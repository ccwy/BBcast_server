package httpserver

import (
	"encoding/json"
	"testing"
	"time"

	"bbcast/server/internal/hub"
)

func captureSnapshot(t *testing.T, s *Server, tenant, deviceID string) captureShare {
	t.Helper()
	var sh captureShare
	if err := json.Unmarshal(s.captureShareSnapshot(tenant, deviceID), &sh); err != nil {
		t.Fatalf("capture_share 快照解码失败: %v", err)
	}
	return sh
}

// 多浏览器共享：A/B 都在看时任一人点停止都真停——captureLeave 不拦截、
// 清全部观看者，调用方转发后 note 广播 mode 空/audio false 全部同步停。
// 另一个 live 页开着（liveBrowsers>1）也不阻塞停止。
func TestCaptureShare_AnyStopStopsAll(t *testing.T) {
	s, _ := newCaptureTestServer(time.Second)
	b1 := hub.NewBrowser("t1", "dev-a", nil)
	b1.Page = "live"
	b2 := hub.NewBrowser("t1", "dev-a", nil)
	b2.Page = "live"
	s.H.AddBrowser(b1)
	s.H.AddBrowser(b2)

	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	sh := s.captureJoin("t1", "dev-a", "viewer-b")
	if sh.Mode != "screen" || sh.Viewers != 2 || sh.LiveBrowsers != 2 {
		t.Fatalf("接管后应 mode=screen viewers=2 liveBrowsers=2，实际 %+v", sh)
	}
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	if !s.captureAudioJoin("t1", "dev-a", "viewer-b") {
		t.Fatal("音频已在采时 B 应接管加入")
	}

	// A 点停止：不拦截，清全部画面+音频观看者（转发前 mode/audio 仍在，
	// 未送达时记录保留供兜底；送达后 note 清 mode/audio 广播同步停）。
	s.captureLeave("t1", "dev-a", "screen_stop", "viewer-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Viewers != 0 || sh.AudioViewers != 0 {
		t.Fatalf("A 停止后应清全部观看者，实际 %+v", sh)
	}
	s.noteCaptureOpViewer("t1", "dev-a", "screen_stop", true, true, nil, "viewer-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "" || sh.Audio || sh.Viewers != 0 || sh.AudioViewers != 0 {
		t.Fatalf("停止送达后应 mode 空/audio false 同步停，实际 %+v", sh)
	}
}

// 看屏停止只清画面观看者、音频停止只清音频观看者，互不误清；
// 两者都任一浏览器发起即真停，不等其他观看者。
func TestCaptureShare_PartialStopsClearOwnViewers(t *testing.T) {
	s, _ := newCaptureTestServer(time.Second)
	s.noteCaptureOpViewer("t1", "dev-a", "screen_shot_start", true, true, nil, "viewer-a")
	s.captureJoin("t1", "dev-a", "viewer-b")
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	s.captureAudioJoin("t1", "dev-a", "viewer-b")

	s.captureLeave("t1", "dev-a", "screen_shot_stop", "viewer-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Viewers != 0 || sh.AudioViewers != 2 {
		t.Fatalf("看屏停止应只清画面观看者，实际 %+v", sh)
	}
	s.noteCaptureOpViewer("t1", "dev-a", "screen_shot_stop", true, true, nil, "viewer-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "" || !sh.Audio || sh.AudioViewers != 2 {
		t.Fatalf("看屏停止送达后应 mode 空、音频继续，实际 %+v", sh)
	}

	s.captureLeave("t1", "dev-a", "audio_stop", "viewer-b")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.AudioViewers != 0 {
		t.Fatalf("音频停止应清全部音频观看者，实际 %+v", sh)
	}
	s.noteCaptureOpViewer("t1", "dev-a", "audio_stop", true, true, nil, "viewer-b")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Audio {
		t.Fatalf("音频停止送达后 audio 应为 false，实际 %+v", sh)
	}
}

// 观看者租约：join/start 续租延长过期；过期观看者计数前 prune，
// 全过期只让计数归零、不直接停设备（captureBrowserGone 兜底），
// 且过期观看者不阻塞他人停止。
func TestCaptureShare_ViewerLeaseExpiryAndRenew(t *testing.T) {
	s, rec := newCaptureTestServer(time.Second)
	now := time.Now()
	s.capture().now = func() time.Time { return now }

	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	s.captureJoin("t1", "dev-a", "viewer-b")
	now = now.Add(40 * time.Second)
	// B 续租（capture_join），A 未续租将在 45 秒过期。
	if sh := s.captureJoin("t1", "dev-a", "viewer-b"); sh.Viewers != 2 {
		t.Fatalf("续租时 A/B 都未过期 viewers 应为 2，实际 %+v", sh)
	}
	now = now.Add(40 * time.Second) // A 已过期，B 续租后仍有效（85 秒到期）
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "screen" || sh.Viewers != 1 {
		t.Fatalf("过期观看者应被 prune 只剩 B，实际 %+v", sh)
	}
	// A 的 start 再次登记即续租（addViewer）：A 回到观看者集合。
	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Viewers != 2 {
		t.Fatalf("A 重新 start 登记后 viewers 应为 2，实际 %+v", sh)
	}

	// 音频租约同理：audio start join 续租，过期 prune。
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	if !s.captureAudioJoin("t1", "dev-a", "viewer-b") {
		t.Fatal("B 应加入音频观看者")
	}
	now = now.Add(40 * time.Second)
	if !s.captureAudioJoin("t1", "dev-a", "viewer-b") {
		t.Fatal("B 音频续租应成功")
	}
	now = now.Add(40 * time.Second) // A 音频租约过期，B 仍有效
	if sh := captureSnapshot(t, s, "t1", "dev-a"); !sh.Audio || sh.AudioViewers != 1 {
		t.Fatalf("过期音频观看者应被 prune 只剩 B，实际 %+v", sh)
	}
	now = now.Add(viewerLeaseTTL) // 全部观看者过期
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "screen" || !sh.Audio || sh.Viewers != 0 || sh.AudioViewers != 0 {
		t.Fatalf("全过期应计数归零但不直接停采集，实际 %+v", sh)
	}
	if rec.count() != 0 {
		t.Fatal("观看者全过期不应直接下发 screen_stop（由 captureBrowserGone 兜底）")
	}
	// 过期不阻塞停止：任一人停止仍清观看者并放行转发（note 后同步停）。
	s.captureLeave("t1", "dev-a", "screen_stop", "viewer-a")
	s.noteCaptureOpViewer("t1", "dev-a", "screen_stop", true, true, nil, "viewer-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "" || sh.Audio {
		t.Fatalf("过期后停止应真停，实际 %+v", sh)
	}
}
