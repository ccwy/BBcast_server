package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/store"
)

func TestRelayUploadProgress(t *testing.T) {
	relayProgressMu.Lock()
	relayProgressByUpload = map[string]*relayUploadProgress{}
	relayProgressByArt = map[string]string{}
	relayProgressMu.Unlock()

	recordRelayUpload("up1", "browser:t\x00u", "art1", 1000, "d1", "a.bin")
	addRelayServed("art1", 400)
	addRelayServed("art1", 250)
	addRelayServed("unknown-art", 999) // 未登记制品忽略

	s := &Server{}
	sess := &auth.Session{TenantID: "t", UserID: "u"}
	req := httptest.NewRequest(http.MethodGet, "/api/files/transfer/progress?kind=upload&id=up1", nil)
	rec := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec, req, sess)
	var j struct {
		OK   bool `json:"ok"`
		Data struct {
			Active bool  `json:"active"`
			Served int64 `json:"served"`
			Size   int64 `json:"size"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil || !j.OK || !j.Data.Active || j.Data.Served != 650 || j.Data.Size != 1000 {
		t.Fatalf("progress = %+v err=%v body=%s", j, err, rec.Body.String())
	}

	// 他人不能查
	other := &auth.Session{TenantID: "t", UserID: "other"}
	rec2 := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec2, req, other)
	var j2 struct {
		Data struct {
			Active bool `json:"active"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &j2)
	if j2.Data.Active {
		t.Fatal("非上传者不应看到进度")
	}

	// 未登记（分片未收完）active=false
	req3 := httptest.NewRequest(http.MethodGet, "/api/files/transfer/progress?kind=upload&id=nope", nil)
	rec3 := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec3, req3, sess)
	_ = json.Unmarshal(rec3.Body.Bytes(), &j2)
	if j2.Data.Active {
		t.Fatal("未登记上传应 active=false")
	}
}

func TestCountingWriter(t *testing.T) {
	rec := httptest.NewRecorder()
	var total int64
	cw := &countingWriter{ResponseWriter: rec, onWrite: func(n int64) { total += n }}
	if _, err := cw.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := cw.Write([]byte("world!")); err != nil {
		t.Fatal(err)
	}
	if total != 11 || rec.Body.String() != "helloworld!" {
		t.Fatalf("total=%d body=%q", total, rec.Body.String())
	}
}

func TestLatestTask(t *testing.T) {
	st := newMediaLeaseStore()
	id1, _, _ := st.CreateTask("dev1", "files_fetch")
	st.Progress(id1, 100)
	id2, _, _ := st.CreateTask("dev1", "files_fetch")
	st.Progress(id2, 200)
	st.CreateTask("dev2", "files_fetch")
	st.CreateTask("dev1", "gallery_fetch")

	task, ok := st.LatestTask("dev1", "files_fetch")
	if !ok || task.ID != id2 || task.Received != 200 {
		t.Fatalf("latest = %+v ok=%v", task, ok)
	}
	if _, ok := st.LatestTask("devX", "files_fetch"); ok {
		t.Fatal("未知设备不应有任务")
	}
}

func TestFilesTransferCancel(t *testing.T) {
	relayProgressMu.Lock()
	relayProgressByUpload = map[string]*relayUploadProgress{}
	relayProgressByArt = map[string]string{}
	relayProgressMu.Unlock()
	mediaChunkMu.Lock()
	mediaChunks = map[string]*mediaUpload{}
	mediaChunkMu.Unlock()

	s := &Server{}
	sess := &auth.Session{TenantID: "t", UserID: "u"}
	cancel := func(sess *auth.Session, body string) bool {
		req := httptest.NewRequest(http.MethodPost, "/api/files/transfer/cancel", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.handleFilesTransferCancel(rec, req, sess)
		var j struct {
			Data struct {
				Cancelled bool `json:"cancelled"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
			t.Fatalf("cancel resp %s err=%v", rec.Body.String(), err)
		}
		return j.Data.Cancelled
	}

	// 分片阶段：删 spool 临时文件；他人不能取消。
	tmp, err := os.CreateTemp(t.TempDir(), "bbcast-media-*")
	if err != nil {
		t.Fatal(err)
	}
	mediaChunkMu.Lock()
	mediaChunks["up1"] = &mediaUpload{owner: "browser:t\x00u", spool: &uploadSpool{file: tmp, path: tmp.Name()}}
	mediaChunkMu.Unlock()
	if cancel(&auth.Session{TenantID: "t", UserID: "other"}, `{"kind":"upload","id":"up1"}`) {
		t.Fatal("他人不应能取消上传")
	}
	if !cancel(sess, `{"kind":"upload","id":"up1"}`) {
		t.Fatal("本人取消分片上传应成功")
	}
	mediaChunkMu.Lock()
	_, exists := mediaChunks["up1"]
	mediaChunkMu.Unlock()
	if exists {
		t.Fatal("取消后分片状态应删除")
	}
	if _, err := os.Stat(tmp.Name()); !os.IsNotExist(err) {
		t.Fatal("取消后 spool 临时文件应删除")
	}

	// 服务端→设备段：标记取消后 /dl/ 写入被切断。
	recordRelayUpload("up2", "browser:t\x00u", "art2", 1000, "d1", "b.bin")
	if !cancel(sess, `{"kind":"upload","id":"up2"}`) || !relayCancelled("art2") {
		t.Fatal("取消应标记制品已取消")
	}
	rec := httptest.NewRecorder()
	cw := &countingWriter{ResponseWriter: rec, cancelled: func() bool { return relayCancelled("art2") }}
	if _, err := cw.Write([]byte("data")); err == nil || rec.Body.Len() != 0 {
		t.Fatalf("已取消制品不应再写出，err=%v body=%q", err, rec.Body.String())
	}

	// fetch 段：撤销租约任务并删已收分片，设备下一片被拒。
	st, err := store.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDevice(store.Device{ID: "d1", TenantID: "t"}); err != nil {
		t.Fatal(err)
	}
	s = &Server{St: st, H: hub.New(), Auth: auth.NewManager(time.Hour)}
	taskID, _, _ := mediaLeases.CreateTask("d1", "files_fetch")
	mediaChunkMu.Lock()
	mediaChunks["dev-up"] = &mediaUpload{deviceID: "d1", taskID: taskID, owner: "device:d1", spool: newUploadSpool()}
	mediaChunkMu.Unlock()
	if !cancel(sess, `{"kind":"fetch"}`) {
		t.Fatal("取消 fetch 应成功")
	}
	if _, ok := mediaLeases.LatestTask("d1", "files_fetch"); ok {
		t.Fatal("取消后租约任务应撤销")
	}
	mediaChunkMu.Lock()
	_, exists = mediaChunks["dev-up"]
	mediaChunkMu.Unlock()
	if exists {
		t.Fatal("取消后设备分片应删除")
	}
}

// 异步完成状态：最后一片/fetch 请求立即返回后，前端轮询 state 收尾，
// 不再阻塞请求等设备完成（反代超时 504 的根因）。
func TestRelayAsyncState(t *testing.T) {
	relayProgressMu.Lock()
	relayProgressByUpload = map[string]*relayUploadProgress{}
	relayProgressByArt = map[string]string{}
	relayFetchJobs = map[string]*relayFetchJob{}
	relayProgressMu.Unlock()

	s := &Server{}
	sess := &auth.Session{TenantID: "t", UserID: "u"}
	get := func(url string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		rec := httptest.NewRecorder()
		s.handleFilesTransferProgress(rec, req, sess)
		var j struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
			t.Fatalf("progress %s err=%v body=%s", url, err, rec.Body.String())
		}
		return j.Data
	}

	recordRelayUpload("up9", "browser:t\x00u", "art9", 1000, "d1", "c.bin")
	if d := get("/api/files/transfer/progress?kind=upload&id=up9"); d["state"] != "active" {
		t.Fatalf("upload state=%v want active", d["state"])
	}
	finishRelayUpload("up9", true, "")
	if d := get("/api/files/transfer/progress?kind=upload&id=up9"); d["state"] != "done" || d["served"] != float64(1000) {
		t.Fatalf("upload done=%v", d)
	}

	startRelayFetchJob("f9", "browser:t\x00u", "files_fetch", "d1", "f9.bin")
	finishRelayFetchJob("f9", false, nil, "文件不存在")
	if d := get("/api/files/transfer/progress?kind=fetch&id=f9"); d["state"] != "error" || d["reason"] != "文件不存在" {
		t.Fatalf("fetch error=%v", d)
	}
	startRelayFetchJob("f10", "browser:t\x00u", "files_fetch", "d1", "f10.bin")
	finishRelayFetchJob("f10", true, map[string]any{"id": "m1", "size": 5}, "")
	d := get("/api/files/transfer/progress?kind=fetch&id=f10")
	res, _ := d["result"].(map[string]any)
	if d["state"] != "done" || res["id"] != "m1" {
		t.Fatalf("fetch done=%v", d)
	}
}

func TestGalleryFetchProgress(t *testing.T) {
	owner := "browser:t\x00u"
	startRelayFetchJob("gal1", owner, "gallery_fetch", "d1", "gal1.jpg")
	finishRelayFetchJob("gal1", true, map[string]any{"id": "media-1"}, "")
	defer func() {
		relayProgressMu.Lock()
		delete(relayFetchJobs, "gal1")
		relayProgressMu.Unlock()
	}()

	s := &Server{}
	sess := &auth.Session{TenantID: "t", UserID: "u"}
	req := httptest.NewRequest(http.MethodGet, "/api/files/transfer/progress?kind=fetch&op=gallery_fetch&id=gal1", nil)
	rec := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec, req, sess)
	var j struct {
		OK   bool `json:"ok"`
		Data struct {
			State  string         `json:"state"`
			Result map[string]any `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil || !j.OK || j.Data.State != "done" || j.Data.Result["id"] != "media-1" {
		t.Fatalf("gallery progress = %+v err=%v body=%s", j, err, rec.Body.String())
	}

	// 设备录音上传 op=rec_stop 合法（录音页轮询上传速度）
	req3 := httptest.NewRequest(http.MethodGet, "/api/files/transfer/progress?kind=fetch&op=rec_stop&id=gal1", nil)
	rec3 := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec3, req3, sess)
	if rec3.Code != http.StatusOK {
		t.Fatalf("rec_stop op status = %d body=%s", rec3.Code, rec3.Body.String())
	}

	// 非法 op 拒绝，不串到别的操作
	req2 := httptest.NewRequest(http.MethodGet, "/api/files/transfer/progress?kind=fetch&op=camera_photo&id=gal1", nil)
	rec2 := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec2, req2, sess)
	if rec2.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad op status = %d body=%s", rec2.Code, rec2.Body.String())
	}
}
