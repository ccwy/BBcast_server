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

// testCertPKI 在临时目录放一张自签当前证书并 Ensure 加载。
func testCertPKI(t *testing.T) *pki.PKI {
	t.Helper()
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
	return p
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
	p := testCertPKI(t)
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

// 单台补发：带 deviceId 只下发该一台（另一台在线也不发），跨租户 404，离线明示未下发；
// 不带 deviceId 仍补发全部在线设备。
func TestCertPush_SingleDevice(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, d := range []store.Device{
		{ID: "d1", TenantID: "t1", Name: "dev1", PubKeyB64: "pk1"},
		{ID: "d2", TenantID: "t1", Name: "dev2", PubKeyB64: "pk2"},
		{ID: "d3", TenantID: "t1", Name: "dev3-offline", PubKeyB64: "pk3"},
		{ID: "d4", TenantID: "t2", Name: "other-tenant", PubKeyB64: "pk4"},
	} {
		if err := st.CreateDevice(d); err != nil {
			t.Fatal(err)
		}
	}
	p := testCertPKI(t)
	if _, err := p.GeneratePending(1, "push-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Rotate(); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New(), Pki: p}
	// d1、d2 在线（不 StartWriter，Send 只入队）；d3 离线
	s.H.Register(hub.NewDeviceConn("d1", "t1", "127.0.0.1", nil))
	s.H.Register(hub.NewDeviceConn("d2", "t1", "127.0.0.1", nil))
	owner := &auth.Session{TenantID: "t1", Role: "owner"}

	push := func(body string, sess *auth.Session) (*httptest.ResponseRecorder, struct {
		Data struct {
			Pushed     int    `json:"pushed"`
			DeviceID   string `json:"deviceId"`
			PushResult string `json:"pushResult"`
		} `json:"data"`
	}) {
		w := httptest.NewRecorder()
		s.handleCertPush(w, certReq(http.MethodPost, "/api/cert/push", body, nil), sess)
		var resp struct {
			Data struct {
				Pushed     int    `json:"pushed"`
				DeviceID   string `json:"deviceId"`
				PushResult string `json:"pushResult"`
			} `json:"data"`
		}
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
		}
		return w, resp
	}

	// 单台：两台在线也只发 1 台
	w, resp := push(`{"deviceId":"d1"}`, owner)
	if w.Code != http.StatusOK || resp.Data.Pushed != 1 || resp.Data.DeviceID != "d1" || resp.Data.PushResult != "sent" {
		t.Fatalf("单台补发应 pushed=1 sent，实际 %d %s", w.Code, w.Body.String())
	}
	// 离线：200 但明示 offline、pushed=0
	w, resp = push(`{"deviceId":"d3"}`, owner)
	if w.Code != http.StatusOK || resp.Data.Pushed != 0 || resp.Data.PushResult != "offline" {
		t.Fatalf("离线单台应 pushed=0 offline，实际 %d %s", w.Code, w.Body.String())
	}
	// 跨租户/不存在 404
	for _, body := range []string{`{"deviceId":"d4"}`, `{"deviceId":"nope"}`} {
		if w, _ := push(body, owner); w.Code != http.StatusNotFound {
			t.Fatalf("%s 应 404，实际 %d", body, w.Code)
		}
	}
	// 非法 JSON 400
	if w, _ := push(`{bad`, owner); w.Code != http.StatusBadRequest {
		t.Fatalf("非法 JSON 应 400，实际 %d", w.Code)
	}
	// 不带 deviceId：全部在线（2 台）
	w, resp = push(`{}`, owner)
	if w.Code != http.StatusOK || resp.Data.Pushed != 2 {
		t.Fatalf("全部补发应 pushed=2，实际 %d %s", w.Code, w.Body.String())
	}
	// 空请求体兼容旧调用
	w, resp = push(``, owner)
	if w.Code != http.StatusOK || resp.Data.Pushed != 2 {
		t.Fatalf("空体全部补发应 pushed=2，实际 %d %s", w.Code, w.Body.String())
	}
}
