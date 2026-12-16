package httpserver

import (
	"encoding/json"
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

func resetSentNotify(t *testing.T) {
	t.Helper()
	sentMu.Lock()
	sentNotifyList = nil
	sentMu.Unlock()
	t.Cleanup(func() {
		sentMu.Lock()
		sentNotifyList = nil
		sentMu.Unlock()
	})
}

func notifyTestServer(t *testing.T, withDevice bool) (*Server, *auth.Session) {
	t.Helper()
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if withDevice {
		if err := st.CreateDevice(store.Device{ID: "d1", TenantID: "t1", Name: "dev1"}); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{St: st, H: hub.New(), Auth: auth.NewManager(time.Hour)},
		&auth.Session{TenantID: "t1", Role: "owner"}
}

func postNotify(t *testing.T, s *Server, sess *auth.Session, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleNotifySend(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/notify/send", strings.NewReader(body)), sess)
	return w
}

// 设备离线发送存待发（queued/pending），无设备明确报错不入队。
func TestNotifySendOfflineQueued(t *testing.T) {
	resetSentNotify(t)
	s, sess := notifyTestServer(t, true)
	w := postNotify(t, s, sess, `{"title":"系统消息","body":"离线消息","popup":true,"bar":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("离线发送应 200 存待发，实际 %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		OK   bool `json:"ok"`
		Data struct {
			Queued bool       `json:"queued"`
			Item   sentNotify `json:"item"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || !resp.Data.Queued || !resp.Data.Item.Pending || resp.Data.Item.DeviceID != "d1" {
		t.Fatalf("离线发送未存待发: %s", w.Body.String())
	}
	if rec, ok := oldestPendingNotify("d1"); !ok || rec.ID != resp.Data.Item.ID {
		t.Fatalf("待发队列里找不到刚存的通知: %+v %v", rec, ok)
	}

	s2, sess2 := notifyTestServer(t, false)
	w = postNotify(t, s2, sess2, `{"body":"无设备"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("无设备发送应 404，实际 %d %s", w.Code, w.Body.String())
	}
}

// 设备上线后按发送顺序推送待发，投递成功清 pending。
func TestDeliverPendingNotifyOnOnline(t *testing.T) {
	resetSentNotify(t)
	s, sess := notifyTestServer(t, true)
	for _, body := range []string{"第一条", "第二条"} {
		if w := postNotify(t, s, sess, `{"body":"`+body+`","popup":true,"bar":false}`); w.Code != http.StatusOK {
			t.Fatalf("离线发送 %s 失败 %d %s", body, w.Code, w.Body.String())
		}
	}

	// 真实 WS 对模拟设备：读 cmd 帧后 Resolve 回结果，与 agent 会话同一路径。
	connCh := make(chan *websocket.Conn, 1)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			connCh <- c
		}
	}))
	defer wsSrv.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	dc := hub.NewDeviceConn("d1", "t1", "127.0.0.1", <-connCh)
	dc.StartWriter()
	s.H.Register(dc)
	defer dc.Close()

	got := make(chan string, 4)
	go func() {
		for {
			var frame struct {
				T     string `json:"t"`
				ReqID string `json:"reqId"`
				Op    string `json:"op"`
				Args  struct {
					Body string `json:"body"`
				} `json:"args"`
			}
			if err := client.ReadJSON(&frame); err != nil {
				return
			}
			got <- frame.Op + ":" + frame.Args.Body
			dc.Resolve(frame.ReqID, hub.Result{OK: true})
		}
	}()

	s.DeliverPendingNotify("d1")
	for _, want := range []string{"notify_show:第一条", "notify_show:第二条"} {
		select {
		case g := <-got:
			if g != want {
				t.Fatalf("待发投递顺序/内容不对：要 %s 实际 %s", want, g)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("待发投递超时，未收到 %s", want)
		}
	}
	if _, ok := oldestPendingNotify("d1"); ok {
		t.Fatal("投递成功后 pending 未清")
	}
}

// 待发关闭即取消队列、删除记录即取消投递；待发达上限明确报错。
func TestPendingNotifyCancelDeleteCap(t *testing.T) {
	resetSentNotify(t)
	s, sess := notifyTestServer(t, true)
	postNotify(t, s, sess, `{"body":"取消我"}`)
	rec, ok := oldestPendingNotify("d1")
	if !ok {
		t.Fatal("待发未入队")
	}
	w := httptest.NewRecorder()
	s.handleNotifyClose(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/notify/close",
		strings.NewReader(`{"id":"`+rec.ID+`"}`)), sess)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"cancelled":true`) {
		t.Fatalf("离线关闭待发应取消队列，实际 %d %s", w.Code, w.Body.String())
	}
	if _, ok := oldestPendingNotify("d1"); ok {
		t.Fatal("取消后待发仍在队列")
	}

	postNotify(t, s, sess, `{"body":"删掉我"}`)
	rec, ok = oldestPendingNotify("d1")
	if !ok {
		t.Fatal("待发未入队")
	}
	w = httptest.NewRecorder()
	s.handleNotifySentDelete(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/notify/sent/delete",
		strings.NewReader(`{"ids":["`+rec.ID+`"]}`)), sess)
	if w.Code != http.StatusOK {
		t.Fatalf("删除待发记录失败 %d %s", w.Code, w.Body.String())
	}
	if _, ok := oldestPendingNotify("d1"); ok {
		t.Fatal("删除记录后待发仍在队列，上线还会推送")
	}

	for i := 0; i < pendingNotifyMaxPerDevice; i++ {
		if !queuePendingNotify(sentNotify{ID: newNotifyID(), DeviceID: "d1", Body: "x", Pending: true}) {
			t.Fatalf("第 %d 条待发入队失败，未达上限", i+1)
		}
	}
	if w := postNotify(t, s, sess, `{"body":"超限"}`); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("待发达上限应 422 明确报错，实际 %d %s", w.Code, w.Body.String())
	}
}

// 多设备发送：不选择发全部（排除其他租户/已吊销），可单选多选，
// 离线逐台存待发；指定无效设备整体 404 不发送；重复 ID 去重。
func TestNotifySendMultiDevice(t *testing.T) {
	resetSentNotify(t)
	s, sess := notifyTestServer(t, true) // d1 / t1
	for _, d := range []store.Device{
		{ID: "d2", TenantID: "t1", Name: "dev2", PubKeyB64: "pk2"},
		{ID: "d3", TenantID: "t2", Name: "other", PubKeyB64: "pk3"},
		{ID: "d4", TenantID: "t1", Name: "revoked", PubKeyB64: "pk4", Revoked: true},
	} {
		if err := s.St.CreateDevice(d); err != nil {
			t.Fatal(err)
		}
	}
	type respT struct {
		OK   bool `json:"ok"`
		Data struct {
			Items       []sentNotify `json:"items"`
			Sent        int          `json:"sent"`
			QueuedCount int          `json:"queuedCount"`
			Failed      int          `json:"failed"`
		} `json:"data"`
	}
	decode := func(w *httptest.ResponseRecorder) respT {
		var r respT
		if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	// 不选择：全部本租户未吊销设备 d1+d2，两台离线各自待发。
	w := postNotify(t, s, sess, `{"body":"全部"}`)
	r := decode(w)
	if w.Code != http.StatusOK || !r.OK || len(r.Data.Items) != 2 || r.Data.QueuedCount != 2 || r.Data.Failed != 0 {
		t.Fatalf("发送全部不对: %d %s", w.Code, w.Body.String())
	}
	if _, ok := oldestPendingNotify("d1"); !ok {
		t.Fatal("d1 未存待发")
	}
	if _, ok := oldestPendingNotify("d2"); !ok {
		t.Fatal("d2 未存待发")
	}
	if _, ok := oldestPendingNotify("d3"); ok {
		t.Fatal("其他租户设备不应收到")
	}
	// 单选 d2（重复 ID 去重只发一条）。
	w = postNotify(t, s, sess, `{"body":"单选","deviceIds":["d2","d2"]}`)
	r = decode(w)
	if len(r.Data.Items) != 1 || r.Data.Items[0].DeviceID != "d2" {
		t.Fatalf("单选不对: %s", w.Body.String())
	}
	// 指定无效/跨租户设备：整体 404，不新增待发。
	before := 0
	sentMu.Lock()
	before = len(sentNotifyList)
	sentMu.Unlock()
	for _, body := range []string{`{"body":"x","deviceIds":["d1","nope"]}`, `{"body":"x","deviceIds":["d3"]}`, `{"body":"x","deviceIds":["d4"]}`} {
		if w := postNotify(t, s, sess, body); w.Code != http.StatusNotFound {
			t.Fatalf("无效设备应 404: %s -> %d %s", body, w.Code, w.Body.String())
		}
	}
	sentMu.Lock()
	after := len(sentNotifyList)
	sentMu.Unlock()
	if after != before {
		t.Fatalf("无效设备请求不应发送任何通知: %d -> %d", before, after)
	}
}

// 删除墓碑重发已并入握手同步序列：DeliverPendingNotify（无序
// goroutine）不得再发 push_delete（标记帧后迟到 delete 破坏客户端
// 保证）；ReplayDeletedPushes 单独调用仍正常重发墓碑。
func TestDeliverPendingNotifyNoPushDelete(t *testing.T) {
	resetSentNotify(t)
	s, sess := notifyTestServer(t, true)
	if w := postNotify(t, s, sess, `{"body":"待发一条","popup":true,"bar":false}`); w.Code != http.StatusOK {
		t.Fatalf("离线发送失败 %d %s", w.Code, w.Body.String())
	}
	s.noteDeletedPush("d1", "push-deleted", "art-1")

	connCh := make(chan *websocket.Conn, 1)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			connCh <- c
		}
	}))
	defer wsSrv.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	dc := hub.NewDeviceConn("d1", "t1", "127.0.0.1", <-connCh)
	dc.StartWriter()
	s.H.Register(dc)
	defer dc.Close()

	ops := make(chan string, 8)
	go func() {
		for {
			var frame struct {
				ReqID string `json:"reqId"`
				Op    string `json:"op"`
			}
			if err := client.ReadJSON(&frame); err != nil {
				return
			}
			ops <- frame.Op
			if frame.ReqID != "" {
				dc.Resolve(frame.ReqID, hub.Result{OK: true})
			}
		}
	}()

	s.DeliverPendingNotify("d1")
	select {
	case op := <-ops:
		if op != "notify_show" {
			t.Fatalf("DeliverPendingNotify 应只发 notify_show，实际先收到 %s", op)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("待发通知未投递")
	}
	// 给无序重发留出暴露窗口：不应再有 push_delete
	select {
	case op := <-ops:
		t.Fatalf("DeliverPendingNotify 不应再发 %s（墓碑已并入握手同步序列）", op)
	case <-time.After(300 * time.Millisecond):
	}
	// 握手同步序列的导出入口仍重发墓碑
	s.ReplayDeletedPushes("d1")
	select {
	case op := <-ops:
		if op != "push_delete" {
			t.Fatalf("ReplayDeletedPushes 应发 push_delete，实际 %s", op)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReplayDeletedPushes 未重发墓碑")
	}
}
