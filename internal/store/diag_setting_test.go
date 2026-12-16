package store

import "testing"

// 新设备默认：诊断入口隐藏（DiagOff=true），且服务端从未显式设置（DiagSet=false）——
// 这样握手不会下发 cfg，客户端自己决定（首次安装隐藏、入网失败显示）。
func TestNewDeviceDiagDefaultsHiddenAndUnset(t *testing.T) {
	st := newTestStore(t)
	// 入网时（handleEnroll）就带上 DiagOff=true：新设备默认隐藏入口
	d := Device{ID: "dev-new", TenantID: "t1", Name: "客厅", PubKeyB64: "pk", DiagOff: true}
	if err := st.CreateDevice(d); err != nil {
		t.Fatalf("CreateDevice: %v", err)
	}
	got, ok := st.DeviceByID("dev-new")
	if !ok {
		t.Fatal("device not found")
	}
	if !got.DiagOff {
		t.Fatal("新设备应默认隐藏诊断入口（DiagOff=true）")
	}
	if got.DiagSet {
		t.Fatal("新设备不应带「已显式设置」标记（DiagSet=false）")
	}
}

// 用户在设备状态里拨动开关后才算显式设置，且值要落库。
func TestDiagExplicitSetPersists(t *testing.T) {
	st := newTestStore(t)
	if err := st.CreateDevice(Device{ID: "dev-1", TenantID: "t1", PubKeyB64: "pk"}); err != nil {
		t.Fatalf("CreateDevice: %v", err)
	}
	if err := st.UpdateDevice("dev-1", func(d *Device) { d.DiagSet = true; d.DiagOff = false }); err != nil {
		t.Fatalf("UpdateDevice: %v", err)
	}
	got, _ := st.DeviceByID("dev-1")
	if !got.DiagSet || got.DiagOff {
		t.Fatalf("显式开启后应为 DiagSet=true, DiagOff=false，实际 %+v", got)
	}
}

// 已吊销设备不能被 UpdateDevice 复活，身份字段不可改。
func TestUpdateDeviceCannotReviveRevoked(t *testing.T) {
	st := newTestStore(t)
	if err := st.CreateDevice(Device{ID: "dev-1", TenantID: "t1", PubKeyB64: "pk1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteDevice("dev-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateDevice("dev-1", func(d *Device) {
		d.Revoked = false
		d.Online = true
		d.PubKeyB64 = "pk2"
		d.TenantID = "t2"
	}); err != nil {
		t.Fatal(err)
	}
	got, _ := st.DeviceByID("dev-1")
	if !got.Revoked || got.Online || got.PubKeyB64 != "pk1" || got.TenantID != "t1" {
		t.Fatalf("吊销/身份字段被改动: %+v", got)
	}
}

// EnrollDevice 原子上限与同公钥复用/吊销拒绝。
func TestEnrollDeviceLimitAndReuse(t *testing.T) {
	st := newTestStore(t)
	for i, pk := range []string{"pk1", "pk2"} {
		_, created, err := st.EnrollDevice(Device{ID: "dev-" + pk, TenantID: "t1", PubKeyB64: pk}, 2)
		if err != nil || !created {
			t.Fatalf("enroll %d: created=%v err=%v", i, created, err)
		}
	}
	if _, _, err := st.EnrollDevice(Device{ID: "dev-3", TenantID: "t1", PubKeyB64: "pk3"}, 2); err != ErrDeviceLimit {
		t.Fatalf("超上限应 ErrDeviceLimit，实际 %v", err)
	}
	// 复用未验签：不写期望/资料（抢写空看门狗期望+覆盖资料的入口已堵），
	// 真设备验签后 state 上报补齐。传全关看门狗+伪造资料也不得落库。
	out, created, err := st.EnrollDevice(Device{ID: "dev-x", TenantID: "t1", PubKeyB64: "pk1", Name: "新名",
		Brand: "伪造", Watchdogs: `{"keepAlive":false}`}, 2)
	if err != nil || created || out.ID != "dev-pk1" || out.Name == "新名" || out.Brand == "伪造" || out.Watchdogs != "" {
		t.Fatalf("同公钥复用不应写期望/资料: %+v created=%v err=%v", out, created, err)
	}
	if err := st.DeleteDevice("dev-pk1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.EnrollDevice(Device{ID: "dev-y", TenantID: "t1", PubKeyB64: "pk1"}, 2); err != ErrDeviceRevoked {
		t.Fatalf("已吊销应 ErrDeviceRevoked，实际 %v", err)
	}
}

// CreateFirstUser 并发只有一个成功。
func TestCreateFirstUserAtomic(t *testing.T) {
	st := newTestStore(t)
	results := make(chan bool, 8)
	for i := 0; i < 8; i++ {
		go func() {
			created, err := st.CreateFirstUser(User{ID: NewID(), TenantID: "t1", Username: "admin", PwdHash: "h", Salt: "s", Role: "owner"})
			if err != nil {
				t.Error(err)
			}
			results <- created
		}()
	}
	n := 0
	for i := 0; i < 8; i++ {
		if <-results {
			n++
		}
	}
	if n != 1 || st.UserCount() != 1 {
		t.Fatalf("应恰好一个建号成功，实际 %d userCount=%d", n, st.UserCount())
	}
}

// 入网新建设备（调用方零值）开机自启必须是未知 -1 而非关闭 0：
// 330cae5 后握手按数据库真值下发，0 会下发 false 把客户端默认开的开机自启关掉。
func TestEnrollNewDeviceAutoStartUnknownNotOff(t *testing.T) {
	st := newTestStore(t)
	out, created, err := st.EnrollDevice(Device{ID: "dev-enroll", TenantID: "t1", Name: "n", PubKeyB64: "pk-enroll"}, 500)
	if err != nil || !created {
		t.Fatalf("enroll: created=%v err=%v", created, err)
	}
	if out.AutoStart != -1 || !out.AutoStartDesired || out.AutoStartPending {
		t.Fatalf("新设备开机自启应未知/期望开/无待下发，实际 %+v", out)
	}
	if !out.DiagOff || out.DiagSet {
		t.Fatalf("新设备诊断入口应默认隐藏/未设置，实际 %+v", out)
	}
	got, _ := st.DeviceByID("dev-enroll")
	if got.AutoStart != -1 {
		t.Fatalf("落库 AutoStart 应 -1，实际 %d", got.AutoStart)
	}
}
