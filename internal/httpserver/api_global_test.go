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
	// 计算器启动全局关闭 + 单台开启：期望值落库、离线待确认，跨租户/吊销不动
	post(s.handleDeviceGlobal, `{"kind":"calc","on":false}`)
	for _, id := range []string{"d1", "d2"} {
		if d, _ := st.DeviceByID(id); !d.CalcStartPending || d.CalcStartDesired != 0 {
			t.Fatalf("%s 计算器全局关闭未落库: %+v", id, d)
		}
	}
	post(s.handleDeviceGlobal, `{"kind":"calc","on":true,"id":"d1"}`)
	if d, _ := st.DeviceByID("d1"); !d.CalcStartPending || d.CalcStartDesired != 1 {
		t.Fatalf("d1 计算器单台开启未落库: %+v", d)
	}
	if d, _ := st.DeviceByID("d2"); d.CalcStartDesired != 0 {
		t.Fatalf("d2 不应被单台计算器操作影响: %+v", d)
	}
	for _, id := range []string{"d3", "d4"} {
		if d, _ := st.DeviceByID(id); d.CalcStartPending {
			t.Fatalf("%s 跨租户/吊销计算器不应被改: %+v", id, d)
		}
	}
	// 计算器密码全局修改 + 单台修改：期望值落库、离线待确认，跨租户/吊销不动
	post(s.handleDeviceGlobal, `{"kind":"calcPassword","password":"246810"}`)
	for _, id := range []string{"d1", "d2"} {
		if d, _ := st.DeviceByID(id); !d.CalcPasswordPending || d.CalcPasswordDesired != "246810" {
			t.Fatalf("%s 计算器密码全局修改未落库: %+v", id, d)
		}
	}
	post(s.handleDeviceGlobal, `{"kind":"calcPassword","password":"13579","id":"d1"}`)
	if d, _ := st.DeviceByID("d1"); !d.CalcPasswordPending || d.CalcPasswordDesired != "13579" {
		t.Fatalf("d1 计算器密码单台修改未落库: %+v", d)
	}
	if d, _ := st.DeviceByID("d2"); d.CalcPasswordDesired != "246810" {
		t.Fatalf("d2 不应被单台密码操作影响: %+v", d)
	}
	for _, id := range []string{"d3", "d4"} {
		if d, _ := st.DeviceByID(id); d.CalcPasswordPending || d.CalcPasswordDesired != "" {
			t.Fatalf("%s 跨租户/吊销密码不应被改: %+v", id, d)
		}
	}
	// 非法密码拒绝：非数字/前导零/超长/空
	for _, body := range []string{
		`{"kind":"calcPassword","password":"12a45"}`,
		`{"kind":"calcPassword","password":"012345"}`,
		`{"kind":"calcPassword","password":"1234567890123456"}`,
		`{"kind":"calcPassword","password":""}`,
	} {
		w = httptest.NewRecorder()
		s.handleDeviceGlobal(w, httptest.NewRequest(http.MethodPost, "https://example.com/",
			strings.NewReader(body)), owner)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("非法密码 %s 应 422，实际 %d", body, w.Code)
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

// 看门狗开关：全局合并落库+Pending，单台只改该台，未知键/跨租户拒绝。
func TestDeviceWatchdogs_GlobalAndSingle(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, d := range []store.Device{
		{ID: "w1", PubKeyB64: "pk1", TenantID: "t1", Name: "a"},
		{ID: "w2", PubKeyB64: "pk2", TenantID: "t1", Name: "b"},
		{ID: "w3", PubKeyB64: "pk3", TenantID: "t2", Name: "c"},
	} {
		if err := st.CreateDevice(d); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{St: st, H: hub.New(), Pki: testCertPKI(t)}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	post := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handleDeviceWatchdogs(w, httptest.NewRequest(http.MethodPost, "https://example.com/", strings.NewReader(body)), owner)
		return w
	}
	// 全局关保活：两台落库 Pending，只存改过的键、其余保持未设置（不物化为开），跨租户不动
	w := post(`{"watchdogs":{"keepAlive":false}}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"total":2`) || !strings.Contains(w.Body.String(), `"offline":2`) {
		t.Fatalf("全局看门狗计数不对: %d %s", w.Code, w.Body.String())
	}
	for _, id := range []string{"w1", "w2"} {
		d, _ := st.DeviceByID(id)
		wd := store.ParseWatchdogs(d.Watchdogs)
		if !d.WatchdogsPending || len(wd) != 1 || wd["keepAlive"] {
			t.Fatalf("%s 全局看门狗未正确落库: %+v", id, d)
		}
	}
	if d, _ := st.DeviceByID("w3"); d.Watchdogs != "" || d.WatchdogsPending {
		t.Fatalf("跨租户不应被改: %+v", d)
	}
	// 单台再关无障碍自恢复：只改 w1，保活保持关（合并而非覆盖）
	w = post(`{"id":"w1","watchdogs":{"accessibility":false}}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"total":1`) {
		t.Fatalf("单台看门狗计数不对: %d %s", w.Code, w.Body.String())
	}
	d1, _ := st.DeviceByID("w1")
	if wd := store.ParseWatchdogs(d1.Watchdogs); len(wd) != 2 || wd["keepAlive"] || wd["accessibility"] {
		t.Fatalf("w1 合并结果不对: %s", d1.Watchdogs)
	}
	d2, _ := st.DeviceByID("w2")
	if wd := store.ParseWatchdogs(d2.Watchdogs); len(wd) != 1 || wd["keepAlive"] {
		t.Fatalf("w2 不应被单台操作影响: %s", d2.Watchdogs)
	}
	// 未知键拒绝、跨租户单台 404
	if w := post(`{"watchdogs":{"nope":true}}`); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知键应 422，实际 %d", w.Code)
	}
	if w := post(`{"id":"w3","watchdogs":{"accessibility":false}}`); w.Code != http.StatusNotFound {
		t.Fatalf("跨租户单台应 404，实际 %d", w.Code)
	}
}

// 落库失败：diag/autostart 全局与单台、单台 diag 接口都返回错误、
// 不计 sent/offline、不报成功（关 DB 模拟写失败，同看门狗接口）。
func TestDeviceGlobalPersistFailure(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"g1", "g2"} {
		if err := st.CreateDevice(store.Device{ID: id, PubKeyB64: "pk" + id, TenantID: "t1", Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{St: st, H: hub.New()}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	st.Close() // 之后 UpdateDevice 写库必失败，设备快照仍在缓存

	for _, tc := range []struct {
		name string
		h    func(http.ResponseWriter, *http.Request, *auth.Session)
		body string
		want string
	}{
		{"单台autostart", s.handleDeviceGlobal, `{"kind":"autostart","on":true,"id":"g1"}`, `"failed":1`},
		{"全局diag", s.handleDeviceGlobal, `{"kind":"diag","on":true}`, `"failed":2`},
		{"全局autostart", s.handleDeviceGlobal, `{"kind":"autostart","on":false}`, `"failed":2`},
		{"单台diag接口", s.handleDeviceDiag, `{"id":"g1","on":true}`, `"ok":false`},
	} {
		w := httptest.NewRecorder()
		tc.h(w, httptest.NewRequest(http.MethodPost, "https://example.com/", strings.NewReader(tc.body)), owner)
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"ok":false`) ||
			!strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), `"sent":1`) {
			t.Fatalf("%s 落库失败应 500 不报成功，实际 %d %s", tc.name, w.Code, w.Body.String())
		}
	}
}
