package httpserver

import (
	"testing"
	"time"

	"bbcast/server/internal/hub"
)

// 多浏览器共享：一人停止只是离开，还有观看者时拦截不转发；
// 最后一个离开才放行停止。
func TestCaptureShare_LeaveHoldUntilLastViewer(t *testing.T) {
	s, _ := newCaptureTestServer(time.Second)
	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	sh := s.captureJoin("t1", "dev-a", "viewer-b")
	if sh.Mode != "screen" || sh.Viewers != 2 {
		t.Fatalf("接管后应 mode=screen viewers=2，实际 %+v", sh)
	}
	if hold, _ := s.captureLeave("t1", "dev-a", "screen_stop", "viewer-a"); !hold {
		t.Fatal("还有观看者时停止应被拦截")
	}
	if hold, _ := s.captureLeave("t1", "dev-a", "screen_stop", "viewer-b"); hold {
		t.Fatal("最后一个观看者离开应放行停止")
	}
}

// 另一个 live 页开着但尚未登记接管：停止也拦截，防接管竞态误停；
// 无 viewerId 的旧前端保持直接转发。
func TestCaptureShare_LiveBrowserHoldAndLegacy(t *testing.T) {
	s, _ := newCaptureTestServer(time.Second)
	s.noteCaptureOpViewer("t1", "dev-a", "screen_shot_start", true, true, nil, "viewer-a")
	b1 := hub.NewBrowser("t1", "dev-a", nil)
	b1.Page = "live"
	b2 := hub.NewBrowser("t1", "dev-a", nil)
	b2.Page = "live"
	s.H.AddBrowser(b1)
	s.H.AddBrowser(b2)
	if hold, _ := s.captureLeave("t1", "dev-a", "screen_shot_stop", "viewer-a"); !hold {
		t.Fatal("还有 live 页开着时停止应被拦截")
	}
	if hold, _ := s.captureLeave("t1", "dev-a", "screen_shot_stop", ""); hold {
		t.Fatal("无 viewerId 应直接转发（旧行为）")
	}
}

// 音频观看者独立计数；screen_stop 被拦截且音频无观看者时需连带停音频。
func TestCaptureShare_AudioViewers(t *testing.T) {
	s, _ := newCaptureTestServer(time.Second)
	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	s.captureJoin("t1", "dev-a", "viewer-b")
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	hold, stopAudio := s.captureLeave("t1", "dev-a", "screen_stop", "viewer-a")
	if !hold || !stopAudio {
		t.Fatalf("screen_stop 拦截且音频无观看者应连带停音频，实际 hold=%v stopAudio=%v", hold, stopAudio)
	}
	// 音频已停，后续 audio_stop 不再拦截误判。
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-b")
	if hold, _ := s.captureLeave("t1", "dev-a", "audio_stop", "viewer-a"); !hold {
		t.Fatal("还有音频观看者时 audio_stop 应拦截")
	}
	if hold, _ := s.captureLeave("t1", "dev-a", "audio_stop", "viewer-b"); hold {
		t.Fatal("最后一个音频观看者离开应放行")
	}
}
