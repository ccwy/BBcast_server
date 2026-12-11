package httpserver

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSecurityHeadersAllowMapSDKs(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://example.test/location", nil)
	w := httptest.NewRecorder()
	setSecurityHeaders(w, req)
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
	if strings.Contains(script, "'unsafe-eval'") || strings.Contains(script, "'unsafe-inline'") {
		t.Fatalf("script-src 不应放开 unsafe-eval/unsafe-inline: %s", script)
	}
	if strings.Contains(csp, "upgrade-insecure-requests") {
		t.Fatalf("HTTP 请求不应下发 upgrade-insecure-requests: %s", csp)
	}
}

func TestSecurityHeadersUpgradeInsecureOnHTTPS(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "https://example.test/location", nil)
	req.TLS = &tls.ConnectionState{}
	w := httptest.NewRecorder()
	setSecurityHeaders(w, req)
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
