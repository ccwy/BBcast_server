package httpserver

import (
	"errors"
	"sync"
	"testing"
	"time"

	"bbcast/server/internal/hub"
)

// 采集兜底测试：用可替换的 sendStop 记录下发，宽限期缩到毫秒级。
type stopRecorder struct {
	mu    sync.Mutex
	calls []string
	ops   []string
	err   error
}

func (r *stopRecorder) send(deviceID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, deviceID)
	return r.err
}

func (r *stopRecorder) sendOp(deviceID, op string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, op)
	return r.err
}

func (r *stopRecorder) opCount(op string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, o := range r.ops {
		if o == op {
			n++
		}
	}
	return n
}

func (r *stopRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func newCaptureTestServer(grace time.Duration) (*Server, *stopRecorder) {
	s := &Server{H: hub.New()}
	rec := &stopRecorder{}
	g := s.capture()
	g.grace = grace
	g.sendStop = rec.send
	g.sendLeaseStop = rec.sendOp
	g.leaseRetryDelay = 30 * time.Millisecond
	// 采集记录默认视为设备在线（join 在线判定）；离线用例自行改 false。
	g.online = func(string) bool { return true }
	return s, rec
}

func waitStops(t *testing.T, rec *stopRecorder, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rec.count() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待兜底停止下发超时：want>=%d got=%d", want, rec.count())
}

// 最后一个观看者断开：宽限期后下发 screen_stop，且只发一次。
func TestCaptureGuard_LastWatcherGoneStops(t *testing.T) {
	s, rec := newCaptureTestServer(30 * time.Millisecond)
	s.noteCaptureOp("t1", "dev-a", "screen_start", true, true, nil)
	s.noteCaptureOp("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`))

	b := hub.NewBrowser("t1", "dev-a", nil)
	s.H.AddBrowser(b)
	s.H.RemoveBrowser(b)
	s.captureBrowserGone("t1", "dev-a")

	waitStops(t, rec, 1)
	time.Sleep(80 * time.Millisecond)
	if rec.count() != 1 {
		t.Fatalf("兜底停止应只下发一次，实际 %d", rec.count())
	}
}

// 仍有其他观看者：不断开误停；最后一个也离开后才停。
func TestCaptureGuard_OtherWatcherKeepsCapture(t *testing.T) {
	s, rec := newCaptureTestServer(30 * time.Millisecond)
	s.noteCaptureOp("t1", "dev-a", "screen_shot_start", true, true, nil)

	b1 := hub.NewBrowser("t1", "dev-a", nil)
	b1.Page = "live"
	b2 := hub.NewBrowser("t1", "dev-a", nil)
	b2.Page = "live"
	s.H.AddBrowser(b1)
	s.H.AddBrowser(b2)
	s.H.RemoveBrowser(b1)
	s.captureBrowserGone("t1", "dev-a")
	time.Sleep(100 * time.Millisecond)
	if rec.count() != 0 {
		t.Fatalf("还有观看者时不应下发停止，实际 %d", rec.count())
	}

	s.H.RemoveBrowser(b2)
	s.captureBrowserGone("t1", "dev-a")
	waitStops(t, rec, 1)
}

// 宽限期内重连（前端 1.5s 自动重连）：取消兜底，不误停正在看的采集。
func TestCaptureGuard_ReconnectWithinGrace(t *testing.T) {
	s, rec := newCaptureTestServer(60 * time.Millisecond)
	s.noteCaptureOp("t1", "dev-a", "screen_virtual_start", true, true, nil)

	b := hub.NewBrowser("t1", "dev-a", nil)
	s.H.AddBrowser(b)
	s.H.RemoveBrowser(b)
	s.captureBrowserGone("t1", "dev-a")

	// 宽限期内新连接连回（captureBrowserBack 与 WS 握手路径一致）。
	b2 := hub.NewBrowser("t1", "dev-a", nil)
	b2.Page = "live"
	s.H.AddBrowser(b2)
	s.captureBrowserBack("dev-a")

	time.Sleep(150 * time.Millisecond)
	if rec.count() != 0 {
		t.Fatalf("宽限期内重连不应下发停止，实际 %d", rec.count())
	}
}

// 正常切页 beacon 已停（记录已清）：WS 随后断开不重复下发。
func TestCaptureGuard_BeaconStopNoDuplicate(t *testing.T) {
	s, rec := newCaptureTestServer(30 * time.Millisecond)
	s.noteCaptureOp("t1", "dev-a", "screen_start", true, true, nil)
	s.noteCaptureOp("t1", "dev-a", "screen_stop", true, true, nil)
	s.captureBrowserGone("t1", "dev-a")
	time.Sleep(100 * time.Millisecond)
	if rec.count() != 0 {
		t.Fatalf("beacon 已停不应重复下发，实际 %d", rec.count())
	}
}

// 停止指令未送达（设备离线）不清记录，观看者离开后兜底仍会下发；
// 下发失败保留记录，下次离开重试。
func TestCaptureGuard_UndeliveredStopAndSendFailureRetry(t *testing.T) {
	s, rec := newCaptureTestServer(30 * time.Millisecond)
	s.noteCaptureOp("t1", "dev-a", "screen_start", true, true, nil)
	s.noteCaptureOp("t1", "dev-a", "screen_stop", false, false, nil) // 未送达

	rec.err = errors.New("device offline")
	s.captureBrowserGone("t1", "dev-a")
	waitStops(t, rec, 1)

	rec.err = nil
	s.captureBrowserGone("t1", "dev-a") // 记录仍在，再次触发重试
	waitStops(t, rec, 2)
}

// audio_start 设备端失败（started=false）不记在采；只有音频时离开也兜底停。
func TestCaptureGuard_AudioOnlyAndFailedStart(t *testing.T) {
	s, rec := newCaptureTestServer(30 * time.Millisecond)
	s.noteCaptureOp("t1", "dev-a", "audio_start", true, true, []byte(`{"started":false}`))
	s.captureBrowserGone("t1", "dev-a")
	time.Sleep(80 * time.Millisecond)
	if rec.count() != 0 {
		t.Fatalf("音频启动失败不应兜底停止，实际 %d", rec.count())
	}

	s.noteCaptureOp("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`))
	s.captureBrowserGone("t1", "dev-a")
	waitStops(t, rec, 1)
}
