package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// 地址页前端 getData 只取 {ok,data} 的 data：GET 必须带包装且含已入网设备与显隐状态，
// 否则设备列表为空、显隐按钮不渲染（回归）。
func TestServerAddrGet_WrappedWithDevices(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "d1", TenantID: "t1", Name: "dev1", ServerAddr: "https://a.example:23676"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New()}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	w := httptest.NewRecorder()
	s.handleServerAddr(w, httptest.NewRequest(http.MethodGet, "https://example.com/api/serveraddr", nil), owner)
	if w.Code != http.StatusOK {
		t.Fatalf("GET 应 200，实际 %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		OK   bool `json:"ok"`
		Data struct {
			Devices []struct {
				ID            string `json:"id"`
				ServerAddr    string `json:"serverAddr"`
				AddrInputShow bool   `json:"addrInputShow"`
			} `json:"devices"`
			Changes []any `json:"changes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || len(resp.Data.Devices) != 1 || resp.Data.Devices[0].ID != "d1" || resp.Data.Devices[0].ServerAddr == "" {
		t.Fatalf("响应包装/设备列表不对: %s", w.Body.String())
	}
	// POST 显隐切换同样带 data 包装且落库
	w = httptest.NewRecorder()
	s.handleServerAddr(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/serveraddr",
		strings.NewReader(`{"id":"d1","addrInput":true}`)), owner)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"data"`) {
		t.Fatalf("POST 应 200 带 data，实际 %d %s", w.Code, w.Body.String())
	}
	if d, ok := st.DeviceByID("d1"); !ok || !d.AddrInputSet || !d.AddrInputShow {
		t.Fatalf("显隐未落库: %+v", d)
	}
	// 客户端确认保存后临时隐藏：实际显隐上报 false、服务端状态仍 true，
	// GET 须透出实际值，前端按钮按实际渲染才能再次开启
	dc := hub.NewDeviceConn("d1", "t1", "127.0.0.1", nil)
	dc.SetState([]byte(`{"dev":{"addrInput":false}}`))
	s.H.Register(dc) // 不 Unregister：测试连接 conn 为 nil，Unregister 关连接会 panic
	w = httptest.NewRecorder()
	s.handleServerAddr(w, httptest.NewRequest(http.MethodGet, "https://example.com/api/serveraddr", nil), owner)
	var resp2 struct {
		Data struct {
			Devices []struct {
				AddrInputShow   bool  `json:"addrInputShow"`
				AddrInputActual *bool `json:"addrInputActual"`
			} `json:"devices"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if len(resp2.Data.Devices) != 1 || !resp2.Data.Devices[0].AddrInputShow ||
		resp2.Data.Devices[0].AddrInputActual == nil || *resp2.Data.Devices[0].AddrInputActual {
		t.Fatalf("实际显隐未透出: %s", w.Body.String())
	}
	// 再次开启（与库中同为 true）应正常下发不报错，cfg 带 force 由客户端清临时隐藏
	w = httptest.NewRecorder()
	s.handleServerAddr(w, httptest.NewRequest(http.MethodPost, "https://example.com/api/serveraddr",
		strings.NewReader(`{"id":"d1","addrInput":true}`)), owner)
	if w.Code != http.StatusOK {
		t.Fatalf("再次开启应 200，实际 %d %s", w.Code, w.Body.String())
	}
}
