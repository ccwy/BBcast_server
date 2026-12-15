package httpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 中间件剥离所有 Set-Cookie 的 Max-Age/Expires（任何来源），删除 Cookie 保留。
func TestForceSessionCookies(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &sessionCookieWriter{ResponseWriter: rec}
	w.Header().Add("Set-Cookie", "a=1; Path=/; Max-Age=31536000; HttpOnly; SameSite=Lax")
	w.Header().Add("Set-Cookie", "b=2; Expires=Wed, 21 Oct 2099 07:28:00 GMT; Secure")
	w.Header().Add("Set-Cookie", "bbcast_sess=; Path=/; Max-Age=0; HttpOnly")
	w.WriteHeader(http.StatusOK)
	got := rec.Header().Values("Set-Cookie")
	if len(got) != 3 {
		t.Fatalf("应保留 3 个 Cookie，实际 %v", got)
	}
	if strings.Contains(strings.ToLower(got[0]), "max-age") || !strings.Contains(got[0], "HttpOnly") {
		t.Errorf("a 应剥离 Max-Age 且保留 HttpOnly：%s", got[0])
	}
	if strings.Contains(strings.ToLower(got[1]), "expires") || !strings.Contains(got[1], "Secure") {
		t.Errorf("b 应剥离 Expires 且保留 Secure：%s", got[1])
	}
	if !strings.Contains(got[2], "Max-Age=0") {
		t.Errorf("删除 Cookie 应原样保留：%s", got[2])
	}
}

// 隐式 200（只 Write）同样剥离。
func TestForceSessionCookiesImplicitWrite(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &sessionCookieWriter{ResponseWriter: rec}
	w.Header().Set("Set-Cookie", "x=y; max-age=86400")
	w.Write([]byte("ok"))
	if v := rec.Header().Get("Set-Cookie"); strings.Contains(strings.ToLower(v), "max-age") {
		t.Errorf("隐式 Write 应剥离 Max-Age：%s", v)
	}
}
