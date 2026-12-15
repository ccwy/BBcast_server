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

// 请求带来的未知 Cookie（反代/插件插入）回写为会话级；本服务 Cookie 不重复，
// 响应已下发同名（含删除）的不回写，重复名只回写一次。
func TestRewriteUnknownCookiesSessionLevel(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &sessionCookieWriter{ResponseWriter: rec, https: true, reqCookies: []*http.Cookie{
		{Name: "proxy_affinity", Value: "abc"},
		{Name: "plugin_x", Value: "1"},
		{Name: "plugin_x", Value: "2"},
		{Name: sessionCookie, Value: "tok"},
		{Name: "bbcast-lang", Value: "zh"},
		{Name: "gone", Value: "old"},
	}}
	w.Header().Add("Set-Cookie", "gone=; Path=/; Max-Age=0")
	w.WriteHeader(http.StatusOK)
	got := rec.Header().Values("Set-Cookie")
	if len(got) != 3 {
		t.Fatalf("应为删除 gone + 回写 2 个未知 Cookie，实际 %v", got)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{"proxy_affinity=abc", "plugin_x=1", "Path=/", "HttpOnly", "Secure", "SameSite=Lax"} {
		if !strings.Contains(joined, want) {
			t.Errorf("回写应含 %q：%v", want, got)
		}
	}
	for _, bad := range []string{"Max-Age=31536000", "Expires=", sessionCookie + "=", "bbcast-lang=", "plugin_x=2", "gone=old"} {
		if strings.Contains(joined, bad) {
			t.Errorf("不应含 %q：%v", bad, got)
		}
	}
	if !strings.Contains(got[0], "Max-Age=0") {
		t.Errorf("删除 Cookie 应保留且不被回写复活：%v", got)
	}
	// 明文 HTTP 回写不带 Secure。
	rec2 := httptest.NewRecorder()
	w2 := &sessionCookieWriter{ResponseWriter: rec2, reqCookies: []*http.Cookie{{Name: "x", Value: "y"}}}
	w2.WriteHeader(http.StatusOK)
	if v := rec2.Header().Get("Set-Cookie"); strings.Contains(v, "Secure") || !strings.Contains(v, "x=y") {
		t.Errorf("HTTP 回写不应带 Secure：%s", v)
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
