package httpserver

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bbcast/server/internal/artifact"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/config"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// 三处全局控制：只作用本租户未吊销设备，逐台落库，离线计入 offline 待下次连接生效。
func TestGlobalControls_TenantIsolation(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, d := range []store.Device{
		{ID: "d1", PubKeyB64: "pk1", TenantID: "t1", Name: "a"},
		{ID: "d2", PubKeyB64: "pk2", TenantID: "t1", Name: "b"},
		{ID: "d3", PubKeyB64: "pk3", TenantID: "t2", Name: "c"},
		{ID: "d4", PubKeyB64: "pk4", TenantID: "t1", Name: "d", Revoked: true},
	} {
		if err := st.CreateDevice(d); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{St: st, H: hub.New(), Pki: testCertPKI(t)}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	post := func(h func(http.ResponseWriter, *http.Request, *auth.Session), body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(http.MethodPost, "https://example.com/", strings.NewReader(body)), owner)
		if w.Code != http.StatusOK {
			t.Fatalf("应 200，实际 %d %s", w.Code, w.Body.String())
		}
		return w
	}
	// 地址输入框全局显示
	w := post(s.handleServerAddr, `{"all":true,"addrInput":true}`)
	if !strings.Contains(w.Body.String(), `"total":2`) || !strings.Contains(w.Body.String(), `"offline":2`) {
		t.Fatalf("全局显隐计数不对: %s", w.Body.String())
	}
	// 证书导入全局显示
	post(s.handleCertPick, `{"all":true,"certPick":true}`)
	// 诊断入口全局开启 + 开机自启全局关闭
	post(s.handleDeviceGlobal, `{"kind":"diag","on":true}`)
	post(s.handleDeviceGlobal, `{"kind":"autostart","on":false}`)
	for _, id := range []string{"d1", "d2"} {
		d, _ := st.DeviceByID(id)
		if !d.AddrInputSet || !d.AddrInputShow || !d.CertPickSet || !d.CertPickShow ||
			!d.DiagSet || d.DiagOff || !d.AutoStartPending || d.AutoStartDesired {
			t.Fatalf("%s 全局状态未落库: %+v", id, d)
		}
	}
	for _, id := range []string{"d3", "d4"} {
		d, _ := st.DeviceByID(id)
		if d.AddrInputSet || d.CertPickSet || d.DiagSet || d.AutoStartPending {
			t.Fatalf("%s 跨租户/吊销不应被改: %+v", id, d)
		}
	}
	// 单台开机自启：只改该台期望值，其他设备不变
	w = post(s.handleDeviceGlobal, `{"kind":"autostart","on":true,"id":"d1"}`)
	if !strings.Contains(w.Body.String(), `"total":1`) || !strings.Contains(w.Body.String(), `"offline":1`) {
		t.Fatalf("单台开机自启计数不对: %s", w.Body.String())
	}
	if d, _ := st.DeviceByID("d1"); !d.AutoStartPending || !d.AutoStartDesired {
		t.Fatalf("d1 单台期望值未落库: %+v", d)
	}
	if d, _ := st.DeviceByID("d2"); !d.AutoStartPending || d.AutoStartDesired {
		t.Fatalf("d2 不应被单台操作影响: %+v", d)
	}
	// 单台跨租户/吊销/不存在 404
	for _, id := range []string{"d3", "d4", "nope"} {
		w = httptest.NewRecorder()
		s.handleDeviceGlobal(w, httptest.NewRequest(http.MethodPost, "https://example.com/",
			strings.NewReader(`{"kind":"autostart","on":true,"id":"`+id+`"}`)), owner)
		if w.Code != http.StatusNotFound {
			t.Fatalf("单台 %s 应 404，实际 %d", id, w.Code)
		}
	}
	// 非法 kind 拒绝
	w = httptest.NewRecorder()
	s.handleDeviceGlobal(w, httptest.NewRequest(http.MethodPost, "https://example.com/",
		strings.NewReader(`{"kind":"x","on":true}`)), owner)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 kind 应 422，实际 %d", w.Code)
	}
}

// 全局升级：逐台建推送记录，离线排队，跨租户/吊销不动。
func TestGlobalClientUpgrade(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, d := range []store.Device{
		{ID: "d1", PubKeyB64: "pk1", TenantID: "t1", Name: "a"},
		{ID: "d2", PubKeyB64: "pk2", TenantID: "t1", Name: "b"},
		{ID: "d3", PubKeyB64: "pk3", TenantID: "t2", Name: "c"},
		{ID: "d4", PubKeyB64: "pk4", TenantID: "t1", Name: "d", Revoked: true},
	} {
		if err := st.CreateDevice(d); err != nil {
			t.Fatal(err)
		}
	}
	apkDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(apkDir, "bbcast-1.0.0-10000.apk"), []byte("fake-apk"), 0o644); err != nil {
		t.Fatal(err)
	}
	art, err := artifact.New(filepath.Join(t.TempDir(), "artifacts"), filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New(), Art: art, Cfg: &config.Config{ClientAPKDir: apkDir}}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	w := httptest.NewRecorder()
	s.handleClientUpdate(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/client-update",
		strings.NewReader(`{"all":true,"name":"bbcast-1.0.0-10000.apk","silent":true}`)), owner)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"total":2`) ||
		!strings.Contains(w.Body.String(), `"offline":2`) {
		t.Fatalf("全局升级应 200 total=2 offline=2，实际 %d %s", w.Code, w.Body.String())
	}
	for _, id := range []string{"d1", "d2"} {
		if got := st.PushesByDevice(id); len(got) != 1 || got[0].Status != store.PushUploaded {
			t.Fatalf("%s 应有一条排队推送记录: %+v", id, got)
		}
	}
	for _, id := range []string{"d3", "d4"} {
		if got := st.PushesByDevice(id); len(got) != 0 {
			t.Fatalf("%s 跨租户/吊销不应有推送记录: %+v", id, got)
		}
	}
}
