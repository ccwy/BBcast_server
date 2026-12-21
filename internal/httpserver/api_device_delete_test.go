package httpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// 删除离线设备：全局类待发指令（通知待发/升级排队/显隐与诊断/开机自启
// 期望/服务器地址）与内存状态全部清理，其他设备保留；通知记录（已投递+待发）级联删除。
func TestDeviceDeleteClearsPendingCommands(t *testing.T) {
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
		if ok, err := s.queuePendingNotify("t1", sentNotify{ID: "n-" + id, DeviceID: id, Body: "待发", Pending: true}); err != nil || !ok {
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
	if err := s.addSentNotify("t1", sentNotify{ID: "n-history", DeviceID: "d-del", Body: "已投递"}); err != nil {
		t.Fatal(err)
	}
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
	if !strings.Contains(w.Body.String(), `"uninstallStatus":"offline"`) {
		t.Fatalf("离线删除应回报卸载未下发，实际 %s", w.Body.String())
	}

	// 待删设备：待发全清
	if _, ok := s.oldestPendingNotify("d-del"); ok {
		t.Fatal("待发通知未清")
	}
	rows, _ := st.NotifyList("t1")
	for _, it := range rows {
		if it.DeviceID == "d-del" {
			t.Fatalf("删除设备应级联删除全部通知记录，残留 %+v", it)
		}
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
	if _, ok := s.oldestPendingNotify("d-keep"); !ok {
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

// registerFakeDevice 真实 WS 对注册一台在线设备，返回连接与客户端。
func registerFakeDevice(t *testing.T, s *Server, id string) (*hub.DeviceConn, *websocket.Conn) {
	t.Helper()
	connCh := make(chan *websocket.Conn, 1)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			connCh <- c
		}
	}))
	t.Cleanup(wsSrv.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	dc := hub.NewDeviceConn(id, "t1", "127.0.0.1", <-connCh)
	dc.StartWriter()
	s.H.Register(dc)
	t.Cleanup(dc.Close)
	return dc, client
}

// 删除在线设备：先落库吊销、借现有连接下发卸载自身并等确认接收、
// 再断开——删除成功后设备已吊销且连接被关、注册表无此设备
// （重连握手必被吊销拒绝，不存在先断开窗口内重连注册成功后
// 继续被服务的竞态）。
func TestDeviceDeleteOnlineRevokesAndDisconnects(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "d-on", TenantID: "t1", Name: "在线机", PubKeyB64: "pk-on"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New()}
	dc, client := registerFakeDevice(t, s, "d-on")
	// 模拟客户端确认接收卸载自身指令（终态进程被杀无法回报，只确认接收）
	go func() {
		var frame struct {
			Op    string `json:"op"`
			ReqID string `json:"reqId"`
		}
		if err := client.ReadJSON(&frame); err != nil {
			return
		}
		if frame.Op == "self_uninstall" {
			dc.Resolve(frame.ReqID, hub.Result{OK: true})
		}
	}()

	w := httptest.NewRecorder()
	s.handleDeviceDelete(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/device/delete",
		strings.NewReader(`{"id":"d-on"}`)), &auth.Session{TenantID: "t1", Role: "owner"})
	if w.Code != http.StatusOK {
		t.Fatalf("删除在线设备应 200，实际 %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"uninstallStatus":"dispatched"`) {
		t.Fatalf("在线删除应回报卸载已下发，实际 %s", w.Body.String())
	}
	if d, _ := st.DeviceByID("d-on"); !d.Revoked {
		t.Fatal("删除后设备应已吊销落库")
	}
	if s.H.IsOnline("d-on") {
		t.Fatal("删除后连接应已注销")
	}
	select {
	case <-dc.Closed():
	case <-time.After(2 * time.Second):
		t.Fatal("删除后设备连接应被关闭")
	}
}

// DeleteDevice 落库失败：报 500、不关连接、不吊销、不下发卸载，
// 设备保持原状可重试。
func TestDeviceDeletePersistFailureKeepsConnection(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "d-fail", TenantID: "t1", Name: "失败机", PubKeyB64: "pk-fail"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New()}
	dc, client := registerFakeDevice(t, s, "d-fail")
	// 破坏 DeleteDevice 事务首步（DELETE FROM pushes）
	if _, err := st.DB().Exec(`DROP TABLE pushes`); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handleDeviceDelete(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/device/delete",
		strings.NewReader(`{"id":"d-fail"}`)), &auth.Session{TenantID: "t1", Role: "owner"})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("落库失败应 500，实际 %d %s", w.Code, w.Body.String())
	}
	if d, _ := st.DeviceByID("d-fail"); d.Revoked {
		t.Fatal("落库失败不应吊销设备")
	}
	if !s.H.IsOnline("d-fail") {
		t.Fatal("落库失败不应断开连接")
	}
	select {
	case <-dc.Closed():
		t.Fatal("落库失败连接不应被关闭")
	default:
	}
	// 落库失败不得下发卸载自身指令
	_ = client.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var frame map[string]any
	if err := client.ReadJSON(&frame); err == nil {
		t.Fatalf("落库失败不应下发指令，实际收到 %v", frame)
	}
}
