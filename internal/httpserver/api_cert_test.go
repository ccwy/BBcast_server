package httpserver

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bbcast/server/internal/auth"
)

func certReq(method, path, body string, headers map[string]string) *http.Request {
	r := httptest.NewRequest(method, "https://example.com"+path, strings.NewReader(body))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

// 证书 API owner-only：非 owner 全部 403（在触碰 Pki 前拒绝，Server 可为空）。
func TestCertAPI_OwnerOnly(t *testing.T) {
	s := &Server{}
	member := &auth.Session{TenantID: "t1", Role: "member"}
	handlers := []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request, *auth.Session)
		req  *http.Request
	}{
		{"status", s.handleCertStatus, certReq(http.MethodGet, "/api/cert", "", nil)},
		{"generate", s.handleCertGenerate, certReq(http.MethodPost, "/api/cert/generate", `{"years":1}`, nil)},
		{"rotate", s.handleCertRotate, certReq(http.MethodPost, "/api/cert/rotate", "", nil)},
		{"push", s.handleCertPush, certReq(http.MethodPost, "/api/cert/push", "", nil)},
		{"upload", s.handleCertUpload, certReq(http.MethodPost, "/api/cert/upload", "", nil)},
		{"delete-record", s.handleCertDeleteRecord, certReq(http.MethodPost, "/api/cert/record/delete", `{"fingerprint":"x"}`, nil)},
	}
	for _, h := range handlers {
		w := httptest.NewRecorder()
		h.fn(w, h.req, member)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s 非 owner 应 403，实际 %d", h.name, w.Code)
		}
	}
}

// POST 同源校验：跨站 Origin / Sec-Fetch-Site=cross-site 拒绝（owner 也不行）。
func TestCertAPI_CrossSiteRejected(t *testing.T) {
	s := &Server{}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	for name, headers := range map[string]map[string]string{
		"cross-origin":     {"Origin": "https://evil.example"},
		"sec-fetch":        {"Sec-Fetch-Site": "cross-site"},
		"origin-no-host":   {"Origin": "null"},
		"origin-bad-parse": {"Origin": "://bad"},
	} {
		w := httptest.NewRecorder()
		s.handleCertRotate(w, certReq(http.MethodPost, "/api/cert/rotate", "", headers), owner)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s 应 403，实际 %d", name, w.Code)
		}
	}
	// 同源 Origin 与无 Origin（非浏览器）不被同源校验拦截：用 generate 非法 JSON 验证走到 400。
	for name, headers := range map[string]map[string]string{
		"same-origin": {"Origin": "https://example.com"},
		"no-origin":   {},
	} {
		w := httptest.NewRecorder()
		s.handleCertGenerate(w, certReq(http.MethodPost, "/api/cert/generate", "{bad", headers), owner)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s 非法 JSON 应 400（已过同源校验），实际 %d", name, w.Code)
		}
	}
}

// generate 请求体上限 4KB：超大请求体 400。
func TestCertGenerate_BodyTooLarge(t *testing.T) {
	s := &Server{}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	body := `{"years":1,"pad":"` + strings.Repeat("x", 5000) + `"}`
	w := httptest.NewRecorder()
	s.handleCertGenerate(w, certReq(http.MethodPost, "/api/cert/generate", body, nil), owner)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("超大请求体应 400，实际 %d", w.Code)
	}
}

// 上传文件总数 >2 拒绝。
func TestCertUpload_TooManyFiles(t *testing.T) {
	s := &Server{}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, field := range []string{"cert", "key", "extra"} {
		fw, err := mw.CreateFormFile(field, field+".pem")
		if err != nil {
			t.Fatal(err)
		}
		fw.Write([]byte("x"))
	}
	mw.Close()
	r := httptest.NewRequest(http.MethodPost, "https://example.com/api/cert/upload", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	s.handleCertUpload(w, r, owner)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("3 个文件应 400，实际 %d", w.Code)
	}
}

// MarkCertRotated 非法指纹不记录，合法指纹记录。
func TestMarkCertRotated_ValidatesFingerprint(t *testing.T) {
	const dev = "test-device-cert-ack"
	certAckMu.Lock()
	delete(certAcks, dev)
	certAckMu.Unlock()
	defer func() {
		certAckMu.Lock()
		delete(certAcks, dev)
		certAckMu.Unlock()
	}()
	MarkCertRotated(dev, "AA:BB\nlog-injection")
	MarkCertRotated(dev, strings.Repeat("A", 5000))
	certAckMu.Lock()
	_, ok := certAcks[dev]
	certAckMu.Unlock()
	if ok {
		t.Fatal("非法指纹不应记录")
	}
	good := strings.Repeat("AB:", 31) + "AB"
	if len(good) != 95 {
		t.Fatalf("测试指纹长度应 95，实际 %d", len(good))
	}
	MarkCertRotated(dev, good)
	certAckMu.Lock()
	ack, ok := certAcks[dev]
	certAckMu.Unlock()
	if !ok || ack.Fingerprint != good {
		t.Fatal("合法指纹应记录")
	}
}
