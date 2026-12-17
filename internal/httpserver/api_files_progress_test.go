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

	initiator := &auth.Session{Token: "token-a", TenantID: "t", UserID: "u"}
	recordRelayUploadFor("up1", browserIdentityOf(initiator), "art1", 1000, "d1", "a.bin")
	addRelayServed("art1", 400)
	addRelayServed("art1", 250)
	addRelayServed("unknown-art", 999) // 未登记制品忽略

	s := &Server{}
	sess := initiator
	req := httptest.NewRequest(http.MethodGet, "/api/files/transfer/progress?kind=upload&id=up1", nil)
	rec := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec, req, sess)
	var j struct {
		OK   bool `json:"ok"`
		Data struct {
			Active bool  `json:"active"`
			Served int64 `json:"served"`
			Size   int64 `json:"size"`
			Mine   bool  `json:"mine"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil || !j.OK || !j.Data.Active || j.Data.Served != 650 || j.Data.Size != 1000 || !j.Data.Mine {
		t.Fatalf("progress = %+v err=%v body=%s", j, err, rec.Body.String())
	}

	// 同租户异会话（同用户另一浏览器）可见进度 mine=false；跨租户不可见。
	other := &auth.Session{Token: "token-b", TenantID: "t", UserID: "u"}
	rec2 := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec2, req, other)
	var j2 struct {
		Data struct {
			Active bool `json:"active"`
			Mine   bool `json:"mine"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &j2)
	if !j2.Data.Active || j2.Data.Mine {
		t.Fatalf("同租户异会话应可见进度 mine=false: %s", rec2.Body.String())
	}
	recCross := httptest.NewRecorder()
	s.handleFilesTransferProgress(recCross, req, &auth.Session{Token: "token-a", TenantID: "other-tenant", UserID: "u"})
	_ = json.Unmarshal(recCross.Body.Bytes(), &j2)
	if j2.Data.Active {
		t.Fatal("跨租户不应看到进度")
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
	sess := &auth.Session{Token: "token-a", TenantID: "t", UserID: "u"}
	otherBrowser := &auth.Session{Token: "token-b", TenantID: "t", UserID: "u"}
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
	idA := browserIdentityOf(sess)
	mediaChunks["up1"] = &mediaUpload{owner: idA.owner, tenant: idA.tenant, sessionHash: idA.sessionHash, spool: &uploadSpool{file: tmp, path: tmp.Name()}}
	mediaChunkMu.Unlock()
	if cancel(otherBrowser, `{"kind":"upload","id":"up1"}`) {
		t.Fatal("同租户异会话不应能取消上传")
	}
	if _, err := os.Stat(tmp.Name()); err != nil {
		t.Fatal("他人取消失败后 spool 应保留、任务继续")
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

	// 服务端→设备段：异会话取消失败不切断，发起会话标记取消后 /dl/ 写入被切断。
	recordRelayUploadFor("up2", idA, "art2", 1000, "d1", "b.bin")
	if cancel(otherBrowser, `{"kind":"upload","id":"up2"}`) || relayCancelled("art2") {
		t.Fatal("同租户异会话不应能取消服务端→设备段上传")
	}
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
	startRelayFetchJobFor("fetch-own", idA, "files_fetch", "d1", "a.bin")
	bindRelayFetchTask("fetch-own", taskID)
	mediaChunkMu.Lock()
	mediaChunks["dev-up"] = &mediaUpload{deviceID: "d1", taskID: taskID, owner: "device:d1", spool: newUploadSpool()}
	mediaChunkMu.Unlock()
	// 无 id 取消也绑发起会话：异会话借无 id 不能误撤发起者的最新抓取。
	if cancel(otherBrowser, `{"kind":"fetch"}`) {
		t.Fatal("异会话无 id 不应能取消他人 fetch")
	}
	if _, ok := mediaLeases.Task(taskID); !ok {
		t.Fatal("异会话取消失败后租约应保留、任务继续")
	}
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
	sess := &auth.Session{Token: "token-a", TenantID: "t", UserID: "u"}
	identity := browserIdentityOf(sess)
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

	recordRelayUploadFor("up9", identity, "art9", 1000, "d1", "c.bin")
	if d := get("/api/files/transfer/progress?kind=upload&id=up9"); d["state"] != "active" {
		t.Fatalf("upload state=%v want active", d["state"])
	}
	finishRelayUpload("up9", true, "")
	if d := get("/api/files/transfer/progress?kind=upload&id=up9"); d["state"] != "done" || d["served"] != float64(1000) {
		t.Fatalf("upload done=%v", d)
	}

	startRelayFetchJobFor("f9", identity, "files_fetch", "d1", "f9.bin")
	finishRelayFetchJob("f9", false, nil, "文件不存在")
	if d := get("/api/files/transfer/progress?kind=fetch&id=f9"); d["state"] != "error" || d["reason"] != "文件不存在" {
		t.Fatalf("fetch error=%v", d)
	}
	startRelayFetchJobFor("f10", identity, "files_fetch", "d1", "f10.bin")
	finishRelayFetchJob("f10", true, map[string]any{"id": "m1", "size": 5}, "")
	d := get("/api/files/transfer/progress?kind=fetch&id=f10")
	res, _ := d["result"].(map[string]any)
	if d["state"] != "done" || res["id"] != "m1" {
		t.Fatalf("fetch done=%v", d)
	}
}

func TestGalleryFetchProgress(t *testing.T) {
	sess := &auth.Session{Token: "token-a", TenantID: "t", UserID: "u"}
	startRelayFetchJobFor("gal1", browserIdentityOf(sess), "gallery_fetch", "d1", "gal1.jpg")
	finishRelayFetchJob("gal1", true, map[string]any{"id": "media-1"}, "")
	defer func() {
		relayProgressMu.Lock()
		delete(relayFetchJobs, "gal1")
		relayProgressMu.Unlock()
	}()

	s := &Server{}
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

// 带 id 取消按任务绑定的 taskID 精确撤销：同设备同 op 有两个抓取时
// 取消较旧的那个，不得误撤最新的（LatestTask 的旧行为）；未绑定
// taskID 的任务取消返回 false 且不退回 LatestTask。
func TestRelayFetchCancelByTaskIDPrecise(t *testing.T) {
	relayProgressMu.Lock()
	relayFetchJobs = map[string]*relayFetchJob{}
	relayProgressMu.Unlock()
	mediaChunkMu.Lock()
	mediaChunks = map[string]*mediaUpload{}
	mediaChunkMu.Unlock()
	t.Cleanup(func() {
		relayProgressMu.Lock()
		relayFetchJobs = map[string]*relayFetchJob{}
		relayProgressMu.Unlock()
		mediaChunkMu.Lock()
		mediaChunks = map[string]*mediaUpload{}
		mediaChunkMu.Unlock()
	})

	s := &Server{}
	sess := &auth.Session{Token: "token-a", TenantID: "t", UserID: "u"}
	identity := browserIdentityOf(sess)
	cancel := func(body string) bool {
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

	// 两个同设备 gallery 抓取：old 先登记先绑定，new 后登记后绑定（最新）。
	startRelayFetchJobFor("gal-old", identity, "gallery_fetch", "d1", "old.jpg")
	oldTask, _, _ := mediaLeases.CreateTask("d1", "gallery_fetch")
	bindRelayFetchTask("gal-old", oldTask)
	startRelayFetchJobFor("gal-new", identity, "gallery_fetch", "d1", "new.jpg")
	newTask, _, _ := mediaLeases.CreateTask("d1", "gallery_fetch")
	bindRelayFetchTask("gal-new", newTask)
	t.Cleanup(func() { mediaLeases.Cancel(newTask) })
	mediaChunkMu.Lock()
	mediaChunks["up-old"] = &mediaUpload{deviceID: "d1", taskID: oldTask, owner: "device:d1", spool: newUploadSpool()}
	mediaChunks["up-new"] = &mediaUpload{deviceID: "d1", taskID: newTask, owner: "device:d1", spool: newUploadSpool()}
	mediaChunkMu.Unlock()

	if !cancel(`{"kind":"gallery","id":"gal-old"}`) {
		t.Fatal("取消 gal-old 应成功")
	}
	if _, ok := mediaLeases.Task(oldTask); ok {
		t.Fatal("gal-old 的租约应撤销")
	}
	if _, ok := mediaLeases.Task(newTask); !ok {
		t.Fatal("gal-new 的租约不应被误撤")
	}
	mediaChunkMu.Lock()
	_, oldChunk := mediaChunks["up-old"]
	_, newChunk := mediaChunks["up-new"]
	mediaChunkMu.Unlock()
	if oldChunk || !newChunk {
		t.Fatalf("分片清理应只删被取消任务的: old=%v new=%v", oldChunk, newChunk)
	}

	// 未绑定 taskID（刚登记未下发）：不退回 LatestTask，newTask 保持。
	startRelayFetchJobFor("gal-unbound", identity, "gallery_fetch", "d1", "unbound.jpg")
	if cancel(`{"kind":"gallery","id":"gal-unbound"}`) {
		t.Fatal("未绑定 taskID 的任务取消应返回 false")
	}
	if _, ok := mediaLeases.Task(newTask); !ok {
		t.Fatal("未绑定取消不得误撤最新租约")
	}

	// fetch（files_fetch）同样精确。
	startRelayFetchJobFor("fetch-a", identity, "files_fetch", "d1", "a.bin")
	taskA, _, _ := mediaLeases.CreateTask("d1", "files_fetch")
	bindRelayFetchTask("fetch-a", taskA)
	startRelayFetchJobFor("fetch-b", identity, "files_fetch", "d1", "b.bin")
	taskB, _, _ := mediaLeases.CreateTask("d1", "files_fetch")
	bindRelayFetchTask("fetch-b", taskB)
	t.Cleanup(func() { mediaLeases.Cancel(taskB) })
	if !cancel(`{"kind":"fetch","id":"fetch-a"}`) {
		t.Fatal("取消 fetch-a 应成功")
	}
	if _, ok := mediaLeases.Task(taskA); ok {
		t.Fatal("fetch-a 租约应撤销")
	}
	if _, ok := mediaLeases.Task(taskB); !ok {
		t.Fatal("fetch-b 租约不应被误撤")
	}
}

// relayAsync 下发前按登记 FIFO 认领待绑定任务并绑定 taskID：
// 先登记的先认领，绑定后不再被认领，其他设备/op 不串。
func TestClaimRelayFetchJobFIFO(t *testing.T) {
	relayProgressMu.Lock()
	relayFetchJobs = map[string]*relayFetchJob{}
	relayProgressMu.Unlock()
	t.Cleanup(func() {
		relayProgressMu.Lock()
		relayFetchJobs = map[string]*relayFetchJob{}
		relayProgressMu.Unlock()
	})
	owner := "browser:t\x00u"
	startRelayFetchJob("c1", owner, "gallery_fetch", "d1", "1.jpg")
	startRelayFetchJob("c2", owner, "gallery_fetch", "d1", "2.jpg")
	startRelayFetchJob("c3", owner, "files_fetch", "d1", "3.bin")
	startRelayFetchJob("c4", owner, "gallery_fetch", "d2", "4.jpg")

	if got := claimRelayFetchJob("d1", "gallery_fetch"); got != "c1" {
		t.Fatalf("首次认领应为 c1，实际 %s", got)
	}
	if !bindRelayFetchTask("c1", "task-1") || bindRelayFetchTask("c1", "task-x") {
		t.Fatal("bind 应只绑一次")
	}
	if got := claimRelayFetchJob("d1", "gallery_fetch"); got != "c2" {
		t.Fatalf("绑定后认领应为 c2，实际 %s", got)
	}
	if got := claimRelayFetchJob("d1", "rec_stop"); got != "" {
		t.Fatalf("无同 op 任务应认领不到，实际 %s", got)
	}
	// injectMediaLease 分配的 _taskId 即绑定值（relayAsync 同路径）。
	args := injectMediaLease("d1", "gallery_fetch", map[string]any{"id": 1})
	m, _ := args.(map[string]any)
	taskID, _ := m["_taskId"].(string)
	if taskID == "" || m["_lease"] == "" {
		t.Fatalf("inject 应带 _taskId/_lease: %v", m)
	}
	t.Cleanup(func() { mediaLeases.Cancel(taskID) })
	if !bindRelayFetchTask(claimRelayFetchJob("d1", "gallery_fetch"), taskID) {
		t.Fatal("认领 c2 并绑定 inject 的 taskID 应成功")
	}
}
