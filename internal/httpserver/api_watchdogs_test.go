package httpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

// 单键改未上报设备：只存该键，其余保持未设置，不打开未触碰键。
func TestDeviceWatchdogsSingleKeyUnreported(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateDevice(store.Device{ID: "w1", PubKeyB64: "pk1", TenantID: "t1", Name: "a"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New()}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	w := httptest.NewRecorder()
	s.handleDeviceWatchdogs(w, httptest.NewRequest(http.MethodPost, "https://example.com/",
		strings.NewReader(`{"id":"w1","watchdogs":{"accessibility":false}}`)), owner)
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d %s", w.Code, w.Body.String())
	}
	d, _ := st.DeviceByID("w1")
	if wd := store.ParseWatchdogs(d.Watchdogs); len(wd) != 1 || wd["accessibility"] || !d.WatchdogsPending {
		t.Fatalf("未触碰键被物化: %s pending=%v", d.Watchdogs, d.WatchdogsPending)
	}
}

// 落库失败：返回错误、不计 sent/offline、不报成功（关 DB 模拟写失败）。
func TestDeviceWatchdogsPersistFailure(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"w1", "w2"} {
		if err := st.CreateDevice(store.Device{ID: id, PubKeyB64: "pk" + id, TenantID: "t1", Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{St: st, H: hub.New()}
	owner := &auth.Session{TenantID: "t1", Role: "owner"}
	st.Close() // 之后 UpdateDevice 写库必失败，设备快照仍在缓存

	// 单台失败 -> 500，sent/offline 均为 0，failed=1
	w := httptest.NewRecorder()
	s.handleDeviceWatchdogs(w, httptest.NewRequest(http.MethodPost, "https://example.com/",
		strings.NewReader(`{"id":"w1","watchdogs":{"accessibility":false}}`)), owner)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"ok":false`) ||
		!strings.Contains(w.Body.String(), `"failed":1`) || !strings.Contains(w.Body.String(), `"sent":0`) ||
		!strings.Contains(w.Body.String(), `"offline":0`) {
		t.Fatalf("单台落库失败应 500+failed=1，实际 %d %s", w.Code, w.Body.String())
	}
	// 全局全部失败 -> 500，failed=2，不假装成功
	w = httptest.NewRecorder()
	s.handleDeviceWatchdogs(w, httptest.NewRequest(http.MethodPost, "https://example.com/",
		strings.NewReader(`{"watchdogs":{"accessibility":false}}`)), owner)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"failed":2`) ||
		!strings.Contains(w.Body.String(), `"total":2`) {
		t.Fatalf("全局落库失败应 500+failed=2，实际 %d %s", w.Code, w.Body.String())
	}
}
