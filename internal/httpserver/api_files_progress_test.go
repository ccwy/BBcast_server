package httpserver

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/artifact"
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
// taskID 的任务取消落 canceled 且不退回 LatestTask 误撤他人租约。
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

	// 未绑定 taskID（刚登记未下发）：取消落 canceled，不退回
	// LatestTask，newTask 保持；迟到完成回调不覆盖 canceled。
	startRelayFetchJobFor("gal-unbound", identity, "gallery_fetch", "d1", "unbound.jpg")
	if !cancel(`{"kind":"gallery","id":"gal-unbound"}`) {
		t.Fatal("未绑定 taskID 的任务取消应成功落 canceled")
	}
	if _, ok := mediaLeases.Task(newTask); !ok {
		t.Fatal("未绑定取消不得误撤最新租约")
	}
	finishRelayFetchJob("gal-unbound", true, map[string]any{"id": "x"}, "")
	relayProgressMu.Lock()
	unboundState := relayFetchJobs["gal-unbound"].state
	galOldState := relayFetchJobs["gal-old"].state
	relayProgressMu.Unlock()
	if unboundState != "canceled" || galOldState != "canceled" {
		t.Fatalf("取消后状态应为 canceled: unbound=%s old=%s", unboundState, galOldState)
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

// relayAsync 精确认领：A/B 两个 handler goroutine 先后登记、逆序
// relay 时，各自认领自己登记的任务，不按 FIFO 串绑；同 goroutine
// 多条取最新登记；认领后不可重复认领；inject 的 _taskId 绑定到
// 认领到的任务。
func TestClaimRelayFetchJobPrecise(t *testing.T) {
	relayProgressMu.Lock()
	relayFetchJobs = map[string]*relayFetchJob{}
	relayProgressMu.Unlock()
	t.Cleanup(func() {
		relayProgressMu.Lock()
		relayFetchJobs = map[string]*relayFetchJob{}
		relayProgressMu.Unlock()
	})
	identity := browserIdentityOf(&auth.Session{Token: "token-a", TenantID: "t", UserID: "u"})

	// 两个 goroutine 各登记一条后等待，逆序认领（B 先 relay）：
	// FIFO 会把 A 的任务给 B，精确配对必须各得其主。
	type claimReq struct {
		registered chan struct{}
		goClaim    chan struct{}
		claimed    chan string
	}
	run := func(jobID string) *claimReq {
		c := &claimReq{make(chan struct{}), make(chan struct{}), make(chan string, 1)}
		go func() {
			startRelayFetchJobFor(jobID, identity, "gallery_fetch", "d1", jobID+".jpg")
			close(c.registered)
			<-c.goClaim
			c.claimed <- claimRelayFetchJob("d1", "gallery_fetch")
		}()
		return c
	}
	a, b := run("claim-a"), run("claim-b")
	<-a.registered
	<-b.registered
	close(b.goClaim)
	if got := <-b.claimed; got != "claim-b" {
		t.Fatalf("B 逆序认领应得自己的 claim-b，实际 %s（FIFO 串绑）", got)
	}
	close(a.goClaim)
	if got := <-a.claimed; got != "claim-a" {
		t.Fatalf("A 认领应得自己的 claim-a，实际 %s", got)
	}
	// 已认领不可重复认领（本 goroutine 无登记，更认领不到）。
	if got := claimRelayFetchJob("d1", "gallery_fetch"); got != "" {
		t.Fatalf("无本 goroutine 登记应认领不到，实际 %s", got)
	}

	// 同 goroutine 顺序登记两条（登记→relay→登记→relay 的等价
	// 形态）：认领取最新登记，绑定后下一条。
	startRelayFetchJobFor("claim-c1", identity, "files_fetch", "d1", "1.bin")
	if got := claimRelayFetchJob("d1", "files_fetch"); got != "claim-c1" {
		t.Fatalf("首次认领应为 claim-c1，实际 %s", got)
	}
	startRelayFetchJobFor("claim-c2", identity, "files_fetch", "d1", "2.bin")
	if got := claimRelayFetchJob("d1", "files_fetch"); got != "claim-c2" {
		t.Fatalf("第二次认领应为 claim-c2，实际 %s", got)
	}
	if got := claimRelayFetchJob("d1", "rec_stop"); got != "" {
		t.Fatalf("无同 op 任务应认领不到，实际 %s", got)
	}
	// injectMediaLease 分配的 _taskId 即绑定值（relayAsync 同路径），只绑一次。
	args := injectMediaLease("d1", "files_fetch", map[string]any{"path": "/x.bin"})
	m, _ := args.(map[string]any)
	taskID, _ := m["_taskId"].(string)
	if taskID == "" || m["_lease"] == "" {
		t.Fatalf("inject 应带 _taskId/_lease: %v", m)
	}
	t.Cleanup(func() { mediaLeases.Cancel(taskID) })
	if !bindRelayFetchTask("claim-c2", taskID) || bindRelayFetchTask("claim-c2", "task-x") {
		t.Fatal("bind 应只绑一次")
	}
	// 显式 jobID 认领：设备/op 不符或已认领都拒绝。
	startRelayFetchJobFor("claim-d", identity, "gallery_fetch", "d1", "d.jpg")
	if claimRelayFetchJobByID("claim-d", "d2", "gallery_fetch") || claimRelayFetchJobByID("claim-d", "d1", "files_fetch") {
		t.Fatal("显式认领设备/op 不符应拒绝")
	}
	if !claimRelayFetchJobByID("claim-d", "d1", "gallery_fetch") || claimRelayFetchJobByID("claim-d", "d1", "gallery_fetch") {
		t.Fatal("显式认领应成功一次、重复拒绝")
	}
}

// 传输 ID 防覆盖：同 ID 被另一会话（同租户异浏览器）或跨租户登记时
// 拒绝且保留原任务/原上传记录；同会话进行中重复登记也拒绝；
// 同会话终态后同 ID 重试允许覆盖。文件/相册传输绑发起浏览器，
// B 只能看进度，不能靠撞 ID 覆盖 A 的任务。
func TestRelayTransferIDAntiOverwrite(t *testing.T) {
	resetRelayGlobals(t)
	a := browserIdentityOf(&auth.Session{Token: "token-a", TenantID: "t", UserID: "u"})
	b := browserIdentityOf(&auth.Session{Token: "token-b", TenantID: "t", UserID: "u"})
	cross := browserIdentityOf(&auth.Session{Token: "token-a", TenantID: "t2", UserID: "u"})

	if !startRelayFetchJobFor("dup-fetch", a, "gallery_fetch", "d1", "a.jpg") {
		t.Fatal("首次登记应成功")
	}
	if startRelayFetchJobFor("dup-fetch", b, "gallery_fetch", "d1", "b.jpg") {
		t.Fatal("同租户异会话同 ID 登记应拒绝")
	}
	if startRelayFetchJobFor("dup-fetch", cross, "gallery_fetch", "d1", "c.jpg") {
		t.Fatal("跨租户同 ID 登记应拒绝")
	}
	if startRelayFetchJobFor("dup-fetch", a, "files_fetch", "d1", "a2.bin") {
		t.Fatal("同会话进行中同 ID 重复登记应拒绝")
	}
	relayProgressMu.Lock()
	job := relayFetchJobs["dup-fetch"]
	relayProgressMu.Unlock()
	if job.name != "a.jpg" || job.op != "gallery_fetch" || job.sessionHash != a.sessionHash {
		t.Fatalf("原任务应保留不变: %+v", job)
	}
	// 终态后异会话仍拒绝（结果可见性不被顶掉），同会话重试允许。
	finishRelayFetchJob("dup-fetch", true, map[string]any{"id": "m1"}, "")
	if startRelayFetchJobFor("dup-fetch", b, "gallery_fetch", "d1", "b.jpg") {
		t.Fatal("终态后异会话同 ID 登记仍应拒绝")
	}
	if !startRelayFetchJobFor("dup-fetch", a, "gallery_fetch", "d1", "a-retry.jpg") {
		t.Fatal("同会话终态后同 ID 重试应允许")
	}

	if !recordRelayUploadFor("dup-up", a, "art-a", 1000, "d1", "a.bin") {
		t.Fatal("首次上传登记应成功")
	}
	addRelayServed("art-a", 400)
	if recordRelayUploadFor("dup-up", b, "art-b", 2000, "d1", "b.bin") {
		t.Fatal("同租户异会话同 upload ID 登记应拒绝")
	}
	if recordRelayUploadFor("dup-up", cross, "art-c", 2000, "d1", "c.bin") {
		t.Fatal("跨租户同 upload ID 登记应拒绝")
	}
	if recordRelayUploadFor("dup-up", a, "art-a2", 2000, "d1", "a2.bin") {
		t.Fatal("同会话进行中同 upload ID 重复登记应拒绝")
	}
	relayProgressMu.Lock()
	up := relayProgressByUpload["dup-up"]
	artMapped := relayProgressByArt["art-a"]
	_, artB := relayProgressByArt["art-b"]
	relayProgressMu.Unlock()
	if up.artifactID != "art-a" || up.served != 400 || up.name != "a.bin" || artMapped != "dup-up" || artB {
		t.Fatalf("原上传记录与制品映射应保留: %+v mapped=%s artB=%v", up, artMapped, artB)
	}
	finishRelayUpload("dup-up", true, "")
	if recordRelayUploadFor("dup-up", b, "art-b", 2000, "d1", "b.bin") {
		t.Fatal("终态后异会话同 upload ID 登记仍应拒绝")
	}
	if !recordRelayUploadFor("dup-up", a, "art-a2", 2000, "d1", "a2.bin") {
		t.Fatal("同会话终态后同 upload ID 重试应允许")
	}
}

// fetch/gallery/upload 取消落 canceled：轮询 state=canceled，
// 迟到完成回调不覆盖；分片阶段取消也有 canceled 记录可轮询。
func TestRelayCancelLandsCanceledState(t *testing.T) {
	resetRelayGlobals(t)
	s := &Server{}
	sess := &auth.Session{Token: "token-a", TenantID: "t", UserID: "u"}
	identity := browserIdentityOf(sess)
	cancel := func(body string) bool {
		rec := httptest.NewRecorder()
		s.handleFilesTransferCancel(rec, httptest.NewRequest(http.MethodPost, "/api/files/transfer/cancel", strings.NewReader(body)), sess)
		var j struct {
			Data struct {
				Cancelled bool `json:"cancelled"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
			t.Fatalf("cancel %s err=%v body=%s", body, err, rec.Body.String())
		}
		return j.Data.Cancelled
	}
	progressState := func(url string) string {
		rec := httptest.NewRecorder()
		s.handleFilesTransferProgress(rec, httptest.NewRequest(http.MethodGet, url, nil), sess)
		var j struct {
			Data struct {
				State string `json:"state"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
			t.Fatalf("progress %s err=%v body=%s", url, err, rec.Body.String())
		}
		return j.Data.State
	}

	// fetch 已绑定租约取消 -> canceled，租约撤销，迟到 error 不覆盖。
	startRelayFetchJobFor("cx-fetch", identity, "files_fetch", "d1", "a.bin")
	taskID, _, _ := mediaLeases.CreateTask("d1", "files_fetch")
	bindRelayFetchTask("cx-fetch", taskID)
	if !cancel(`{"kind":"fetch","id":"cx-fetch"}`) {
		t.Fatal("fetch 取消应成功")
	}
	if st := progressState("/api/files/transfer/progress?kind=fetch&id=cx-fetch"); st != "canceled" {
		t.Fatalf("fetch 取消后 state 应为 canceled，实际 %s", st)
	}
	finishRelayFetchJob("cx-fetch", false, nil, "device error")
	if st := progressState("/api/files/transfer/progress?kind=fetch&id=cx-fetch"); st != "canceled" {
		t.Fatalf("迟到完成回调不应覆盖 canceled，实际 %s", st)
	}
	if cancel(`{"kind":"fetch","id":"cx-fetch"}`) {
		t.Fatal("已 canceled 重复取消应返回 false")
	}

	// gallery 未下发绑定取消 -> canceled（relayAsync 不再下发见下个测试）。
	startRelayFetchJobFor("cx-gal", identity, "gallery_fetch", "d1", "a.jpg")
	if !cancel(`{"kind":"gallery","id":"cx-gal"}`) {
		t.Fatal("gallery 取消应成功")
	}
	if st := progressState("/api/files/transfer/progress?kind=fetch&op=gallery_fetch&id=cx-gal"); st != "canceled" {
		t.Fatalf("gallery 取消后 state 应为 canceled，实际 %s", st)
	}

	// upload 服务端→设备段取消 -> canceled，迟到 done 不覆盖。
	recordRelayUploadFor("cx-up", identity, "art-cx", 1000, "d1", "b.bin")
	if !cancel(`{"kind":"upload","id":"cx-up"}`) {
		t.Fatal("upload 取消应成功")
	}
	if st := progressState("/api/files/transfer/progress?kind=upload&id=cx-up"); st != "canceled" {
		t.Fatalf("upload 取消后 state 应为 canceled，实际 %s", st)
	}
	finishRelayUpload("cx-up", true, "")
	if st := progressState("/api/files/transfer/progress?kind=upload&id=cx-up"); st != "canceled" {
		t.Fatalf("迟到 done 不应覆盖 canceled，实际 %s", st)
	}

	// upload 分片阶段取消 -> spool 删除且落 canceled 记录。
	mediaChunkMu.Lock()
	mediaChunks["cx-chunk"] = &mediaUpload{
		owner: identity.owner, tenant: identity.tenant, sessionHash: identity.sessionHash,
		name: "c.bin", spool: newUploadSpool(),
	}
	mediaChunkMu.Unlock()
	if !cancel(`{"kind":"upload","id":"cx-chunk"}`) {
		t.Fatal("分片阶段取消应成功")
	}
	if st := progressState("/api/files/transfer/progress?kind=upload&id=cx-chunk"); st != "canceled" {
		t.Fatalf("分片取消后 state 应为 canceled，实际 %s", st)
	}
	// 同会话同 ID 重传：canceled 记录可被新登记覆盖。
	if !recordRelayUploadFor("cx-chunk", identity, "art-cx2", 10, "d1", "c.bin") {
		t.Fatal("取消后同会话同 ID 重传登记应允许")
	}
}

// relayAsync 交错下发精确认领：A/B 登记后逆序 relay，设备收到的
// 每条指令 _taskId 必须绑到发起它的任务；撞 ID 登记被拒的请求
// relayAsync 不下发、不回调完成、不动原任务。
func TestRelayAsyncPreciseBindingAndDuplicateID(t *testing.T) {
	resetRelayGlobals(t)
	s, _, sess := shareTestServer(t)
	dev := startFakeShareDevice(t, s)
	identity := browserIdentityOf(sess)

	type req struct {
		registered chan struct{}
		goRelay    chan struct{}
		done       chan bool
	}
	run := func(jobID, path string) *req {
		r := &req{make(chan struct{}), make(chan struct{}), make(chan bool, 1)}
		go func() {
			startRelayFetchJobFor(jobID, identity, "files_fetch", "d1", path)
			close(r.registered)
			<-r.goRelay
			s.relayAsync("d1", "files_fetch", map[string]any{"path": path}, 5000,
				func(ok bool, data map[string]any, reason string) {
					finishRelayFetchJob(jobID, ok, data, reason)
					r.done <- ok
				})
		}()
		return r
	}
	a, b := run("bind-a", "/a.bin"), run("bind-b", "/b.bin")
	<-a.registered
	<-b.registered
	close(b.goRelay) // B 先下发：FIFO 会把 B 的租约绑到 A 的任务
	close(a.goRelay)
	if !<-a.done || !<-b.done {
		t.Fatal("两条 fetch 都应成功完成")
	}
	ops, args := dev.frames()
	if len(ops) != 2 {
		t.Fatalf("设备应收到 2 条指令，实际 %v", ops)
	}
	relayProgressMu.Lock()
	taskA, taskB := relayFetchJobs["bind-a"].taskID, relayFetchJobs["bind-b"].taskID
	relayProgressMu.Unlock()
	if taskA == "" || taskB == "" || taskA == taskB {
		t.Fatalf("两任务应各绑不同 taskID: a=%s b=%s", taskA, taskB)
	}
	for _, arg := range args {
		switch arg["path"] {
		case "/a.bin":
			if arg["_taskId"] != taskA {
				t.Fatalf("/a.bin 指令 _taskId=%v 应绑 bind-a 的 %s", arg["_taskId"], taskA)
			}
		case "/b.bin":
			if arg["_taskId"] != taskB {
				t.Fatalf("/b.bin 指令 _taskId=%v 应绑 bind-b 的 %s（串绑）", arg["_taskId"], taskB)
			}
		default:
			t.Fatalf("未知指令参数 %v", arg)
		}
	}

	// 撞 ID：另一会话登记同 ID 被拒后 relayAsync 不下发、不回调，
	// 原任务保持 active 不被覆盖。
	startRelayFetchJobFor("victim", identity, "gallery_fetch", "d1", "victim.jpg")
	other := browserIdentityOf(&auth.Session{Token: "token-b", TenantID: "t1", UserID: "u1"})
	before := dev.count("gallery_fetch")
	doneCalled := make(chan struct{}, 1)
	go func() {
		if startRelayFetchJobFor("victim", other, "gallery_fetch", "d1", "evil.jpg") {
			t.Error("异会话撞 ID 登记应被拒")
		}
		s.relayAsync("d1", "gallery_fetch", map[string]any{"id": 99}, 5000,
			func(ok bool, data map[string]any, reason string) {
				finishRelayFetchJob("victim", ok, data, reason)
				doneCalled <- struct{}{}
			})
		doneCalled <- struct{}{} // relayAsync 同步返回即到这里；真下发时 done 也会再发一次
	}()
	<-doneCalled
	time.Sleep(100 * time.Millisecond)
	if dev.count("gallery_fetch") != before {
		t.Fatal("撞 ID 的 relayAsync 不应向设备下发")
	}
	select {
	case <-doneCalled:
		t.Fatal("撞 ID 的 relayAsync 不应回调完成覆盖原任务")
	default:
	}
	relayProgressMu.Lock()
	victim := relayFetchJobs["victim"]
	relayProgressMu.Unlock()
	if victim.state != "active" || victim.name != "victim.jpg" || victim.taskID != "" {
		t.Fatalf("原任务应保持不变: %+v", victim)
	}
}

// 传输登记撞 ID（另一浏览器进行中同 ID）各入口回 409 且不下发设备：
// 相册抓取/文件抓取/粘贴/设备录音停止/文件上传；上传撞 ID 还清掉
// 本次刚建制品（元数据+内容），原任务记录不被 finish 误标终态。
func TestTransferRegisterConflict409(t *testing.T) {
	resetRelayGlobals(t)
	s, st, sess := shareTestServer(t)
	dev := startFakeShareDevice(t, s)
	other := browserIdentityOf(&auth.Session{Token: "token-b", TenantID: "t1", UserID: "u1"})
	for _, id := range []string{"conflict-gallery", "conflict-fetch", "conflict-paste", "conflict-rec"} {
		if !startRelayFetchJobFor(id, other, "files_fetch", "d1", "old.bin") {
			t.Fatalf("预登记 %s 应成功", id)
		}
	}
	cases := []struct {
		name    string
		handler func(http.ResponseWriter, *http.Request, *auth.Session)
		url     string
		body    string
	}{
		{"gallery", s.handleGalleryFetch, "/api/gallery/fetch", `{"id":1,"fetchId":"conflict-gallery","name":"a.jpg"}`},
		{"fetch", s.handleFileFetch, "/api/files/fetch", `{"path":"/sdcard/a.txt","id":"conflict-fetch"}`},
		{"paste", s.handleFilePaste, "/api/files/paste", `{"id":"conflict-paste","mode":"copy","paths":["/sdcard/a.txt"],"dest":"/sdcard/Download"}`},
		{"rec_stop", s.handleRecordingStop, "/api/recordings/stop", `{"mode":"device","fetchId":"conflict-rec"}`},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		c.handler(rec, httptest.NewRequest(http.MethodPost, c.url, strings.NewReader(c.body)), sess)
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s 撞 ID 应 409，实际 %d %s", c.name, rec.Code, rec.Body.String())
		}
	}
	for _, op := range []string{"gallery_fetch", "files_fetch", "files_paste", "rec_stop"} {
		if dev.count(op) != 0 {
			t.Fatalf("撞 ID 不应下发 %s，实际 %d", op, dev.count(op))
		}
	}

	art, err := artifact.New(filepath.Join(t.TempDir(), "artifacts"), filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	s.Art = art
	if !recordRelayUploadFor("conflict-up", other, "art-other", 100, "d1", "old.bin") {
		t.Fatal("预登记上传应成功")
	}
	body := "hello-conflict"
	rec := httptest.NewRecorder()
	s.handleFileUpload(rec, httptest.NewRequest(http.MethodPost,
		"/api/files/upload?path=/sdcard&name=new.bin&upload=conflict-up&finish=1",
		strings.NewReader(body)), sess)
	if rec.Code != http.StatusConflict {
		t.Fatalf("上传撞 ID 应 409，实际 %d %s", rec.Code, rec.Body.String())
	}
	if dev.count("files_write_url") != 0 {
		t.Fatal("上传撞 ID 不应下发 files_write_url")
	}
	sum := sha256.Sum256([]byte(body))
	sha := hex.EncodeToString(sum[:])
	if st.ArtifactSHAReferenced(sha, "") || art.Exists(sha) {
		t.Fatal("上传撞 ID 应清掉本次制品元数据与内容")
	}
	relayProgressMu.Lock()
	p := relayProgressByUpload["conflict-up"]
	relayProgressMu.Unlock()
	if p == nil || p.artifactID != "art-other" || p.state != "active" || p.cancelled {
		t.Fatalf("原上传任务不应被覆盖/误标终态，实际 %+v", p)
	}
}

// TTL 只删终态：fetch/gallery/paste/upload 进行中超 30 分钟不误删
// （大文件长传输），终态超 TTL 才清、终态未超保留；进度增长刷新
// updated（upload served / fetch received），无增长轮询与终态迟到
// 写入不刷新；超上限淘汰也只动终态、全 active 时不淘汰。
func TestRelayTransferTTLOnlyTerminal(t *testing.T) {
	resetRelayGlobals(t)
	s := &Server{}
	sess := &auth.Session{Token: "token-a", TenantID: "t", UserID: "u"}
	identity := browserIdentityOf(sess)
	old := time.Now().Add(-relayProgressTTL - time.Minute)
	backdateJob := func(id string, at time.Time) {
		relayProgressMu.Lock()
		relayFetchJobs[id].updated = at
		relayProgressMu.Unlock()
	}
	backdateUpload := func(id string, at time.Time) {
		relayProgressMu.Lock()
		relayProgressByUpload[id].updated = at
		relayProgressMu.Unlock()
	}
	jobUpdated := func(id string) (time.Time, bool) {
		relayProgressMu.Lock()
		defer relayProgressMu.Unlock()
		j, ok := relayFetchJobs[id]
		if !ok {
			return time.Time{}, false
		}
		return j.updated, true
	}
	uploadUpdated := func(id string) (time.Time, bool) {
		relayProgressMu.Lock()
		defer relayProgressMu.Unlock()
		p, ok := relayProgressByUpload[id]
		if !ok {
			return time.Time{}, false
		}
		return p.updated, true
	}

	// 进行中四类任务全部回拨超 TTL。
	for id, op := range map[string]string{
		"ttl-fetch": "files_fetch", "ttl-gallery": "gallery_fetch",
		"ttl-paste": "files_paste", "ttl-rec": "rec_stop",
	} {
		if !startRelayFetchJobFor(id, identity, op, "d1", id+".bin") {
			t.Fatalf("登记 %s 应成功", id)
		}
		backdateJob(id, old)
	}
	if !recordRelayUploadFor("ttl-up", identity, "art-ttl", 1000, "d1", "up.bin") {
		t.Fatal("登记 ttl-up 应成功")
	}
	backdateUpload("ttl-up", old)

	// 终态超 TTL 应清，终态未超 TTL 应保留。
	startRelayFetchJobFor("ttl-done-old", identity, "files_fetch", "d1", "a.bin")
	finishRelayFetchJob("ttl-done-old", true, nil, "")
	backdateJob("ttl-done-old", old)
	startRelayFetchJobFor("ttl-err-fresh", identity, "files_fetch", "d1", "b.bin")
	finishRelayFetchJob("ttl-err-fresh", false, nil, "x")
	recordRelayUploadFor("ttl-up-done-old", identity, "art-ttl-old", 10, "d1", "c.bin")
	finishRelayUpload("ttl-up-done-old", true, "")
	backdateUpload("ttl-up-done-old", old)
	recordRelayUploadFor("ttl-up-cancel-fresh", identity, "art-ttl-cancel", 10, "d1", "d.bin")
	if _, ok := markRelayCancelledByUpload("ttl-up-cancel-fresh", identity); !ok {
		t.Fatal("取消 ttl-up-cancel-fresh 应成功")
	}

	// 触发两处清理入口：新登记 fetch 任务 + 新登记上传，
	// 再轮询一次进行中 upload（handler 内也跑 expire）。
	startRelayFetchJobFor("ttl-trigger", identity, "files_fetch", "d1", "t.bin")
	recordRelayUploadFor("ttl-up-trigger", identity, "art-ttl-trigger", 10, "d1", "t2.bin")
	rec := httptest.NewRecorder()
	s.handleFilesTransferProgress(rec, httptest.NewRequest(http.MethodGet,
		"/api/files/transfer/progress?kind=upload&id=ttl-up", nil), sess)
	if !strings.Contains(rec.Body.String(), `"state":"active"`) {
		t.Fatalf("进行中 upload 超 TTL 轮询应仍 active: %s", rec.Body.String())
	}
	for _, id := range []string{"ttl-fetch", "ttl-gallery", "ttl-paste", "ttl-rec", "ttl-err-fresh"} {
		if _, ok := jobUpdated(id); !ok {
			t.Fatalf("任务 %s 不应被 TTL 删除", id)
		}
	}
	if _, ok := jobUpdated("ttl-done-old"); ok {
		t.Fatal("终态 fetch 超 TTL 应被清理")
	}
	if _, ok := uploadUpdated("ttl-up"); !ok {
		t.Fatal("进行中 upload 超 TTL 不应被删除")
	}
	if _, ok := uploadUpdated("ttl-up-cancel-fresh"); !ok {
		t.Fatal("终态 upload 未超 TTL 应保留")
	}
	if _, ok := uploadUpdated("ttl-up-done-old"); ok {
		t.Fatal("终态 upload 超 TTL 应被清理")
	}
	relayProgressMu.Lock()
	_, artOldMapped := relayProgressByArt["art-ttl-old"]
	artMapped := relayProgressByArt["art-ttl"]
	relayProgressMu.Unlock()
	if artOldMapped || artMapped != "ttl-up" {
		t.Fatalf("制品映射应随终态清理、进行中保留: old=%v ttl=%s", artOldMapped, artMapped)
	}

	// upload 进度刷新 updated；终态后迟到写入不计数不刷新。
	addRelayServed("art-ttl", 100)
	if at, _ := uploadUpdated("ttl-up"); !at.After(old) {
		t.Fatal("addRelayServed 应刷新 updated")
	}
	finishRelayUpload("ttl-up", true, "")
	backdateUpload("ttl-up", old)
	addRelayServed("art-ttl", 100)
	relayProgressMu.Lock()
	served := relayProgressByUpload["ttl-up"].served
	relayProgressMu.Unlock()
	if at, _ := uploadUpdated("ttl-up"); !at.Equal(old) || served != 1000 {
		t.Fatalf("终态迟到写入不应计数/刷新: updated=%v served=%d", at, served)
	}

	// fetch 进度刷新 updated：received 增长才刷新，无增长轮询不刷新。
	taskID, _, _ := mediaLeases.CreateTask("d1", "files_fetch")
	t.Cleanup(func() { mediaLeases.Cancel(taskID) })
	if !bindRelayFetchTask("ttl-fetch", taskID) {
		t.Fatal("绑定 ttl-fetch 租约应成功")
	}
	pollFetch := func() {
		rec := httptest.NewRecorder()
		s.handleFilesTransferProgress(rec, httptest.NewRequest(http.MethodGet,
			"/api/files/transfer/progress?kind=fetch&id=ttl-fetch", nil), sess)
		if rec.Code != http.StatusOK {
			t.Fatalf("fetch 轮询 status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	backdateJob("ttl-fetch", old)
	mediaLeases.Progress(taskID, 123)
	pollFetch()
	if at, _ := jobUpdated("ttl-fetch"); !at.After(old) {
		t.Fatal("received 增长应刷新 fetch updated")
	}
	backdateJob("ttl-fetch", old)
	pollFetch() // received 未增长
	if at, _ := jobUpdated("ttl-fetch"); !at.Equal(old) {
		t.Fatal("received 无增长的轮询不应刷新 updated")
	}
	mediaLeases.Progress(taskID, 456)
	pollFetch()
	if at, _ := jobUpdated("ttl-fetch"); !at.After(old) {
		t.Fatal("received 再增长应再刷新 updated")
	}

	// 超上限淘汰只动终态：256 个 active + 2 个终态，expire 后
	// 终态全淘汰、active 一个不少（宁可暂时超上限）。
	resetRelayGlobals(t)
	now := time.Now()
	relayProgressMu.Lock()
	for i := 0; i < relayProgressMax; i++ {
		id := "cap-active-" + strconv.Itoa(i)
		relayProgressByUpload[id] = &relayUploadProgress{state: "active", updated: old}
	}
	relayProgressByUpload["cap-done-1"] = &relayUploadProgress{state: "done", updated: now}
	relayProgressByUpload["cap-done-2"] = &relayUploadProgress{state: "error", updated: now}
	expireRelayProgressLocked(now)
	activeLeft, total := 0, len(relayProgressByUpload)
	for _, p := range relayProgressByUpload {
		if p.state == "active" {
			activeLeft++
		}
	}
	relayProgressMu.Unlock()
	if activeLeft != relayProgressMax || total != relayProgressMax {
		t.Fatalf("上限淘汰应只删终态: active=%d total=%d want %d", activeLeft, total, relayProgressMax)
	}
}
