package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

func renameTestServer(t *testing.T) (*Server, *store.Store, *auth.Session) {
	t.Helper()
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, d := range []store.Device{
		{ID: "d1", TenantID: "t1", Name: "旧名", NameDesired: "旧名", PubKeyB64: "pk1"},
		{ID: "d2", TenantID: "t2", Name: "他人设备", PubKeyB64: "pk2"},
		{ID: "d3", TenantID: "t1", Name: "已删设备", PubKeyB64: "pk3", Revoked: true},
	} {
		if err := st.CreateDevice(d); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{St: st, H: hub.New()}, st, &auth.Session{TenantID: "t1", Role: "owner"}
}

func postRename(s *Server, sess *auth.Session, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.handleDeviceRename(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/device/rename", strings.NewReader(body)), sess)
	return w
}

// 离线改名：期望值落库待上线同步，列表显示新名+pending；跨租户/吊销拒绝。
func TestDeviceRenameOfflinePending(t *testing.T) {
	s, st, owner := renameTestServer(t)
	w := postRename(s, owner, `{"id":"d1","name":"新名"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"pending":true`) || !strings.Contains(w.Body.String(), `"offline":true`) {
		t.Fatalf("离线改名应 pending，实际 %d %s", w.Code, w.Body.String())
	}
	d, _ := st.DeviceByID("d1")
	if d.Name != "旧名" || d.NameDesired != "新名" || !d.NamePending {
		t.Fatalf("离线期望值未落库: %+v", d)
	}
	for _, id := range []string{"d2", "d3", "nope"} {
		if w := postRename(s, owner, `{"id":"`+id+`","name":"x"}`); w.Code != http.StatusNotFound {
			t.Fatalf("%s 应 404，实际 %d %s", id, w.Code, w.Body.String())
		}
	}
}

// 在线改名：等设备保存确认后才生效；设备明确失败恢复旧期望值并报错。
func TestDeviceRenameOnlineConfirmAndFailure(t *testing.T) {
	s, st, owner := renameTestServer(t)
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

	// 模拟客户端：第一次保存成功确认，第二次明确失败。
	go func() {
		for i := 0; ; i++ {
			var frame struct {
				ReqID string `json:"reqId"`
				Op    string `json:"op"`
				Args  struct {
					Name string `json:"name"`
				} `json:"args"`
			}
			if err := client.ReadJSON(&frame); err != nil {
				return
			}
			if frame.Op != "device_rename" {
				dc.Resolve(frame.ReqID, hub.Result{OK: false, Reason: "unknown op"})
				continue
			}
			if i == 0 {
				data, _ := json.Marshal(map[string]string{"name": frame.Args.Name})
				dc.Resolve(frame.ReqID, hub.Result{OK: true, Data: data})
			} else {
				dc.Resolve(frame.ReqID, hub.Result{OK: false, Reason: "设备名称保存失败"})
			}
		}
	}()

	w := postRename(s, owner, `{"id":"d1","name":"客厅电视"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"synced":true`) {
		t.Fatalf("在线改名应确认同步，实际 %d %s", w.Code, w.Body.String())
	}
	if d, _ := st.DeviceByID("d1"); d.Name != "客厅电视" || d.NameDesired != "客厅电视" || d.NamePending {
		t.Fatalf("确认后名称未生效: %+v", d)
	}

	w = postRename(s, owner, `{"id":"d1","name":"卧室电视"}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "设备端修改名称失败") {
		t.Fatalf("设备失败应 502 报错，实际 %d %s", w.Code, w.Body.String())
	}
	if d, _ := st.DeviceByID("d1"); d.Name != "客厅电视" || d.NameDesired != "客厅电视" || d.NamePending {
		t.Fatalf("失败后应退回旧名: %+v", d)
	}
}
