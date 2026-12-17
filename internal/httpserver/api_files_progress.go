package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
)

// 文件中转传输进度（仅内存，服务端是中转不是存储）：
//   - 中转下载第一段（设备→服务端）：读 media 租约任务的已接收字节；
//   - 中转上传第二段（服务端→设备）：浏览器分片收完登记 uploadId→制品，
//     设备经 /dl/ 下载时计数已发字节。
// 前端轮询 GET /api/files/transfer/progress 显示实时速度/进度；
// 浏览器↔服务端两段前端自己能计量，不走这里。

type relayUploadProgress struct {
	owner      string
	artifactID string
	deviceID   string // 目标设备（共享状态列表用）
	name       string // 文件名（共享状态列表用）
	size       int64
	served     int64
	cancelled  bool
	// state: active=设备下载写入中，done=成功，error=失败（reason 为原因）。
	// 最后一片请求只登记任务立即返回、不阻塞等设备下载完整文件：大文件第二段
	// 可达分钟级，阻塞请求会被反代 proxy_read_timeout 先断回 504，而服务端与
	// 设备其实继续完成，表现为“100% 报 504 但文件已写入”。前端轮询本状态收尾。
	state   string
	reason  string
	updated time.Time
}

// relayFetchJob 设备指令异步任务（设备→服务端段同理不阻塞 HTTP 请求）：
// files_fetch/gallery_fetch/files_paste/rec_stop 共用一张表，op 区分来源。
type relayFetchJob struct {
	owner     string
	op        string // gallery_fetch / files_fetch / files_paste / rec_stop
	deviceID  string
	name      string // 文件名/录音名（共享状态列表用，未知为空）
	state     string // active/done/error/canceled
	reason    string
	data      map[string]any
	cancelled bool // 粘贴取消标记：设备端无法停，只标记不再收尾覆盖
	updated   time.Time
}

var relayFetchJobs = map[string]*relayFetchJob{}

var (
	relayProgressMu       sync.Mutex
	relayProgressByUpload = map[string]*relayUploadProgress{}
	relayProgressByArt    = map[string]string{} // artifactID -> uploadID
)

const (
	relayProgressTTL = 30 * time.Minute
	relayProgressMax = 256
)

// expireRelayProgressLocked 清理过期条目；超上限时按最旧淘汰。调用方须持有 relayProgressMu。
func expireRelayProgressLocked(now time.Time) {
	for id, p := range relayProgressByUpload {
		if now.Sub(p.updated) > relayProgressTTL {
			delete(relayProgressByUpload, id)
			delete(relayProgressByArt, p.artifactID)
		}
	}
	for len(relayProgressByUpload) >= relayProgressMax {
		oldestID, oldest := "", time.Time{}
		for id, p := range relayProgressByUpload {
			if oldestID == "" || p.updated.Before(oldest) {
				oldestID, oldest = id, p.updated
			}
		}
		if oldestID == "" {
			break
		}
		delete(relayProgressByArt, relayProgressByUpload[oldestID].artifactID)
		delete(relayProgressByUpload, oldestID)
	}
}

// recordRelayUpload 浏览器分片收完、制品登记后调用：之后设备下载该制品的字节数
// 可按 uploadId 查询。owner 与上传绑定一致，只有上传者本人能查。
func recordRelayUpload(uploadID, owner, artifactID string, size int64, deviceID, name string) {
	if uploadID == "" || artifactID == "" {
		return
	}
	now := time.Now()
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	expireRelayProgressLocked(now)
	if old, ok := relayProgressByUpload[uploadID]; ok {
		delete(relayProgressByArt, old.artifactID)
	}
	relayProgressByUpload[uploadID] = &relayUploadProgress{
		owner: owner, artifactID: artifactID, deviceID: deviceID, name: name,
		size: size, state: "active", updated: now,
	}
	relayProgressByArt[artifactID] = uploadID
}

// finishRelayUpload 记录中转上传最终结果，前端轮询据此收尾（成功/报错）。
func finishRelayUpload(uploadID string, ok bool, reason string) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	if p, found := relayProgressByUpload[uploadID]; found {
		if ok {
			p.state = "done"
			p.served = p.size
		} else {
			p.state = "error"
			p.reason = reason
		}
		p.updated = time.Now()
	}
}

func startRelayFetchJob(id, owner, op, deviceID, name string) {
	now := time.Now()
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	for k, j := range relayFetchJobs {
		if now.Sub(j.updated) > relayProgressTTL {
			delete(relayFetchJobs, k)
		}
	}
	relayFetchJobs[id] = &relayFetchJob{
		owner: owner, op: op, deviceID: deviceID, name: name,
		state: "active", updated: now,
	}
}

func finishRelayFetchJob(id string, ok bool, data map[string]any, reason string) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	if j, found := relayFetchJobs[id]; found && !j.cancelled {
		if ok {
			j.state = "done"
			j.data = data
		} else {
			j.state = "error"
			j.reason = reason
		}
		j.updated = time.Now()
	}
}

// relayAsync 后台执行设备指令并回调结果：HTTP 请求立即返回，
// 完成状态由前端轮询 progress 接口获取，避免长阻塞请求被反代超时断开（504）。
func (s *Server) relayAsync(deviceID, op string, args map[string]any, timeoutMs int,
	done func(ok bool, data map[string]any, reason string)) {
	go func() {
		r := (&http.Request{}).WithContext(context.Background())
		res, code, reason := s.relayTo(r, deviceID, op, args, timeoutMs)
		ok := code == http.StatusOK && res.OK
		var data map[string]any
		if len(res.Data) > 0 {
			_ = json.Unmarshal(res.Data, &data)
		}
		if !ok && reason == "" {
			reason = resultText(res)
		}
		if !ok && reason == "" {
			reason = "device error"
		}
		done(ok, data, reason)
	}()
}

// addRelayServed 设备经 /dl/ 下载制品时累计已发字节；非文件上传制品（推送安装等）无登记、直接忽略。
func addRelayServed(artifactID string, n int64) {
	if n <= 0 {
		return
	}
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	uploadID, ok := relayProgressByArt[artifactID]
	if !ok {
		return
	}
	if p, ok := relayProgressByUpload[uploadID]; ok {
		p.served += n
		p.updated = time.Now()
	}
}

// countingWriter 统计实际写出的字节数（/dl/ 响应计数）。
// 只包 Write，不实现 io.ReaderFrom：ServeContent 走通用拷贝，
// 避免 sendfile 绕过计数；大文件拷贝带宽仍远高于网络。
type countingWriter struct {
	http.ResponseWriter
	onWrite func(n int64)
	// cancelled 非空且返回 true 时拒绝继续写：浏览器取消中转上传后，
	// 切断设备正在进行的 /dl/ 下载流，设备校验失败删临时文件、不留半成品。
	cancelled func() bool
}

var errRelayCancelled = errors.New("relay transfer cancelled")

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.cancelled != nil && c.cancelled() {
		return 0, errRelayCancelled
	}
	n, err := c.ResponseWriter.Write(p)
	if n > 0 && c.onWrite != nil {
		c.onWrite(int64(n))
	}
	return n, err
}

// Unwrap 让 http.ResponseController 能穿透到原始 ResponseWriter（Flush 等）。
func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// handleFilesTransferProgress 前端轮询中转进度：
//   - kind=fetch：当前设备最新抓取任务已接收字节（设备→服务端，op=files_fetch/gallery_fetch）；
//   - kind=paste&id=<jobId>：复制/移动粘贴异步任务状态与逐项结果（仅发起者本人可查）；
//   - kind=upload&id=<uploadId>：设备已下载字节（服务端→设备），仅上传者本人可查。
func (s *Server) handleFilesTransferProgress(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	switch r.URL.Query().Get("kind") {
	case "fetch", "paste":
		kind := r.URL.Query().Get("kind")
		owner := "browser:" + sess.TenantID + "\x00" + sess.UserID
		fetchID := strings.TrimSpace(r.URL.Query().Get("id"))
		var jobState, jobReason string
		var jobData map[string]any
		jobFound := false
		if fetchID != "" {
			relayProgressMu.Lock()
			if j, found := relayFetchJobs[fetchID]; found && j.owner == owner {
				jobFound, jobState, jobReason, jobData = true, j.state, j.reason, j.data
			}
			relayProgressMu.Unlock()
		}
		// op 区分抓取来源：文件管理 files_fetch / 相册下载 gallery_fetch / 设备录音上传 rec_stop，
		// 已接收字节都读对应租约任务；其余 op 一律拒绝，不串到别的操作。
		// kind=paste 只查异步任务状态，不读租约。
		op := strings.TrimSpace(r.URL.Query().Get("op"))
		if op == "" {
			op = "files_fetch"
		}
		if kind == "fetch" && op != "files_fetch" && op != "gallery_fetch" && op != "rec_stop" {
			writeErr(w, http.StatusUnprocessableEntity, "bad op")
			return
		}
		var received int64
		var started int64
		active := false
		if kind == "fetch" && s.Auth != nil && s.St != nil {
			deviceID, _ := s.currentDeviceID(sess)
			if task, found := mediaLeases.LatestTask(deviceID, op); found {
				active, received, started = true, task.Received, task.CreatedAt.UnixMilli()
			}
		}
		data := map[string]any{"active": active, "received": received, "started": started}
		if jobFound {
			data["state"] = jobState
			data["reason"] = jobReason
			if jobData != nil {
				data["result"] = jobData
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": data})
	case "upload":
		uploadID := strings.TrimSpace(r.URL.Query().Get("id"))
		owner := "browser:" + sess.TenantID + "\x00" + sess.UserID
		relayProgressMu.Lock()
		expireRelayProgressLocked(time.Now())
		p, found := relayProgressByUpload[uploadID]
		var served, size int64
		var state, reason string
		if found && p.owner == owner {
			served, size, state, reason = p.served, p.size, p.state, p.reason
		} else {
			found = false
		}
		relayProgressMu.Unlock()
		if !found {
			// 分片还没收完（未登记）或不是本人上传：前端据此继续显示浏览器→服务端段。
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"active": false, "served": 0}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
			"active": true, "served": served, "size": size, "state": state, "reason": reason,
		}})
	default:
		writeErr(w, http.StatusUnprocessableEntity, "bad kind")
	}
}

// markRelayCancelledByUpload 按 uploadId 标记取消（仅上传者本人），返回制品 ID。
func markRelayCancelledByUpload(uploadID, owner string) (string, bool) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	p, ok := relayProgressByUpload[uploadID]
	if !ok || p.owner != owner {
		return "", false
	}
	p.cancelled = true
	p.updated = time.Now()
	return p.artifactID, true
}

// markRelayCancelledByArtifact 按制品 ID 标记取消（浏览器断开最后一片请求时）。
func markRelayCancelledByArtifact(artifactID string) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	if uploadID, ok := relayProgressByArt[artifactID]; ok {
		if p, ok := relayProgressByUpload[uploadID]; ok {
			p.cancelled = true
			p.updated = time.Now()
		}
	}
}

func relayCancelled(artifactID string) bool {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	uploadID, ok := relayProgressByArt[artifactID]
	if !ok {
		return false
	}
	p, ok := relayProgressByUpload[uploadID]
	return ok && p.cancelled
}

// cancelRelayFetchLease 撤销某设备某抓取动作的最新租约任务并删已收分片，
// 设备下一片收到 410 后停止上传。fetch/gallery 共用。
func (s *Server) cancelRelayFetchLease(deviceID, op string) bool {
	if deviceID == "" {
		return false
	}
	task, found := mediaLeases.LatestTask(deviceID, op)
	if !found {
		return false
	}
	if path := mediaLeases.Cancel(task.ID); path != "" {
		_ = os.Remove(path)
	}
	mediaChunkMu.Lock()
	for id, up := range mediaChunks {
		if up.taskID == task.ID {
			deleteMediaChunkLocked(id)
		}
	}
	mediaChunkMu.Unlock()
	return true
}

// cancelRelayPasteJob 标记粘贴任务取消（仅发起者本人、进行中）：设备端
// 复制/移动没有取消指令、无法真正停掉，只标记任务不再出现在共享列表、
// 完成回调不覆盖取消状态；调用方必须在响应里明示设备端可能继续执行。
func cancelRelayPasteJob(id, owner string) bool {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	j, ok := relayFetchJobs[id]
	if !ok || j.owner != owner || j.op != "files_paste" || j.state != "active" {
		return false
	}
	j.cancelled = true
	j.state = "canceled"
	j.reason = "已取消（设备端可能继续执行）"
	j.updated = time.Now()
	return true
}

// handleFilesTransferCancel 浏览器取消文件管理中转传输，真正停掉并清理临时数据：
//   - kind=upload&id=<uploadId>：分片阶段删服务端 spool（内存/临时文件）；
//     已进入服务端→设备段则标记取消切断 /dl/ 流并删中转制品，设备删临时文件；
//   - kind=fetch：撤销当前设备 files_fetch 租约任务并删已收分片，
//     设备下一片收到 410 后停止上传；
//   - kind=gallery[&id=<fetchId>]：同 fetch，撤销 gallery_fetch 租约；
//     带 id 时先校验任务归属/op，不误撤他人的抓取；
//   - kind=paste&id=<jobId>：设备端复制/移动无法取消，只标记任务取消，
//     响应 deviceStopped=false + note 明示设备端可能继续执行。
func (s *Server) handleFilesTransferCancel(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	cancelled := false
	data := map[string]any{}
	switch req.Kind {
	case "upload":
		uploadID := strings.TrimSpace(req.ID)
		owner := "browser:" + sess.TenantID + "\x00" + sess.UserID
		mediaChunkMu.Lock()
		if up, ok := mediaChunks[uploadID]; ok && up.owner == owner {
			deleteMediaChunkLocked(uploadID)
			cancelled = true
		}
		mediaChunkMu.Unlock()
		if artID, ok := markRelayCancelledByUpload(uploadID, owner); ok {
			cancelled = true
			if s.St != nil && s.Art != nil {
				if a, found := s.St.DeleteArtifact(artID); found && !s.St.ArtifactSHAReferenced(a.SHA256, a.ID) {
					s.Art.Remove(a.SHA256)
				}
			}
		}
	case "fetch", "gallery":
		// 带 id（共享列表取消）时按任务记录的 op/device 撤销对应租约：
		// kind=fetch 可能是 files_fetch 或 rec_stop，不能误撤另一种；
		// 先校验任务归属，他人任务不撤。不带 id（本页取消）按当前设备
		// 最新同类租约撤销，与原 fetch 行为一致。
		defaultOp := "files_fetch"
		if req.Kind == "gallery" {
			defaultOp = "gallery_fetch"
		}
		if id := strings.TrimSpace(req.ID); id != "" {
			owner := "browser:" + sess.TenantID + "\x00" + sess.UserID
			relayProgressMu.Lock()
			j, found := relayFetchJobs[id]
			valid := found && j.owner == owner &&
				((req.Kind == "gallery" && j.op == "gallery_fetch") ||
					(req.Kind == "fetch" && (j.op == "files_fetch" || j.op == "rec_stop")))
			var jobOp, jobDevice string
			if valid {
				jobOp, jobDevice = j.op, j.deviceID
			}
			relayProgressMu.Unlock()
			if !valid {
				break
			}
			if jobDevice == "" {
				jobDevice, _ = s.currentDeviceID(sess)
			}
			cancelled = s.cancelRelayFetchLease(jobDevice, jobOp)
			break
		}
		deviceID, _ := s.currentDeviceID(sess)
		cancelled = s.cancelRelayFetchLease(deviceID, defaultOp)
	case "paste":
		owner := "browser:" + sess.TenantID + "\x00" + sess.UserID
		cancelled = cancelRelayPasteJob(strings.TrimSpace(req.ID), owner)
		if cancelled {
			// 明示：只是服务端任务记录取消，设备端复制/移动无法停、可能继续完成。
			data["deviceStopped"] = false
			data["note"] = "设备端复制/移动无法取消，已取消任务记录，设备端可能继续执行"
		}
	default:
		writeErr(w, http.StatusUnprocessableEntity, "bad kind")
		return
	}
	data["cancelled"] = cancelled
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": data})
}
