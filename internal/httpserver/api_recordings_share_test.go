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
	// B 录音中新点监听 manual join 接管同一路，不重启麦克风。
	if !s.captureAudioJoinManual("t1", "d1", "viewer-b") {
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
	if !s.captureAudioJoinManual("t1", "d1", "viewer-c") {
		t.Fatal("录音中监听 manual join 应成功")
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

// 开停以最新指令为准：任一端停后 join-only 接管/续租不得复活已停
// 音频（started=false、不转发 audio_start），用户新点开启可正常拉起；
// 录音中停监听后迟到续租同样不复活，新点监听 manual join 可加入。
func TestAudioJoinOnlyDoesNotReviveStopped(t *testing.T) {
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
	audio := func(op, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleAudioControl(rec, httptest.NewRequest(http.MethodPost, "/api/audio/"+op, strings.NewReader(body)), sess, op)
		return rec
	}

	if rec := audio("start", `{"source":"mic","aac":true,"purpose":"listen","viewerId":"viewer-a"}`); rec.Code != http.StatusOK || dev.count("audio_start") != 1 {
		t.Fatalf("新点监听应拉起: code=%d body=%s starts=%d", rec.Code, rec.Body.String(), dev.count("audio_start"))
	}
	if rec := audio("stop", `{"viewerId":"viewer-a"}`); rec.Code != http.StatusOK || dev.count("audio_stop") != 1 {
		t.Fatalf("停监听应真停: code=%d body=%s stops=%d", rec.Code, rec.Body.String(), dev.count("audio_stop"))
	}
	// B 迟到的接管/续租 join-only：回 started=false，不复活。
	rec := audio("start", `{"source":"mic","aac":true,"purpose":"listen","joinOnly":true,"viewerId":"viewer-b"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"started":false`) || dev.count("audio_start") != 1 {
		t.Fatalf("join-only 不得复活已停音频: code=%d body=%s starts=%d", rec.Code, rec.Body.String(), dev.count("audio_start"))
	}
	// B 新点开启是最新指令，可正常拉起。
	if rec := audio("start", `{"source":"mic","aac":true,"purpose":"listen","viewerId":"viewer-b"}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"started":true`) || dev.count("audio_start") != 2 {
		t.Fatalf("新点开启应拉起: code=%d body=%s starts=%d", rec.Code, rec.Body.String(), dev.count("audio_start"))
	}
	audio("stop", `{"viewerId":"viewer-b"}`)

	// 录音中停监听后迟到续租不复活，新点监听可加入同一路。
	rec = httptest.NewRecorder()
	s.handleRecordingStart(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/start",
		strings.NewReader(`{"mode":"server","name":"join-only"}`)), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("开服务端录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
	starts := dev.count("audio_start")
	if rec := audio("start", `{"source":"mic","aac":true,"purpose":"listen","viewerId":"viewer-a"}`); !strings.Contains(rec.Body.String(), `"shared":true`) {
		t.Fatalf("录音中新点监听应 manual join: %s", rec.Body.String())
	}
	audio("stop", `{"viewerId":"viewer-a"}`) // 录音中停监听，只清观看者
	if sh := captureSnapshot(t, s, "t1", "d1"); !sh.ServerRecording || sh.AudioViewers != 0 {
		t.Fatalf("停监听后应录音继续、观看者归零: %+v", sh)
	}
	rec = audio("start", `{"source":"mic","aac":true,"purpose":"listen","joinOnly":true,"viewerId":"viewer-a"}`)
	if !strings.Contains(rec.Body.String(), `"started":false`) || dev.count("audio_start") != starts {
		t.Fatalf("录音中迟到续租不得复活监听: body=%s starts=%d want %d", rec.Body.String(), dev.count("audio_start"), starts)
	}
	if rec := audio("start", `{"source":"mic","aac":true,"purpose":"listen","viewerId":"viewer-a"}`); !strings.Contains(rec.Body.String(), `"shared":true`) {
		t.Fatalf("录音中新点监听应可加入: %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.handleRecordingStop(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/stop",
		strings.NewReader(`{"mode":"server"}`)), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("停服务端录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// 监听 AAC 时开服务端录音必须切 PCM：录音器跳过 AAC 帧，复用 AAC
// 会录出空文件。切 PCM 重启同一路，监听观看者保留，停录音不杀监听。
func TestServerRecordingSwitchesAacListenToPcm(t *testing.T) {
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

	s.noteCaptureOpViewerSource("t1", "d1", "audio_start", true, true,
		[]byte(`{"started":true,"actualSource":"mic"}`), "viewer-a", "mic", true)
	rec := httptest.NewRecorder()
	s.handleRecordingStart(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/start",
		strings.NewReader(`{"mode":"server","name":"AAC切PCM"}`)), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("AAC 监听中开服务端录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if dev.count("audio_start") != 1 {
		t.Fatalf("AAC 复用必须切 PCM 重发一次 audio_start，实际 %d", dev.count("audio_start"))
	}
	ops, args := dev.frames()
	for i, op := range ops {
		if op == "audio_start" && args[i]["aac"] == true {
			t.Fatalf("切 PCM 的 audio_start 不得带 aac=true: %v", args[i])
		}
	}
	if sh := captureSnapshot(t, s, "t1", "d1"); !sh.Audio || !sh.ServerRecording || sh.AudioViewers != 1 {
		t.Fatalf("切 PCM 后监听与录音应共存: %+v", sh)
	}
	if _, _, aac := s.captureAudioActive("t1", "d1"); aac {
		t.Fatal("录音中音频编码应已切 PCM")
	}
	rec = httptest.NewRecorder()
	s.handleRecordingStop(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/stop",
		strings.NewReader(`{"mode":"server"}`)), sess)
	if rec.Code != http.StatusOK || dev.count("audio_stop") != 0 {
		t.Fatalf("停录音应保留监听: code=%d body=%s stops=%d", rec.Code, rec.Body.String(), dev.count("audio_stop"))
	}
}

// 麦克风服务端仲裁：screen_stop/设备录音/双开服务端录音/对讲互斥
// 不得打断现有占用或录出空文件，后到者明确 409 且不转发指令。
func TestMicArbitrationConflicts(t *testing.T) {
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
	recStart := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleRecordingStart(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/start", strings.NewReader(body)), sess)
		return rec
	}
	recStop := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleRecordingStop(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/stop", strings.NewReader(body)), sess)
		return rec
	}
	audioStart := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleAudioControl(rec, httptest.NewRequest(http.MethodPost, "/api/audio/start", strings.NewReader(body)), sess, "start")
		return rec
	}

	// 监听中开设备录音：409 不转发 rec_start（设备端会停推流打断监听）。
	s.noteCaptureOpViewerSource("t1", "d1", "audio_start", true, true,
		[]byte(`{"started":true,"actualSource":"mic"}`), "viewer-a", "mic", true)
	if rec := recStart(`{"mode":"device"}`); rec.Code != http.StatusConflict || dev.count("rec_start") != 0 {
		t.Fatalf("监听中设备录音应 409 不转发: code=%d rec_starts=%d", rec.Code, dev.count("rec_start"))
	}
	s.noteCaptureOpViewer("t1", "d1", "audio_stop", true, true, nil, "viewer-a")

	// 对讲占用中开设备/服务端录音：409。
	if res := s.talkSet("t1", "d1", "viewer-a", talkReq{On: true}); !res.Active {
		t.Fatal("对讲占用应成功")
	}
	if rec := recStart(`{"mode":"device"}`); rec.Code != http.StatusConflict {
		t.Fatalf("对讲中设备录音应 409: %d %s", rec.Code, rec.Body.String())
	}
	if rec := recStart(`{"mode":"server"}`); rec.Code != http.StatusConflict {
		t.Fatalf("对讲中服务端录音应 409: %d %s", rec.Code, rec.Body.String())
	}
	s.talkSet("t1", "d1", "viewer-a", talkReq{})

	// 设备录音中：双开设备录音/服务端录音/麦克风监听/对讲全 409 不转发。
	if rec := recStart(`{"mode":"device"}`); rec.Code != http.StatusOK || dev.count("rec_start") != 1 {
		t.Fatalf("开设备录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := recStart(`{"mode":"device"}`); rec.Code != http.StatusConflict || dev.count("rec_start") != 1 {
		t.Fatalf("双开设备录音应 409 不转发: code=%d rec_starts=%d", rec.Code, dev.count("rec_start"))
	}
	if rec := recStart(`{"mode":"server"}`); rec.Code != http.StatusConflict {
		t.Fatalf("设备录音中服务端录音应 409: %d %s", rec.Code, rec.Body.String())
	}
	if rec := audioStart(`{"source":"mic","aac":true,"purpose":"listen","viewerId":"viewer-b"}`); rec.Code != http.StatusConflict {
		t.Fatalf("设备录音中监听应 409: %d %s", rec.Code, rec.Body.String())
	}
	if rec := audioStart(`{"source":"mic","aac":true,"purpose":"talk","viewerId":"viewer-b"}`); rec.Code != http.StatusConflict {
		t.Fatalf("设备录音中对讲应 409: %d %s", rec.Code, rec.Body.String())
	}
	if rec := recStop(`{"mode":"device"}`); rec.Code != http.StatusOK {
		t.Fatalf("停设备录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 已停后另一端迟到的停止以服务端状态为准：409 不再转发 rec_stop。
	if rec := recStop(`{"mode":"device"}`); rec.Code != http.StatusConflict || dev.count("rec_stop") != 1 {
		t.Fatalf("已停后迟到停设备录音应 409 不转发: code=%d rec_stops=%d", rec.Code, dev.count("rec_stop"))
	}

	// 服务端录音中：双开/设备录音/对讲 409；screen_stop 只停画面。
	s.noteCaptureOpViewer("t1", "d1", "screen_start", true, true, nil, "viewer-a")
	if rec := recStart(`{"mode":"server","name":"仲裁"}`); rec.Code != http.StatusOK {
		t.Fatalf("开服务端录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
	starts := dev.count("audio_start")
	if rec := recStart(`{"mode":"server"}`); rec.Code != http.StatusConflict || dev.count("audio_start") != starts || dev.count("audio_stop") != 0 {
		t.Fatalf("双开服务端录音应 409 且不碰麦克风: code=%d starts=%d stops=%d", rec.Code, dev.count("audio_start"), dev.count("audio_stop"))
	}
	if rec := recStart(`{"mode":"device"}`); rec.Code != http.StatusConflict || dev.count("rec_start") != 1 {
		t.Fatalf("服务端录音中设备录音应 409 不转发: code=%d rec_starts=%d", rec.Code, dev.count("rec_start"))
	}
	if rec := audioStart(`{"source":"mic","aac":true,"purpose":"talk","viewerId":"viewer-b"}`); rec.Code != http.StatusConflict {
		t.Fatalf("服务端录音中对讲应 409: %d %s", rec.Code, rec.Body.String())
	}
	rec := httptest.NewRecorder()
	s.handleDeviceOp(rec, httptest.NewRequest(http.MethodPost, "/api/device/op",
		strings.NewReader(`{"op":"screen_stop","args":{"viewerId":"viewer-a"}}`)), sess)
	if rec.Code != http.StatusOK || dev.count("screen_stop") != 0 ||
		dev.count("screen_virtual_stop") != 1 || dev.count("screen_shot_stop") != 1 {
		t.Fatalf("录音中 screen_stop 应转只停画面: code=%d body=%s screen_stop=%d virtual=%d shot=%d",
			rec.Code, rec.Body.String(), dev.count("screen_stop"), dev.count("screen_virtual_stop"), dev.count("screen_shot_stop"))
	}
	if sh := captureSnapshot(t, s, "t1", "d1"); sh.Mode != "" || !sh.Audio || !sh.ServerRecording {
		t.Fatalf("停画面后录音音频应保留: %+v", sh)
	}
	if rec := recStop(`{"mode":"server"}`); rec.Code != http.StatusOK {
		t.Fatalf("停服务端录音 code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// 录音页消息通知两端同步：监听/对讲/设备录音/服务端录音启停的
// 消息都记序号进 share/state，另一浏览器按序号递增显示同一条，
// 不只同步按钮状态；停止清消息、已保存同样走序号。
func TestRecordingPageMessageSyncSeq(t *testing.T) {
	s, st, sess := shareTestServer(t)
	_ = startFakeShareDevice(t, s)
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
	msg := func() (uint64, string) {
		st := getShareState(t, s, sess)
		return st.Recording.ResultSeq, st.Recording.ResultState
	}
	var last uint64
	want := func(kind string) {
		t.Helper()
		seq, got := msg()
		if got != kind || seq <= last {
			t.Fatalf("共享消息应为 %s 且序号递增，实际 seq=%d kind=%s last=%d", kind, seq, got, last)
		}
		last = seq
	}
	audio := func(op, body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		s.handleAudioControl(rec, httptest.NewRequest(http.MethodPost, "/api/audio/"+op, strings.NewReader(body)), sess, op)
		if rec.Code != http.StatusOK {
			t.Fatalf("audio %s code=%d body=%s", op, rec.Code, rec.Body.String())
		}
	}
	recOp := func(action, body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		if action == "start" {
			s.handleRecordingStart(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/start", strings.NewReader(body)), sess)
		} else {
			s.handleRecordingStop(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/stop", strings.NewReader(body)), sess)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("recording %s code=%d body=%s", action, rec.Code, rec.Body.String())
		}
	}

	audio("start", `{"source":"mic","aac":true,"purpose":"listen","viewerId":"viewer-a"}`)
	want("listen_hint")
	audio("stop", `{"viewerId":"viewer-a"}`)
	want("stopped")

	recOp("start", `{"mode":"server","name":"消息同步"}`)
	want("server_hint")
	recOp("stop", `{"mode":"server"}`)
	want("done")

	recOp("start", `{"mode":"device"}`)
	want("device_hint")
	recOp("stop", `{"mode":"device"}`)
	want("done")
}
