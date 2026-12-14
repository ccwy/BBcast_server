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

// device/op 带 deviceId 时定向转发到该设备（切设备/卸载补发停止指令用）：
// 跨租户/不存在 404，同租户离线 409（证明走的是定向设备而非会话选中设备）。
func TestDeviceOp_TargetedDeviceID(t *testing.T) {
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDevice(store.Device{ID: "dev-a", TenantID: "t1", Name: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDevice(store.Device{ID: "dev-b", TenantID: "t2", Name: "B"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New()}
	sess := &auth.Session{TenantID: "t1", Role: "owner"}
	post := func(body string) int {
		r := httptest.NewRequest(http.MethodPost, "https://example.com/api/device/op", strings.NewReader(body))
		w := httptest.NewRecorder()
		s.handleDeviceOp(w, r, sess)
		return w.Code
	}
	if code := post(`{"op":"screen_stop","deviceId":"dev-b"}`); code != http.StatusNotFound {
		t.Fatalf("跨租户 deviceId 应 404，实际 %d", code)
	}
	if code := post(`{"op":"screen_stop","deviceId":"nope"}`); code != http.StatusNotFound {
		t.Fatalf("不存在 deviceId 应 404，实际 %d", code)
	}
	if code := post(`{"op":"screen_stop","deviceId":"dev-a"}`); code != http.StatusConflict {
		t.Fatalf("同租户离线设备应 409（定向转发），实际 %d", code)
	}
}

func TestDeviceOpWhitelist(t *testing.T) {
	s := &Server{}
	sess := &auth.Session{TenantID: "t1", Role: "owner"}
	for _, op := range []string{"sms_send", "file_delete", "push_install", ""} {
		r := httptest.NewRequest(http.MethodPost, "https://example.com/api/device/op",
			strings.NewReader(`{"op":"`+op+`"}`))
		w := httptest.NewRecorder()
		s.handleDeviceOp(w, r, sess)
		want := http.StatusForbidden
		if op == "" {
			want = http.StatusUnprocessableEntity
		}
		if w.Code != want {
			t.Fatalf("op=%q 应 %d，实际 %d", op, want, w.Code)
		}
	}
}
