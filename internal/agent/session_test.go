package agent

import (
	"encoding/json"
	"testing"

	"bbcast/server/internal/store"
)

func TestBrowserRtcType(t *testing.T) {
	cases := map[string]string{
		"rtc_answer": "rtc_answer",
		"answer":     "rtc_answer",
		"rtc_ice":    "rtc_ice",
		"rtc_state":  "rtc_state",
		"rtc_error":  "rtc_error",
	}
	for in, want := range cases {
		if got := browserRtcType(in); got != want {
			t.Fatalf("browserRtcType(%q)=%q, want %q", in, got, want)
		}
	}
}

func TestBuildBrowserStateInjectsConnectionIP(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	raw := []byte(`{"dev":{"model":"TV","connIp":"192.0.2.99"}}`)

	msg := BuildBrowserState(st, "tenant", "device", "full", "203.0.113.9", raw)
	var got struct {
		Dev struct {
			ConnIP string `json:"connIp"`
		} `json:"dev"`
	}
	if err := json.Unmarshal(msg, &got); err != nil {
		t.Fatal(err)
	}
	if got.Dev.ConnIP != "203.0.113.9" {
		t.Fatalf("connIp=%q, want server-observed IP", got.Dev.ConnIP)
	}

	msg = BuildBrowserState(st, "tenant", "device", "full", "", raw)
	got.Dev.ConnIP = ""
	if err := json.Unmarshal(msg, &got); err != nil {
		t.Fatal(err)
	}
	if got.Dev.ConnIP != "" {
		t.Fatalf("offline connIp=%q, want removed client-reported value", got.Dev.ConnIP)
	}
}

// 已入网旧设备不重新入网：state 帧上报的品牌/型号/系统/架构应回填落库。
func TestPersistDeviceStateBrandModelSystemArch(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "dev-1", TenantID: "tenant-default", Name: "旧名", Model: "旧型号", PubKeyB64: "pk", AutoStart: -1}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st}
	s.persistDeviceState("dev-1", []byte(`{"dev":{"brand":"Xiaomi","model":"2509FPN0BC","os":"Android 15 · SDK 35","abi":"arm64-v8a"}}`))
	d, ok := st.DeviceByID("dev-1")
	if !ok || d.Brand != "Xiaomi" || d.Model != "2509FPN0BC" || d.System != "Android 15 · SDK 35" || d.Arch != "arm64-v8a" {
		t.Fatalf("回填失败: %+v", d)
	}
	if d.Name != "旧名" {
		t.Fatalf("state 回填不应覆盖设备名称: %q", d.Name)
	}
}

// 设备资料（App 版本）随 state 落库；开机自启无待下发时上报值同步为数据库期望值，
// 之后每次握手按数据库真值下发。实时状态字段（电量等）不落库——devices 表无对应列。
// 离线改名期望值：state 上报旧名保留 Pending，上报新名才落 Name 并清 Pending。
func TestPersistDeviceStateNamePendingConfirm(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "dev-name", TenantID: "tenant-default", Name: "旧名", NameDesired: "新名", NamePending: true, PubKeyB64: "pk", AutoStart: -1}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st}
	s.persistDeviceState("dev-name", []byte(`{"dev":{"name":"旧名"}}`))
	if d, _ := st.DeviceByID("dev-name"); d.Name != "旧名" || !d.NamePending {
		t.Fatalf("上报旧名不应清 Pending: %+v", d)
	}
	s.persistDeviceState("dev-name", []byte(`{"dev":{"name":"新名"}}`))
	if d, _ := st.DeviceByID("dev-name"); d.Name != "新名" || d.NameDesired != "新名" || d.NamePending {
		t.Fatalf("上报新名应确认生效: %+v", d)
	}
}

func TestPersistDeviceStateAppVerAndAutoStartDesired(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "dev-2", TenantID: "tenant-default", Name: "n", PubKeyB64: "pk", AutoStart: -1}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st}
	s.persistDeviceState("dev-2", []byte(`{"dev":{"appVer":"1.0.1 (10001)","autoStart":true,"battPct":88}}`))
	d, _ := st.DeviceByID("dev-2")
	if d.AppVer != "1.0.1 (10001)" || d.AutoStart != 1 || !d.AutoStartDesired || d.AutoStartPending {
		t.Fatalf("资料/期望值落库失败: %+v", d)
	}
	// 本地改关：无待下发，上报回写数据库期望值
	s.persistDeviceState("dev-2", []byte(`{"dev":{"autoStart":false}}`))
	d, _ = st.DeviceByID("dev-2")
	if d.AutoStart != 0 || d.AutoStartDesired {
		t.Fatalf("本地改动未回写期望值: %+v", d)
	}
}

// 看门狗开关：首次上报落库；网页改后 Pending，上报旧值不清、上报新值清。
func TestPersistDeviceStateWatchdogs(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "dev-wd", TenantID: "tenant-default", Name: "n", PubKeyB64: "pk", AutoStart: -1}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st}
	allOn := `{"dev":{"watchdogs":{"keepAlive":true,"frame":true,"handshake":true,"audio":true,"accessibility":true}}}`
	s.persistDeviceState("dev-wd", []byte(allOn))
	d, _ := st.DeviceByID("dev-wd")
	if d.Watchdogs == "" || d.WatchdogsPending || !store.WatchdogsEqual(store.ParseWatchdogs(d.Watchdogs), store.DefaultWatchdogs()) {
		t.Fatalf("首次上报应落库全开: %+v", d)
	}
	// 网页关保活：期望值落库+Pending
	desired := store.DefaultWatchdogs()
	desired["keepAlive"] = false
	st.UpdateDevice("dev-wd", func(dv *store.Device) {
		dv.Watchdogs = store.EncodeWatchdogs(desired)
		dv.WatchdogsPending = true
	})
	s.persistDeviceState("dev-wd", []byte(allOn)) // 设备还没应用，上报旧值
	d, _ = st.DeviceByID("dev-wd")
	if !d.WatchdogsPending || store.ParseWatchdogs(d.Watchdogs)["keepAlive"] {
		t.Fatalf("上报旧值不应清 Pending/覆盖期望: %+v", d)
	}
	s.persistDeviceState("dev-wd", []byte(`{"dev":{"watchdogs":{"keepAlive":false,"frame":true,"handshake":true,"audio":true,"accessibility":true}}}`))
	d, _ = st.DeviceByID("dev-wd")
	if d.WatchdogsPending || store.ParseWatchdogs(d.Watchdogs)["keepAlive"] {
		t.Fatalf("上报新值应清 Pending: %+v", d)
	}
}
