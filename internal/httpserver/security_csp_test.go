package httpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/config"
)

func TestSecurityHeadersAllowMapSDKs(t *testing.T) {
	w := httptest.NewRecorder()
	setSecurityHeaders(w, false, "/location")
	csp := w.Header().Get("Content-Security-Policy")

	for _, host := range []string{
		"https://webapi.amap.com",
		"https://*.amap.com",
		"https://api.map.baidu.com",
		"https://*.bdimg.com",
		"https://*.bdstatic.com",
		"https://dlswbr.baidu.com",
	} {
		if !strings.Contains(csp, host) {
			t.Fatalf("CSP 缺少地图 SDK 域名 %s: %s", host, csp)
		}
	}
	script := cspDirective(csp, "script-src")
	// 高德 JS API v2.0 内核使用 eval/new Function 与 javascript: URL，
	// 接入高德必须放开 'unsafe-eval'（必需）与 'unsafe-inline'（javascript: URL）。
	// 这是第三方地图 SDK 的已知安全取舍；OpenStreetMap（默认源）不需要。
	if !strings.Contains(script, "'unsafe-eval'") {
		t.Fatalf("接入高德地图需要 script-src 放开 'unsafe-eval': %s", script)
	}
	if !strings.Contains(script, "'unsafe-inline'") {
		t.Fatalf("接入高德地图需要 script-src 放开 'unsafe-inline': %s", script)
	}
	if strings.Contains(csp, "upgrade-insecure-requests") {
		t.Fatalf("HTTP 请求不应下发 upgrade-insecure-requests: %s", csp)
	}
}

func TestSecurityHeadersNoMapDomainsOffLocation(t *testing.T) {
	for _, path := range []string{"/", "/live", "/devices", "/login", "/api/devices"} {
		w := httptest.NewRecorder()
		setSecurityHeaders(w, true, path)
		csp := w.Header().Get("Content-Security-Policy")
		for _, host := range []string{"amap.com", "baidu.com", "bdimg.com", "bdstatic.com", "'unsafe-eval'", "img-src 'self' data: blob: https:", "connect-src 'self' ws: wss: https:"} {
			if strings.Contains(csp, host) {
				t.Fatalf("%s CSP 不应含地图放行 %s: %s", path, host, csp)
			}
		}
		if !strings.Contains(csp, "script-src 'self' 'unsafe-inline' blob:") {
			t.Fatalf("%s CSP script-src 应只同源: %s", path, csp)
		}
	}
}

func TestSecurityHeadersUpgradeInsecureOnHTTPS(t *testing.T) {
	w := httptest.NewRecorder()
	setSecurityHeaders(w, true, "/")
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "upgrade-insecure-requests") {
		t.Fatalf("HTTPS 响应应包含 upgrade-insecure-requests: %s", csp)
	}
}

func cspDirective(csp, name string) string {
	for _, part := range strings.Split(csp, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, name+" ") {
			return part
		}
	}
	return ""
}

func TestCheckSameOrigin(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		want    bool
	}{
		{"no origin non-browser", nil, true},
		{"same origin", map[string]string{"Origin": "https://example.test"}, true},
		{"cross origin", map[string]string{"Origin": "https://evil.test"}, false},
		{"null origin", map[string]string{"Origin": "null"}, false},
		{"fetch cross-site", map[string]string{"Sec-Fetch-Site": "cross-site"}, false},
		{"fetch same-site", map[string]string{"Sec-Fetch-Site": "same-site"}, false},
		{"fetch same-origin", map[string]string{"Sec-Fetch-Site": "same-origin"}, true},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodPost, "https://example.test/api/logout", nil)
		for k, v := range c.headers {
			req.Header.Set(k, v)
		}
		if got := checkSameOrigin(req); got != c.want {
			t.Errorf("%s: checkSameOrigin=%v want %v", c.name, got, c.want)
		}
	}
}

func TestIsHTTPSOnlyTrustsTrustedProxy(t *testing.T) {
	s := &Server{Cfg: &config.Config{TLS: true}}
	// 公网直连伪造 X-Forwarded-Proto 不得冒充 HTTPS
	req := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("X-Forwarded-Proto", "https")
	if s.isHTTPS(req) {
		t.Fatal("公网伪造转发头不应判定为 HTTPS")
	}
	if s.plainHTTPAllowed(req) {
		t.Fatal("公网明文不应放行")
	}
	// 私网反代回源 + 转发头 https 放行
	req.RemoteAddr = "172.17.0.1:1234"
	if !s.isHTTPS(req) || !s.plainHTTPAllowed(req) {
		t.Fatal("私网反代回源应判定 HTTPS 并放行")
	}
	// 反代明确报告原始明文：应跳转
	req.Header.Set("X-Forwarded-Proto", "http")
	if s.plainHTTPAllowed(req) {
		t.Fatal("反代报告原始明文时不应放行")
	}
	// 局域网直连明文放行
	req.Header.Del("X-Forwarded-Proto")
	req.RemoteAddr = "192.168.1.50:1234"
	if !s.plainHTTPAllowed(req) {
		t.Fatal("私网直连明文应放行")
	}
	// TRUSTED_PROXIES=none 时不信任何转发头
	s2 := &Server{Cfg: &config.Config{TLS: true, TrustedProxies: "none"}}
	req.RemoteAddr = "172.17.0.1:1234"
	req.Header.Set("X-Forwarded-Proto", "https")
	if s2.isHTTPS(req) {
		t.Fatal("none 时不应信任转发头")
	}
}

func TestLoginLimiterReserveAtomic(t *testing.T) {
	l := newRateLimiter(3, time.Minute, time.Minute)
	for i := 0; i < 3; i++ {
		release, _, blocked := l.Reserve("k")
		if blocked {
			t.Fatalf("第 %d 次预占不应被锁", i+1)
		}
		release(false)
	}
	if _, _, blocked := l.Reserve("k"); !blocked {
		t.Fatal("达到上限后应锁定")
	}
	// 成功清零
	l2 := newRateLimiter(3, time.Minute, time.Minute)
	release, _, _ := l2.Reserve("k")
	release(true)
	for i := 0; i < 3; i++ {
		r, _, blocked := l2.Reserve("k")
		if blocked {
			t.Fatal("成功清零后不应提前锁定")
		}
		r(false)
	}
	// Refund 退回单个名额
	l3 := newRateLimiter(2, time.Minute, time.Minute)
	r1, _, _ := l3.Reserve("k")
	_ = r1
	l3.Refund("k")
	for i := 0; i < 2; i++ {
		r, _, blocked := l3.Reserve("k")
		if blocked {
			t.Fatal("Refund 后名额应恢复")
		}
		r(false)
	}
}

func TestPlainHTTPPublicRedirectsToHTTPS(t *testing.T) {
	s := &Server{Cfg: &config.Config{TLS: true}}
	req := httptest.NewRequest(http.MethodGet, "http://example.test:23676/login?x=1", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusPermanentRedirect {
		t.Fatalf("公网明文应 308，实际 %d", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "https://example.test:23676/login?x=1" {
		t.Fatalf("Location 错误: %s", loc)
	}
}

func TestCrossSitePostForbidden(t *testing.T) {
	s := &Server{Cfg: &config.Config{TLS: true}}
	req := httptest.NewRequest(http.MethodPost, "https://example.test/api/logout", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("Origin", "https://evil.test")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("跨站 POST 应 403，实际 %d", w.Code)
	}
}

func TestLoginLimiterDualDimension(t *testing.T) {
	// 多 IP 爆破同一用户名：用户名维度锁定，换新 IP 也拒绝，
	// 且被拒时新 IP 维度不计数。
	l := newRateLimiter(3, time.Minute, time.Minute)
	for i := 0; i < 3; i++ {
		release, _, blocked := l.ReserveMulti("user:alice", "ip:1.1.1."+string(rune('1'+i)))
		if blocked {
			t.Fatalf("第 %d 次不应被锁", i+1)
		}
		release(false)
	}
	if _, _, blocked := l.ReserveMulti("user:alice", "ip:9.9.9.9"); !blocked {
		t.Fatal("换 IP 爆破同一用户名应被用户名维度锁定")
	}
	if _, ok := l.m["ip:9.9.9.9"]; ok {
		t.Fatal("被锁拒绝时 IP 维度不应计数")
	}
	// 单 IP 扫多个用户名：IP 维度锁定，换用户名也拒绝。
	l2 := newRateLimiter(3, time.Minute, time.Minute)
	for i := 0; i < 3; i++ {
		release, _, blocked := l2.ReserveMulti("user:u"+string(rune('1'+i)), "ip:2.2.2.2")
		if blocked {
			t.Fatalf("第 %d 次不应被锁", i+1)
		}
		release(false)
	}
	if _, _, blocked := l2.ReserveMulti("user:other", "ip:2.2.2.2"); !blocked {
		t.Fatal("单 IP 扫号应被 IP 维度锁定")
	}
	// 成功双维度清零。
	l3 := newRateLimiter(2, time.Minute, time.Minute)
	release, _, _ := l3.ReserveMulti("user:bob", "ip:3.3.3.3")
	release(true)
	for i := 0; i < 2; i++ {
		r, _, blocked := l3.ReserveMulti("user:bob", "ip:3.3.3.3")
		if blocked {
			t.Fatal("成功清零后不应提前锁定")
		}
		r(false)
	}
}
