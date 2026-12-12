package httpserver

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
)

// ===== 登录限流（防暴力破解）=====
// 按来源 IP 统计登录失败次数，超过阈值后临时锁定，抵御口令爆破。
// 只按 IP 限流（不按用户名），避免“按用户名锁定”本身变成账号枚举侧信道。
const (
	loginMaxFails     = 8
	loginWindow       = 15 * time.Minute
	loginLockDuration = 15 * time.Minute
)

type loginAttempt struct {
	fails       int
	windowStart time.Time
	lockedUntil time.Time
}

// LoginLimiter 是一个进程内的简易登录失败限流器。
type LoginLimiter struct {
	mu sync.Mutex
	m  map[string]*loginAttempt
}

// NewLoginLimiter 创建限流器并启动后台清理协程。
func NewLoginLimiter() *LoginLimiter {
	l := &LoginLimiter{m: make(map[string]*loginAttempt)}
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
			if now.After(a.lockedUntil) && now.Sub(a.windowStart) > loginWindow {
				delete(l.m, k)
			}
		}
		l.mu.Unlock()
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
func (l *LoginLimiter) Fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	a, ok := l.m[key]
	if !ok || now.Sub(a.windowStart) > loginWindow {
		a = &loginAttempt{windowStart: now}
		l.m[key] = a
	}
	a.fails++
	if a.fails >= loginMaxFails {
		a.lockedUntil = now.Add(loginLockDuration)
	}
}

// Reset 登录成功后清零失败计数。
func (l *LoginLimiter) Reset(key string) {
	l.mu.Lock()
	delete(l.m, key)
	l.mu.Unlock()
}

// remoteIP 取真实来源 IP，优先使用反向代理透传的 X-Forwarded-For / X-Real-IP。
func remoteIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if xr := r.Header.Get("X-Real-IP"); xr != "" {
		return xr
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// ===== 登录恒定时校验（防用户名枚举时序侧信道）=====
// 预先生成一份固定的盐/哈希：当用户名不存在时，也执行一次等价耗时的 PBKDF2，
// 让“用户存在 / 不存在”两条分支的耗时一致，避免通过响应时间枚举账号。
var dummySaltB64, dummyHashB64 string

func init() {
	dummySaltB64, dummyHashB64, _ = auth.HashPassword("bbcast-timing-equalizer-dummy")
}

// ===== 安全响应头 =====
// setSecurityHeaders 为所有响应补充基础安全头。
// CSP 默认只允许同源脚本；定位页会按用户选择加载高德/百度地图 SDK，
// 因此对这两家 SDK 的公开资源域名做最小放行，而不是整体放开 https:。
// 地图瓦片仍由 img-src 的 https: 覆盖，API 请求由 connect-src 的 https: 覆盖。
// 注意：高德 JS API v2.0 内核使用 eval/new Function 与 javascript: URL 实现，
// 因此 script-src 必须放开 'unsafe-eval'（必需）与 'unsafe-inline'（javascript: URL 需要），
// 否则报 EvalError 与 "JavaScript URL violates CSP"，并连锁导致 WebGLRender 模块无法构造、地图空白。
// 这是接入高德 v2.0 的已知安全取舍；OpenStreetMap（默认源）无需此放宽。
const (
	cspMapScript = "https://webapi.amap.com https://*.amap.com " +
		"https://api.map.baidu.com https://*.map.baidu.com https://map.baidu.com " +
		"https://*.bdimg.com https://*.bdstatic.com https://dlswbr.baidu.com"
	cspMapStyle = "https://*.amap.com https://api.map.baidu.com " +
		"https://*.map.baidu.com https://*.bdimg.com https://*.bdstatic.com"
)

func setSecurityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("Permissions-Policy", "camera=(self), microphone=(self), geolocation=(self)")
	csp := "default-src 'self'; " +
		"base-uri 'self'; " +
		"object-src 'none'; " +
		"frame-ancestors 'none'; " +
		"form-action 'self'; " +
		"script-src 'self' 'unsafe-eval' 'unsafe-inline' blob: " + cspMapScript + "; " +
		"style-src 'self' 'unsafe-inline' " + cspMapStyle + "; " +
		"img-src 'self' data: blob: https:; " +
		"media-src 'self' blob: data:; " +
		"font-src 'self' data: " + cspMapStyle + "; " +
		"worker-src 'self' blob: " + cspMapScript + "; " +
		"frame-src 'self' https://*.amap.com https://*.map.baidu.com https://map.baidu.com; " +
		"connect-src 'self' ws: wss: https:"
	// 百度地图 SDK 的校验/反作弊脚本可能按页面协议拼出 http:// 地址；
	// 在 HTTPS 页面上用 upgrade-insecure-requests 自动升级，避免混合内容被拦截。
	if isHTTPS(r) {
		csp += "; upgrade-insecure-requests"
	}
	h.Set("Content-Security-Policy", csp)
	if isHTTPS(r) {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
}
