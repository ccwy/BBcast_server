package httpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/hub"
	"bbcast/server/internal/logx"
)

// 文件中转传输进度（仅内存，服务端是中转不是存储）：
//   - 中转下载第一段（设备→服务端）：读 media 租约任务的已接收字节；
//   - 中转上传第二段（服务端→设备）：浏览器分片收完登记 uploadId→制品，
//     设备经 /dl/ 下载时计数已发字节。
// 前端轮询 GET /api/files/transfer/progress 显示实时速度/进度；
// 浏览器↔服务端两段前端自己能计量，不走这里。

// browserIdentity 发起浏览器身份：owner（tenant+user）保留作上传续写绑定，
// tenant 决定共享可见范围，sessionHash（sess.Token 的 sha256，勿存明文、
// 勿下发前端）决定取消权与 mine。同一浏览器多标签共用会话 cookie，
// mine 同为 true；同用户另一浏览器会话不同，mine=false 只看进度不能取消。
type browserIdentity struct {
	tenant      string
	user        string
	owner       string
	sessionHash string
}

func browserIdentityOf(sess *auth.Session) browserIdentity {
	if sess == nil {
		return browserIdentity{}
	}
	id := browserIdentity{
		tenant: sess.TenantID, user: sess.UserID,
		owner: "browser:" + sess.TenantID + "\x00" + sess.UserID,
	}
	if sess.Token != "" {
		sum := sha256.Sum256([]byte(sess.Token))
		id.sessionHash = hex.EncodeToString(sum[:])
	}
	return id
}

// identityFromOwner 旧记录只有 owner 字符串时解析 tenant/user，
// 无会话信息：同租户仍可见进度，但 sessionHash 为空、谁都不能取消
// （发起浏览器未知，不能让同租户他人冒领取消权）。
func identityFromOwner(owner string) browserIdentity {
	id := browserIdentity{owner: owner}
	rest, ok := strings.CutPrefix(owner, "browser:")
	if !ok {
		return id
	}
	id.tenant, id.user, _ = strings.Cut(rest, "\x00")
	return id
}

// visible 同租户可见进度（跨租户不可见）。
func (id browserIdentity) visible(tenant string) bool {
	return id.tenant != "" && tenant != "" && id.tenant == tenant
}

// mine 是否本会话发起：取消权与前端 mine 标记都按它判定。
// 记录无 sessionHash（旧记录）或调用方无会话时恒 false。
func (id browserIdentity) mine(tenant, sessionHash string) bool {
	return sessionHash != "" && id.sessionHash != "" &&
		id.sessionHash == sessionHash && id.visible(tenant)
}

type relayUploadProgress struct {
	owner string
	// tenant/sessionHash 共享可见与取消绑定（见 browserIdentity）。
	tenant      string
	sessionHash string
	artifactID  string
	deviceID    string // 目标设备（共享状态列表用）
	name        string // 文件名（共享状态列表用）
	size        int64
	served      int64
	cancelled   bool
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
	owner string
	// tenant/sessionHash 共享可见与取消绑定（见 browserIdentity）。
	tenant      string
	sessionHash string
	op          string // gallery_fetch / files_fetch / files_paste / rec_stop
	deviceID    string
	// taskID 本任务的媒体租约任务 ID（relayAsync 下发前 injectMediaLease
	// 分配后绑定）：带 id 取消/查进度按它精确撤销/读取，不用同设备
	// 同 op 的 LatestTask（会误撤/误读另一个浏览器或用户的抓取）。
	// paste 无租约恒空；刚登记、尚未下发时也为空。
	taskID    string
	seq       int64  // 登记序号：relayAsync 按 FIFO 认领待绑定任务
	name      string // 文件名/录音名（共享状态列表用，未知为空）
	state     string // active/done/error/canceled
	reason    string
	data      map[string]any
	cancelled bool // 粘贴取消标记：设备端无法停，只标记不再收尾覆盖
	updated   time.Time
}

var relayFetchJobs = map[string]*relayFetchJob{}

// relayFetchSeq 登记序号计数（relayProgressMu 保护）。
var relayFetchSeq int64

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

// recordRelayUpload 旧签名兼容（无会话记录）：同租户可见、不可取消。
func recordRelayUpload(uploadID, owner, artifactID string, size int64, deviceID, name string) {
	recordRelayUploadFor(uploadID, identityFromOwner(owner), artifactID, size, deviceID, name)
}

// recordRelayUploadFor 浏览器分片收完、制品登记后调用：之后设备下载该制品的
// 字节数可按 uploadId 查询；同租户可见进度，只有发起会话能取消。
func recordRelayUploadFor(uploadID string, id browserIdentity, artifactID string, size int64, deviceID, name string) {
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
		owner: id.owner, tenant: id.tenant, sessionHash: id.sessionHash,
		artifactID: artifactID, deviceID: deviceID, name: name,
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

// startRelayFetchJob 旧签名兼容（无会话记录）：同租户可见、不可取消。
func startRelayFetchJob(id, owner, op, deviceID, name string) {
	startRelayFetchJobFor(id, identityFromOwner(owner), op, deviceID, name)
}

func startRelayFetchJobFor(id string, identity browserIdentity, op, deviceID, name string) {
	now := time.Now()
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	for k, j := range relayFetchJobs {
		if now.Sub(j.updated) > relayProgressTTL {
			delete(relayFetchJobs, k)
		}
	}
	relayFetchSeq++
	relayFetchJobs[id] = &relayFetchJob{
		owner: identity.owner, tenant: identity.tenant, sessionHash: identity.sessionHash,
		op: op, deviceID: deviceID, name: name,
		state: "active", updated: now, seq: relayFetchSeq,
	}
}

// relayFetchLeaseOps 会产生设备→服务端媒体上传、带租约的异步 op。
func relayFetchLeaseOp(op string) bool {
	return op == "files_fetch" || op == "gallery_fetch" || op == "rec_stop"
}

// claimRelayFetchJob 认领同设备同 op 最早登记、尚未绑定租约的进行中任务。
// 调用方（各 handler）都是 startRelayFetchJob 后立刻 relayAsync，
// 同步认领按登记 FIFO 配对；返回任务 id，无可认领返回空。
func claimRelayFetchJob(deviceID, op string) string {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	bestID := ""
	var bestSeq int64
	for id, j := range relayFetchJobs {
		if j.deviceID != deviceID || j.op != op || j.state != "active" || j.cancelled || j.taskID != "" {
			continue
		}
		if bestID == "" || j.seq < bestSeq {
			bestID, bestSeq = id, j.seq
		}
	}
	return bestID
}

// bindRelayFetchTask 把租约 taskID 绑定到任务（只绑一次，不覆盖）。
func bindRelayFetchTask(id, taskID string) bool {
	if id == "" || taskID == "" {
		return false
	}
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	j, ok := relayFetchJobs[id]
	if !ok || j.taskID != "" {
		return false
	}
	j.taskID = taskID
	j.updated = time.Now()
	return true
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
// 与 relayTo 的区别：租约由这里同步 inject 并把 taskID 绑定到刚登记的
// relayFetchJob 后再下发，带 id 取消才能按 taskID 精确撤销本任务的
// 租约（relayTo 内部 inject 的 taskID 调用方拿不到）。
func (s *Server) relayAsync(deviceID, op string, args map[string]any, timeoutMs int,
	done func(ok bool, data map[string]any, reason string)) {
	online := s.H != nil && s.H.IsOnline(deviceID)
	var sendArgs any = args
	if online && relayFetchLeaseOp(op) {
		jobID := claimRelayFetchJob(deviceID, op)
		sendArgs = injectMediaLease(deviceID, op, args)
		if m, ok := sendArgs.(map[string]any); ok {
			if taskID, _ := m["_taskId"].(string); taskID != "" {
				bindRelayFetchTask(jobID, taskID)
			}
		}
	}
	go func() {
		if !online {
			log.Printf("[中继] op=%s device=%s 失败：设备离线", op, deviceID)
			done(false, nil, "device offline")
			return
		}
		start := time.Now()
		res, err := s.H.Request(context.Background(), deviceID, op, sendArgs, msDuration(timeoutMs))
		if err != nil {
			reason := err.Error()
			if errors.Is(err, hub.ErrTimeout) {
				reason = "device timeout"
				log.Printf("[中继] op=%s device=%s 超时 %s", op, deviceID, time.Since(start).Round(time.Millisecond))
			} else {
				log.Printf("[中继] op=%s device=%s 失败：%v", op, deviceID, err)
			}
			done(false, nil, reason)
			return
		}
		logx.Debugf("[中继] op=%s device=%s ok=%v 耗时=%s", op, deviceID, res.OK, time.Since(start).Round(time.Millisecond))
		ok := res.OK
		var data map[string]any
		if len(res.Data) > 0 {
			_ = json.Unmarshal(res.Data, &data)
		}
		reason := ""
		if !ok {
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

// handleFilesTransferProgress 前端轮询中转进度：同租户可见进度并带 mine，
// 跨租户不可见；result 逐项结果只给发起会话（共享只看进度）。
//   - kind=fetch：抓取任务已接收字节（设备→服务端，op=files_fetch/gallery_fetch/rec_stop）；
//   - kind=paste&id=<jobId>：复制/移动粘贴异步任务状态；
//   - kind=upload&id=<uploadId>：设备已下载字节（服务端→设备）。
func (s *Server) handleFilesTransferProgress(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	switch r.URL.Query().Get("kind") {
	case "fetch", "paste":
		kind := r.URL.Query().Get("kind")
		identity := browserIdentityOf(sess)
		fetchID := strings.TrimSpace(r.URL.Query().Get("id"))
		var jobState, jobReason, jobTaskID string
		var jobData map[string]any
		jobFound, jobMine := false, false
		if fetchID != "" {
			relayProgressMu.Lock()
			if j, found := relayFetchJobs[fetchID]; found && identity.visible(j.tenant) {
				jobFound, jobState, jobReason, jobTaskID = true, j.state, j.reason, j.taskID
				jobMine = identity.mine(j.tenant, j.sessionHash)
				if jobMine {
					jobData = j.data
				}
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
		if kind == "fetch" && fetchID != "" {
			// 带 id 只读本任务绑定的租约，不串同设备同 op 的最新任务；
			// 任务不存在/跨租户/租约已结束则 active=false（state 另报）。
			if jobFound && jobTaskID != "" {
				if task, found := mediaLeases.Task(jobTaskID); found {
					active, received, started = true, task.Received, task.CreatedAt.UnixMilli()
				}
			}
		} else if kind == "fetch" && s.Auth != nil && s.St != nil {
			// 无 id 旧路径：当前设备最新同类租约。
			deviceID, _ := s.currentDeviceID(sess)
			if task, found := mediaLeases.LatestTask(deviceID, op); found {
				active, received, started = true, task.Received, task.CreatedAt.UnixMilli()
			}
		}
		data := map[string]any{"active": active, "received": received, "started": started, "mine": jobMine}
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
		identity := browserIdentityOf(sess)
		relayProgressMu.Lock()
		expireRelayProgressLocked(time.Now())
		p, found := relayProgressByUpload[uploadID]
		var served, size int64
		var state, reason string
		mine := false
		if found && identity.visible(p.tenant) {
			served, size, state, reason = p.served, p.size, p.state, p.reason
			mine = identity.mine(p.tenant, p.sessionHash)
		} else {
			found = false
		}
		relayProgressMu.Unlock()
		if !found {
			// 分片还没收完（未登记）或跨租户：前端据此继续显示浏览器→服务端段。
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"active": false, "served": 0, "mine": false}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
			"active": true, "served": served, "size": size, "state": state, "reason": reason, "mine": mine,
		}})
	default:
		writeErr(w, http.StatusUnprocessableEntity, "bad kind")
	}
}

// markRelayCancelledByUpload 按 uploadId 标记取消（仅发起会话），返回制品 ID。
func markRelayCancelledByUpload(uploadID string, identity browserIdentity) (string, bool) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	p, ok := relayProgressByUpload[uploadID]
	if !ok || !identity.mine(p.tenant, p.sessionHash) {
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

// cancelRelayLeaseTask 撤销指定租约任务并删已收分片，设备下一片
// 收到 410 后停止上传。任务不存在返回 false。
func cancelRelayLeaseTask(taskID string) bool {
	if _, found := mediaLeases.Task(taskID); !found {
		return false
	}
	if path := mediaLeases.Cancel(taskID); path != "" {
		_ = os.Remove(path)
	}
	mediaChunkMu.Lock()
	for id, up := range mediaChunks {
		if up.taskID == taskID {
			deleteMediaChunkLocked(id)
		}
	}
	mediaChunkMu.Unlock()
	return true
}

// cancelRelayFetchLeaseByTask 按任务绑定的 taskID 精确撤销租约：
// 先核对租约的设备/op 与任务记录一致，不误撤同设备同 op 的其他抓取。
// taskID 为空（尚未下发绑定）直接返回 false，绝不退回 LatestTask。
func (s *Server) cancelRelayFetchLeaseByTask(taskID, deviceID, op string) bool {
	if taskID == "" {
		return false
	}
	task, found := mediaLeases.Task(taskID)
	if !found {
		return false
	}
	if deviceID != "" && task.DeviceID != deviceID {
		return false
	}
	if op != "" && task.Action != op {
		return false
	}
	return cancelRelayLeaseTask(taskID)
}

// cancelRelayFetchLeaseForSession 无 id 取消（发起页自身）：只撤销本会话
// 在该设备该 op 最新登记任务绑定的租约，不退回 LatestTask——同租户另一
// 浏览器后发起的抓取不能被本页无 id 取消误撤，他人也不能借无 id 取消
// 发起者的任务。无本会话任务（或旧无会话记录）返回 false。
func (s *Server) cancelRelayFetchLeaseForSession(deviceID, op string, identity browserIdentity) bool {
	if deviceID == "" {
		return false
	}
	relayProgressMu.Lock()
	var best *relayFetchJob
	for _, j := range relayFetchJobs {
		if j.deviceID != deviceID || j.op != op || j.state != "active" || j.cancelled || j.taskID == "" {
			continue
		}
		if !identity.mine(j.tenant, j.sessionHash) {
			continue
		}
		if best == nil || j.seq > best.seq {
			best = j
		}
	}
	var taskID string
	if best != nil {
		taskID = best.taskID
	}
	relayProgressMu.Unlock()
	if taskID == "" {
		return false
	}
	return s.cancelRelayFetchLeaseByTask(taskID, deviceID, op)
}

// cancelRelayPasteJob 标记粘贴任务取消（仅发起会话、进行中）：设备端
// 复制/移动没有取消指令、无法真正停掉，只标记任务不再出现在共享列表、
// 完成回调不覆盖取消状态；调用方必须在响应里明示设备端可能继续执行。
func cancelRelayPasteJob(id string, identity browserIdentity) bool {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	j, ok := relayFetchJobs[id]
	if !ok || !identity.mine(j.tenant, j.sessionHash) || j.op != "files_paste" || j.state != "active" {
		return false
	}
	j.cancelled = true
	j.state = "canceled"
	j.reason = "已取消（设备端可能继续执行）"
	j.updated = time.Now()
	return true
}

// handleFilesTransferCancel 浏览器取消文件管理中转传输（仅发起会话可取消，
// 同租户他人 cancelled=false 且不触发任何清理），真正停掉并清理临时数据：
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
	identity := browserIdentityOf(sess)
	switch req.Kind {
	case "upload":
		uploadID := strings.TrimSpace(req.ID)
		mediaChunkMu.Lock()
		if up, ok := mediaChunks[uploadID]; ok && identity.mine(up.tenant, up.sessionHash) {
			deleteMediaChunkLocked(uploadID)
			cancelled = true
		}
		mediaChunkMu.Unlock()
		if artID, ok := markRelayCancelledByUpload(uploadID, identity); ok {
			cancelled = true
			if s.St != nil && s.Art != nil {
				if a, found := s.St.DeleteArtifact(artID); found && !s.St.ArtifactSHAReferenced(a.SHA256, a.ID) {
					s.Art.Remove(a.SHA256)
				}
			}
		}
	case "fetch", "gallery":
		// 带 id（共享列表取消）时按任务绑定的 taskID 精确撤销租约：
		// kind=fetch 可能是 files_fetch 或 rec_stop，不能误撤另一种，
		// 更不能误撤同设备同 op 的另一个抓取（不用 LatestTask）；
		// 先校验发起会话，他人任务不撤。不带 id（发起页自身取消）只撤销
		// 本会话在当前设备该 op 的任务，不误撤同租户他人的最新抓取。
		defaultOp := "files_fetch"
		if req.Kind == "gallery" {
			defaultOp = "gallery_fetch"
		}
		if id := strings.TrimSpace(req.ID); id != "" {
			relayProgressMu.Lock()
			j, found := relayFetchJobs[id]
			valid := found && identity.mine(j.tenant, j.sessionHash) &&
				((req.Kind == "gallery" && j.op == "gallery_fetch") ||
					(req.Kind == "fetch" && (j.op == "files_fetch" || j.op == "rec_stop")))
			var jobOp, jobDevice, jobTaskID string
			if valid {
				jobOp, jobDevice, jobTaskID = j.op, j.deviceID, j.taskID
			}
			relayProgressMu.Unlock()
			if !valid {
				break
			}
			cancelled = s.cancelRelayFetchLeaseByTask(jobTaskID, jobDevice, jobOp)
			break
		}
		deviceID, _ := s.currentDeviceID(sess)
		cancelled = s.cancelRelayFetchLeaseForSession(deviceID, defaultOp, identity)
	case "paste":
		cancelled = cancelRelayPasteJob(strings.TrimSpace(req.ID), identity)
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
