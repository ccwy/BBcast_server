package httpserver

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/store"
)

// 音频代次：同轮复用不变，停后重开递增（快速重开另一端凭新代次跟随）。
func TestAudioGenIncrementsOnReopen(t *testing.T) {
	s, _, _ := shareTestServer(t)
	s.noteCaptureOpViewer("t1", "d1", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	g1 := s.captureAudioGen("t1", "d1")
	s.noteServerRecordingStart("t1", "d1", "mic")
	if g := s.captureAudioGen("t1", "d1"); g != g1 || g1 == 0 {
		t.Fatalf("同轮复用 audioGen 应不变: %d -> %d", g1, g)
	}
	if keep, trans := s.finishServerRecording("t1", "d1"); !keep || !trans {
		t.Fatalf("有监听停录音应保留音频且 transitioned: keep=%v trans=%v", keep, trans)
	}
	if g := s.captureAudioGen("t1", "d1"); g != g1 {
		t.Fatalf("录音停保留音频代次应不变: %d -> %d", g1, g)
	}
	s.noteCaptureOpViewer("t1", "d1", "audio_stop", true, true, nil, "")
	s.noteCaptureOpViewer("t1", "d1", "audio_start", true, true, []byte(`{"started":true}`), "viewer-b")
	if g := s.captureAudioGen("t1", "d1"); g <= g1 {
		t.Fatalf("重开 audioGen 应递增: %d -> %d", g1, g)
	}
}

// 2GB 自动停收尾：记终态结果、清 serverRec、无监听停麦克风；
// 迟到手动收尾不重复记结果。
func TestServerRecordingAutoStopTerminal(t *testing.T) {
	s, _, sess := shareTestServer(t)
	dev := startFakeShareDevice(t, s)
	s.noteServerRecordingStart("t1", "d1", "mic")
	s.OnServerRecordingAutoStop("t1", "d1", errors.New("save failed"))
	if dev.count("audio_stop") != 1 {
		t.Fatalf("自动停无监听应下发 audio_stop 一次，实际 %d", dev.count("audio_stop"))
	}
	seq, state, reason := s.recordingResultSnapshot("t1", "d1")
	if seq != 1 || state != "error" || reason != "save failed" {
		t.Fatalf("自动停终态不正确: seq=%d state=%s reason=%s", seq, state, reason)
	}
	s.OnServerRecordingAutoStop("t1", "d1", nil)
	if seq2, _, _ := s.recordingResultSnapshot("t1", "d1"); seq2 != 1 {
		t.Fatalf("迟到收尾不应重复记结果 seq=%d", seq2)
	}
	_ = sess
}

// 安装上传被另一端取消后分片 409 不再落盘续传。
func TestPushChunkAfterCancelConflict(t *testing.T) {
	s, st, sess := shareTestServer(t)
	rec := store.PushRecord{ID: "push-cancel-chunk", TenantID: "t1", DeviceID: "d1", Name: "a.apk", Status: store.PushCanceled, CreatedAt: time.Now()}
	if err := st.CreatePush(rec); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	s.handlePushChunk(rr, httptest.NewRequest(http.MethodPost, "/api/push/push-cancel-chunk/chunk", strings.NewReader("abc")), sess, rec)
	if rr.Code != http.StatusConflict {
		t.Fatalf("取消后分片应 409，实际 %d body=%s", rr.Code, rr.Body.String())
	}
}
