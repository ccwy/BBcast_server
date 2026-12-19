package httpserver

import (
	"encoding/json"
	"errors"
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
	return s, st, &auth.Session{Token: "token-a", TenantID: "t1", UserID: "u1", Role: "owner"}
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
		Preview       bool   `json:"preview"`
		Recording     bool   `json:"recording"`
		Facing        string `json:"facing"`
		Viewers       int    `json:"viewers"`
		Gen           uint64 `json:"gen"`
		Shooting      bool   `json:"shooting"`
		PhotoSeq      uint64 `json:"photoSeq"`
		PhotoFailSeq  uint64 `json:"photoFailSeq"`
		PhotoError    string `json:"photoError"`
		MineShooting  bool   `json:"mineShooting"`
		MineRecording bool   `json:"mineRecording"`
	} `json:"camera"`
	Audio struct {
		Active  bool   `json:"active"`
		Viewers int    `json:"viewers"`
		Gen     uint64 `json:"gen"`
	} `json:"audio"`
	Talk struct {
		Active       bool   `json:"active"`
		Gen          uint64 `json:"gen"`
		Participants int    `json:"participants"`
	} `json:"talk"`
	Recording struct {
		ServerActive   bool   `json:"serverActive"`
		ServerReceived int64  `json:"serverReceived"`
		DeviceActive   bool   `json:"deviceActive"`
		DeviceName     string `json:"deviceName"`
		ResultSeq      uint64 `json:"resultSeq"`
		ResultState    string `json:"resultState"`
		ResultReason   string `json:"resultReason"`
	} `json:"recording"`
	ClientDownloads []shareClientDownloadView `json:"clientDownloads"`
	Transfers       []shareTransferView       `json:"transfers"`
}

func getShareState(t *testing.T, s *Server, sess *auth.Session, viewers ...string) shareStateResponse {
	t.Helper()
	path := "/api/share/state"
	if len(viewers) > 0 && viewers[0] != "" {
		path += "?viewerId=" + viewers[0]
	}
	rec := httptest.NewRecorder()
	s.handleShareState(rec, httptest.NewRequest(http.MethodGet, path, nil), sess)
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

// 对讲共享：A 开启 B 直接加入同一场（同 gen、参与者 2、分路不同），
// 任一参与者结束全场结束，迟到续租/加入不复活，leaveOnly 只退本人，
// 全员租约过期整场消失，过期后可开新一场（新 gen）。
func TestShareTalkSharedLease(t *testing.T) {
	s, _, sess := shareTestServer(t)
	now := time.Now()
	s.share().now = func() time.Time { return now }

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleShareTalk(rec, httptest.NewRequest(http.MethodPost, "/api/share/talk", strings.NewReader(body)), sess)
		return rec
	}
	decode := func(rec *httptest.ResponseRecorder) (gen uint64, participants int) {
		var out struct {
			Gen          uint64 `json:"gen"`
			Participants int    `json:"participants"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("talk 响应解码: %v %s", err, rec.Body.String())
		}
		return out.Gen, out.Participants
	}
	// A 开启，B 打开页面 joinOnly 直接加入同一场。
	rec := post(`{"viewerId":"viewer-a","on":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("A 开启对讲应成功: %d %s", rec.Code, rec.Body.String())
	}
	genA, n := decode(rec)
	if genA == 0 || n != 1 {
		t.Fatalf("A 开启 gen/participants 应为非0/1: gen=%d n=%d", genA, n)
	}
	rec = post(`{"viewerId":"viewer-b","on":true,"joinOnly":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("B 加入对讲应成功: %d %s", rec.Code, rec.Body.String())
	}
	if genB, n := decode(rec); genB != genA || n != 2 {
		t.Fatalf("B 应加入同一场: genA=%d genB=%d n=%d", genA, genB, n)
	}
	// 上行分路不同且都是参与者；非参与者无分路。
	slotA, okA := s.talkSlot("t1", "d1", "viewer-a")
	slotB, okB := s.talkSlot("t1", "d1", "viewer-b")
	if !okA || !okB || slotA == slotB {
		t.Fatalf("A/B 上行分路应不同: a=%d/%v b=%d/%v", slotA, okA, slotB, okB)
	}
	if _, ok := s.talkSlot("t1", "d1", "viewer-c"); ok {
		t.Fatal("非参与者不应有上行分路")
	}
	if st := getShareState(t, s, sess); !st.Talk.Active {
		t.Fatal("对讲中 state.talk.active 应为 true")
	}
	// B 关页 leaveOnly 只退本人，A 仍在对讲。
	if rec := post(`{"viewerId":"viewer-b","on":false,"leaveOnly":true}`); rec.Code != http.StatusOK {
		t.Fatalf("B leaveOnly 应成功: %d %s", rec.Code, rec.Body.String())
	}
	if st := getShareState(t, s, sess); !st.Talk.Active {
		t.Fatal("B 退出后 A 对讲应仍 active")
	}
	// B 重新加入后点结束：全场结束，A 迟到续租 409 不复活。
	if rec := post(`{"viewerId":"viewer-b","on":true,"joinOnly":true}`); rec.Code != http.StatusOK {
		t.Fatalf("B 重新加入应成功: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"viewerId":"viewer-b","on":false}`); rec.Code != http.StatusOK {
		t.Fatalf("B 结束对讲应成功: %d %s", rec.Code, rec.Body.String())
	}
	if st := getShareState(t, s, sess); st.Talk.Active {
		t.Fatal("任一参与者结束应全场结束")
	}
	if rec := post(`{"viewerId":"viewer-a","on":true,"joinOnly":true,"gen":` + jsonNumber(genA) + `}`); rec.Code != http.StatusConflict {
		t.Fatalf("已结束对讲迟到续租应 409 不复活: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"viewerId":"viewer-c","on":true,"joinOnly":true}`); rec.Code != http.StatusConflict {
		t.Fatalf("无对讲时 joinOnly 应 409 不拉起: %d %s", rec.Code, rec.Body.String())
	}
	// A 开新一场（新 gen）；上一场迟到结束不误停新一场。
	rec = post(`{"viewerId":"viewer-a","on":true}`)
	gen2, _ := decode(rec)
	if rec.Code != http.StatusOK || gen2 == genA {
		t.Fatalf("新一场应新 gen: code=%d gen=%d old=%d", rec.Code, gen2, genA)
	}
	if rec := post(`{"viewerId":"viewer-b","on":false,"gen":` + jsonNumber(genA) + `}`); rec.Code != http.StatusOK {
		t.Fatalf("迟到结束应回成功但不误停: %d %s", rec.Code, rec.Body.String())
	}
	if st := getShareState(t, s, sess); !st.Talk.Active {
		t.Fatal("上一场迟到结束不应误停新一场")
	}
	// 全员租约过期整场消失。
	now = now.Add(talkLeaseTTL + time.Second)
	if st := getShareState(t, s, sess); st.Talk.Active {
		t.Fatal("租约全过期后 talk.active 应为 false")
	}
	if rec := post(`{"on":true}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺 viewerId 应 422: %d %s", rec.Code, rec.Body.String())
	}
}

func jsonNumber(v uint64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// fakeShareDevice 注册一台假设备：记录收到的 op 并一律回成功。
type fakeShareDevice struct {
	mu   sync.Mutex
	ops  []string
	args []map[string]any // 与 ops 同序的指令参数（核对租约 taskID 绑定用）
}

func (f *fakeShareDevice) frames() ([]string, []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...), append([]map[string]any(nil), f.args...)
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
	return startFakeShareDeviceID(t, s, "d1")
}

func startFakeShareDeviceID(t *testing.T, s *Server, deviceID string) *fakeShareDevice {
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
	dc := hub.NewDeviceConn(deviceID, "t1", "127.0.0.1", <-connCh)
	dc.StartWriter()
	s.H.Register(dc)
	t.Cleanup(dc.Close)
	f := &fakeShareDevice{}
	go func() {
		for {
			var frame struct {
				ReqID string         `json:"reqId"`
				Op    string         `json:"op"`
				Args  map[string]any `json:"args"`
			}
			if err := client.ReadJSON(&frame); err != nil {
				return
			}
			f.mu.Lock()
			f.ops = append(f.ops, frame.Op)
			f.args = append(f.args, frame.Args)
			f.mu.Unlock()
			dc.Resolve(frame.ReqID, hub.Result{OK: true, Data: json.RawMessage(`{"started":true}`)})
		}
	}()
	return f
}

// 相机预览多浏览器共享：同朝向加入不重复 relay、切换朝向 relay、
// A/B 都在看时任一人停止都 relay stop 真停并清全部观看者；录像启停更新状态。
func TestShareCameraPreviewSharedStop(t *testing.T) {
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
	if strings.Contains(rec.Body.String(), `"shared":true`) || dev.count("camera_preview_stop") != 1 {
		t.Fatalf("A/B 都在看时 A 停止应 relay stop 真停: %s stops=%d", rec.Body.String(), dev.count("camera_preview_stop"))
	}
	if st := getShareState(t, s, sess); st.Camera.Preview || st.Camera.Viewers != 0 || st.Camera.Facing != "front" {
		t.Fatalf("停止后状态不正确: %+v", st.Camera)
	}

	record := func(action string) {
		rec := httptest.NewRecorder()
		s.handleCameraRecord(rec, httptest.NewRequest(http.MethodPost, "/api/camera/record",
			strings.NewReader(`{"action":"`+action+`","viewerId":"viewer-b"}`)), sess)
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

// 相机最新指令为准：joinOnly 接管/续租不复活已停预览、代次区分
// 停后重开的新一路、拍照状态/成功计数共享且重复拍照不重复下发、
// 录像重复开始幂等同步。
func TestShareCameraJoinOnlyPhotoRecord(t *testing.T) {
	s, _, sess := shareTestServer(t)
	dev := startFakeShareDevice(t, s)
	post := func(handler func(http.ResponseWriter, *http.Request, *auth.Session), path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)), sess)
		return rec
	}
	preview := func(body string) *httptest.ResponseRecorder {
		return post(s.handleCameraPreview, "/api/camera/preview", body)
	}
	if rec := preview(`{"on":true,"fps":4,"facing":"back","viewerId":"viewer-a"}`); rec.Code != http.StatusOK {
		t.Fatalf("preview start code=%d body=%s", rec.Code, rec.Body.String())
	}
	gen1 := getShareState(t, s, sess).Camera.Gen
	if gen1 == 0 {
		t.Fatal("预览开启后 gen 应非 0")
	}
	// B 接管同代次 joinOnly 成功且不重复 start。
	if rec := preview(`{"on":true,"joinOnly":true,"gen":` + jsonNumber(gen1) + `,"facing":"back","viewerId":"viewer-b"}`); rec.Code != http.StatusOK || dev.count("camera_preview_start") != 1 {
		t.Fatalf("joinOnly 接管应成功不重复 start: code=%d starts=%d body=%s", rec.Code, dev.count("camera_preview_start"), rec.Body.String())
	}
	// A 停（最新指令全停）后 B 迟到续租 joinOnly 409、不复活。
	if rec := preview(`{"on":false,"viewerId":"viewer-a"}`); rec.Code != http.StatusOK {
		t.Fatalf("preview stop code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := preview(`{"on":true,"joinOnly":true,"gen":` + jsonNumber(gen1) + `,"facing":"back","viewerId":"viewer-b"}`); rec.Code != http.StatusConflict || dev.count("camera_preview_start") != 1 {
		t.Fatalf("已停后 joinOnly 应 409 不复活: code=%d starts=%d body=%s", rec.Code, dev.count("camera_preview_start"), rec.Body.String())
	}
	// B 重新明确开启是新一路：代次变化，A 旧代次续租 409 不串入。
	if rec := preview(`{"on":true,"fps":4,"facing":"back","viewerId":"viewer-b"}`); rec.Code != http.StatusOK {
		t.Fatalf("preview restart code=%d body=%s", rec.Code, rec.Body.String())
	}
	gen2 := getShareState(t, s, sess).Camera.Gen
	if gen2 == gen1 {
		t.Fatalf("停后重开 gen 应变化: %d -> %d", gen1, gen2)
	}
	if rec := preview(`{"on":true,"joinOnly":true,"gen":` + jsonNumber(gen1) + `,"facing":"back","viewerId":"viewer-a"}`); rec.Code != http.StatusConflict {
		t.Fatalf("旧代次 joinOnly 应 409: code=%d body=%s", rec.Code, rec.Body.String())
	}
	// 拍照：成功计数递增供其他页同步；拍照中重复拍照 409 不下发。
	if rec := post(s.handleCameraPhoto, "/api/camera/photo", `{"deviceId":"d1"}`); rec.Code != http.StatusOK || dev.count("camera_photo") != 1 {
		t.Fatalf("photo code=%d count=%d body=%s", rec.Code, dev.count("camera_photo"), rec.Body.String())
	}
	if st := getShareState(t, s, sess); st.Camera.Shooting || st.Camera.PhotoSeq != 1 {
		t.Fatalf("拍照成功后 shooting=false photoSeq=1: %+v", st.Camera)
	}
	if !s.cameraPhotoBegin(sess.TenantID, "d1", "viewer-b") {
		t.Fatal("cameraPhotoBegin 应成功")
	}
	if st := getShareState(t, s, sess, "viewer-a"); !st.Camera.Shooting || st.Camera.MineShooting {
		t.Fatalf("拍照中其他浏览器应 shooting=true mineShooting=false: %+v", st.Camera)
	}
	if st := getShareState(t, s, sess, "viewer-b"); !st.Camera.MineShooting {
		t.Fatalf("拍照发起页 mineShooting 应为 true: %+v", st.Camera)
	}
	if rec := post(s.handleCameraPhoto, "/api/camera/photo", `{"deviceId":"d1"}`); rec.Code != http.StatusConflict || dev.count("camera_photo") != 1 {
		t.Fatalf("拍照中重复拍照应 409 不下发: code=%d count=%d", rec.Code, dev.count("camera_photo"))
	}
	s.cameraPhotoFinish(sess.TenantID, "d1", false, "camera busy")
	if st := getShareState(t, s, sess); st.Camera.PhotoFailSeq != 1 || st.Camera.PhotoError != "camera busy" {
		t.Fatalf("拍照失败应递增 photoFailSeq 带原因: %+v", st.Camera)
	}
	// 录像重复开始幂等：只下发一次 start；非发起端（viewer-a）
	// 停止同样下发 stop，任一端可停、最新指令为准。
	record := func(action string) *httptest.ResponseRecorder {
		return post(s.handleCameraRecord, "/api/camera/record", `{"action":"`+action+`","viewerId":"viewer-b"}`)
	}
	if rec := record("start"); rec.Code != http.StatusOK {
		t.Fatalf("record start code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := record("start"); rec.Code != http.StatusOK || dev.count("camera_record_start") != 1 {
		t.Fatalf("录像重复开始应幂等: code=%d starts=%d body=%s", rec.Code, dev.count("camera_record_start"), rec.Body.String())
	}
	if st := getShareState(t, s, sess, "viewer-a"); !st.Camera.Recording || st.Camera.MineRecording {
		t.Fatalf("录像中其他浏览器应 recording=true mineRecording=false: %+v", st.Camera)
	}
	if st := getShareState(t, s, sess, "viewer-b"); !st.Camera.MineRecording {
		t.Fatalf("录像发起页 mineRecording 应为 true: %+v", st.Camera)
	}
	if rec := post(s.handleCameraRecord, "/api/camera/record", `{"action":"stop","viewerId":"viewer-a"}`); rec.Code != http.StatusOK || dev.count("camera_record_stop") != 1 {
		t.Fatalf("非发起端 record stop code=%d stops=%d body=%s", rec.Code, dev.count("camera_record_stop"), rec.Body.String())
	}
	if st := getShareState(t, s, sess, "viewer-a"); st.Camera.Recording || st.Camera.MineRecording {
		t.Fatalf("录像完成其他浏览器应释放: %+v", st.Camera)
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
// 同租户传输（fetch/gallery/paste/upload）齐全带 mine，跨租户任务不串。
func TestShareStateAggregation(t *testing.T) {
	resetRelayGlobals(t)
	s, st, sess := shareTestServer(t)
	identity := browserIdentityOf(sess)
	otherIdentity := browserIdentityOf(&auth.Session{Token: "token-b", TenantID: "t1", UserID: "u1"})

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
		ID: "share-dl-active", Owner: "t1", SessionHash: otherIdentity.sessionHash, Status: "downloading", Stage: "downloading",
		Read: 40, Total: 100, Name: "bbcast.apk", Started: time.Now(), Updated: time.Now(),
	}
	clientDownloadJobs.jobs["share-dl-done"] = &clientDownloadJob{
		ID: "share-dl-done", Owner: "t1", Status: "done", Stage: "done", Started: time.Now(), Updated: time.Now(),
	}
	// 跨租户进行中任务不应出现在本租户共享状态。
	clientDownloadJobs.jobs["share-dl-other-tenant"] = &clientDownloadJob{
		ID: "share-dl-other-tenant", Owner: "t2", Status: "downloading", Stage: "downloading",
		Name: "secret.apk", Started: time.Now(), Updated: time.Now(),
	}
	clientDownloadJobs.mu.Unlock()
	t.Cleanup(func() {
		clientDownloadJobs.mu.Lock()
		delete(clientDownloadJobs.jobs, "share-dl-active")
		delete(clientDownloadJobs.jobs, "share-dl-done")
		delete(clientDownloadJobs.jobs, "share-dl-other-tenant")
		clientDownloadJobs.mu.Unlock()
	})
	if active := clientDownloadJobs.listActiveFor("t1"); len(active) != 1 || active[0].ID != "share-dl-active" {
		t.Fatalf("listActiveFor 应只含本租户进行中任务: %+v", active)
	}

	startRelayFetchJobFor("job-fetch", identity, "files_fetch", "d1", "movie.mp4")
	startRelayFetchJobFor("job-gallery", identity, "gallery_fetch", "d1", "IMG_1.jpg")
	startRelayFetchJobFor("job-paste", identity, "files_paste", "d1", "a.txt 等 2 项")
	startRelayFetchJobFor("job-rec", identity, "rec_stop", "d1", "设备录音甲")
	// 同租户异会话任务可见 mine=false；跨租户任务不可见。
	startRelayFetchJobFor("job-other", otherIdentity, "files_fetch", "d1", "other.bin")
	startRelayFetchJob("job-cross-tenant", "browser:t2\x00u1", "files_fetch", "d1", "secret.bin")
	startRelayFetchJobFor("job-done", identity, "files_fetch", "d1", "done.bin")
	finishRelayFetchJob("job-done", true, nil, "")
	recordRelayUploadFor("up-share", identity, "art-share", 1000, "d1", "upload.bin")
	addRelayServed("art-share", 300)

	// gallery 租约已接收字节应反映到 transfers.received（精确绑定，
	// 不靠 LatestTask 猜同设备同 op 最新任务）。
	taskID, _, _ := mediaLeases.CreateTask("d1", "gallery_fetch")
	bindRelayFetchTask("job-gallery", taskID)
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
		state.ClientDownloads[0].Read != 40 || state.ClientDownloads[0].Total != 100 || state.ClientDownloads[0].Mine {
		t.Fatalf("clientDownloads 不正确: %+v", state.ClientDownloads)
	}
	byID := map[string]shareTransferView{}
	for _, tr := range state.Transfers {
		byID[tr.ID] = tr
	}
	if len(byID) != 7 || byID["job-done"].State != "done" {
		t.Fatalf("transfers 应为同租户 7 条含终态（跨租户不列），实际 %+v", state.Transfers)
	}
	if tr := byID["job-other"]; tr.Mine || tr.Name != "other.bin" {
		t.Fatalf("同租户异会话 transfer 应可见 mine=false: %+v", tr)
	}
	if _, ok := byID["job-cross-tenant"]; ok {
		t.Fatal("跨租户 transfer 不应列出")
	}
	if tr := byID["job-gallery"]; tr.Kind != "gallery" || tr.Op != "gallery_fetch" || tr.Received != 123 || tr.Name != "IMG_1.jpg" || tr.DeviceID != "d1" {
		t.Fatalf("gallery transfer 不正确: %+v", tr)
	}
	if tr := byID["job-fetch"]; tr.Kind != "fetch" || tr.Op != "files_fetch" || !tr.Mine {
		t.Fatalf("fetch transfer 不正确: %+v", tr)
	}
	if tr := byID["job-paste"]; tr.Kind != "paste" || tr.Op != "files_paste" {
		t.Fatalf("paste transfer 不正确: %+v", tr)
	}
	if tr := byID["job-rec"]; tr.Kind != "fetch" || tr.Op != "rec_stop" {
		t.Fatalf("rec_stop transfer 不正确: %+v", tr)
	}
	if tr := byID["up-share"]; tr.Kind != "upload" || !tr.Mine || tr.Served != 300 || tr.Size != 1000 || tr.Name != "upload.bin" || tr.DeviceID != "d1" {
		t.Fatalf("upload transfer 不正确: %+v", tr)
	}
}

// 传输取消新 kind：gallery 撤销租约删分片；paste 只标记取消并明示
// 设备端未停，完成回调不覆盖取消状态，他人不能取消。
func TestShareTransferCancelGalleryAndPaste(t *testing.T) {
	resetRelayGlobals(t)
	s, _, sess := shareTestServer(t)
	identity := browserIdentityOf(sess)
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

	startRelayFetchJobFor("gal-cancel", identity, "gallery_fetch", "d1", "IMG_2.jpg")
	taskID, _, _ := mediaLeases.CreateTask("d1", "gallery_fetch")
	bindRelayFetchTask("gal-cancel", taskID)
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
	// 同租户异会话带 id 不能误撤（取消绑发起会话），任务继续。
	startRelayFetchJobFor("gal-other", identity, "gallery_fetch", "d1", "IMG_3.jpg")
	taskID2, _, _ := mediaLeases.CreateTask("d1", "gallery_fetch")
	bindRelayFetchTask("gal-other", taskID2)
	t.Cleanup(func() { mediaLeases.Cancel(taskID2) })
	other := &auth.Session{Token: "token-b", TenantID: "t1", UserID: "u1"}
	if ok, _ := cancel(other, `{"kind":"gallery","id":"gal-other"}`); ok {
		t.Fatal("同租户异会话不应能取消 gallery 抓取")
	}
	if _, found := mediaLeases.Task(taskID2); !found {
		t.Fatal("异会话取消失败后 gallery 租约应保留、任务继续")
	}
	// 发起会话可取消。
	if ok, _ := cancel(sess, `{"kind":"gallery","id":"gal-other"}`); !ok {
		t.Fatal("发起会话应能取消 gallery 抓取")
	}

	startRelayFetchJobFor("paste-cancel", identity, "files_paste", "d1", "a.txt")
	if ok, _ := cancel(other, `{"kind":"paste","id":"paste-cancel"}`); ok {
		t.Fatal("同租户异会话不应能取消粘贴任务")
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
	foundCanceled := false
	for _, tr := range getShareState(t, s, sess).Transfers {
		if tr.ID == "paste-cancel" && tr.State == "canceled" {
			foundCanceled = true
		}
	}
	if !foundCanceled {
		t.Fatal("已取消粘贴应以 canceled 终态出现在共享 transfers 供另一端同步消息")
	}
}

// 相机缓存清理：停指令未落地（stopPending+观看者已清）时显式开启
// 不得 join 幽灵 preview 缓存，必须真下发 start 重新触发设备；
// joinOnly 迟到续租 409 不复活；leaveOnly 退最后一个观看者立即
// 兜底停清缓存，下次开启真下发（不等刷新页面/租约过期）。
func TestShareCameraExplicitStartAfterStopPendingAndLeaveOnly(t *testing.T) {
	s, _, sess := shareTestServer(t)
	dev := startFakeShareDevice(t, s)
	preview := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleCameraPreview(rec, httptest.NewRequest(http.MethodPost, "/api/camera/preview", strings.NewReader(body)), sess)
		return rec
	}
	if rec := preview(`{"on":true,"fps":4,"facing":"back","viewerId":"viewer-a"}`); rec.Code != http.StatusOK || dev.count("camera_preview_start") != 1 {
		t.Fatalf("首次开启应下发 start: code=%d starts=%d body=%s", rec.Code, dev.count("camera_preview_start"), rec.Body.String())
	}
	// 模拟停指令已收到但转发未落地：观看者已清、preview 缓存残留。
	s.cameraLeave("t1", "d1", "viewer-a")
	if rec := preview(`{"on":true,"joinOnly":true,"facing":"back","viewerId":"viewer-a"}`); rec.Code != http.StatusConflict || dev.count("camera_preview_start") != 1 {
		t.Fatalf("停未落地 joinOnly 应 409 不复活: code=%d starts=%d body=%s", rec.Code, dev.count("camera_preview_start"), rec.Body.String())
	}
	if rec := preview(`{"on":true,"fps":4,"facing":"back","viewerId":"viewer-a"}`); rec.Code != http.StatusOK || dev.count("camera_preview_start") != 2 {
		t.Fatalf("停未落地显式开启应真下发 start 不 join 缓存: code=%d starts=%d body=%s", rec.Code, dev.count("camera_preview_start"), rec.Body.String())
	}
	if st := getShareState(t, s, sess); !st.Camera.Preview || st.Camera.Viewers != 1 {
		t.Fatalf("重开后状态不正确: %+v", st.Camera)
	}
	// leaveOnly 退最后一个观看者：立即下发 stop 清 preview 缓存。
	if rec := preview(`{"on":false,"leaveOnly":true,"viewerId":"viewer-a"}`); rec.Code != http.StatusOK || dev.count("camera_preview_stop") != 1 {
		t.Fatalf("leaveOnly 应兜底停一次: code=%d stops=%d body=%s", rec.Code, dev.count("camera_preview_stop"), rec.Body.String())
	}
	if st := getShareState(t, s, sess); st.Camera.Preview || st.Camera.Viewers != 0 {
		t.Fatalf("leaveOnly 后缓存应清: %+v", st.Camera)
	}
	if rec := preview(`{"on":true,"fps":4,"facing":"back","viewerId":"viewer-a"}`); rec.Code != http.StatusOK || dev.count("camera_preview_start") != 3 {
		t.Fatalf("leaveOnly 后开启应真下发 start: code=%d starts=%d body=%s", rec.Code, dev.count("camera_preview_start"), rec.Body.String())
	}
}

// 相机观看者租约：同朝向 join 续租延长过期；全过期后 share state
// 清理 preview 并下发 camera_preview_stop（不持锁下发），只下发一次。
func TestShareCameraViewerLeaseExpiryCleanup(t *testing.T) {
	s, _, sess := shareTestServer(t)
	now := time.Now()
	s.share().now = func() time.Time { return now }
	sends := 0
	lockFree := true
	s.share().sendCameraStop = func(deviceID, facing string) error {
		sends++
		if deviceID != "d1" || facing != "back" {
			t.Errorf("兜底 stop 参数不正确: device=%s facing=%s", deviceID, facing)
		}
		if s.share().mu.TryLock() {
			s.share().mu.Unlock()
		} else {
			lockFree = false
		}
		return nil
	}

	s.noteCameraPreview("t1", "d1", true, "back", "viewer-a")
	if joined, viewers := s.cameraJoin("t1", "d1", "back", "viewer-b", false); !joined || viewers != 2 {
		t.Fatalf("B 加入应 joined viewers=2，实际 joined=%v viewers=%d", joined, viewers)
	}
	now = now.Add(40 * time.Second)
	// B 以同朝向 preview on 续租，A 未续租将在 45 秒过期。
	if joined, viewers := s.cameraJoin("t1", "d1", "back", "viewer-b", false); !joined || viewers != 2 {
		t.Fatalf("B 续租应 joined viewers=2，实际 joined=%v viewers=%d", joined, viewers)
	}
	now = now.Add(40 * time.Second) // A 过期，B 仍有效（85 秒到期）
	if st := getShareState(t, s, sess); !st.Camera.Preview || st.Camera.Viewers != 1 || sends != 0 {
		t.Fatalf("A 过期只剩 B 时不应兜底停: %+v sends=%d", st.Camera, sends)
	}
	now = now.Add(10 * time.Second) // B 也过期，观看者全过期
	if st := getShareState(t, s, sess); st.Camera.Preview || st.Camera.Viewers != 0 || st.Camera.Facing != "back" {
		t.Fatalf("全过期应清理 preview: %+v", st.Camera)
	}
	if sends != 1 || !lockFree {
		t.Fatalf("全过期应锁外下发一次 camera_preview_stop，实际 sends=%d lockFree=%v", sends, lockFree)
	}
	if st := getShareState(t, s, sess); st.Camera.Preview || sends != 1 {
		t.Fatalf("清理后不应重复下发: %+v sends=%d", st.Camera, sends)
	}
}

// 相机过期兜底下发失败保留 preview 可重试；无 viewerId 旧前端开启的
// 预览不走过期兜底；主动停止清观看者后转发失败也可由 share state 重试。
func TestShareCameraViewerLeaseExpiryStopRetry(t *testing.T) {
	s, _, sess := shareTestServer(t)
	now := time.Now()
	s.share().now = func() time.Time { return now }
	sends := 0
	s.share().sendCameraStop = func(deviceID, facing string) error {
		sends++
		if sends == 1 {
			return errors.New("device offline")
		}
		return nil
	}

	s.noteCameraPreview("t1", "d1", true, "front", "viewer-a")
	now = now.Add(viewerLeaseTTL + time.Second)
	if st := getShareState(t, s, sess); !st.Camera.Preview || st.Camera.Viewers != 0 || sends != 1 {
		t.Fatalf("下发失败应保留 preview 可重试: %+v sends=%d", st.Camera, sends)
	}
	if st := getShareState(t, s, sess); st.Camera.Preview || sends != 2 {
		t.Fatalf("重试成功应清理 preview: %+v sends=%d", st.Camera, sends)
	}

	// 旧前端无 viewerId 开启：无租约观看者，不误停。
	s.noteCameraPreview("t1", "d1", true, "back", "")
	now = now.Add(10 * time.Minute)
	if st := getShareState(t, s, sess); !st.Camera.Preview || sends != 2 {
		t.Fatalf("无 viewerId 预览不应被过期兜底停: %+v sends=%d", st.Camera, sends)
	}
	// 主动停止已清观看者但转发失败（note 未清 preview）：share state 重试停。
	s.cameraLeave("t1", "d1", "viewer-a")
	if st := getShareState(t, s, sess); st.Camera.Preview || sends != 3 {
		t.Fatalf("主动停止转发失败后应可重试停: %+v sends=%d", st.Camera, sends)
	}
}

// 相机观看者全过期但 share state 尚未兜底停时，续租 join 仍接管不重启；
// noteCameraPreview start 登记同样续租。
func TestShareCameraViewerLeaseRenewAfterExpiry(t *testing.T) {
	s, _, sess := shareTestServer(t)
	now := time.Now()
	s.share().now = func() time.Time { return now }
	sends := 0
	s.share().sendCameraStop = func(deviceID, facing string) error { sends++; return nil }

	s.noteCameraPreview("t1", "d1", true, "back", "viewer-a")
	now = now.Add(viewerLeaseTTL + time.Second)
	if joined, viewers := s.cameraJoin("t1", "d1", "back", "viewer-a", false); !joined || viewers != 1 {
		t.Fatalf("过期后未兜底停时续租应接管，实际 joined=%v viewers=%d", joined, viewers)
	}
	if st := getShareState(t, s, sess); !st.Camera.Preview || st.Camera.Viewers != 1 || sends != 0 {
		t.Fatalf("续租后不应兜底停: %+v sends=%d", st.Camera, sends)
	}
	now = now.Add(40 * time.Second)
	s.noteCameraPreview("t1", "d1", true, "front", "viewer-a") // 切换朝向 start 续租
	now = now.Add(40 * time.Second)
	if st := getShareState(t, s, sess); !st.Camera.Preview || st.Camera.Facing != "front" || st.Camera.Viewers != 1 || sends != 0 {
		t.Fatalf("note start 续租后不应兜底停: %+v sends=%d", st.Camera, sends)
	}
}

// 相机观看者过期定时器主动停预览：不轮询 share state，租约到期后
// 定时器自己下发 camera_preview_stop；下发失败按重试间隔再试，
// 成功后不再重复下发。无 viewerId 开启不设定时器、不误停。
func TestShareCameraViewerLeaseTimerStopsPreview(t *testing.T) {
	s, _, _ := shareTestServer(t)
	st := s.share()
	st.cameraLeaseTTL = 30 * time.Millisecond
	st.cameraRetryDelay = 30 * time.Millisecond
	sends := 0
	var mu sync.Mutex
	st.sendCameraStop = func(deviceID, facing string) error {
		mu.Lock()
		defer mu.Unlock()
		sends++
		if sends == 1 {
			return errors.New("device offline")
		}
		return nil
	}
	sendCount := func() int { mu.Lock(); defer mu.Unlock(); return sends }
	previewOn := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		cam := st.cameras["d1"]
		return cam != nil && cam.preview
	}

	s.noteCameraPreview("t1", "d1", true, "back", "viewer-a")
	// 不调用 getShareState/cameraShareSnapshot：只等定时器主动停+重试。
	deadline := time.Now().Add(2 * time.Second)
	for previewOn() || sendCount() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("定时器应主动停预览并失败重试: preview=%v sends=%d", previewOn(), sendCount())
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if sendCount() != 2 {
		t.Fatalf("停成功后不应重复下发，实际 sends=%d", sendCount())
	}

	// 无 viewerId 旧前端开启：无租约定时器，不误停。
	s.noteCameraPreview("t1", "d1", true, "back", "")
	time.Sleep(100 * time.Millisecond)
	if !previewOn() || sendCount() != 2 {
		t.Fatalf("无 viewerId 预览不应被定时器停: preview=%v sends=%d", previewOn(), sendCount())
	}
	s.noteCameraPreview("t1", "d1", false, "back", "")
}

// share state 音频计数前 prune 过期租约；采集观看者全过期不直接停设备，
// audio 仍 active，续租 join 后计数恢复。
func TestShareAudioViewerLeaseExpiryPruned(t *testing.T) {
	s, _, sess := shareTestServer(t)
	// captureAudioJoin 查设备在线：离线残留会被清掉不恒成功，
	// 本测试验在线续租/prune，必须先注册在线设备。
	startFakeShareDevice(t, s)
	now := time.Now()
	s.capture().now = func() time.Time { return now }

	s.noteCaptureOpViewer("t1", "d1", "audio_start", true, true, []byte(`{"started":true}`), "viewer-a")
	if !s.captureAudioJoin("t1", "d1", "viewer-b") {
		t.Fatal("B 应加入音频观看者")
	}
	if st := getShareState(t, s, sess); !st.Audio.Active || st.Audio.Viewers != 2 {
		t.Fatalf("音频观看者应为 2: %+v", st.Audio)
	}
	now = now.Add(viewerLeaseTTL + time.Second)
	if st := getShareState(t, s, sess); !st.Audio.Active || st.Audio.Viewers != 0 {
		t.Fatalf("全过期应 prune 计数归零但不直接停音频: %+v", st.Audio)
	}
	if !s.captureAudioJoin("t1", "d1", "viewer-a") {
		t.Fatal("音频仍在采时续租 join 应成功")
	}
	if st := getShareState(t, s, sess); !st.Audio.Active || st.Audio.Viewers != 1 {
		t.Fatalf("续租后音频观看者应为 1: %+v", st.Audio)
	}
}

// 旧无会话记录：同租户可见进度 mine=false，但谁都不能取消
// （发起浏览器未知，不能让同租户他人冒领取消权）。
func TestShareLegacyNoSessionTransferNotCancellable(t *testing.T) {
	resetRelayGlobals(t)
	s, _, sess := shareTestServer(t)
	startRelayFetchJob("legacy-paste", "browser:t1\x00u1", "files_paste", "d1", "a.txt")
	recordRelayUpload("legacy-up", "browser:t1\x00u1", "art-legacy", 100, "d1", "b.bin")

	state := getShareState(t, s, sess)
	seen := map[string]bool{}
	for _, tr := range state.Transfers {
		seen[tr.ID] = tr.Mine
	}
	if mine, ok := seen["legacy-paste"]; !ok || mine {
		t.Fatalf("旧记录应可见 mine=false: %+v", state.Transfers)
	}
	if mine, ok := seen["legacy-up"]; !ok || mine {
		t.Fatalf("旧上传记录应可见 mine=false: %+v", state.Transfers)
	}
	for _, body := range []string{`{"kind":"paste","id":"legacy-paste"}`, `{"kind":"upload","id":"legacy-up"}`} {
		rec := httptest.NewRecorder()
		s.handleFilesTransferCancel(rec, httptest.NewRequest(http.MethodPost, "/api/files/transfer/cancel", strings.NewReader(body)), sess)
		if !strings.Contains(rec.Body.String(), `"cancelled":false`) {
			t.Fatalf("旧无会话记录 %s 不应可取消: %s", body, rec.Body.String())
		}
	}
	if relayCancelled("art-legacy") {
		t.Fatal("旧上传记录不应被标记取消")
	}
}

// camera preview / audio / share talk honoring 请求体 deviceId：
// 带目标 deviceId 时按该设备启停/续租/占用（防切设备竞态误停误续
// 会话当前新设备），不带按会话当前设备，跨租户 deviceId 拒绝。
func TestMediaHandlersHonorDeviceID(t *testing.T) {
	s, st, sess := shareTestServer(t)
	if err := st.CreateDevice(store.Device{ID: "d2", TenantID: "t1", Name: "卧室", PubKeyB64: "pk2"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDevice(store.Device{ID: "d3", TenantID: "t2", Name: "他人", PubKeyB64: "pk3"}); err != nil {
		t.Fatal(err)
	}
	dev1 := startFakeShareDeviceID(t, s, "d1")
	dev2 := startFakeShareDeviceID(t, s, "d2")
	// 会话当前设备为 d1（首台在线）；以下带 deviceId=d2 的指令不得落到 d1。

	post := func(handler func(http.ResponseWriter, *http.Request, *auth.Session), url, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodPost, url, strings.NewReader(body)), sess)
		return rec
	}

	// 相机预览：d2 开启、续租 join 不重复 start、d2 停止；d1 全程无指令。
	if rec := post(s.handleCameraPreview, "/api/camera/preview", `{"on":true,"fps":4,"facing":"back","viewerId":"viewer-a","deviceId":"d2"}`); rec.Code != http.StatusOK {
		t.Fatalf("d2 preview on: %d %s", rec.Code, rec.Body.String())
	}
	if dev2.count("camera_preview_start") != 1 || dev1.count("camera_preview_start") != 0 {
		t.Fatalf("preview start 应只发 d2: d1=%d d2=%d", dev1.count("camera_preview_start"), dev2.count("camera_preview_start"))
	}
	if st := getShareState(t, s, sess); st.DeviceID != "d1" || st.Camera.Preview {
		t.Fatalf("当前设备 d1 不应显示 d2 的预览: %+v", st.Camera)
	}
	rec := post(s.handleCameraPreview, "/api/camera/preview", `{"on":true,"fps":4,"facing":"back","viewerId":"viewer-a","deviceId":"d2"}`)
	if !strings.Contains(rec.Body.String(), `"shared":true`) || dev2.count("camera_preview_start") != 1 {
		t.Fatalf("d2 续租应 join 不重复 start: %s starts=%d", rec.Body.String(), dev2.count("camera_preview_start"))
	}
	if rec := post(s.handleCameraPreview, "/api/camera/preview", `{"on":false,"viewerId":"viewer-a","deviceId":"d2"}`); rec.Code != http.StatusOK {
		t.Fatalf("d2 preview off: %d %s", rec.Code, rec.Body.String())
	}
	if dev2.count("camera_preview_stop") != 1 || dev1.count("camera_preview_stop") != 0 {
		t.Fatalf("preview stop 应只发 d2: d1=%d d2=%d", dev1.count("camera_preview_stop"), dev2.count("camera_preview_stop"))
	}
	if rec := post(s.handleCameraPreview, "/api/camera/preview", `{"on":true,"viewerId":"viewer-a","deviceId":"d3"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("跨租户 deviceId preview 应 404: %d %s", rec.Code, rec.Body.String())
	}

	// 音频：d2 start、续租 join 不重复 start、d2 stop；d1 无指令。
	audio := func(op, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleAudioControl(rec, httptest.NewRequest(http.MethodPost, "/api/audio/"+op, strings.NewReader(body)), sess, op)
		return rec
	}
	if rec := audio("start", `{"source":"mic","viewerId":"viewer-a","deviceId":"d2"}`); rec.Code != http.StatusOK {
		t.Fatalf("d2 audio start: %d %s", rec.Code, rec.Body.String())
	}
	if dev2.count("audio_start") != 1 || dev1.count("audio_start") != 0 {
		t.Fatalf("audio start 应只发 d2: d1=%d d2=%d", dev1.count("audio_start"), dev2.count("audio_start"))
	}
	if rec := audio("start", `{"source":"mic","viewerId":"viewer-a","deviceId":"d2"}`); !strings.Contains(rec.Body.String(), `"shared":true`) || dev2.count("audio_start") != 1 {
		t.Fatalf("d2 音频续租应 join 不重复 start: %s starts=%d", rec.Body.String(), dev2.count("audio_start"))
	}
	if rec := audio("stop", `{"viewerId":"viewer-a","deviceId":"d2"}`); rec.Code != http.StatusOK {
		t.Fatalf("d2 audio stop: %d %s", rec.Code, rec.Body.String())
	}
	if dev2.count("audio_stop") != 1 || dev1.count("audio_stop") != 0 {
		t.Fatalf("audio stop 应只发 d2: d1=%d d2=%d", dev1.count("audio_stop"), dev2.count("audio_stop"))
	}
	if rec := audio("start", `{"viewerId":"viewer-a","deviceId":"d3"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("跨租户 deviceId audio 应 404: %d %s", rec.Code, rec.Body.String())
	}
	// 不带 deviceId 按会话当前设备 d1。
	if rec := audio("start", `{"source":"mic","viewerId":"viewer-a"}`); rec.Code != http.StatusOK || dev1.count("audio_start") != 1 {
		t.Fatalf("无 deviceId audio start 应发当前设备 d1: %d %s d1starts=%d", rec.Code, rec.Body.String(), dev1.count("audio_start"))
	}
	if rec := audio("stop", `{"viewerId":"viewer-a"}`); rec.Code != http.StatusOK || dev1.count("audio_stop") != 1 {
		t.Fatalf("无 deviceId audio stop 应发当前设备 d1: %d %s", rec.Code, rec.Body.String())
	}

	// 对讲：d2 占用不挡 d1（当前设备）占用；带 deviceId 释放只释放 d2。
	if rec := post(s.handleShareTalk, "/api/share/talk", `{"viewerId":"viewer-a","on":true,"deviceId":"d2"}`); rec.Code != http.StatusOK {
		t.Fatalf("d2 talk on: %d %s", rec.Code, rec.Body.String())
	}
	if st := getShareState(t, s, sess); st.Talk.Active {
		t.Fatal("d2 对讲占用不应显示到当前设备 d1")
	}
	if rec := post(s.handleShareTalk, "/api/share/talk", `{"viewerId":"viewer-b","on":true}`); rec.Code != http.StatusOK {
		t.Fatalf("d1 talk on 应与 d2 互不干扰: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(s.handleShareTalk, "/api/share/talk", `{"viewerId":"viewer-a","on":false,"deviceId":"d2"}`); rec.Code != http.StatusOK {
		t.Fatalf("d2 talk off: %d %s", rec.Code, rec.Body.String())
	}
	if st := getShareState(t, s, sess); !st.Talk.Active {
		t.Fatal("释放 d2 不应误释放 d1 对讲")
	}
	if rec := post(s.handleShareTalk, "/api/share/talk", `{"viewerId":"viewer-a","on":true,"deviceId":"d3"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("跨租户 deviceId talk 应 404: %d %s", rec.Code, rec.Body.String())
	}
}
