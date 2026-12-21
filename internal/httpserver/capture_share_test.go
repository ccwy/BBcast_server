package httpserver

import (
	"encoding/json"
	"strings"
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

// 观看者租约：join/start 续租延长过期；过期观看者计数前 prune
// 只清本人，快照本身不下发停止（全过期由租约定时器停，见
// TestCaptureShare_LeaseTimerPrunesGhost），过期不阻塞他人停止。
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
		t.Fatalf("全过期快照应计数归零（定时器负责停），实际 %+v", sh)
	}
	if rec.count() != 0 {
		t.Fatal("快照 prune 不应直接下发 screen_stop")
	}
	// 过期不阻塞停止：任一人停止仍清观看者并放行转发（note 后同步停）。
	s.captureLeave("t1", "dev-a", "screen_stop", "viewer-a")
	s.noteCaptureOpViewer("t1", "dev-a", "screen_stop", true, true, nil, "viewer-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "" || sh.Audio {
		t.Fatalf("过期后停止应真停，实际 %+v", sh)
	}
}

// join 查设备在线：设备离线时 mode/audio 是残留，captureJoin 清理后返回
// 空快照、captureAudioJoin 返回 false（不恒成功）；服务端录音标记保留
// （会话仍在服务端），录音收尾后才清。
func TestCaptureShare_JoinOfflineClearsResidual(t *testing.T) {
	s, _ := newCaptureTestServer(time.Second)
	online := true
	s.capture().online = func(string) bool { return online }

	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	s.noteServerRecordingStart("t1", "dev-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "screen" || !sh.Audio || !sh.ServerRecording {
		t.Fatalf("在线时应 mode/audio/serverRecording 齐全，实际 %+v", sh)
	}

	online = false
	sh := s.captureJoin("t1", "dev-a", "viewer-b")
	if sh.Mode != "" || sh.Audio || sh.Viewers != 0 || sh.AudioViewers != 0 {
		t.Fatalf("离线 join 应清残留 mode/audio/观看者，实际 %+v", sh)
	}
	if !sh.ServerRecording {
		t.Fatalf("离线清残留应保留服务端录音标记，实际 %+v", sh)
	}
	if s.captureAudioJoin("t1", "dev-a", "viewer-b") {
		t.Fatal("离线时音频 join 不应恒成功")
	}
	if keep, _ := s.finishServerRecording("t1", "dev-a"); keep {
		t.Fatal("无监听观看者时录音收尾不应保留 audio")
	}
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.ServerRecording || sh.Audio || sh.Mode != "" {
		t.Fatalf("录音收尾后共享状态应全清，实际 %+v", sh)
	}
}

// 服务端录音进共享状态：录音中监听 join 接管不重启、录音停保留监听
// audio 状态；无监听时录音停清 audio；监听停止在录音中只清观看者。
func TestCaptureShare_ServerRecordingSharedAudio(t *testing.T) {
	s, _ := newCaptureTestServer(time.Second)

	// 监听先开，录音加入同一路音频：观看者保留，广播带 serverRecording。
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	s.noteServerRecordingStart("t1", "dev-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); !sh.Audio || !sh.ServerRecording || sh.AudioViewers != 1 {
		t.Fatalf("录音开始应 audio/serverRecording=true 且保留监听者，实际 %+v", sh)
	}
	// 录音中另一浏览器新点监听 manual join 成功接管（不重发
	// audio_start 由调用方保证）；join-only 非成员不得加入/复活。
	if s.captureAudioJoin("t1", "dev-a", "viewer-b") {
		t.Fatal("录音中 join-only 非成员不应加入")
	}
	if !s.captureAudioJoinManual("t1", "dev-a", "viewer-b") {
		t.Fatal("录音中监听 join 应接管成功")
	}
	// 录音停：仍有监听观看者，audio 保留、只清录音标记。
	if keep, _ := s.finishServerRecording("t1", "dev-a"); !keep {
		t.Fatal("有监听观看者时录音停应保留 audio")
	}
	if sh := captureSnapshot(t, s, "t1", "dev-a"); !sh.Audio || sh.ServerRecording || sh.AudioViewers != 2 {
		t.Fatalf("录音停不应杀监听状态，实际 %+v", sh)
	}
	s.noteCaptureOpViewer("t1", "dev-a", "audio_stop", true, true, nil, "viewer-a")

	// 录音单独开、无监听：停录音清 audio。
	s.noteServerRecordingStart("t1", "dev-a")
	if keep, _ := s.finishServerRecording("t1", "dev-a"); keep {
		t.Fatal("无监听观看者时录音停不应保留 audio")
	}
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Audio || sh.ServerRecording {
		t.Fatalf("无监听录音停后 audio/serverRecording 应为 false，实际 %+v", sh)
	}

	// 录音中停监听：只清观看者，audio/serverRec 保留，调用方据此不转发。
	s.noteServerRecordingStart("t1", "dev-a")
	if !s.captureAudioJoinManual("t1", "dev-a", "viewer-a") {
		t.Fatal("录音中监听 manual join 应成功")
	}
	// 已登记观看者 join-only 续租成功。
	if !s.captureAudioJoin("t1", "dev-a", "viewer-a") {
		t.Fatal("录音中已登记观看者续租应成功")
	}
	if !s.noteAudioListenerStop("t1", "dev-a", "viewer-a") {
		t.Fatal("录音中停监听应返回 true 拦截 audio_stop 转发")
	}
	if sh := captureSnapshot(t, s, "t1", "dev-a"); !sh.Audio || !sh.ServerRecording || sh.AudioViewers != 0 {
		t.Fatalf("停监听不应打断录音状态，实际 %+v", sh)
	}
	// screen_stop 连带停音频但保留录音标记。
	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	s.noteCaptureOpViewer("t1", "dev-a", "screen_stop", true, true, nil, "viewer-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "" || sh.Audio || !sh.ServerRecording {
		t.Fatalf("screen_stop 应清 mode/audio 保留录音标记，实际 %+v", sh)
	}
	s.finishServerRecording("t1", "dev-a")
	if s.noteAudioListenerStop("t1", "dev-a", "viewer-a") {
		t.Fatal("无录音时停监听应返回 false 走原真停转发")
	}
}

// 租约定时器：每浏览器独立租期，A 到期只清本人、B 继续直播/监听
// 不受影响；全部到期才分路停画面+音频。服务端录音占用时监听全
// 过期不误停麦克风。
func TestCaptureShare_LeaseTimerPrunesGhost(t *testing.T) {
	s, rec := newCaptureTestServer(time.Second)
	g := s.capture()
	g.leaseTTL = 60 * time.Millisecond

	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	s.captureJoin("t1", "dev-a", "viewer-b")
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	s.captureAudioJoin("t1", "dev-a", "viewer-b")
	// B 续租，A 不续：A 到期只清 A。
	time.Sleep(30 * time.Millisecond)
	s.captureJoin("t1", "dev-a", "viewer-b")
	s.captureAudioJoin("t1", "dev-a", "viewer-b")
	deadline := time.Now().Add(2 * time.Second)
	for {
		sh := captureSnapshot(t, s, "t1", "dev-a")
		if sh.Viewers == 1 && sh.AudioViewers == 1 {
			if sh.Mode != "screen" || !sh.Audio {
				t.Fatalf("A 到期不应影响 B 直播/监听: %+v", sh)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 A 租约到期只清本人超时: %+v", sh)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if rec.opCount("screen_virtual_stop") != 0 || rec.opCount("audio_stop") != 0 {
		t.Fatalf("仍有观看者不应下发停止 ops=%v", rec.ops)
	}
	// B 也到期：全部过期分路停画面+音频+扬声器。
	deadline = time.Now().Add(2 * time.Second)
	for {
		sh := captureSnapshot(t, s, "t1", "dev-a")
		if sh.Mode == "" && !sh.Audio && rec.opCount("screen_virtual_stop") == 1 && rec.opCount("audio_stop") == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待全过期停采集超时: %+v ops=%v", sh, rec.ops)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 服务端录音占用：监听观看者全过期不误停麦克风，录音继续。
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	s.noteServerRecordingStart("t1", "dev-a", "mic")
	time.Sleep(150 * time.Millisecond)
	if sh := captureSnapshot(t, s, "t1", "dev-a"); !sh.Audio || !sh.ServerRecording || sh.AudioViewers != 0 {
		t.Fatalf("录音中监听全过期应保留音频: %+v", sh)
	}
	if rec.opCount("audio_stop") != 1 {
		t.Fatalf("录音中不应再下发 audio_stop ops=%v", rec.ops)
	}
	s.finishServerRecording("t1", "dev-a")
}

// 对讲参与者独立租期：A 到期只清本人 B 继续，全到期整场结束停
// 扬声器+麦克风；仍有监听观看者时只停扬声器保留麦克风。
func TestTalkLeaseTimerExpiry(t *testing.T) {
	s, rec := newCaptureTestServer(time.Second)
	st := s.share()
	st.talkLeaseTTLValue = 60 * time.Millisecond
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	s.captureAudioJoin("t1", "dev-a", "viewer-b")
	s.talkSet("t1", "dev-a", "viewer-a", talkReq{On: true})
	res := s.talkSet("t1", "dev-a", "viewer-b", talkReq{On: true})
	time.Sleep(30 * time.Millisecond)
	// B 续租，A 到期只清 A。
	s.talkSet("t1", "dev-a", "viewer-b", talkReq{On: true, JoinOnly: true, Gen: res.Gen})
	deadline := time.Now().Add(2 * time.Second)
	for {
		active, _, participants := s.talkSnapshot("t1", "dev-a")
		if active && participants == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 A 对讲租约到期只清本人超时 active=%v participants=%d", active, participants)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if rec.opCount("audio_play_stop") != 0 || rec.opCount("audio_stop") != 0 {
		t.Fatalf("仍有参与者不应停设备 ops=%v", rec.ops)
	}
	// B 也到期：整场结束停扬声器+麦克风（音频观看者同为参与者）。
	deadline = time.Now().Add(2 * time.Second)
	for {
		active, _, _ := s.talkSnapshot("t1", "dev-a")
		sh := captureSnapshot(t, s, "t1", "dev-a")
		if !active && !sh.Audio && rec.opCount("audio_play_stop") == 1 && rec.opCount("audio_stop") == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待对讲全过期收尾超时 active=%v sh=%+v ops=%v", active, sh, rec.ops)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// capture_share 广播带 audioSource：设备 actualSource 优先记录，
// WS 请求 source 兜底，录音复用监听不覆盖、停监听保留、真停清空。
func TestCaptureShare_AudioSourceBroadcast(t *testing.T) {
	s, _ := newCaptureTestServer(time.Second)

	s.noteCaptureOpViewerSource("t1", "dev-a", "audio_start", true, true,
		[]byte(`{"started":true,"actualSource":"shell-output-mute"}`), "viewer-a", "shell-mute")
	if raw := string(s.captureShareSnapshot("t1", "dev-a")); !strings.Contains(raw, `"audioSource":"shell-output-mute"`) {
		t.Fatalf("广播应带 actualSource，实际 %s", raw)
	}
	if got := s.captureAudioSource("t1", "dev-a"); got != "shell-output-mute" {
		t.Fatalf("captureAudioSource 应为 shell-output-mute，实际 %q", got)
	}
	// 录音复用监听音频：请求 source=mic 不覆盖已有 actualSource；
	// 停监听保留来源，录音收尾无监听清 audio 与来源。
	s.noteServerRecordingStart("t1", "dev-a", "mic")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.AudioSource != "shell-output-mute" || !sh.ServerRecording {
		t.Fatalf("录音复用不应覆盖来源，实际 %+v", sh)
	}
	if !s.noteAudioListenerStop("t1", "dev-a", "viewer-a") {
		t.Fatal("录音中停监听应拦截转发")
	}
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.AudioSource != "shell-output-mute" || !sh.Audio {
		t.Fatalf("停监听应保留音频与来源，实际 %+v", sh)
	}
	if keep, _ := s.finishServerRecording("t1", "dev-a"); keep {
		t.Fatal("无监听观看者录音收尾不应保留 audio")
	}
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Audio || sh.AudioSource != "" {
		t.Fatalf("录音收尾清 audio 后来源应清空，实际 %+v", sh)
	}

	// WS 火发无响应：记录请求 source；audio_stop 真停清空。
	s.noteCaptureOpViewerSource("t1", "dev-a", "audio_start", true, true, nil, "viewer-a", "internal")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.AudioSource != "internal" {
		t.Fatalf("请求 source 应进广播，实际 %+v", sh)
	}
	s.noteCaptureOpViewer("t1", "dev-a", "audio_stop", true, true, nil, "viewer-a")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Audio || sh.AudioSource != "" {
		t.Fatalf("audio_stop 后来源应清空，实际 %+v", sh)
	}
	// 录音单独拉起：记录录音 source。
	s.noteServerRecordingStart("t1", "dev-a", "mic")
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.AudioSource != "mic" || !sh.ServerRecording {
		t.Fatalf("录音单独拉起应记录来源 mic，实际 %+v", sh)
	}
	s.finishServerRecording("t1", "dev-a")
}

// B 切入实时画面第一帧不到：切 WS 不能只靠 A 前端发 video_route
// （A 冻结/ctl 丢失时帧只进 A 的 DataChannel）。多人+采集在跑时
// 服务端广播前权威下发 route=ws；节流期内续租不重发，超过节流
// 周期重申（防 A 的 RTC 随后就绪把路由切回 RTC、首个 IDR 被吞后
// 无人纠正，B 永久 0fps）；回单人清位，再多人重新下发；单人/看屏
// 不下发。
func TestCaptureShare_SharedWsRouteServerForced(t *testing.T) {
	s, _ := newCaptureTestServer(time.Second)
	sent := 0
	s.capture().sendSharedWsRoute = func(string) error { sent++; return nil }
	b1 := hub.NewBrowser("t1", "dev-a", nil)
	b1.Page = "live"
	s.H.AddBrowser(b1)

	// 单人开启：不下发，A 可走 RTC。
	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	if sent != 0 {
		t.Fatalf("单人不应下发共享 WS 路由，实际 %d", sent)
	}
	// B 切入（第二个 live 页）+ 接管续租：节流期内只下发一次。
	b2 := hub.NewBrowser("t1", "dev-a", nil)
	b2.Page = "live"
	s.H.AddBrowser(b2)
	s.captureJoin("t1", "dev-a", "viewer-b")
	s.captureJoin("t1", "dev-a", "viewer-b")
	if sent != 1 {
		t.Fatalf("多人应下发一次共享 WS 路由，实际 %d", sent)
	}
	// 超过节流周期后续租重申路由+催帧：首发被 A 端 RTC 就绪覆盖/
	// IDR 被吞时靠周期重申恢复，不永久卡 0fps。
	base := s.capture().nowTime()
	s.capture().now = func() time.Time { return base.Add(sharedWsRouteReassert + time.Second) }
	s.captureJoin("t1", "dev-a", "viewer-b")
	if sent != 2 {
		t.Fatalf("超过节流周期应重申共享 WS 路由，实际 %d", sent)
	}
	s.capture().now = time.Now
	// B 离开回单人清位；再切入重新下发。
	s.H.RemoveBrowser(b2)
	s.broadcastCaptureShare("t1", "dev-a")
	s.H.AddBrowser(b2)
	s.captureJoin("t1", "dev-a", "viewer-b")
	if sent != 3 {
		t.Fatalf("回单人后再多人应重新下发，实际 %d", sent)
	}
	// 停采集清位：再开启多人重新下发。
	s.noteCaptureOpViewer("t1", "dev-a", "screen_stop", true, true, nil, "viewer-a")
	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	if sent != 4 {
		t.Fatalf("停后重开多人应重新下发，实际 %d", sent)
	}
}

// 播放释放：A/B 都在看时 A 离开只清本人不停止；最后一个观看者离开
// 立即停画面+音频，切回不再还在播放。录音页开着时只停画面保音频。
func TestCaptureShare_ViewerLeaveLastStops(t *testing.T) {
	s, rec := newCaptureTestServer(time.Second)
	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	s.captureJoin("t1", "dev-a", "viewer-b")
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	s.captureAudioJoin("t1", "dev-a", "viewer-b")

	s.captureViewerLeave("t1", "dev-a", "viewer-a")
	if len(rec.ops) != 0 {
		t.Fatalf("仍有观看者离开不应停止，实际 ops=%v", rec.ops)
	}
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "screen" || sh.Viewers != 1 {
		t.Fatalf("A 离开后应剩 B 观看，实际 %+v", sh)
	}
	s.captureViewerLeave("t1", "dev-a", "viewer-b")
	if rec.opCount("screen_virtual_stop") != 1 || rec.opCount("audio_stop") != 1 {
		t.Fatalf("最后观看者离开应停画面+音频，实际 ops=%v", rec.ops)
	}
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "" || sh.Audio {
		t.Fatalf("全部离开后采集应结束，实际 %+v", sh)
	}

	// 录音页开着（监听占用）：离开实时画面只停画面，音频保留。
	rec.ops = nil
	rp := hub.NewBrowser("t1", "dev-a", nil)
	rp.Page = "recordings"
	s.H.AddBrowser(rp)
	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	s.noteCaptureOpViewer("t1", "dev-a", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	s.captureViewerLeave("t1", "dev-a", "viewer-a")
	if rec.opCount("screen_virtual_stop") != 1 || rec.opCount("audio_stop") != 0 {
		t.Fatalf("录音页占用时应只停画面，实际 ops=%v", rec.ops)
	}
	if sh := captureSnapshot(t, s, "t1", "dev-a"); sh.Mode != "" || !sh.Audio {
		t.Fatalf("只停画面后音频应保留，实际 %+v", sh)
	}
}

// 全部切到其它页面：其它页 WS 仍绑定设备也不能算观看者，live 页
// 全离开宽限后兜底停止（此前按全部页面计数永不停止）。
func TestCaptureGuard_GoneIgnoresOtherPages(t *testing.T) {
	s, rec := newCaptureTestServer(30 * time.Millisecond)
	s.noteCaptureOpViewer("t1", "dev-a", "screen_start", true, true, nil, "viewer-a")
	other := hub.NewBrowser("t1", "dev-a", nil)
	other.Page = "camera"
	s.H.AddBrowser(other)
	s.captureBrowserGone("t1", "dev-a")
	waitStops(t, rec, 1)
}
