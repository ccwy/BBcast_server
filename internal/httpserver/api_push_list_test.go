package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// 全局升级弹窗轮询 ?all=1 必须带全部设备记录：只查当前设备时，
// 非当前设备装完状态也永远停在“已上传”。默认仍只带当前设备，
// 且 all 不得跨租户。
func TestPushListAllDevices(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, d := range []store.Device{
		{ID: "d1", PubKeyB64: "pk1", TenantID: "t1", Name: "a"},
		{ID: "d2", PubKeyB64: "pk2", TenantID: "t1", Name: "b"},
		{ID: "d3", PubKeyB64: "pk3", TenantID: "t2", Name: "c"},
	} {
		if err := st.CreateDevice(d); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []store.PushRecord{
		{ID: "p1", TenantID: "t1", DeviceID: "d1", Name: "a.apk", Status: store.PushInstalled, Method: store.PushMethodAccessibility, CreatedAt: time.Now()},
		{ID: "p2", TenantID: "t1", DeviceID: "d2", Name: "a.apk", Status: store.PushInstalled, CreatedAt: time.Now()},
		{ID: "p3", TenantID: "t2", DeviceID: "d3", Name: "a.apk", Status: store.PushInstalled, CreatedAt: time.Now()},
	} {
		if err := st.CreatePush(p); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{St: st, H: hub.New(), Auth: auth.NewManager(time.Hour)}
	sess := &auth.Session{TenantID: "t1", Role: "owner"}
	get := func(url string) map[string]string {
		w := httptest.NewRecorder()
		s.handlePushList(w, httptest.NewRequest(http.MethodGet, url, nil), sess)
		if w.Code != http.StatusOK {
			t.Fatalf("%s 应 200，实际 %d %s", url, w.Code, w.Body.String())
		}
		var body struct {
			Items []struct {
				ID       string `json:"id"`
				DeviceID string `json:"deviceId"`
				Status   string `json:"status"`
				Method   string `json:"method"`
			} `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, it := range body.Items {
			out[it.ID] = it.DeviceID + ":" + it.Status + ":" + it.Method
		}
		return out
	}
	// 默认：当前设备（租户首台 d1）一条
	if got := get("https://example.com/api/pushes"); len(got) != 1 || got["p1"] != "d1:INSTALLED:accessibility" {
		t.Fatalf("默认应只带当前设备: %v", got)
	}
	// all=1：本租户两台都带、状态为已安装，不带跨租户 p3
	got := get("https://example.com/api/pushes?all=1")
	if len(got) != 2 || got["p1"] != "d1:INSTALLED:accessibility" || got["p2"] != "d2:INSTALLED:" {
		t.Fatalf("all=1 应带本租户全部设备: %v", got)
	}
}
