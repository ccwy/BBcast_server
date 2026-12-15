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

// 强制所有 Cookie 会话级：剥离 Set-Cookie 响应头里的 Max-Age/Expires，
// 不管是本服务下发、还是经本服务响应透传的第三方 Cookie，关浏览器即失效。
// 删除 Cookie（Max-Age<=0 或 Expires 已过期）原样保留，否则退出登录删不掉。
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

// sessionCookieWriter 在响应头真正写出前统一剥离 Cookie 持久化属性。
type sessionCookieWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *sessionCookieWriter) strip() {
	if !w.wrote {
		w.wrote = true
		forceSessionCookies(w.Header())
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
