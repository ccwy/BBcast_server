package httpserver

import (
	"strings"
	"sync"
	"testing"
	"time"

	"bbcast/server/internal/hub"
)

type watchRecorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *watchRecorder) send(deviceID string, on bool, scopes []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, deviceID+"|"+boolStr(on)+"|"+strings.Join(scopes, ","))
	return nil
}

func boolStr(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func (r *watchRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func newWatchTestServer() (*Server, *watchRecorder) {
	s := &Server{H: hub.New()}
	s.H.Register(hub.NewDeviceConn("dev-a", "t1", "", nil))
	rec := &watchRecorder{}
	s.stateWatch().send = rec.send
	return s, rec
}

// 按页面分片下发：live 与 logs 并集；同集合续租间隔内不重发；
// 分片集合变化立即重发。
func TestStateWatch_ScopesUnionAndChangeResend(t *testing.T) {
	s, rec := newWatchTestServer()
	s.demandStateWatch("t1", "dev-a", time.Minute, scopeLive)
	s.demandStateWatch("t1", "dev-a", time.Minute, scopeLive) // 同集合不重发
	s.demandStateWatch("t1", "dev-a", time.Minute, scopeLogs) // 集合变化重发
	got := rec.snapshot()
	want := []string{"dev-a|on|live", "dev-a|on|live,logs"}
	if len(got) != len(want) {
		t.Fatalf("calls=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("calls=%v want %v", got, want)
		}
	}
	s.dropStateWatch("dev-a")
}

// 分片过期收缩：logs 先到期下发只剩 live，live 到期下发 off 并删条目。
func TestStateWatch_ScopeShrinkThenOff(t *testing.T) {
	s, rec := newWatchTestServer()
	s.demandStateWatch("t1", "dev-a", 300*time.Millisecond, scopeLive)
	s.demandStateWatch("t1", "dev-a", 60*time.Millisecond, scopeLogs)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		calls := rec.snapshot()
		if len(calls) >= 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := rec.snapshot()
	want := []string{"dev-a|on|live", "dev-a|on|live,logs", "dev-a|on|live", "dev-a|off|"}
	if len(got) != len(want) {
		t.Fatalf("calls=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("calls=%v want %v", got, want)
		}
	}
}

// 设备离线登记需求不下发、不记已发；上线后下一次需求触达补发。
func TestStateWatch_OfflineDemandDeferred(t *testing.T) {
	s := &Server{H: hub.New()}
	rec := &watchRecorder{}
	s.stateWatch().send = rec.send
	s.demandStateWatch("t1", "dev-a", time.Minute, scopePerms)
	if n := len(rec.snapshot()); n != 0 {
		t.Fatalf("离线不应下发，calls=%v", rec.snapshot())
	}
	s.H.Register(hub.NewDeviceConn("dev-a", "t1", "", nil))
	s.demandStateWatch("t1", "dev-a", time.Minute, scopePerms)
	got := rec.snapshot()
	if len(got) != 1 || got[0] != "dev-a|on|perms" {
		t.Fatalf("上线补发 calls=%v", got)
	}
	s.dropStateWatch("dev-a")
}
