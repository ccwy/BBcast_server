package httpserver

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/artifact"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/config"
	"bbcast/server/internal/store"
)

// 每个页面路由都必须有对应的模板文件，避免新模块漏放模板后在线上 404。
func TestPageRoutesHaveTemplates(t *testing.T) {
	want := []string{"/", "/devices", "/install", "/location", "/live", "/camera", "/gallery", "/sms", "/calls", "/contacts", "/files", "/apps", "/screenrecord"}
	if pageRoutes["/"] != "devices.html" || pageRoutes["/live"] != "live.html" {
		t.Errorf("首页应为设备管理、实时画面应为 /live，实际 /=%s /live=%s", pageRoutes["/"], pageRoutes["/live"])
	}
	for _, p := range want {
		file, ok := pageRoutes[p]
		if !ok {
			t.Errorf("页面路由缺失：%s", p)
			continue
		}
		full := filepath.Join("..", "..", "webassets", "pages", file)
		if _, err := os.Stat(full); err != nil {
			t.Errorf("模板不存在：%s -> %s", p, full)
		}
	}
}

func TestClampLimit(t *testing.T) {
	cases := []struct{ in, def, max, want int }{
		{0, 30, 200, 30},
		{-5, 30, 200, 30},
		{10, 30, 200, 10},
		{999, 30, 200, 200},
	}
	for _, c := range cases {
		if got := clampLimit(c.in, c.def, c.max); got != c.want {
			t.Errorf("clampLimit(%d,%d,%d)=%d，期望 %d", c.in, c.def, c.max, got, c.want)
		}
	}
}

func TestQueryLimit(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/sms?limit=500", nil)
	if got := queryLimit(r, 30, 200); got != 200 {
		t.Errorf("limit 应被夹到 200，实际 %d", got)
	}
	r = httptest.NewRequest(http.MethodGet, "/api/sms?limit=abc", nil)
	if got := queryLimit(r, 30, 200); got != 30 {
		t.Errorf("非法 limit 应回退默认值 30，实际 %d", got)
	}
}

// 参数缺失/方法错误时必须在触达设备前就返回，避免无意义的等待。
func TestNewHandlersValidateEarly(t *testing.T) {
	s := &Server{}

	rec := httptest.NewRecorder()
	s.handleCameraPhoto(rec, httptest.NewRequest(http.MethodGet, "/api/camera/photo", nil), nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("camera GET 应为 405，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.handleGalleryThumb(rec, httptest.NewRequest(http.MethodGet, "/api/gallery/thumb", nil), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("缺少 id 应为 422，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.handleFileDownload(rec, httptest.NewRequest(http.MethodGet, "/api/files/download", nil), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("缺少 path 应为 422，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/apps/open", strings.NewReader(`{"package":"  "}`))
	s.handleAppOpen(rec, req, nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("空包名应为 422，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/apps/uninstall", strings.NewReader(`{"packages":[]}`))
	s.handleAppUninstall(rec, req, nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("空批量卸载应为 422，实际 %d", rec.Code)
	}
}

// 登录 Cookie 必须是会话级：无 Max-Age/Expires，关浏览器即退出登录。
// token 只存在该 Cookie 里（前端不写 localStorage），不会跳登录循环。
func TestSessionCookieIsSessionLevel(t *testing.T) {
	rec := httptest.NewRecorder()
	setSessionCookie(rec, true, "tok-123")
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("应下发 1 个 Cookie，实际 %d", len(cookies))
	}
	c := cookies[0]
	if c.Name != sessionCookie || c.Value != "tok-123" {
		t.Fatalf("Cookie 名称/值错误：%s=%s", c.Name, c.Value)
	}
	if c.MaxAge != 0 || !c.Expires.IsZero() {
		t.Fatalf("登录 Cookie 必须是会话级，MaxAge=%d Expires=%v", c.MaxAge, c.Expires)
	}
	if !c.HttpOnly {
		t.Fatal("页面鉴权 Cookie 必须是 HttpOnly")
	}
	if !c.Secure {
		t.Fatal("HTTPS 下页面鉴权 Cookie 必须是 Secure")
	}
}

func TestRTCDeviceType(t *testing.T) {
	cases := map[string]string{
		"rtc_offer":   "offer",
		"rtc_restart": "restart",
		"rtc_ice":     "ice",
		"rtc_cancel":  "cancel",
	}
	for in, want := range cases {
		if got := rtcDeviceType(in); got != want {
			t.Fatalf("rtcDeviceType(%q)=%q, want %q", in, got, want)
		}
	}
}

// /dl 签名必须带时间戳且 7 天内有效；文件名净化防响应头注入。
func TestDownloadSignatureExpiry(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	art, err := artifact.New(filepath.Join(t.TempDir(), "artifacts"), filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDevice(store.Device{ID: "dev-1", TenantID: "t1",
		PubKeyB64: base64.StdEncoding.EncodeToString(pub)}); err != nil {
		t.Fatal(err)
	}
	sha, size, err := art.Save(strings.NewReader("hello-apk"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateArtifact(store.Artifact{ID: "art-1", TenantID: "t1", SHA256: sha, Size: size,
		Name: "evil\"\r\nSet-Cookie: x.apk", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, Art: art}
	get := func(ts string, sign bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://example.test/dl/art-1", nil)
		req.Header.Set("X-BB-Device", "dev-1")
		if ts != "" {
			req.Header.Set("X-BB-Ts", ts)
		}
		if sign {
			sig := ed25519.Sign(priv, []byte("BBCAST-DL-V1\x00art-1\x00"+ts))
			req.Header.Set("X-BB-Sig", base64.StdEncoding.EncodeToString(sig))
		}
		w := httptest.NewRecorder()
		s.handleDownload(w, req)
		return w
	}
	now := strconv.FormatInt(time.Now().Unix(), 10)
	w := get(now, true)
	if w.Code != http.StatusOK {
		t.Fatalf("有效签名应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if cd := w.Header().Get("Content-Disposition"); strings.ContainsAny(cd, "\r\n") || strings.Contains(cd, "Set-Cookie:") && strings.Contains(cd, "\n") {
		t.Fatalf("Content-Disposition 未净化: %q", cd)
	}
	old := strconv.FormatInt(time.Now().Add(-8*24*time.Hour).Unix(), 10)
	if w := get(old, true); w.Code != http.StatusForbidden {
		t.Fatalf("过期签名应 403，实际 %d", w.Code)
	}
	if w := get("", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("无时间戳签名应 401，实际 %d", w.Code)
	}
	// 旧协议（只签制品 ID）不得通过
	req := httptest.NewRequest(http.MethodGet, "https://example.test/dl/art-1", nil)
	req.Header.Set("X-BB-Device", "dev-1")
	req.Header.Set("X-BB-Ts", now)
	req.Header.Set("X-BB-Sig", base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte("art-1"))))
	w = httptest.NewRecorder()
	s.handleDownload(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("旧签名协议应 403，实际 %d", w.Code)
	}
}

// 登录响应不回 token，只下发 HttpOnly Cookie。
func TestLoginDoesNotReturnToken(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	salt, hash, err := auth.HashPassword("correct-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUser(store.User{ID: "u1", TenantID: "t1", Username: "admin",
		PwdHash: hash, Salt: salt, Role: "owner", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, Auth: auth.NewManager(time.Hour), Cfg: &config.Config{TLS: true}}
	req := httptest.NewRequest(http.MethodPost, "https://example.test/api/login",
		strings.NewReader(`{"username":"admin","password":"correct-password"}`))
	req.RemoteAddr = "203.0.113.9:1234"
	w := httptest.NewRecorder()
	s.handleLogin(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("登录应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "token") {
		t.Fatalf("登录响应不应包含 token: %s", w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Value == "" {
		t.Fatalf("应下发 HttpOnly 会话 Cookie: %+v", cookies)
	}
}

// /api/me 是登录页探活接口：未登录返回 200 {loggedIn:false}（控制台无 401 红字），
// 已登录返回原数据 + loggedIn:true；其他 /api/ 仍 401。
func TestMeUnauthenticatedReturns200(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := &Server{St: st, Auth: auth.NewManager(time.Hour)}

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://example.com/api/me", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"loggedIn":false`) {
		t.Errorf("未登录 /api/me 应 200 loggedIn:false，实际 %d %s", rec.Code, rec.Body.String())
	}

	sess, err := s.Auth.Create("u1", "t1", "owner")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://example.com/api/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess.Token})
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"loggedIn":true`) ||
		!strings.Contains(rec.Body.String(), `"tenantId":"t1"`) {
		t.Errorf("已登录 /api/me 应 200 loggedIn:true+原数据，实际 %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://example.com/api/devices", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("其他接口未登录仍应 401，实际 %d", rec.Code)
	}
}
