package agent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// cfgRetryFixture 真实 WS 对模拟设备连接：writer 未启动时发送队列
// 恰好 256 满，可确定性触发 cfg 入队超时；启动 writer 后客户端
// 读到的帧序即入队序。
type cfgRetryFixture struct {
	st     *store.Store
	srv    *Server
	dc     *hub.DeviceConn
	client *websocket.Conn
}

func newCfgRetryFixture(t *testing.T, delays []time.Duration) *cfgRetryFixture {
	t.Helper()
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.CreateDevice(store.Device{ID: "dev-cfg", TenantID: "t1", Name: "旧名", PubKeyB64: "pk", AutoStart: -1}); err != nil {
		t.Fatal(err)
	}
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
	h := hub.New()
	dc := hub.NewDeviceConn("dev-cfg", "t1", "127.0.0.1", <-connCh)
	h.Register(dc)
	t.Cleanup(dc.Close)
	srv := &Server{St: st, H: h, cfgEnqueueTimeout: 20 * time.Millisecond, cfgRetryDelays: delays}
	return &cfgRetryFixture{st: st, srv: srv, dc: dc, client: client}
}

// fillQueue 把发送队列填满（writer 未启动），后续入队必超时。
func (f *cfgRetryFixture) fillQueue(t *testing.T) {
	t.Helper()
	for i := 0; i < 256; i++ {
		if err := f.dc.Send(map[string]any{"t": "ping", "i": i}); err != nil {
			t.Fatalf("填队列第 %d 帧失败: %v", i, err)
		}
	}
}

func (f *cfgRetryFixture) retryPending() bool {
	f.srv.cfgRetryMu.Lock()
	defer f.srv.cfgRetryMu.Unlock()
	_, ok := f.srv.cfgRetries["dev-cfg"]
	return ok
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", what)
}

// readCfgFrames 启动 writer 并读帧，返回收到的全部 cfg 帧 data
// （读到 want 个 cfg 或超时为止）。
func (f *cfgRetryFixture) readCfgFrames(t *testing.T, want int) []map[string]any {
	t.Helper()
	f.dc.StartWriter()
	f.client.SetReadDeadline(time.Now().Add(5 * time.Second))
	var out []map[string]any
	for len(out) < want {
		var frame struct {
			T    string         `json:"t"`
			Data map[string]any `json:"data"`
		}
		if err := f.client.ReadJSON(&frame); err != nil {
			t.Fatalf("读帧失败（已收 cfg %d 个）: %v", len(out), err)
		}
		if frame.T == "cfg" {
			out = append(out, frame.Data)
		}
	}
	return out
}

// 入队超时后退避重试：重读 DB 最新期望（非失败时快照）、保留 force
// 标记；重试待发期间第二次失败只合并标记、仍只有一个待重试、
// 最终只补发一帧合并后的 cfg。
func TestSendDeviceCfgTimeoutRetryMergesAndRereads(t *testing.T) {
	f := newCfgRetryFixture(t, []time.Duration{300 * time.Millisecond})
	f.fillQueue(t)
	if f.srv.SendDeviceCfg("dev-cfg", map[string]any{"certPickForce": true}) {
		t.Fatal("队列满时首次尝试应返回 false")
	}
	if !f.retryPending() {
		t.Fatal("超时后应排待重试")
	}
	// 待重试期间管理员又改期望+另一 force 标记，同样超时：合并而非另排
	if err := f.st.UpdateDevice("dev-cfg", func(dv *store.Device) {
		dv.NameDesired = "新名"
		dv.NamePending = true
	}); err != nil {
		t.Fatal(err)
	}
	if f.srv.SendDeviceCfg("dev-cfg", map[string]any{"addrInputForce": true}) {
		t.Fatal("队列仍满应返回 false")
	}
	f.srv.cfgRetryMu.Lock()
	n := len(f.srv.cfgRetries)
	f.srv.cfgRetryMu.Unlock()
	if n != 1 {
		t.Fatalf("同设备待重试应合并为 1 个，实际 %d", n)
	}
	cfgs := f.readCfgFrames(t, 1)
	data := cfgs[0]
	if data["certPickForce"] != true || data["addrInputForce"] != true {
		t.Fatalf("重试 cfg 应合并保留两路 force 标记: %v", data)
	}
	if data["deviceName"] != "新名" {
		t.Fatalf("重试应重读最新期望（新名），实际 %v", data["deviceName"])
	}
	waitFor(t, "重试成功后待重试清除", func() bool { return !f.retryPending() })
}

// 待重试期间一次成功下发合并 force 并取消重试：之后不再补发旧帧。
func TestSendDeviceCfgSuccessCancelsPendingRetry(t *testing.T) {
	f := newCfgRetryFixture(t, []time.Duration{400 * time.Millisecond})
	f.fillQueue(t)
	if f.srv.SendDeviceCfg("dev-cfg", map[string]any{"certPickForce": true}) {
		t.Fatal("队列满应返回 false")
	}
	// 排空队列后管理员再操作：成功帧应带上待重试的 force
	f.dc.StartWriter()
	f.client.SetReadDeadline(time.Now().Add(5 * time.Second))
	for i := 0; i < 256; i++ {
		var frame map[string]any
		if err := f.client.ReadJSON(&frame); err != nil {
			t.Fatalf("排空第 %d 帧失败: %v", i, err)
		}
	}
	if !f.srv.SendDeviceCfg("dev-cfg", nil) {
		t.Fatal("队列排空后应下发成功")
	}
	if f.retryPending() {
		t.Fatal("成功下发应取消待重试")
	}
	var frame struct {
		T    string         `json:"t"`
		Data map[string]any `json:"data"`
	}
	if err := f.client.ReadJSON(&frame); err != nil {
		t.Fatal(err)
	}
	if frame.T != "cfg" || frame.Data["certPickForce"] != true {
		t.Fatalf("成功帧应合并待重试 force: %+v", frame)
	}
	// 过退避时间后不得再有补发帧
	time.Sleep(600 * time.Millisecond)
	f.client.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if err := f.client.ReadJSON(&frame); err == nil {
		t.Fatalf("重试已取消不应再补发，实际收到 %+v", frame)
	}
}

// 重试触发时设备离线/已吊销即停，不再排。
func TestCfgRetryStopsWhenOfflineOrRevoked(t *testing.T) {
	// 离线
	f := newCfgRetryFixture(t, []time.Duration{50 * time.Millisecond})
	f.fillQueue(t)
	if f.srv.SendDeviceCfg("dev-cfg", map[string]any{"certPickForce": true}) {
		t.Fatal("队列满应返回 false")
	}
	f.srv.H.Unregister("dev-cfg")
	waitFor(t, "离线后待重试清除", func() bool { return !f.retryPending() })

	// 已吊销（连接还在注册表里）
	f2 := newCfgRetryFixture(t, []time.Duration{50 * time.Millisecond})
	f2.fillQueue(t)
	if f2.srv.SendDeviceCfg("dev-cfg", map[string]any{"certPickForce": true}) {
		t.Fatal("队列满应返回 false")
	}
	if err := f2.st.DeleteDevice("dev-cfg"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "吊销后待重试清除", func() bool { return !f2.retryPending() })
}

// 队列持续满：退避有限次后放弃，不无限重试；放弃后新失败可重新排。
func TestCfgRetryExhausts(t *testing.T) {
	f := newCfgRetryFixture(t, []time.Duration{30 * time.Millisecond, 30 * time.Millisecond})
	f.fillQueue(t)
	if f.srv.SendDeviceCfg("dev-cfg", nil) {
		t.Fatal("队列满应返回 false")
	}
	waitFor(t, "退避耗尽后待重试清除", func() bool { return !f.retryPending() })
	if f.srv.SendDeviceCfg("dev-cfg", nil) {
		t.Fatal("队列仍满应返回 false")
	}
	if !f.retryPending() {
		t.Fatal("耗尽放弃后新失败应重新排重试")
	}
}

// 离线时 SendDeviceCfg 不排重试（期望靠握手同步）；已吊销同理。
func TestSendDeviceCfgOfflineNoRetry(t *testing.T) {
	f := newCfgRetryFixture(t, []time.Duration{50 * time.Millisecond})
	f.srv.H.Unregister("dev-cfg")
	if f.srv.SendDeviceCfg("dev-cfg", map[string]any{"certPickForce": true}) {
		t.Fatal("离线应返回 false")
	}
	if f.retryPending() {
		t.Fatal("离线不应排重试")
	}
}
