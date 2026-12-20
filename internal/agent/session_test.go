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

	msg := BuildBrowserState(st, "tenant", "device", "full", "203.0.113.9", raw, nil)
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

	msg = BuildBrowserState(st, "tenant", "device", "full", "", raw, nil)
	got.Dev.ConnIP = ""
	if err := json.Unmarshal(msg, &got); err != nil {
		t.Fatal(err)
	}
	if got.Dev.ConnIP != "" {
		t.Fatalf("offline connIp=%q, want removed client-reported value", got.Dev.ConnIP)
	}
}

func TestBuildBrowserStateGrantAllRunning(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for raw, want := range map[string]bool{
		`{"permGrantAllRunning":true,"permGrantAllSeq":3}`:  true,
		`{"permGrantAllRunning":false,"permGrantAllSeq":3}`: false,
		`{"permGrantAllRunning":"true"}`:                    false,
		`{}`:                                                false,
	} {
		msg := BuildBrowserState(st, "tenant", "device", "full", "", []byte(raw), nil)
		var got struct {
			Running bool `json:"permGrantAllRunning"`
		}
		if err := json.Unmarshal(msg, &got); err != nil {
			t.Fatal(err)
		}
		if got.Running != want {
			t.Fatalf("raw=%s running=%v, want %v", raw, got.Running, want)
		}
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
	allOn := `{"dev":{"watchdogs":{"keepAlive":true,"frame":true,"handshake":true,"audio":true,"accessibility":true,"usbDebug":true,"screenAuto":true,"silentInstall":true,"adbGrant":false}}}`
	s.persistDeviceState("dev-wd", []byte(allOn))
	d, _ := st.DeviceByID("dev-wd")
	if d.Watchdogs == "" || d.WatchdogsPending || !store.WatchdogsEqual(store.ParseWatchdogs(d.Watchdogs), store.DefaultWatchdogs()) {
		t.Fatalf("首次上报应落库默认值: %+v", d)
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
	s.persistDeviceState("dev-wd", []byte(`{"dev":{"watchdogs":{"keepAlive":false,"frame":true,"handshake":true,"audio":true,"accessibility":true,"usbDebug":true,"screenAuto":true,"silentInstall":true,"adbGrant":false}}}`))
	d, _ = st.DeviceByID("dev-wd")
	if d.WatchdogsPending || store.ParseWatchdogs(d.Watchdogs)["keepAlive"] {
		t.Fatalf("上报新值应清 Pending: %+v", d)
	}
}

// 部分键上报不物化：只报一键只存一键，未上报键保持未设置。
func TestPersistDeviceStateWatchdogsPartialNoMaterialize(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "dev-wdp", TenantID: "tenant-default", Name: "n", PubKeyB64: "pk", AutoStart: -1}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st}
	s.persistDeviceState("dev-wdp", []byte(`{"dev":{"watchdogs":{"audio":false}}}`))
	d, _ := st.DeviceByID("dev-wdp")
	if wd := store.ParseWatchdogs(d.Watchdogs); len(wd) != 1 || wd["audio"] || d.WatchdogsPending {
		t.Fatalf("部分键上报物化了未上报键: %s pending=%v", d.Watchdogs, d.WatchdogsPending)
	}
	// 再报另一键：合并已知子集，仍不补其余键
	s.persistDeviceState("dev-wdp", []byte(`{"dev":{"watchdogs":{"frame":true}}}`))
	d, _ = st.DeviceByID("dev-wdp")
	if wd := store.ParseWatchdogs(d.Watchdogs); len(wd) != 2 || wd["audio"] || !wd["frame"] {
		t.Fatalf("部分键合并结果不对: %s", d.Watchdogs)
	}
	// 未知键上报不落库
	s.persistDeviceState("dev-wdp", []byte(`{"dev":{"watchdogs":{"nope":false}}}`))
	d, _ = st.DeviceByID("dev-wdp")
	if wd := store.ParseWatchdogs(d.Watchdogs); len(wd) != 2 {
		t.Fatalf("未知键不应落库: %s", d.Watchdogs)
	}
}

// Pending 清除条件：期望键缺报不清；管理员改回与上报同值后上报清；
// 上报多出期望外键不阻止清除。
func TestPersistDeviceStateWatchdogsPendingConditions(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "dev-wdc", TenantID: "tenant-default", Name: "n", PubKeyB64: "pk", AutoStart: -1,
		Watchdogs: `{"keepAlive":false}`, WatchdogsPending: true}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st}
	// 期望键未上报（只报其它键）：不清 Pending、不覆盖期望
	s.persistDeviceState("dev-wdc", []byte(`{"dev":{"watchdogs":{"frame":false}}}`))
	d, _ := st.DeviceByID("dev-wdc")
	if !d.WatchdogsPending || d.Watchdogs != `{"keepAlive":false}` {
		t.Fatalf("缺报期望键不应清 Pending/覆盖期望: %+v", d)
	}
	// 管理员改回与设备当前同值（keepAlive=true 待确认）：上报同值应清，
	// 不能因「处理期间期望变过」被顶掉卡住
	st.UpdateDevice("dev-wdc", func(dv *store.Device) {
		dv.Watchdogs = `{"keepAlive":true}`
		dv.WatchdogsPending = true
	})
	s.persistDeviceState("dev-wdc", []byte(`{"dev":{"watchdogs":{"keepAlive":true,"frame":false,"audio":true}}}`))
	d, _ = st.DeviceByID("dev-wdc")
	if d.WatchdogsPending {
		t.Fatalf("上报确认最新期望应清 Pending: %+v", d)
	}
	if wd := store.ParseWatchdogs(d.Watchdogs); !wd["keepAlive"] || wd["frame"] || !wd["audio"] || len(wd) != 3 {
		t.Fatalf("确认后应合并上报已知键: %s", d.Watchdogs)
	}
}

// 握手 cfg 下发前重读最新期望：握手窗口内管理员改的开关必须下发新值，
// 不能用验签前旧快照让设备应用旧值、Pending 卡住。
func TestHandshakeCfgFreshDesired(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "dev-hs", TenantID: "tenant-default", Name: "旧名", PubKeyB64: "pk", AutoStart: -1, CalcStart: -1, CalcStartDesired: -1,
		Watchdogs: `{"keepAlive":true}`}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st}
	// 模拟握手窗口内管理员改开关+改名（旧快照已读走之后）
	st.UpdateDevice("dev-hs", func(dv *store.Device) {
		dv.Watchdogs = `{"keepAlive":false}`
		dv.WatchdogsPending = true
		dv.NameDesired = "新名"
		dv.NamePending = true
	})
	data, ok := s.handshakeCfg("dev-hs")
	if !ok {
		t.Fatal("设备存在应返回 cfg")
	}
	wd, _ := data["watchdogs"].(map[string]bool)
	if len(wd) != 1 || wd["keepAlive"] {
		t.Fatalf("握手应下发最新看门狗期望，实际 %v", data["watchdogs"])
	}
	if data["deviceName"] != "新名" {
		t.Fatalf("握手应下发最新名称期望，实际 %v", data["deviceName"])
	}
	// 计算器开关默认开启：期望为空不下发（客户端默认开），明确关闭才下发 false
	if _, has := data["calcStart"]; has {
		t.Fatalf("计算器期望为空不应下发，实际 %v", data["calcStart"])
	}
	st.UpdateDevice("dev-hs", func(dv *store.Device) {
		dv.CalcStartDesired = 0
		dv.CalcStartPending = true
	})
	data, _ = s.handshakeCfg("dev-hs")
	if v, has := data["calcStart"]; !has || v != false {
		t.Fatalf("计算器明确关闭应下发 false，实际 %v", data["calcStart"])
	}
	// 上报实际值确认：清 Pending、实际值落库
	s.persistDeviceState("dev-hs", []byte(`{"dev":{"calcStart":false}}`))
	if d, _ := st.DeviceByID("dev-hs"); d.CalcStartPending || d.CalcStart != 0 {
		t.Fatalf("计算器上报确认未清 Pending: %+v", d)
	}
	// 计算器密码默认 123456789：期望为空不下发，明确设置才下发
	if _, has := data["calcPassword"]; has {
		t.Fatalf("计算器密码期望为空不应下发，实际 %v", data["calcPassword"])
	}
	st.UpdateDevice("dev-hs", func(dv *store.Device) {
		dv.CalcPasswordDesired = "246810"
		dv.CalcPasswordPending = true
	})
	data, _ = s.handshakeCfg("dev-hs")
	if v, has := data["calcPassword"]; !has || v != "246810" {
		t.Fatalf("计算器密码应下发期望值，实际 %v", data["calcPassword"])
	}
	// 上报实际密码确认：清 Pending、实际值落库；非法上报忽略
	s.persistDeviceState("dev-hs", []byte(`{"dev":{"calcPassword":"246810"}}`))
	if d, _ := st.DeviceByID("dev-hs"); d.CalcPasswordPending || d.CalcPassword != "246810" {
		t.Fatalf("计算器密码上报确认未清 Pending: %+v", d)
	}
	s.persistDeviceState("dev-hs", []byte(`{"dev":{"calcPassword":"abc"}}`))
	if d, _ := st.DeviceByID("dev-hs"); d.CalcPassword != "246810" {
		t.Fatalf("非法密码上报不应落库: %+v", d)
	}
	if _, ok := s.handshakeCfg("nope"); ok {
		t.Fatal("不存在设备不应返回 cfg")
	}
}

// caps 判定：RTC 关强制 ws；RTC 开以 rtcCapable 为准（不信本地旧 caps）；
// 老客户端无 rtcCapable 沿用 caps。
func TestResolveCaps(t *testing.T) {
	tru, fls := true, false
	cases := []struct {
		rtcOn bool
		hello frame
		want  string
	}{
		{false, frame{Caps: "full", RtcCapable: &tru}, "ws"},
		{false, frame{Caps: "ws"}, "ws"},
		{true, frame{Caps: "ws", RtcCapable: &tru}, "full"}, // 服务端重开 RTC，一次连接恢复
		{true, frame{Caps: "full", RtcCapable: &fls}, "ws"},
		{true, frame{Caps: "full"}, "full"},
		{true, frame{Caps: "ws"}, "ws"},
		{true, frame{}, ""},
	}
	for _, c := range cases {
		if got := resolveCaps(c.rtcOn, c.hello); got != c.want {
			t.Fatalf("resolveCaps(%v, %+v)=%q, want %q", c.rtcOn, c.hello, got, c.want)
		}
	}
	// hello JSON 新字段解析：缺失为 nil，false 明确区分
	var h frame
	if err := json.Unmarshal([]byte(`{"t":"hello","caps":"ws","rtcCapable":true}`), &h); err != nil || h.RtcCapable == nil || !*h.RtcCapable {
		t.Fatalf("rtcCapable=true 解析失败: %+v %v", h, err)
	}
	h = frame{}
	if err := json.Unmarshal([]byte(`{"t":"hello","caps":"ws"}`), &h); err != nil || h.RtcCapable != nil {
		t.Fatalf("rtcCapable 缺失应为 nil: %+v %v", h, err)
	}
}

// 开机自启 Pending：上报旧值不清不覆盖期望；管理员改回与上报同值后上报清；
// 无 Pending 本地改动回写期望（同看门狗判定）。
func TestPersistDeviceStateAutoStartPendingConditions(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "dev-as", TenantID: "tenant-default", Name: "n", PubKeyB64: "pk",
		AutoStart: 1, AutoStartDesired: false, AutoStartPending: true}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st}
	// 设备还没应用期望关，上报旧值开：不清 Pending、不覆盖期望
	s.persistDeviceState("dev-as", []byte(`{"dev":{"autoStart":true}}`))
	d, _ := st.DeviceByID("dev-as")
	if !d.AutoStartPending || d.AutoStartDesired || d.AutoStart != 1 {
		t.Fatalf("上报旧值不应清 Pending/覆盖期望: %+v", d)
	}
	// 管理员改回开（与设备当前同值）待确认：上报同值应清 Pending
	st.UpdateDevice("dev-as", func(dv *store.Device) {
		dv.AutoStartDesired = true
		dv.AutoStartPending = true
	})
	s.persistDeviceState("dev-as", []byte(`{"dev":{"autoStart":true}}`))
	d, _ = st.DeviceByID("dev-as")
	if d.AutoStartPending || !d.AutoStartDesired {
		t.Fatalf("上报确认最新期望应清 Pending: %+v", d)
	}
	// 设备应用期望关后上报关：先设期望关 Pending，再上报关清
	st.UpdateDevice("dev-as", func(dv *store.Device) {
		dv.AutoStartDesired = false
		dv.AutoStartPending = true
	})
	s.persistDeviceState("dev-as", []byte(`{"dev":{"autoStart":false}}`))
	d, _ = st.DeviceByID("dev-as")
	if d.AutoStartPending || d.AutoStartDesired || d.AutoStart != 0 {
		t.Fatalf("上报新值应清 Pending: %+v", d)
	}
}
