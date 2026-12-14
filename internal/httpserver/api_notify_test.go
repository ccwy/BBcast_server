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
