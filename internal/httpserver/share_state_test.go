package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/media"
	"bbcast/server/internal/recording"
	"bbcast/server/internal/store"
)

func shareTestServer(t *testing.T) (*Server, *store.Store, *auth.Session) {
	t.Helper()
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.CreateDevice(store.Device{ID: "d1", TenantID: "t1", Name: "客厅", PubKeyB64: "pk1"}); err != nil {
		t.Fatal(err)
	}
	s := &Server{St: st, H: hub.New(), Auth: auth.NewManager(time.Hour)}
	return s, st, &auth.Session{TenantID: "t1", UserID: "u1", Role: "owner"}
}

// resetRelayGlobals 传输任务是包级全局表，测试前后清空防互相污染。
func resetRelayGlobals(t *testing.T) {
	t.Helper()
	clear := func() {
		relayProgressMu.Lock()
		relayFetchJobs = map[string]*relayFetchJob{}
		relayProgressByUpload = map[string]*relayUploadProgress{}
		relayProgressByArt = map[string]string{}
		relayProgressMu.Unlock()
		mediaChunkMu.Lock()
		mediaChunks = map[string]*mediaUpload{}
		mediaChunkMu.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

type shareStateResponse struct {
	DeviceID string `json:"deviceId"`
	Camera   struct {
		Preview   bool   `json:"preview"`
		Recording bool   `json:"recording"`
		Facing    string `json:"facing"`
		Viewers   int    `json:"viewers"`
	} `json:"camera"`
	Audio struct {
		Active  bool `json:"active"`
		Viewers int  `json:"viewers"`
	} `json:"audio"`
	Talk struct {
		Active bool `json:"active"`
	} `json:"talk"`
	Recording struct {
		ServerActive   bool   `json:"serverActive"`
		ServerReceived int64  `json:"serverReceived"`
		DeviceActive   bool   `json:"deviceActive"`
		DeviceName     string `json:"deviceName"`
	} `json:"recording"`
	ClientDownloads []shareClientDownloadView `json:"clientDownloads"`
	Transfers       []shareTransferView       `json:"transfers"`
}

func getShareState(t *testing.T, s *Server, sess *auth.Session) shareStateResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleShareState(rec, httptest.NewRequest(http.MethodGet, "/api/share/state", nil), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("share state code=%d body=%s", rec.Code, rec.Body.String())
	}
	var envelope struct {
		OK   bool               `json:"ok"`
		Data shareStateResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || !envelope.OK {
		t.Fatalf("share state decode err=%v body=%s", err, rec.Body.String())
	}
	out := envelope.Data
	if out.ClientDownloads == nil || out.Transfers == nil {
		t.Fatalf("数组应为 [] 不为 null: %s", rec.Body.String())
	}
	return out
}

// 对讲互斥：他人占用 409、续租成功、非占用者释放不踢租约、过期后可接管。
func TestShareTalkMutexLease(t *testing.T) {
	s, _, sess := shareTestServer(t)
	now := time.Now()
	s.share().now = func() time.Time { return now }

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleShareTalk(rec, httptest.NewRequest(http.MethodPost, "/api/share/talk", strings.NewReader(body)), sess)
		return rec
	}
	if rec := post(`{"viewerId":"viewer-a","on":true}`); rec.Code != http.StatusOK {
		t.Fatalf("首次占用应成功: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"viewerId":"viewer-b","on":true}`); rec.Code != http.StatusConflict {
		t.Fatalf("他人占用应 409: %d %s", rec.Code, rec.Body.String())
	}
	now = now.Add(6 * time.Second)
	if rec := post(`{"viewerId":"viewer-a","on":true}`); rec.Code != http.StatusOK {
		t.Fatalf("占用者续租应成功: %d %s", rec.Code, rec.Body.String())
	}
	// 续租后又过 6 秒（距首次 12 秒）：租约仍有效，他人仍冲突。
	now = now.Add(6 * time.Second)
	if rec := post(`{"viewerId":"viewer-b","on":true}`); rec.Code != http.StatusConflict {
		t.Fatalf("续租后租约应仍有效: %d %s", rec.Code, rec.Body.String())
	}
	// 非占用者释放：冲突且不踢掉租约。
	if rec := post(`{"viewerId":"viewer-b","on":false}`); rec.Code != http.StatusConflict {
		t.Fatalf("非占用者释放应 409: %d %s", rec.Code, rec.Body.String())
	}
	if st := getShareState(t, s, sess); !st.Talk.Active {
		t.Fatal("对讲占用中 state.talk.active 应为 true")
	}
	// 占用者释放后他人可占用；过期后也可接管。
	if rec := post(`{"viewerId":"viewer-a","on":false}`); rec.Code != http.StatusOK {
		t.Fatalf("占用者释放应成功: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"viewerId":"viewer-b","on":true}`); rec.Code != http.StatusOK {
		t.Fatalf("释放后他人占用应成功: %d %s", rec.Code, rec.Body.String())
	}
	now = now.Add(talkLeaseTTL + time.Second)
	if st := getShareState(t, s, sess); st.Talk.Active {
		t.Fatal("租约过期后 talk.active 应为 false")
	}
	if rec := post(`{"viewerId":"viewer-a","on":true}`); rec.Code != http.StatusOK {
		t.Fatalf("过期后接管应成功: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"on":true}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺 viewerId 应 422: %d %s", rec.Code, rec.Body.String())
	}
}

// fakeShareDevice 注册一台假设备：记录收到的 op 并一律回成功。
type fakeShareDevice struct {
	mu  sync.Mutex
	ops []string
}

func (f *fakeShareDevice) count(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, o := range f.ops {
		if o == op {
			n++
		}
	}
	return n
}

func startFakeShareDevice(t *testing.T, s *Server) *fakeShareDevice {
	t.Helper()
	connCh := make(chan *websocket.Conn, 1)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err == nil {
			connCh <- c
		}
	}))
	t.Cleanup(wsSrv.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	dc := hub.NewDeviceConn("d1", "t1", "127.0.0.1", <-connCh)
	dc.StartWriter()
	s.H.Register(dc)
	t.Cleanup(dc.Close)
	f := &fakeShareDevice{}
	go func() {
		for {
			var frame struct {
				ReqID string `json:"reqId"`
				Op    string `json:"op"`
			}
			if err := client.ReadJSON(&frame); err != nil {
				return
			}
			f.mu.Lock()
			f.ops = append(f.ops, frame.Op)
			f.mu.Unlock()
			dc.Resolve(frame.ReqID, hub.Result{OK: true, Data: json.RawMessage(`{"started":true}`)})
		}
	}()
	return f
}

// 相机预览引用计数：同朝向加入不重复 relay、切换朝向 relay、
// 还有观看者停止不 relay、最后离开才 relay stop；录像启停更新状态。
func TestShareCameraPreviewRefcount(t *testing.T) {
	s, _, sess := shareTestServer(t)
	dev := startFakeShareDevice(t, s)
	preview := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleCameraPreview(rec, httptest.NewRequest(http.MethodPost, "/api/camera/preview", strings.NewReader(body)), sess)
		if rec.Code != http.StatusOK {
			t.Fatalf("preview %s code=%d body=%s", body, rec.Code, rec.Body.String())
		}
		return rec
	}

	preview(`{"on":true,"fps":4,"facing":"back","viewerId":"viewer-a"}`)
	if dev.count("camera_preview_start") != 1 {
		t.Fatalf("首次预览应 relay 一次 start，实际 %d", dev.count("camera_preview_start"))
	}
	if st := getShareState(t, s, sess); !st.Camera.Preview || st.Camera.Facing != "back" || st.Camera.Viewers != 1 {
		t.Fatalf("预览状态不正确: %+v", st.Camera)
	}

	rec := preview(`{"on":true,"fps":4,"facing":"back","viewerId":"viewer-b"}`)
	if !strings.Contains(rec.Body.String(), `"shared":true`) || dev.count("camera_preview_start") != 1 {
		t.Fatalf("同朝向加入不应重复 relay: %s starts=%d", rec.Body.String(), dev.count("camera_preview_start"))
	}
	if st := getShareState(t, s, sess); st.Camera.Viewers != 2 {
		t.Fatalf("加入后 viewers 应为 2: %+v", st.Camera)
	}

	preview(`{"on":true,"fps":4,"facing":"front","viewerId":"viewer-b"}`)
	if dev.count("camera_preview_start") != 2 {
		t.Fatalf("切换朝向应 relay start，实际 %d", dev.count("camera_preview_start"))
	}
	if st := getShareState(t, s, sess); st.Camera.Facing != "front" || st.Camera.Viewers != 2 {
		t.Fatalf("切换朝向后状态不正确: %+v", st.Camera)
	}

	rec = preview(`{"on":false,"viewerId":"viewer-a"}`)
	if !strings.Contains(rec.Body.String(), `"shared":true`) || dev.count("camera_preview_stop") != 0 {
		t.Fatalf("还有观看者停止不应 relay: %s stops=%d", rec.Body.String(), dev.count("camera_preview_stop"))
	}
	preview(`{"on":false,"viewerId":"viewer-b"}`)
	if dev.count("camera_preview_stop") != 1 {
		t.Fatalf("最后观看者离开应 relay stop，实际 %d", dev.count("camera_preview_stop"))
	}
	if st := getShareState(t, s, sess); st.Camera.Preview || st.Camera.Viewers != 0 || st.Camera.Facing != "front" {
		t.Fatalf("停止后状态不正确: %+v", st.Camera)
	}

	record := func(action string) {
		rec := httptest.NewRecorder()
		s.handleCameraRecord(rec, httptest.NewRequest(http.MethodPost, "/api/camera/record",
			strings.NewReader(`{"action":"`+action+`","viewerId":"viewer-a"}`)), sess)
		if rec.Code != http.StatusOK {
			t.Fatalf("record %s code=%d body=%s", action, rec.Code, rec.Body.String())
		}
	}
	record("start")
	if st := getShareState(t, s, sess); !st.Camera.Recording {
		t.Fatal("录像开始后 camera.recording 应为 true")
	}
	record("stop")
	if st := getShareState(t, s, sess); st.Camera.Recording {
		t.Fatal("录像停止后 camera.recording 应为 false")
	}
}

// 设备录音启停更新共享状态（同步 stop 路径）。
func TestShareDeviceRecordingState(t *testing.T) {
	s, _, sess := shareTestServer(t)
	startFakeShareDevice(t, s)

	rec := httptest.NewRecorder()
	s.handleRecordingStart(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/start",
		strings.NewReader(`{"mode":"device","name":"会议录音"}`)), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("device rec start code=%d body=%s", rec.Code, rec.Body.String())
	}
	if st := getShareState(t, s, sess); !st.Recording.DeviceActive || st.Recording.DeviceName != "会议录音" {
		t.Fatalf("设备录音状态不正确: %+v", st.Recording)
	}

	rec = httptest.NewRecorder()
	s.handleRecordingStop(rec, httptest.NewRequest(http.MethodPost, "/api/recordings/stop",
		strings.NewReader(`{"mode":"device"}`)), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("device rec stop code=%d body=%s", rec.Code, rec.Body.String())
	}
	if st := getShareState(t, s, sess); st.Recording.DeviceActive || st.Recording.DeviceName != "" {
		t.Fatalf("设备录音停止后状态应清空: %+v", st.Recording)
	}
}

// 共享状态聚合：音频（capture）、服务端录音（Rec）、客户端下载、
// 同 owner 传输（fetch/gallery/paste/upload）齐全，他人任务不串。
func TestShareStateAggregation(t *testing.T) {
	resetRelayGlobals(t)
	s, st, sess := shareTestServer(t)
	owner := "browser:t1\x00u1"

	s.noteCaptureOpViewer("t1", "d1", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	s.noteDeviceRecording("t1", "d1", true, "设备录音甲")

	dir := t.TempDir()
	mediaStore, err := media.New(filepath.Join(dir, "media"), filepath.Join(dir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	recMgr, err := recording.New(filepath.Join(dir, "rec"), mediaStore)
	if err != nil {
		t.Fatal(err)
	}
	s.Rec = recMgr
	if err := recMgr.Start("t1", "d1", "服务端录音甲"); err != nil {
		t.Fatal(err)
	}

	// 客户端下载：进行中列出、已结束不列。
	clientDownloadJobs.mu.Lock()
	clientDownloadJobs.jobs["share-dl-active"] = &clientDownloadJob{
		ID: "share-dl-active", Status: "downloading", Stage: "downloading",
		Read: 40, Total: 100, Name: "bbcast.apk", Started: time.Now(), Updated: time.Now(),
	}
	clientDownloadJobs.jobs["share-dl-done"] = &clientDownloadJob{
		ID: "share-dl-done", Status: "done", Stage: "done", Started: time.Now(), Updated: time.Now(),
	}
	clientDownloadJobs.mu.Unlock()
	t.Cleanup(func() {
		clientDownloadJobs.mu.Lock()
		delete(clientDownloadJobs.jobs, "share-dl-active")
		delete(clientDownloadJobs.jobs, "share-dl-done")
		clientDownloadJobs.mu.Unlock()
	})
	if active := clientDownloadJobs.listActive(); len(active) != 1 || active[0].ID != "share-dl-active" {
		t.Fatalf("listActive 应只含进行中任务: %+v", active)
	}

	startRelayFetchJob("job-fetch", owner, "files_fetch", "d1", "movie.mp4")
	startRelayFetchJob("job-gallery", owner, "gallery_fetch", "d1", "IMG_1.jpg")
	startRelayFetchJob("job-paste", owner, "files_paste", "d1", "a.txt 等 2 项")
	startRelayFetchJob("job-rec", owner, "rec_stop", "d1", "设备录音甲")
	startRelayFetchJob("job-other", "browser:t1\x00other", "files_fetch", "d1", "secret.bin")
	startRelayFetchJob("job-done", owner, "files_fetch", "d1", "done.bin")
	finishRelayFetchJob("job-done", true, nil, "")
	recordRelayUpload("up-share", owner, "art-share", 1000, "d1", "upload.bin")
	addRelayServed("art-share", 300)

	// gallery 租约已接收字节应反映到 transfers.received。
	taskID, _, _ := mediaLeases.CreateTask("d1", "gallery_fetch")
	mediaLeases.Progress(taskID, 123)
	t.Cleanup(func() { mediaLeases.Cancel(taskID) })

	state := getShareState(t, s, sess)
	if state.DeviceID != "d1" || !state.Audio.Active || state.Audio.Viewers != 1 {
		t.Fatalf("device/audio 不正确: %+v audio=%+v", state.DeviceID, state.Audio)
	}
	if !state.Recording.ServerActive || !state.Recording.DeviceActive || state.Recording.DeviceName != "设备录音甲" {
		t.Fatalf("recording 不正确: %+v", state.Recording)
	}
	if len(state.ClientDownloads) != 1 || state.ClientDownloads[0].Name != "bbcast.apk" ||
		state.ClientDownloads[0].Read != 40 || state.ClientDownloads[0].Total != 100 {
		t.Fatalf("clientDownloads 不正确: %+v", state.ClientDownloads)
	}
	byID := map[string]shareTransferView{}
	for _, tr := range state.Transfers {
		byID[tr.ID] = tr
	}
	if len(byID) != 5 {
		t.Fatalf("transfers 应为同 owner 进行中 5 条，实际 %+v", state.Transfers)
	}
	if tr := byID["job-gallery"]; tr.Kind != "gallery" || tr.Op != "gallery_fetch" || tr.Received != 123 || tr.Name != "IMG_1.jpg" || tr.DeviceID != "d1" {
		t.Fatalf("gallery transfer 不正确: %+v", tr)
	}
	if tr := byID["job-fetch"]; tr.Kind != "fetch" || tr.Op != "files_fetch" {
		t.Fatalf("fetch transfer 不正确: %+v", tr)
	}
	if tr := byID["job-paste"]; tr.Kind != "paste" || tr.Op != "files_paste" {
		t.Fatalf("paste transfer 不正确: %+v", tr)
	}
	if tr := byID["job-rec"]; tr.Kind != "fetch" || tr.Op != "rec_stop" {
		t.Fatalf("rec_stop transfer 不正确: %+v", tr)
	}
	if tr := byID["up-share"]; tr.Kind != "upload" || tr.Served != 300 || tr.Size != 1000 || tr.Name != "upload.bin" || tr.DeviceID != "d1" {
		t.Fatalf("upload transfer 不正确: %+v", tr)
	}
}

// 传输取消新 kind：gallery 撤销租约删分片；paste 只标记取消并明示
// 设备端未停，完成回调不覆盖取消状态，他人不能取消。
func TestShareTransferCancelGalleryAndPaste(t *testing.T) {
	resetRelayGlobals(t)
	s, _, sess := shareTestServer(t)
	owner := "browser:t1\x00u1"
	cancel := func(sess *auth.Session, body string) (bool, map[string]any) {
		rec := httptest.NewRecorder()
		s.handleFilesTransferCancel(rec, httptest.NewRequest(http.MethodPost, "/api/files/transfer/cancel", strings.NewReader(body)), sess)
		var j struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
			t.Fatalf("cancel %s decode err=%v body=%s", body, err, rec.Body.String())
		}
		cancelled, _ := j.Data["cancelled"].(bool)
		return cancelled, j.Data
	}

	startRelayFetchJob("gal-cancel", owner, "gallery_fetch", "d1", "IMG_2.jpg")
	taskID, _, _ := mediaLeases.CreateTask("d1", "gallery_fetch")
	mediaChunkMu.Lock()
	mediaChunks["gal-up"] = &mediaUpload{deviceID: "d1", taskID: taskID, owner: "device:d1", spool: newUploadSpool()}
	mediaChunkMu.Unlock()
	if ok, _ := cancel(sess, `{"kind":"gallery","id":"gal-cancel"}`); !ok {
		t.Fatal("gallery 取消应成功")
	}
	if _, found := mediaLeases.LatestTask("d1", "gallery_fetch"); found {
		t.Fatal("gallery 取消后租约任务应撤销")
	}
	mediaChunkMu.Lock()
	_, chunkExists := mediaChunks["gal-up"]
	mediaChunkMu.Unlock()
	if chunkExists {
		t.Fatal("gallery 取消后设备分片应删除")
	}
	// 他人带 id 不能误撤（任务归属校验）。
	startRelayFetchJob("gal-other", owner, "gallery_fetch", "d1", "IMG_3.jpg")
	taskID2, _, _ := mediaLeases.CreateTask("d1", "gallery_fetch")
	t.Cleanup(func() { mediaLeases.Cancel(taskID2) })
	other := &auth.Session{TenantID: "t1", UserID: "other"}
	if ok, _ := cancel(other, `{"kind":"gallery","id":"gal-other"}`); ok {
		t.Fatal("他人不应能取消 gallery 抓取")
	}

	startRelayFetchJob("paste-cancel", owner, "files_paste", "d1", "a.txt")
	if ok, _ := cancel(other, `{"kind":"paste","id":"paste-cancel"}`); ok {
		t.Fatal("他人不应能取消粘贴任务")
	}
	ok, data := cancel(sess, `{"kind":"paste","id":"paste-cancel"}`)
	if !ok || data["deviceStopped"] != false || data["note"] == nil || data["note"] == "" {
		t.Fatalf("paste 取消应明示 deviceStopped=false+note，实际 ok=%v data=%v", ok, data)
	}
	// 设备端最终完成回调不覆盖取消状态；共享列表不再出现。
	finishRelayFetchJob("paste-cancel", true, map[string]any{"okCount": 1}, "")
	relayProgressMu.Lock()
	jobState := relayFetchJobs["paste-cancel"].state
	relayProgressMu.Unlock()
	if jobState != "canceled" {
		t.Fatalf("paste 取消状态不应被完成回调覆盖，实际 %s", jobState)
	}
	for _, tr := range getShareState(t, s, sess).Transfers {
		if tr.ID == "paste-cancel" {
			t.Fatal("已取消粘贴不应出现在共享 transfers")
		}
	}
}
