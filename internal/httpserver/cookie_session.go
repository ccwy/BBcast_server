package httpserver

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 强制所有 Cookie 会话级，关浏览器即失效，分三层尽力覆盖：
//  1. 剥离本服务响应 Set-Cookie 里的 Max-Age/Expires（本服务下发或透传的都算）；
//     删除 Cookie（Max-Age<=0 或 Expires 已过期）原样保留，否则退出登录删不掉。
//  2. 请求带来的每个非本服务 Cookie（反代/浏览器插件插入的，含 HttpOnly 的，
//     服务端不认也照样处理），在响应里同名同值、Path=/、无过期回写为会话级，
//     覆盖浏览器里那份持久版；除 host-only 外还按请求 Host 逐级剥标签，
//     对每个父域各发一份带 Domain=父域 的会话级副本，覆盖父域那份持久版
//     （如 _clck 在 .192286.xyz 上一份、子域 host-only 回写覆盖不了它）；
//     本服务 Cookie 本已会话级，不重复回写。
//  3. 前端 JS 定时扫描 document.cookie，把可见 Cookie 重写为会话级
//     （插件在页面打开期间中途插入的也能转，见 webassets/js/core/i18n.js）。
//
// 边界：反代若每个响应都重新插入持久 Cookie、且其 Set-Cookie 排在本服务
// 响应头之后，浏览器以最后一条为准，同响应内本服务的回写会被覆盖——
// 本服务回写只能在下一请求再覆盖回去，反代每响应都插则永远压不过，
// 这种只能在反代侧关掉插入；其余情况（插入一次、插件插入）都能覆盖。
func stripCookiePersistence(v string) string {
	parts := strings.Split(v, ";")
	out := make([]string, 0, len(parts))
	out = append(out, strings.TrimSpace(parts[0]))
	for _, p := range parts[1:] {
		attr := strings.TrimSpace(p)
		name, val, _ := strings.Cut(attr, "=")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "max-age":
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n <= 0 {
				return v // 删除 Cookie，保留
			}
			continue
		case "expires":
			if t, err := http.ParseTime(strings.TrimSpace(val)); err == nil && !t.After(time.Now()) {
				return v // 已过期即删除，保留
			}
			continue
		}
		if attr != "" {
			out = append(out, attr)
		}
	}
	return strings.Join(out, "; ")
}

func forceSessionCookies(h http.Header) {
	vals := h.Values("Set-Cookie")
	if len(vals) == 0 {
		return
	}
	h.Del("Set-Cookie")
	for _, v := range vals {
		h.Add("Set-Cookie", stripCookiePersistence(v))
	}
}

// ownCookies 本服务自己的 Cookie 名，本已会话级，不参与未知 Cookie 回写。
var ownCookies = map[string]bool{sessionCookie: true, "bbcast-lang": true}

// parentDomains 按请求 Host 逐级剥标签列出父域（至少两段）：
// bbcast.192286.xyz -> [192286.xyz]，a.b.example.com -> [b.example.com example.com]。
// IP、localhost、单标签主机名没有父域，返回 nil。
// 公共后缀（如 co.uk）浏览器会拒绝写入，无副作用。
func parentDomains(host string) []string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" || host == "localhost" || net.ParseIP(host) != nil {
		return nil
	}
	labels := strings.Split(host, ".")
	var out []string
	for i := 1; len(labels)-i >= 2; i++ {
		out = append(out, strings.Join(labels[i:], "."))
	}
	return out
}

// rewriteUnknownCookies 把请求带来的非本服务 Cookie 回写为会话级（同名同值、
// Path=/、无 Max-Age/Expires）。请求头看不到原 Cookie 的属性与 Domain，
// 除 host-only 一份外，对每个父域再发一份 Domain=父域，覆盖父域持久版。
// 统一带 HttpOnly 防把原本 HttpOnly 的降级成 JS 可读，Secure 按是否 HTTPS，
// SameSite=Lax。响应里已下发同名 Cookie（含删除）时不回写，避免复活刚删的。
func rewriteUnknownCookies(h http.Header, reqCookies []*http.Cookie, https bool, host string) {
	if len(reqCookies) == 0 {
		return
	}
	set := map[string]bool{}
	for _, v := range h.Values("Set-Cookie") {
		if name, _, ok := strings.Cut(v, "="); ok {
			set[strings.TrimSpace(name)] = true
		}
	}
	seen := map[string]bool{}
	domains := append([]string{""}, parentDomains(host)...) // "" = host-only
	for _, c := range reqCookies {
		if c == nil || ownCookies[c.Name] || set[c.Name] || seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		for _, d := range domains {
			v := (&http.Cookie{
				Name: c.Name, Value: c.Value, Path: "/", Domain: d,
				HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: https,
			}).String()
			if v != "" { // 名字/值非法时 String() 返回空，跳过不下发
				h.Add("Set-Cookie", v)
			}
		}
	}
}

// sessionCookieWriter 在响应头真正写出前统一剥离 Cookie 持久化属性，
// 并把请求带来的未知 Cookie 回写为会话级。
type sessionCookieWriter struct {
	http.ResponseWriter
	reqCookies []*http.Cookie
	https      bool
	host       string
	wrote      bool
}

// expireOwnDomainCookies 删除本服务 Cookie 的 Domain 变体残留。
// 本服务只下发 host-only 会话/语言 Cookie；父域或 Domain=本机 的同名副本
// （旧版、反代或前端克隆留下）会与新值同时发送且顺序不定，旧值排前时
// 服务端曾误判未登录（iOS 14 登录后弹回登录页）。请求带了自有 Cookie 名
// 时，在响应里把 Domain 变体逐个过期，只保留 host-only 一份。
func expireOwnDomainCookies(h http.Header, reqCookies []*http.Cookie, https bool, host string) {
	present := map[string]bool{}
	for _, c := range reqCookies {
		if c != nil && ownCookies[c.Name] {
			present[c.Name] = true
		}
	}
	if len(present) == 0 {
		return
	}
	domains := parentDomains(host)
	if hname := cookieHostName(host); hname != "" {
		domains = append([]string{hname}, domains...)
	}
	for name := range present {
		for _, d := range domains {
			v := (&http.Cookie{
				Name: name, Value: "", Path: "/", Domain: d, MaxAge: -1,
				HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: https,
			}).String()
			if v != "" {
				h.Add("Set-Cookie", v)
			}
		}
	}
}

// cookieHostName 返回可作 Domain 属性的主机名（去端口）；IP/localhost 返回空。
func cookieHostName(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" || host == "localhost" || net.ParseIP(host) != nil || !strings.Contains(host, ".") {
		return ""
	}
	return host
}

func (w *sessionCookieWriter) strip() {
	if !w.wrote {
		w.wrote = true
		forceSessionCookies(w.Header())
		rewriteUnknownCookies(w.Header(), w.reqCookies, w.https, w.host)
		expireOwnDomainCookies(w.Header(), w.reqCookies, w.https, w.host)
	}
}

func (w *sessionCookieWriter) WriteHeader(code int) {
	w.strip()
	w.ResponseWriter.WriteHeader(code)
}

func (w *sessionCookieWriter) Write(p []byte) (int, error) {
	w.strip()
	return w.ResponseWriter.Write(p)
}

func (w *sessionCookieWriter) ReadFrom(src io.Reader) (int64, error) {
	w.strip()
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	return io.Copy(struct{ io.Writer }{w.ResponseWriter}, src)
}

func (w *sessionCookieWriter) Flush() {
	w.strip()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *sessionCookieWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.strip()
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return h.Hijack()
}

func (w *sessionCookieWriter) Push(target string, opts *http.PushOptions) error {
	if p, ok := w.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return http.ErrNotSupported
}

// Unwrap 让 http.ResponseController 能穿透到原始 ResponseWriter。
func (w *sessionCookieWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
