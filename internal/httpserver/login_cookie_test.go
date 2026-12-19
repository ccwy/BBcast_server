package httpserver

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/config"
	"bbcast/server/internal/store"
)

// 同名会话 Cookie 多份时旧值排前也不能误判未登录（iOS 14 登录回跳）：
// 逐个校验，任一有效即认。
func TestDuplicateSessionCookieStaleFirst(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := &Server{St: st, Auth: auth.NewManager(time.Hour)}
	sess, err := s.Auth.Create("u1", "t1", "owner")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://bb.example.com/api/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "stale-invalid"})
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess.Token})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"loggedIn":true`) {
		t.Fatalf("旧 Cookie 排前仍应认有效会话，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 只有旧值时仍未登录。
	req2 := httptest.NewRequest(http.MethodGet, "https://bb.example.com/api/me", nil)
	req2.AddCookie(&http.Cookie{Name: sessionCookie, Value: "stale-invalid"})
	rec2 := httptest.NewRecorder()
	s.ServeHTTP(rec2, req2)
	if !strings.Contains(rec2.Body.String(), `"loggedIn":false`) {
		t.Fatalf("只有旧 Cookie 应未登录，实际 %s", rec2.Body.String())
	}
}

// 请求带自有 Cookie 时，响应过期 Domain 变体残留，只留 host-only 一份。
func TestExpireOwnDomainCookies(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &sessionCookieWriter{ResponseWriter: rec, https: true,
		host: "bbcast-server-android-224.192286.xyz:51242",
		reqCookies: []*http.Cookie{
			{Name: sessionCookie, Value: "stale"},
			{Name: sessionCookie, Value: "new"},
			{Name: "bbcast-lang", Value: "zh"},
		}}
	w.WriteHeader(http.StatusOK)
	joined := strings.Join(rec.Header().Values("Set-Cookie"), "\n")
	for _, want := range []string{
		sessionCookie + "=; Path=/; Domain=bbcast-server-android-224.192286.xyz; Max-Age=0",
		sessionCookie + "=; Path=/; Domain=192286.xyz; Max-Age=0",
		"bbcast-lang=; Path=/; Domain=192286.xyz; Max-Age=0",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("应过期 Domain 变体 %q，实际 %v", want, rec.Header().Values("Set-Cookie"))
		}
	}
	if strings.Contains(joined, sessionCookie+"=stale") || strings.Contains(joined, sessionCookie+"=new") {
		t.Errorf("不应回写自有 Cookie 值：%v", rec.Header().Values("Set-Cookie"))
	}
}

// 原生表单登录：成功 303 跳首页并下发会话 Cookie，失败 303 回登录页带 err 码。
func TestNativeFormLogin(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	salt, hash, err := auth.HashPassword("correct-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUser(store.User{ID: "u1", TenantID: "t1", Username: "admin",
		PwdHash: hash, Salt: salt, Role: "owner", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, Auth: auth.NewManager(time.Hour), Cfg: &config.Config{TLS: true}}
	post := func(password string) *httptest.ResponseRecorder {
		form := url.Values{"username": {"admin"}, "password": {password}}
		req := httptest.NewRequest(http.MethodPost, "https://bb.example.com/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://bb.example.com")
		req.RemoteAddr = "203.0.113.9:1234"
		// 旧 Cookie 排前模拟 iOS 14 残留，登录响应应清理 Domain 变体。
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "stale-invalid"})
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}
	rec := post("correct-password")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("原生登录成功应 303 跳 /，实际 %d Location=%q", rec.Code, rec.Header().Get("Location"))
	}
	var hasSession, hasExpire bool
	for _, v := range rec.Header().Values("Set-Cookie") {
		if strings.HasPrefix(v, sessionCookie+"=") && !strings.Contains(v, "Domain=") && !strings.Contains(v, "Max-Age=0") {
			hasSession = true
		}
		if strings.Contains(v, "Domain=example.com") && strings.Contains(v, "Max-Age=0") {
			hasExpire = true
		}
	}
	if !hasSession || !hasExpire {
		t.Fatalf("应下发 host-only 会话并过期 Domain 变体，实际 %v", rec.Header().Values("Set-Cookie"))
	}
	rec = post("wrong-password")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login?err=bad" {
		t.Fatalf("原生登录失败应 303 回 /login?err=bad，实际 %d Location=%q", rec.Code, rec.Header().Get("Location"))
	}
}
