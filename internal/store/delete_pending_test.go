package store

import (
	"testing"
	"time"
)

// 离线设备攒了一身全局待发指令（升级排队/地址/显隐/诊断/开机自启期望）时
// 删除设备：待发全部清掉、录制中轨迹结束，其他设备原样保留。
func TestDeleteDeviceClearsPendingCommands(t *testing.T) {
	dir := t.TempDir()
	st, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	pending := func(id, pk string) Device {
		return Device{
			ID: id, TenantID: "t1", Name: id, PubKeyB64: pk,
			NameDesired: "待同步名", NamePending: true,
			DiagOff: false, DiagSet: true,
			AutoStart: 0, AutoStartDesired: true, AutoStartPending: true,
			ServerAddr:    "https://new.example.com:23676",
			AddrInputShow: true, AddrInputSet: true,
			CertPickShow: true, CertPickSet: true,
		}
	}
	for _, d := range []Device{pending("dev-del", "pk-del"), pending("dev-keep", "pk-keep")} {
		if err := st.CreateDevice(d); err != nil {
			t.Fatal(err)
		}
		if err := st.CreatePush(PushRecord{ID: "push-" + d.ID, TenantID: "t1", DeviceID: d.ID,
			Name: "bbcast.apk", Status: PushUploaded, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := st.AddServerAddrChange(ServerAddrChange{TenantID: "t1", DeviceID: d.ID,
			NewAddr: "https://new.example.com:23676", Source: "server", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateLocationTrack(LocationTrack{ID: "track-" + d.ID, TenantID: "t1",
			DeviceID: d.ID, Status: TrackRecording, StartedAt: time.Now(), CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		st.SetLocation(Location{DeviceID: d.ID, TenantID: "t1", Lat: 1, Lng: 2, UpdatedAt: time.Now()})
	}

	if err := st.DeleteDevice("dev-del"); err != nil {
		t.Fatal(err)
	}

	d, ok := st.DeviceByID("dev-del")
	if !ok || !d.Revoked || d.Online {
		t.Fatalf("墓碑状态不对: %+v ok=%v", d, ok)
	}
	if d.NameDesired != "" || d.NamePending || d.DiagSet || !d.DiagOff || d.AutoStart != -1 || d.AutoStartDesired || d.AutoStartPending ||
		d.ServerAddr != "" || d.AddrInputShow || d.AddrInputSet || d.CertPickShow || d.CertPickSet {
		t.Fatalf("待发期望值未清: %+v", d)
	}
	if got := st.PushesByDevice("dev-del"); len(got) != 0 {
		t.Fatalf("升级排队记录未清: %+v", got)
	}
	if _, ok := st.LocationByDevice("dev-del"); ok {
		t.Fatal("内存定位未清")
	}
	tr, ok := st.LocationTrackByID("track-dev-del")
	if !ok || tr.Status != TrackFinished || tr.EndedAt.IsZero() {
		t.Fatalf("录制中轨迹应结束保留: %+v ok=%v", tr, ok)
	}
	changes := st.ServerAddrChanges("t1", 200)
	if len(changes) != 1 || changes[0].DeviceID != "dev-keep" {
		t.Fatalf("地址修改记录只应剩其他设备: %+v", changes)
	}

	// 其他设备全部保留
	k, _ := st.DeviceByID("dev-keep")
	if k.Revoked || !k.NamePending || !k.DiagSet || !k.AutoStartPending || k.ServerAddr == "" ||
		!k.AddrInputSet || !k.CertPickSet {
		t.Fatalf("其他设备期望值被误清: %+v", k)
	}
	if got := st.PushesByDevice("dev-keep"); len(got) != 1 {
		t.Fatalf("其他设备推送记录被误清: %+v", got)
	}
	if tr, _ := st.LocationTrackByID("track-dev-keep"); tr.Status != TrackRecording {
		t.Fatalf("其他设备轨迹被误结束: %+v", tr)
	}
	if _, ok := st.LocationByDevice("dev-keep"); !ok {
		t.Fatal("其他设备定位被误清")
	}

	// 重启后墓碑期望值仍是清掉的（落库而非只清缓存）
	st2, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	d2, _ := st2.DeviceByID("dev-del")
	if !d2.Revoked || d2.NamePending || d2.DiagSet || d2.AutoStartPending || d2.ServerAddr != "" ||
		d2.AddrInputSet || d2.CertPickSet {
		t.Fatalf("重启后待发期望值复活: %+v", d2)
	}
	if got := st2.PushesByDevice("dev-del"); len(got) != 0 {
		t.Fatalf("重启后推送记录复活: %+v", got)
	}
}
