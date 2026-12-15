package httpserver

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/clientip"
)

// ===== 失败/尝试限流（防暴力破解与未登录接口滥用）=====
// 按来源 IP（或账号）统计窗口内尝试次数，超过阈值后临时锁定。
// 登录双维度：用户名维度防多 IP 分布式爆破同一账号，IP 维度防单 IP 扫号。
// 用户名不存在也同样计数锁定，锁定响应不构成账号枚举侧信道。
const (
	loginMaxFails     = 8
	loginWindow       = 15 * time.Minute
	loginLockDuration = 15 * time.Minute

	enrollMaxAttempts  = 30
	enrollWindow       = 10 * time.Minute
	enrollLockDuration = 10 * time.Minute
)

type loginAttempt struct {
	fails       int
	windowStart time.Time
	lockedUntil time.Time
}

// LoginLimiter 是一个进程内的简易尝试限流器（登录失败、改密失败、入网尝试共用）。
type LoginLimiter struct {
	mu       sync.Mutex
	m        map[string]*loginAttempt
	maxFails int
	window   time.Duration
	lockDur  time.Duration
}

// NewLoginLimiter 创建登录限流器并启动后台清理协程。
func NewLoginLimiter() *LoginLimiter {
	return newRateLimiter(loginMaxFails, loginWindow, loginLockDuration)
}

func newRateLimiter(maxFails int, window, lockDur time.Duration) *LoginLimiter {
	l := &LoginLimiter{m: make(map[string]*loginAttempt), maxFails: maxFails, window: window, lockDur: lockDur}
	go l.gc()
	return l
}

func (l *LoginLimiter) gc() {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for range t.C {
		now := time.Now()
		l.mu.Lock()
		for k, a := range l.m {
			if now.After(a.lockedUntil) && now.Sub(a.windowStart) > l.window {
				delete(l.m, k)
			}
		}
		l.mu.Unlock()
	}
}

// Reserve 原子预占一次尝试名额：校验（PBKDF2）开始前先计数，
// 并发请求无法靠“都还没记录失败”绕过上限。被锁定时返回剩余时长且不计数。
// 返回的 release 必须调用一次：success=true 清零计数（登录/改密成功），
// success=false 保留本次计数，达到阈值即锁定。入网限流按尝试总数计，
// 成功也不清零，调用方传 false。
func (l *LoginLimiter) Reserve(key string) (release func(success bool), retryAfter time.Duration, blocked bool) {
	return l.ReserveMulti(key)
}

// ReserveMulti 多维度原子预占：任一维度被锁定则整体拒绝且所有维度都不计数，
// 否则所有维度同时计数。登录用它同时占用户名与 IP 两个维度：
// 换 IP 爆破同一用户名会在用户名维度锁定，单 IP 扫多个用户名会在 IP 维度锁定。
// success=true 时所有维度清零。
func (l *LoginLimiter) ReserveMulti(keys ...string) (release func(success bool), retryAfter time.Duration, blocked bool) {
	now := time.Now()
	l.mu.Lock()
	for _, key := range keys {
		if a, ok := l.m[key]; ok && now.Before(a.lockedUntil) {
			if d := a.lockedUntil.Sub(now); d > retryAfter {
				retryAfter = d
			}
		}
	}
	if retryAfter > 0 {
		l.mu.Unlock()
		return nil, retryAfter, true
	}
	for _, key := range keys {
		a, ok := l.m[key]
		if !ok || now.Sub(a.windowStart) > l.window {
			a = &loginAttempt{windowStart: now}
			l.m[key] = a
		}
		a.fails++
		if a.fails >= l.maxFails {
			a.lockedUntil = now.Add(l.lockDur)
		}
	}
	l.mu.Unlock()
	var once sync.Once
	return func(success bool) {
		once.Do(func() {
			if success {
				for _, key := range keys {
					l.Reset(key)
				}
			}
		})
	}, 0, false
}

// Refund 退回一次 Reserve 预占（不清除历史计数）。
// 入网限流用它区分“已知设备复用/证书不符等合法重试”（退回）与
// “新建设备/非法请求”（计数），避免合法设备 5 秒重试把同 IP 锁死。
func (l *LoginLimiter) Refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a, ok := l.m[key]; ok && a.fails > 0 {
		a.fails--
		if a.fails < l.maxFails {
			a.lockedUntil = time.Time{}
		}
	}
}

// Blocked 报告该键当前是否处于锁定期，并返回剩余时长。
func (l *LoginLimiter) Blocked(key string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.m[key]
	if !ok {
		return 0, false
	}
	if now := time.Now(); now.Before(a.lockedUntil) {
		return a.lockedUntil.Sub(now), true
	}
	return 0, false
}

// Fail 记录一次失败；达到阈值即进入锁定期。
// 新代码应使用 Reserve 原子预占，避免并发绕过。
func (l *LoginLimiter) Fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	a, ok := l.m[key]
	if !ok || now.Sub(a.windowStart) > l.window {
		a = &loginAttempt{windowStart: now}
		l.m[key] = a
	}
	a.fails++
	if a.fails >= l.maxFails {
		a.lockedUntil = now.Add(l.lockDur)
	}
}

// Reset 成功后清零失败计数。
func (l *LoginLimiter) Reset(key string) {
	l.mu.Lock()
	delete(l.m, key)
	l.mu.Unlock()
}

// loginLimiter 返回登录/改密限流器；未注入时懒创建，保证测试直接构造 Server 也有限流。
func (s *Server) loginLimiter() *LoginLimiter {
	s.limiterMu.Lock()
	defer s.limiterMu.Unlock()
	if s.Login == nil {
		s.Login = NewLoginLimiter()
	}
	return s.Login
}

// enrollLimiter 返回入网限流器（按来源 IP 计尝试总数）。
func (s *Server) enrollLimiter() *LoginLimiter {
	s.limiterMu.Lock()
	defer s.limiterMu.Unlock()
	if s.enrollLim == nil {
		s.enrollLim = newRateLimiter(enrollMaxAttempts, enrollWindow, enrollLockDuration)
	}
	return s.enrollLim
}

// remoteIP 取来源 IP：默认只用 RemoteAddr，只有命中配置的可信反代才信任转发头。
func (s *Server) remoteIP(r *http.Request) string {
	trusted := ""
	if s.Cfg != nil {
		trusted = s.Cfg.TrustedProxies
	}
	return clientip.FromRequest(r, trusted)
}

// ===== 可信代理与明文 HTTP 判定 =====
// 与 clientip 包同一套语义：TRUSTED_PROXIES 空=自动信任回环/私网/链路本地来源，
// none/off=不信任任何转发头，非空=只信任配置命中的 IP/CIDR。

func remoteAddrIP(remoteAddr string) (netip.Addr, bool) {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}

// isLocalSourceIP 报告地址是否属于回环/私网/链路本地/ULA（反代回源与局域网直连范围）。
// CGNAT 共享段（100.64.0.0/10）不算私网：运营商 NAT 后的直连客户端按公网处理。
func isLocalSourceIP(ip netip.Addr) bool {
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip.Is4() {
		b := ip.As4()
		switch {
		case b[0] == 10:
			return true
		case b[0] == 172 && b[1] >= 16 && b[1] <= 31:
			return true
		case b[0] == 192 && b[1] == 168:
			return true
		}
		return false
	}
	// IPv6 ULA fc00::/7
	b := ip.As16()
	return b[0]&0xfe == 0xfc
}

// trustedProxySource 报告连接来源是否为可信反向代理（可信任其转发头）。
func (s *Server) trustedProxySource(r *http.Request) bool {
	ip, ok := remoteAddrIP(r.RemoteAddr)
	if !ok {
		return false
	}
	trusted := ""
	if s.Cfg != nil {
		trusted = strings.TrimSpace(s.Cfg.TrustedProxies)
	}
	switch strings.ToLower(trusted) {
	case "":
		return isLocalSourceIP(ip)
	case "none", "off":
		return false
	}
	for _, entry := range strings.FieldsFunc(trusted, func(c rune) bool {
		return c == ',' || c == ';' || c == ' ' || c == '\t' || c == '\n' || c == '\r'
	}) {
		if strings.Contains(entry, "/") {
			if p, err := netip.ParsePrefix(entry); err == nil && p.Contains(ip) {
				return true
			}
			continue
		}
		if pip, err := netip.ParseAddr(strings.Trim(entry, "[]")); err == nil && pip.Unmap() == ip {
			return true
		}
	}
	return false
}

// isHTTPS 判断请求实际是否为 HTTPS：直连 TLS，或可信反代回源时其 X-Forwarded-Proto。
// 公网直连客户端伪造的转发头一律不信，避免明文请求冒充 HTTPS 拿到 Secure Cookie/HSTS。
func (s *Server) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !s.trustedProxySource(r) {
		return false
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if i := strings.IndexByte(proto, ','); i >= 0 {
		proto = proto[:i]
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

// plainHTTPAllowed 报告明文 HTTP 请求是否可放行：未启用 TLS 时全部放行（反代/沙箱后）；
// 启用 TLS 时仅私网/回环来源（反代回源、局域网）与可信代理放行，公网明文应跳转 HTTPS。
func (s *Server) plainHTTPAllowed(r *http.Request) bool {
	if s.Cfg == nil || !s.Cfg.TLS {
		return true
	}
	if s.isHTTPS(r) {
		return true
	}
	// 可信代理明确报告原始请求是明文（X-Forwarded-Proto: http）：原始客户端走的
	// 是公网明文，应跳转 HTTPS，而不是借回源通道放行。
	if s.trustedProxySource(r) && strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")) != "" {
		return false
	}
	if ip, ok := remoteAddrIP(r.RemoteAddr); ok && isLocalSourceIP(ip) {
		return true
	}
	return s.trustedProxySource(r)
}

// ===== CSRF 同源校验 =====
// 所有非 GET 请求做同源校验：带 Origin 时其 host 必须与 Host 一致；
// 无 Origin 时看 Sec-Fetch-Site，cross-site/same-site 拒绝；
// 两者皆无视为非浏览器客户端（设备入网/上传）放行。
func checkSameOrigin(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return false
		}
		return strings.EqualFold(u.Host, r.Host)
	}
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))) {
	case "cross-site", "same-site":
		return false
	}
	return true
}

// ===== 登录恒定时校验（防用户名枚举时序侧信道）=====
// 预先生成一份固定的盐/哈希：当用户名不存在时，也执行一次等价耗时的 PBKDF2，
// 让“用户存在 / 不存在”两条分支的耗时一致，避免通过响应时间枚举账号。
var dummySaltB64, dummyHashB64 string

func init() {
	dummySaltB64, dummyHashB64, _ = auth.HashPassword("bbcast-timing-equalizer-dummy")
}

// ===== 安全响应头 =====
// setSecurityHeaders 为所有响应补充基础安全头，CSP 按路径下发：
// 只有定位管理页（/location）放行高德/百度地图 SDK 域名，其余页面
// 只允许同源等必要源（核查过：其他页面脚本/样式/图片/接口全同源，
// 无外部源需求；内联主题脚本需要 script-src 'unsafe-inline'）。
// 注意：高德 JS API v2.0 内核使用 eval/new Function 与 javascript: URL 实现，
// 因此定位页 script-src 必须放开 'unsafe-eval'（必需）与 'unsafe-inline'（javascript: URL 需要），
// 否则报 EvalError 与 "JavaScript URL violates CSP"，并连锁导致 WebGLRender 模块无法构造、地图空白。
// 这是接入高德 v2.0 的已知安全取舍，仅限定位页；OpenStreetMap（默认源）无需此放宽。
// 地图瓦片由定位页 img-src 的 https: 覆盖，地图 API 由 connect-src 的 https: 覆盖。
const (
	cspMapScript = "https://webapi.amap.com https://*.amap.com " +
		"https://api.map.baidu.com https://*.map.baidu.com https://map.baidu.com " +
		"https://*.bdimg.com https://*.bdstatic.com https://dlswbr.baidu.com"
	cspMapStyle = "https://*.amap.com https://api.map.baidu.com " +
		"https://*.map.baidu.com https://*.bdimg.com https://*.bdstatic.com"
)

func setSecurityHeaders(w http.ResponseWriter, https bool, path string) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Permissions-Policy", "camera=(self), microphone=(self), geolocation=(self)")
	csp := "default-src 'self'; " +
		"base-uri 'self'; " +
		"object-src 'none'; " +
		"frame-ancestors 'none'; " +
		"form-action 'self'; "
	if path == "/location" {
		csp += "script-src 'self' 'unsafe-eval' 'unsafe-inline' blob: " + cspMapScript + "; " +
			"style-src 'self' 'unsafe-inline' " + cspMapStyle + "; " +
			"img-src 'self' data: blob: https:; " +
			"media-src 'self' blob: data:; " +
			"font-src 'self' data: " + cspMapStyle + "; " +
			"worker-src 'self' blob: " + cspMapScript + "; " +
			"frame-src 'self' https://*.amap.com https://*.map.baidu.com https://map.baidu.com; " +
			"connect-src 'self' ws: wss: https:"
	} else {
		csp += "script-src 'self' 'unsafe-inline' blob:; " +
			"style-src 'self' 'unsafe-inline'; " +
			"img-src 'self' data: blob:; " +
			"media-src 'self' blob: data:; " +
			"font-src 'self' data:; " +
			"worker-src 'self' blob:; " +
			"frame-src 'self'; " +
			"connect-src 'self' ws: wss:"
	}
	// 百度地图 SDK 的校验/反作弊脚本可能按页面协议拼出 http:// 地址；
	// 在 HTTPS 页面上用 upgrade-insecure-requests 自动升级，避免混合内容被拦截。
	if https {
		csp += "; upgrade-insecure-requests"
	}
	h.Set("Content-Security-Policy", csp)
	if https {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
}
