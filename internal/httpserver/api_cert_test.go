package httpserver

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/pki"
	"bbcast/server/internal/store"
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
		{"pick", s.handleCertPick, certReq(http.MethodPost, "/api/cert/pick", `{"id":"d1","certPick":true}`, nil)},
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

// 证书选择框显隐：POST 落库（certPickSet/Show），状态透出服务端状态与客户端实际显隐
// （导入后临时隐藏 actual=false、show 仍 true，前端按实际渲染才能再次开启）。
func TestCertPick_ToggleAndActual(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "d1", TenantID: "t1", Name: "dev1"}); err != nil {
		t.Fatal(err)
	}
	certDir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pk8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "server.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "server.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk8}), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := pki.Ensure(certDir)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New(), Pki: p}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	w := httptest.NewRecorder()
	s.handleCertPick(w, certReq(http.MethodPost, "/api/cert/pick", `{"id":"d1","certPick":true}`, nil), owner)
	if w.Code != http.StatusOK {
		t.Fatalf("POST 应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if d, ok := st.DeviceByID("d1"); !ok || !d.CertPickSet || !d.CertPickShow {
		t.Fatalf("显隐未落库: %+v", d)
	}
	// 跨租户设备 404
	w = httptest.NewRecorder()
	s.handleCertPick(w, certReq(http.MethodPost, "/api/cert/pick", `{"id":"d1","certPick":false}`, nil),
		&auth.Session{TenantID: "t2", Role: "owner"})
	if w.Code != http.StatusNotFound {
		t.Fatalf("跨租户应 404，实际 %d", w.Code)
	}
	// 客户端导入后临时隐藏：实际 false 透出，服务端 show 仍 true
	dc := hub.NewDeviceConn("d1", "t1", "127.0.0.1", nil)
	dc.SetState([]byte(`{"dev":{"certPick":false}}`))
	s.H.Register(dc) // 不 Unregister：测试连接 conn 为 nil，Unregister 关连接会 panic
	w = httptest.NewRecorder()
	s.handleCertStatus(w, certReq(http.MethodGet, "/api/cert", "", nil), owner)
	var resp struct {
		Data struct {
			Devices []struct {
				CertPickShow   bool  `json:"certPickShow"`
				CertPickActual *bool `json:"certPickActual"`
			} `json:"devices"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Data.Devices) != 1 || !resp.Data.Devices[0].CertPickShow ||
		resp.Data.Devices[0].CertPickActual == nil || *resp.Data.Devices[0].CertPickActual {
		t.Fatalf("实际显隐未透出: %s", w.Body.String())
	}
}
