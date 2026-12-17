package httpserver

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/media"
	"bbcast/server/internal/recording"
)

// 服务端录音与监听共享同一路音频：监听中开录音不重发 audio_start、
// 录音中监听 join 接管、停录音不下发 audio_stop 杀监听、无录音时
// 停录音冲突且不碰监听；内录来源与现有监听冲突明确报错不打断。
func TestServerRecordingSharesAudioWithListener(t *testing.T) {
	s, st, sess := shareTestServer(t)
	dev := startFakeShareDevice(t, s)
	dir := t.TempDir()
	mediaStore, err := media.New(filepath.Join(dir, "media"), filepath.Join(dir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	recMgr, err := recording.New(filepath.Join(dir, "rec"), mediaStore)
	if err != nil {
		t.Fatal(err)
	}
	s.Media = mediaStore
	s.Rec = recMgr

	start := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleRecordingStart(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/start", strings.NewReader(body)), sess)
		return rec
	}
	stop := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleRecordingStop(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/stop", strings.NewReader(`{"mode":"server"}`)), sess)
		return rec
	}

	// A 监听中：开服务端录音复用麦克风，不重发 audio_start。
	s.noteCaptureOpViewer("t1", "d1", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	if rec := start(`{"mode":"server","name":"共享录音"}`); rec.Code != http.StatusOK {
		t.Fatalf("监听中开服务端录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if dev.count("audio_start") != 0 {
		t.Fatalf("复用监听音频不应重发 audio_start，实际 %d", dev.count("audio_start"))
	}
	if sh := captureSnapshot(t, s, "t1", "d1"); !sh.Audio || !sh.ServerRecording || sh.AudioViewers != 1 {
		t.Fatalf("录音应进共享状态，实际 %+v", sh)
	}
	if state := getShareState(t, s, sess); !state.Recording.ServerActive || !state.Audio.Active || state.Audio.Viewers != 1 {
		t.Fatalf("share state 应含服务端录音与音频，实际 recording=%+v audio=%+v", state.Recording, state.Audio)
	}
	// B 录音中监听 join 接管同一路，不重启麦克风。
	if !s.captureAudioJoin("t1", "d1", "viewer-b") {
		t.Fatal("录音中 B 监听 join 应成功")
	}
	if dev.count("audio_start") != 0 {
		t.Fatal("监听 join 不应向设备发 audio_start")
	}
	// 停录音：有监听观看者，不下发 audio_stop，监听状态保留。
	if rec := stop(); rec.Code != http.StatusOK {
		t.Fatalf("停服务端录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if dev.count("audio_stop") != 0 {
		t.Fatalf("停录音不应下发 audio_stop 杀监听，实际 %d", dev.count("audio_stop"))
	}
	if sh := captureSnapshot(t, s, "t1", "d1"); !sh.Audio || sh.ServerRecording || sh.AudioViewers != 2 {
		t.Fatalf("停录音后监听状态应保留，实际 %+v", sh)
	}
	if state := getShareState(t, s, sess); state.Recording.ServerActive || !state.Audio.Active {
		t.Fatalf("停录音后 share state 应 serverActive=false audio 保留，实际 recording=%+v audio=%+v", state.Recording, state.Audio)
	}
	// 无录音时再停：冲突且不碰监听。
	if rec := stop(); rec.Code != http.StatusConflict {
		t.Fatalf("无录音停应 409，实际 %d %s", rec.Code, rec.Body.String())
	}
	if dev.count("audio_stop") != 0 {
		t.Fatal("无录音停不应下发 audio_stop")
	}
	// 监听中切内录录音：明确冲突，不打断监听、不留录音会话。
	if rec := start(`{"mode":"server","source":"internal"}`); rec.Code != http.StatusConflict {
		t.Fatalf("监听中内录录音应 409，实际 %d %s", rec.Code, rec.Body.String())
	}
	if s.Rec.Active("d1") || dev.count("audio_start") != 0 {
		t.Fatal("内录冲突不应启动录音或重发 audio_start")
	}
	s.noteCaptureOpViewer("t1", "d1", "audio_stop", true, true, nil, "viewer-a")

	// 无监听开录音：正常拉起麦克风；录音中加入监听后停录音仍保留监听。
	if rec := start(`{"mode":"server","name":"单独录音"}`); rec.Code != http.StatusOK {
		t.Fatalf("单独开服务端录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if dev.count("audio_start") != 1 {
		t.Fatalf("无监听开录音应发一次 audio_start，实际 %d", dev.count("audio_start"))
	}
	if !s.captureAudioJoin("t1", "d1", "viewer-c") {
		t.Fatal("录音中监听 join 应成功")
	}
	if rec := stop(); rec.Code != http.StatusOK {
		t.Fatalf("停单独录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if dev.count("audio_stop") != 0 {
		t.Fatal("有监听时停录音不应下发 audio_stop")
	}
	if sh := captureSnapshot(t, s, "t1", "d1"); !sh.Audio || sh.ServerRecording || sh.AudioViewers != 1 {
		t.Fatalf("停录音后监听应保留，实际 %+v", sh)
	}
}

// 录音中停监听三入口（WS audio / /api/audio/stop / device/op beacon
// audio_stop）都不向设备转发 audio_stop 打断录音；WS/API start join
// 接管不重发 audio_start，API join 响应带来源。录音停且无监听后
// 才下发一次 audio_stop。
func TestAudioListenerStopDuringServerRecording(t *testing.T) {
	s, st, sess := shareTestServer(t)
	dev := startFakeShareDevice(t, s)
	dir := t.TempDir()
	mediaStore, err := media.New(filepath.Join(dir, "media"), filepath.Join(dir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	recMgr, err := recording.New(filepath.Join(dir, "rec"), mediaStore)
	if err != nil {
		t.Fatal(err)
	}
	s.Media = mediaStore
	s.Rec = recMgr

	rec := httptest.NewRecorder()
	s.handleRecordingStart(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/start",
		strings.NewReader(`{"mode":"server","name":"录音中停监听"}`)), sess)
	if rec.Code != http.StatusOK || dev.count("audio_start") != 1 {
		t.Fatalf("开服务端录音 code=%d body=%s audio_start=%d", rec.Code, rec.Body.String(), dev.count("audio_start"))
	}
	if sh := captureSnapshot(t, s, "t1", "d1"); sh.AudioSource != "mic" || !sh.ServerRecording {
		t.Fatalf("录音广播应带 audioSource=mic，实际 %+v", sh)
	}

	// WS audio start join + stop：不转发 start/stop 到设备。
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleBrowserWS(w, r, sess)
	}))
	defer wsSrv.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waitViewers := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			if sh := captureSnapshot(t, s, "t1", "d1"); sh.AudioViewers == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("等待音频观看者=%d 超时，实际 %+v", want, captureSnapshot(t, s, "t1", "d1"))
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if err := conn.WriteJSON(map[string]any{"type": "audio", "op": "start", "source": "mic", "viewerId": "viewer-b"}); err != nil {
		t.Fatal(err)
	}
	waitViewers(1)
	if dev.count("audio_start") != 1 {
		t.Fatalf("WS join 不应重发 audio_start，实际 %d", dev.count("audio_start"))
	}
	if err := conn.WriteJSON(map[string]any{"type": "audio", "op": "stop", "viewerId": "viewer-b"}); err != nil {
		t.Fatal(err)
	}
	waitViewers(0)
	time.Sleep(50 * time.Millisecond)
	if dev.count("audio_stop") != 0 {
		t.Fatalf("录音中 WS 停监听不应转发 audio_stop，实际 %d", dev.count("audio_stop"))
	}

	// API audio start join 带来源、stop 拦截；device/op beacon 同样拦截。
	rec = httptest.NewRecorder()
	s.handleAudioControl(rec, httptest.NewRequest(http.MethodPost, "/api/audio/start",
		strings.NewReader(`{"source":"mic","viewerId":"viewer-c"}`)), sess, "start")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"shared":true`) ||
		!strings.Contains(rec.Body.String(), `"actualSource":"mic"`) || dev.count("audio_start") != 1 {
		t.Fatalf("API join 应 shared+actualSource 且不重发: code=%d body=%s starts=%d",
			rec.Code, rec.Body.String(), dev.count("audio_start"))
	}
	rec = httptest.NewRecorder()
	s.handleAudioControl(rec, httptest.NewRequest(http.MethodPost, "/api/audio/stop",
		strings.NewReader(`{"viewerId":"viewer-c"}`)), sess, "stop")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"serverRecording":true`) {
		t.Fatalf("录音中 API 停监听 code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.handleDeviceOp(rec, httptest.NewRequest(http.MethodPost, "/api/device/op",
		strings.NewReader(`{"op":"audio_stop","args":{"viewerId":"viewer-c"}}`)), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("录音中 beacon audio_stop code=%d body=%s", rec.Code, rec.Body.String())
	}
	if dev.count("audio_stop") != 0 {
		t.Fatalf("录音中停监听不应转发 audio_stop，实际 %d", dev.count("audio_stop"))
	}
	if sh := captureSnapshot(t, s, "t1", "d1"); !sh.Audio || !sh.ServerRecording || sh.AudioViewers != 0 || sh.AudioSource != "mic" {
		t.Fatalf("停监听后录音状态应保留，实际 %+v", sh)
	}

	// 停录音且无监听：下发一次 audio_stop 真停麦克风。
	rec = httptest.NewRecorder()
	s.handleRecordingStop(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/stop",
		strings.NewReader(`{"mode":"server"}`)), sess)
	if rec.Code != http.StatusOK || dev.count("audio_stop") != 1 {
		t.Fatalf("停录音 code=%d body=%s audio_stop=%d", rec.Code, rec.Body.String(), dev.count("audio_stop"))
	}
}
