package httpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// 删除离线设备：全局类待发指令（通知待发/升级排队/显隐与诊断/开机自启
// 期望/服务器地址）与内存状态全部清理，其他设备保留；已投递通知历史保留。
func TestDeviceDeleteClearsPendingCommands(t *testing.T) {
	resetSentNotify(t)
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pendingDev := func(id, pk string) store.Device {
		return store.Device{ID: id, TenantID: "t1", Name: id, PubKeyB64: pk,
			DiagSet: true, AutoStartDesired: true, AutoStartPending: true,
			ServerAddr:    "https://new.example.com:23676",
			AddrInputShow: true, AddrInputSet: true, CertPickShow: true, CertPickSet: true}
	}
	for _, d := range []store.Device{pendingDev("d-del", "pk1"), pendingDev("d-keep", "pk2")} {
		if err := st.CreateDevice(d); err != nil {
			t.Fatal(err)
		}
		if err := st.CreatePush(store.PushRecord{ID: "push-" + d.ID, TenantID: "t1", DeviceID: d.ID,
			Name: "bbcast.apk", Status: store.PushUploaded, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateLocationTrack(store.LocationTrack{ID: "track-" + d.ID, TenantID: "t1",
			DeviceID: d.ID, Status: store.TrackRecording, StartName: "甲", EndName: "乙",
			StartedAt: time.Now(), CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{St: st, H: hub.New()}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}

	// 内存待发/状态：两台各一份，另给待删设备一条已投递历史
	for _, id := range []string{"d-del", "d-keep"} {
		if !queuePendingNotify(sentNotify{ID: "n-" + id, DeviceID: id, Body: "待发", Pending: true}) {
			t.Fatal("待发通知入队失败")
		}
		notifySettingsMu.Lock()
		notifySettingsMem[id] = notifySettings{AllowCopy: false, AllowClose: true}
		notifySettingsMu.Unlock()
		certAckMu.Lock()
		certAcks[id] = certAck{Fingerprint: "aa", Time: 1}
		certAckMu.Unlock()
		mediaLeases.CreateTask(id, "gallery_fetch")
		mediaChunkMu.Lock()
		mediaChunks["up-"+id] = &mediaUpload{deviceID: id, spool: newUploadSpool(), updated: time.Now()}
		mediaChunkMu.Unlock()
		tr, _ := st.LocationTrackByID("track-" + id)
		s.tracks().mu.Lock()
		s.tracks().attachLocked(tr)
		s.tracks().mu.Unlock()
	}
	addSentNotify(sentNotify{ID: "n-history", DeviceID: "d-del", Body: "已投递"})
	g := s.capture()
	g.mu.Lock()
	g.grace = time.Hour
	for _, id := range []string{"d-del", "d-keep"} {
		g.states[id] = &captureState{tenant: "t1", mode: "shot"}
		g.armTimerLocked(id)
	}
	g.mu.Unlock()
	t.Cleanup(func() {
		notifySettingsMu.Lock()
		delete(notifySettingsMem, "d-del")
		delete(notifySettingsMem, "d-keep")
		notifySettingsMu.Unlock()
		certAckMu.Lock()
		delete(certAcks, "d-del")
		delete(certAcks, "d-keep")
		certAckMu.Unlock()
		mediaLeases.DropDevice("d-del")
		mediaLeases.DropDevice("d-keep")
		dropMediaChunksForDevice("d-del")
		dropMediaChunksForDevice("d-keep")
		s.tracks().DropDevice("d-del")
		s.tracks().DropDevice("d-keep")
		s.captureDropDevice("d-del")
		s.captureDropDevice("d-keep")
	})

	w := httptest.NewRecorder()
	s.handleDeviceDelete(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/device/delete",
		strings.NewReader(`{"id":"d-del"}`)), owner)
	if w.Code != http.StatusOK {
		t.Fatalf("删除应 200，实际 %d %s", w.Code, w.Body.String())
	}

	// 待删设备：待发全清
	if _, ok := oldestPendingNotify("d-del"); ok {
		t.Fatal("待发通知未清")
	}
	sentMu.Lock()
	historyKept := false
	for _, it := range sentNotifyList {
		if it.ID == "n-history" {
			historyKept = true
		}
	}
	sentMu.Unlock()
	if !historyKept {
		t.Fatal("已投递通知历史不应随待发清理误删")
	}
	notifySettingsMu.Lock()
	_, settingsLeft := notifySettingsMem["d-del"]
	_, settingsKept := notifySettingsMem["d-keep"]
	notifySettingsMu.Unlock()
	if settingsLeft || !settingsKept {
		t.Fatalf("弹窗设置清理不对 left=%v kept=%v", settingsLeft, settingsKept)
	}
	certAckMu.Lock()
	_, ackLeft := certAcks["d-del"]
	_, ackKept := certAcks["d-keep"]
	certAckMu.Unlock()
	if ackLeft || !ackKept {
		t.Fatalf("换证确认清理不对 left=%v kept=%v", ackLeft, ackKept)
	}
	g.mu.Lock()
	_, capLeft := g.states["d-del"]
	_, timerLeft := g.timers["d-del"]
	_, capKept := g.states["d-keep"]
	g.mu.Unlock()
	if capLeft || timerLeft || !capKept {
		t.Fatalf("采集守卫清理不对 state=%v timer=%v kept=%v", capLeft, timerLeft, capKept)
	}
	if _, ok := mediaLeases.LatestTask("d-del", "gallery_fetch"); ok {
		t.Fatal("上传租约任务未清")
	}
	if _, ok := mediaLeases.LatestTask("d-keep", "gallery_fetch"); !ok {
		t.Fatal("其他设备上传任务被误清")
	}
	mediaChunkMu.Lock()
	_, chunkLeft := mediaChunks["up-d-del"]
	_, chunkKept := mediaChunks["up-d-keep"]
	mediaChunkMu.Unlock()
	if chunkLeft || !chunkKept {
		t.Fatalf("分片缓冲清理不对 left=%v kept=%v", chunkLeft, chunkKept)
	}
	s.tracks().mu.Lock()
	_, trackLeft := s.tracks().active["d-del"]
	_, trackKept := s.tracks().active["d-keep"]
	s.tracks().mu.Unlock()
	if trackLeft || !trackKept {
		t.Fatalf("轨迹采样会话清理不对 left=%v kept=%v", trackLeft, trackKept)
	}
	d, _ := st.DeviceByID("d-del")
	if !d.Revoked || d.DiagSet || d.AutoStartPending || d.ServerAddr != "" ||
		d.AddrInputSet || d.CertPickSet {
		t.Fatalf("落库待发期望值未清: %+v", d)
	}
	if got := st.PushesByDevice("d-del"); len(got) != 0 {
		t.Fatalf("升级排队记录未清: %+v", got)
	}
	if tr, _ := st.LocationTrackByID("track-d-del"); tr.Status != store.TrackFinished {
		t.Fatalf("录制中轨迹应结束: %+v", tr)
	}

	// 其他设备：待发保留
	if _, ok := oldestPendingNotify("d-keep"); !ok {
		t.Fatal("其他设备待发通知被误清")
	}
	k, _ := st.DeviceByID("d-keep")
	if k.Revoked || !k.DiagSet || !k.AutoStartPending || k.ServerAddr == "" ||
		!k.AddrInputSet || !k.CertPickSet {
		t.Fatalf("其他设备期望值被误清: %+v", k)
	}
	if got := st.PushesByDevice("d-keep"); len(got) != 1 {
		t.Fatalf("其他设备推送记录被误清: %+v", got)
	}
}
