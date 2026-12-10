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
