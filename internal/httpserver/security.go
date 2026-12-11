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

// validatePasswordStrength 返回空串表示通过，否则返回中文失败原因。
// 策略：至少 10 位，且同时包含字母和数字，拒绝 123456 这类弱口令。
func validatePasswordStrength(pw string) string {
	if len([]rune(pw)) < 10 {
		return "密码至少 10 位"
	}
	var hasLetter, hasDigit bool
	for _, c := range pw {
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c > 0x7f:
			hasLetter = true
		}
	}
	if !hasLetter || !hasDigit {
		return "密码需同时包含字母和数字"
	}
	return ""
}

// ===== 安全响应头 =====
// setSecurityHeaders 为所有响应补充基础安全头。
// CSP 采用宽松但有效的策略：允许自身与外链脚本/地图瓦片、内联样式、ws/wss 与 blob/媒体，
// 以免影响实时画面、地图、WebRTC 等既有功能；同时禁止被 iframe 嵌套（防点击劫持）、
// 禁止 object 加载、限制 base-uri / form-action。
func setSecurityHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Permissions-Policy", "camera=(self), microphone=(self), geolocation=(self)")
	h.Set("Content-Security-Policy",
		"default-src 'self'; "+
			"base-uri 'self'; "+
			"object-src 'none'; "+
			"frame-ancestors 'none'; "+
			"form-action 'self'; "+
			"script-src 'self' 'unsafe-inline' https:; "+
			"style-src 'self' 'unsafe-inline'; "+
			"img-src 'self' data: blob: https:; "+
			"media-src 'self' blob: data:; "+
			"font-src 'self' data:; "+
			"connect-src 'self' ws: wss: https:")
	if isHTTPS(r) {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
}
