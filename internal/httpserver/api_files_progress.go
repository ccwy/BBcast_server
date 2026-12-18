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
	"runtime"
	"strconv"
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
	// state: active=设备下载写入中，done=成功，error=失败，canceled=已取消
	//（reason 为原因）。终态不被迟到的完成回调覆盖。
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
	taskID string
	seq    int64 // 登记序号：同 goroutine 多次登记时认领最新一条、无 id 取消取最新
	// registerGID 登记任务的 handler goroutine：现有调用方都是登记后在
	// 同一 goroutine 立刻 relayAsync，relayAsync 据此精确认领本请求刚
	// 登记的任务，不再按登记 FIFO 猜（并发交错时 FIFO 会把 A 的租约
	// taskID 绑到 B 的任务上，进度/取消全串）。新调用方应直接用
	// relayAsyncJob 传 jobID，不依赖 goroutine 配对。
	registerGID int64
	// relayClaimed 已被 relayAsync 认领下发：同一任务不得二次下发，
	// paste 无 taskID 也靠它防重复认领。
	relayClaimed bool
	name         string // 文件名/录音名（共享状态列表用，未知为空）
	state        string // active/done/error/canceled
	reason       string
	data         map[string]any
	cancelled    bool // 粘贴取消标记：设备端无法停，只标记不再收尾覆盖
	// lastReceived 上次轮询进度时租约已接收字节：received 增长才刷新
	// updated（真有进度才算活跃，单纯轮询不刷新、不扰动共享列表排序）。
	lastReceived int64
	updated      time.Time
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

// relayTerminal 非 active 即终态（done/error/canceled）：TTL 只删终态。
// 进行中的传输（fetch/gallery/paste/upload）大文件可超 30 分钟，
// 按登记/绑定时间误删会让进度查询、取消、完成收尾、共享列表全丢任务；
// active 只等 finish/取消落终态后才开始计 TTL（终态迁移刷新 updated）。
func relayTerminal(state string) bool { return state != "active" }

// expireRelayProgressLocked 清理过期终态条目；超上限时按最旧淘汰终态。
// 全是进行中时宁可暂时超上限也不淘汰 active（并发数本身有界，
// 删掉会切断取消/进度/收尾）。调用方须持有 relayProgressMu。
func expireRelayProgressLocked(now time.Time) {
	for id, p := range relayProgressByUpload {
		if relayTerminal(p.state) && now.Sub(p.updated) > relayProgressTTL {
			delete(relayProgressByUpload, id)
			delete(relayProgressByArt, p.artifactID)
		}
	}
	for len(relayProgressByUpload) >= relayProgressMax {
		oldestID, oldest := "", time.Time{}
		for id, p := range relayProgressByUpload {
			if !relayTerminal(p.state) {
				continue
			}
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

// expireRelayFetchJobsLocked 清理过期终态抓取/粘贴任务，口径同
// expireRelayProgressLocked：active 超 TTL 不删。调用方须持有 relayProgressMu。
func expireRelayFetchJobsLocked(now time.Time) {
	for id, j := range relayFetchJobs {
		if relayTerminal(j.state) && now.Sub(j.updated) > relayProgressTTL {
			delete(relayFetchJobs, id)
		}
	}
}

// recordRelayUpload 旧签名兼容（无会话记录）：同租户可见、不可取消。
func recordRelayUpload(uploadID, owner, artifactID string, size int64, deviceID, name string) bool {
	return recordRelayUploadFor(uploadID, identityFromOwner(owner), artifactID, size, deviceID, name)
}

// recordRelayUploadFor 浏览器分片收完、制品登记后调用：之后设备下载该制品的
// 字节数可按 uploadId 查询；同租户可见进度，只有发起会话能取消。
// 同 ID 防覆盖：已有记录且 tenant/session 任一不同（另一浏览器/租户
// 撞 ID 或猜 ID）拒绝登记、保留原记录与制品映射，返回 false；
// 同会话进行中重复登记也拒绝（防制品映射被换掉、取消切错流），
// 同会话终态后同 ID 重试才允许覆盖。调用方应检查返回值回冲突，
// 未检查时 relayAsync 按制品映射校验兜底不下发、不覆盖原状态。
func recordRelayUploadFor(uploadID string, id browserIdentity, artifactID string, size int64, deviceID, name string) bool {
	if uploadID == "" || artifactID == "" {
		return false
	}
	now := time.Now()
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	expireRelayProgressLocked(now)
	if old, ok := relayProgressByUpload[uploadID]; ok {
		if old.tenant != id.tenant || old.sessionHash != id.sessionHash || old.state == "active" {
			return false
		}
		delete(relayProgressByArt, old.artifactID)
	}
	relayProgressByUpload[uploadID] = &relayUploadProgress{
		owner: id.owner, tenant: id.tenant, sessionHash: id.sessionHash,
		artifactID: artifactID, deviceID: deviceID, name: name,
		size: size, state: "active", updated: now,
	}
	relayProgressByArt[artifactID] = uploadID
	return true
}

// finishRelayUpload 记录中转上传最终结果，前端轮询据此收尾（成功/报错）。
// 只从 active 迁移：已取消/已终态不被迟到的完成回调覆盖回 done/error。
func finishRelayUpload(uploadID string, ok bool, reason string) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	if p, found := relayProgressByUpload[uploadID]; found && p.state == "active" && !p.cancelled {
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
func startRelayFetchJob(id, owner, op, deviceID, name string) bool {
	return startRelayFetchJobFor(id, identityFromOwner(owner), op, deviceID, name)
}

// startRelayFetchJobFor 登记异步传输任务。同 ID 防覆盖：已有记录且
// tenant/session 任一不同拒绝登记、保留原任务，返回 false；同会话
// 进行中重复登记也拒绝（防 taskID 绑定与结果被新请求顶掉），同会话
// 终态后同 ID 重试才允许覆盖。调用方应检查返回值回冲突，未检查时
// relayAsync 认领不到本 goroutine 的任务会拒绝下发且不回调完成，
// 不会绑租约/写结果到被撞 ID 的原任务上。
func startRelayFetchJobFor(id string, identity browserIdentity, op, deviceID, name string) bool {
	if id == "" {
		return false
	}
	now := time.Now()
	gid := currentGoroutineID()
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	expireRelayFetchJobsLocked(now)
	if old, ok := relayFetchJobs[id]; ok &&
		(old.tenant != identity.tenant || old.sessionHash != identity.sessionHash || old.state == "active") {
		return false
	}
	relayFetchSeq++
	relayFetchJobs[id] = &relayFetchJob{
		owner: identity.owner, tenant: identity.tenant, sessionHash: identity.sessionHash,
		op: op, deviceID: deviceID, name: name,
		state: "active", updated: now, seq: relayFetchSeq, registerGID: gid,
	}
	return true
}

// currentGoroutineID 解析当前 goroutine 编号，仅用于登记与紧随其后的
// relayAsync 精确配对（见 relayFetchJob.registerGID）；解析失败返回 0，
// 认领时 0 不匹配任何任务（宁可不绑、不下发，也不串绑他人任务）。
func currentGoroutineID() int64 {
	var buf [64]byte
	fields := strings.Fields(string(buf[:runtime.Stack(buf[:], false)]))
	if len(fields) < 2 {
		return 0
	}
	gid, _ := strconv.ParseInt(fields[1], 10, 64)
	return gid
}

// relayFetchLeaseOps 会产生设备→服务端媒体上传、带租约的异步 op。
func relayFetchLeaseOp(op string) bool {
	return op == "files_fetch" || op == "gallery_fetch" || op == "rec_stop"
}

// claimRelayFetchJob 精确认领本 goroutine 刚登记、尚未下发的任务并
// 标记已认领：同设备同 op、进行中、未取消、未认领、未绑定，且
// registerGID 与当前 goroutine 一致；同 goroutine 多条时取最新登记
// （登记后立刻 relayAsync，最新一条即本请求的那条）。不再按登记
// FIFO 跨请求猜配对——A/B 并发交错时 FIFO 会把租约 taskID 串绑到
// 另一个浏览器的任务。认领不到返回空，调用方不得退回 FIFO/LatestTask。
func claimRelayFetchJob(deviceID, op string) string {
	gid := currentGoroutineID()
	if gid == 0 {
		return ""
	}
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	bestID := ""
	var bestSeq int64
	for id, j := range relayFetchJobs {
		if j.registerGID != gid || j.deviceID != deviceID || j.op != op ||
			j.state != "active" || j.cancelled || j.relayClaimed || j.taskID != "" {
			continue
		}
		if bestID == "" || j.seq > bestSeq {
			bestID, bestSeq = id, j.seq
		}
	}
	if bestID != "" {
		relayFetchJobs[bestID].relayClaimed = true
	}
	return bestID
}

// claimRelayFetchJobByID 按显式 jobID 认领（relayAsyncJob 路径）：
// 校验设备/op 一致、进行中、未取消、未认领后标记已认领；
// 任一不符返回 false，调用方拒绝下发、不回调完成。
func claimRelayFetchJobByID(id, deviceID, op string) bool {
	if id == "" {
		return false
	}
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	j, ok := relayFetchJobs[id]
	if !ok || j.deviceID != deviceID || j.op != op ||
		j.state != "active" || j.cancelled || j.relayClaimed {
		return false
	}
	j.relayClaimed = true
	return true
}

// bindRelayFetchTask 把租约 taskID 绑定到任务（只绑一次，不覆盖；
// 已取消/已终态不绑，调用方应撤销刚分配的租约并放弃下发）。
func bindRelayFetchTask(id, taskID string) bool {
	if id == "" || taskID == "" {
		return false
	}
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	j, ok := relayFetchJobs[id]
	if !ok || j.taskID != "" || j.state != "active" || j.cancelled {
		return false
	}
	j.taskID = taskID
	j.updated = time.Now()
	return true
}

// finishRelayFetchJob 只从 active 迁移：已取消/已终态不被迟到的
// 完成回调覆盖（取消后设备请求迟到返回 error 也保持 canceled）。
func finishRelayFetchJob(id string, ok bool, data map[string]any, reason string) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	if j, found := relayFetchJobs[id]; found && j.state == "active" && !j.cancelled {
		if ok {
			j.state = "done"
			j.data = data
			if results, isList := data["results"].([]any); isList {
				failed := 0
				for _, item := range results {
					if m, isMap := item.(map[string]any); isMap && m["ok"] != true {
						failed++
					}
				}
				if failed > 0 {
					okCount := len(results) - failed
					if v, isNum := data["okCount"].(float64); isNum {
						okCount = int(v)
					}
					j.reason = "partial_failed:" + strconv.Itoa(okCount) + "/" + strconv.Itoa(failed)
				}
			}
		} else {
			j.state = "error"
			j.reason = reason
		}
		j.updated = time.Now()
	}
}

// relayAsync 后台执行设备指令并回调结果：HTTP 请求立即返回，
// 完成状态由前端轮询 progress 接口获取，避免长阻塞请求被反代超时断开（504）。
// 与 relayTo 的区别：租约由这里同步 inject 并把 taskID 精确绑定到
// 本请求刚登记的 relayFetchJob 后再下发，带 id 取消才能按 taskID
// 精确撤销本任务的租约（relayTo 内部 inject 的 taskID 调用方拿不到）。
// 任务认领按登记 goroutine 精确配对（见 claimRelayFetchJob），
// 不再 FIFO；新调用方优先 relayAsyncJob 显式传 jobID。
func (s *Server) relayAsync(deviceID, op string, args map[string]any, timeoutMs int,
	done func(ok bool, data map[string]any, reason string)) {
	s.relayAsyncJob("", deviceID, op, args, timeoutMs, done)
}

// relayAsyncJob 同 relayAsync，jobID 非空时按 ID 精确认领任务。
// 受跟踪的 op（fetch/gallery/rec_stop/paste）认领不到任务——登记被
// 同 ID 防覆盖拒绝、已取消、或根本没登记——时拒绝下发且不回调
// done：下发会执行一个无主传输，回调 finish 又会把结果写到被撞
// ID 的原任务上。files_write_url 按 args.artifactId 核对中转上传
// 登记（映射一致、进行中、未取消）才下发，同理防同 ID 覆盖后
// 迟到的完成回调覆盖原上传状态；无 artifactId 的旧调用不跟踪、照常下发。
func (s *Server) relayAsyncJob(jobID, deviceID, op string, args map[string]any, timeoutMs int,
	done func(ok bool, data map[string]any, reason string)) {
	tracked := relayFetchLeaseOp(op) || op == "files_paste"
	if tracked {
		claimed := ""
		if jobID != "" {
			if claimRelayFetchJobByID(jobID, deviceID, op) {
				claimed = jobID
			}
		} else {
			claimed = claimRelayFetchJob(deviceID, op)
		}
		if claimed == "" {
			log.Printf("[中继] op=%s device=%s 未下发：传输任务未登记/已取消/同ID冲突", op, deviceID)
			return
		}
		jobID = claimed
	} else if op == "files_write_url" {
		if artifactID, _ := args["artifactId"].(string); artifactID != "" && !relayUploadDispatchable(artifactID) {
			log.Printf("[中继] op=%s device=%s 未下发：中转上传未登记/已取消/同ID冲突", op, deviceID)
			return
		}
	}
	online := s.H != nil && s.H.IsOnline(deviceID)
	var sendArgs any = args
	if online && relayFetchLeaseOp(op) {
		sendArgs = injectMediaLease(deviceID, op, args)
		if m, ok := sendArgs.(map[string]any); ok {
			if taskID, _ := m["_taskId"].(string); taskID != "" && !bindRelayFetchTask(jobID, taskID) {
				// 认领后、绑定前被取消：撤销刚分配的租约，放弃下发，
				// 不回调 done 覆盖 canceled 状态。
				cancelRelayLeaseTask(taskID)
				log.Printf("[中继] op=%s device=%s 未下发：任务已取消", op, deviceID)
				return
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

// relayUploadDispatchable 中转上传登记是否可下发：制品映射一致、
// 进行中、未取消。同 ID 登记被拒的上传其制品不在映射里，返回 false。
func relayUploadDispatchable(artifactID string) bool {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	uploadID, ok := relayProgressByArt[artifactID]
	if !ok {
		return false
	}
	p, ok := relayProgressByUpload[uploadID]
	return ok && p.artifactID == artifactID && p.state == "active" && !p.cancelled
}

// addRelayServed 设备经 /dl/ 下载制品时累计已发字节并刷新 updated
// （进度即活跃）；非文件上传制品（推送安装等）无登记、直接忽略。
// 只计进行中：终态后迟到的在途写入不计数、不刷新 updated，
// 免得把已完成/已取消记录的 TTL 一直往后推、served 超过 size。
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
	if p, ok := relayProgressByUpload[uploadID]; ok && p.state == "active" && !p.cancelled {
		p.served += n
		p.updated = time.Now()
	}
}

// touchRelayFetchProgress 轮询读到租约已接收字节时调用：received
// 比上次增长才刷新 updated（fetch/gallery/rec_stop 的进度即活跃，
// 与 upload 的 addRelayServed 同口径）；无增长的单纯轮询不刷新。
// paste 无租约进度，靠 TTL 只删终态保活，不走这里。
func touchRelayFetchProgress(id string, received int64) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	if j, ok := relayFetchJobs[id]; ok && j.state == "active" && !j.cancelled && received > j.lastReceived {
		j.lastReceived = received
		j.updated = time.Now()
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
		if kind == "fetch" && fetchID != "" && jobFound && jobTaskID != "" {
			// 只读本任务精确绑定的租约，不串同设备同 op 的最新任务；
			// 无 id/未绑定/租约已结束则 active=false（state 另报），
			// 不退回 LatestTask 猜另一个浏览器的抓取进度。
			if task, found := mediaLeases.Task(jobTaskID); found {
				active, received, started = true, task.Received, task.CreatedAt.UnixMilli()
				// 进度增长刷新 updated：长抓取 updated 不停留在绑定时刻。
				touchRelayFetchProgress(fetchID, received)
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

// markRelayCancelledByUpload 按 uploadId 标记取消（仅发起会话、进行中），
// 状态落 canceled（迟到完成回调不再覆盖），返回制品 ID。
// 已终态返回 false，不把 done/error 改写成 canceled。
func markRelayCancelledByUpload(uploadID string, identity browserIdentity) (string, bool) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	p, ok := relayProgressByUpload[uploadID]
	if !ok || !identity.mine(p.tenant, p.sessionHash) || p.state != "active" {
		return "", false
	}
	p.cancelled = true
	p.state = "canceled"
	p.reason = "已取消"
	p.updated = time.Now()
	return p.artifactID, true
}

// recordRelayUploadCancelled 分片阶段取消（尚无中转登记）时落一条
// canceled 记录，前端轮询 upload 进度能看到 canceled 而不是无记录
// 继续等；已有记录不覆盖（进行中由 markRelayCancelledByUpload 处理）。
// 同会话之后同 ID 重传时终态记录可被 recordRelayUploadFor 覆盖。
func recordRelayUploadCancelled(uploadID string, identity browserIdentity, name string) {
	if uploadID == "" {
		return
	}
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	if _, ok := relayProgressByUpload[uploadID]; ok {
		return
	}
	relayProgressByUpload[uploadID] = &relayUploadProgress{
		owner: identity.owner, tenant: identity.tenant, sessionHash: identity.sessionHash,
		name: name, cancelled: true, state: "canceled", reason: "已取消",
		updated: time.Now(),
	}
}

// markRelayCancelledByArtifact 按制品 ID 标记取消（浏览器断开最后一片请求时），
// 状态落 canceled；已终态不覆盖。
func markRelayCancelledByArtifact(artifactID string) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	if uploadID, ok := relayProgressByArt[artifactID]; ok {
		if p, ok := relayProgressByUpload[uploadID]; ok && p.state == "active" {
			p.cancelled = true
			p.state = "canceled"
			p.reason = "已取消"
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

// markRelayFetchJobCancelled 把进行中的抓取任务落 canceled（仅发起
// 会话、op 在 allowed 内），返回任务的 op/device/taskID 供撤销租约。
// 未绑定 taskID（尚未下发）也落 canceled：relayAsync 认领时排除已
// 取消任务，不会再下发。已终态返回 ok=false，不改写 done/error。
func markRelayFetchJobCancelled(id string, identity browserIdentity, allowed ...string) (op, deviceID, taskID string, ok bool) {
	relayProgressMu.Lock()
	defer relayProgressMu.Unlock()
	j, found := relayFetchJobs[id]
	if !found || !identity.mine(j.tenant, j.sessionHash) || j.state != "active" {
		return "", "", "", false
	}
	for _, a := range allowed {
		if j.op == a {
			j.cancelled = true
			j.state = "canceled"
			j.reason = "已取消"
			j.updated = time.Now()
			return j.op, j.deviceID, j.taskID, true
		}
	}
	return "", "", "", false
}

// cancelRelayFetchLeaseForSession 无 id 取消（发起页自身）：只取消本会话
// 在该设备该 op 最新登记的进行中任务并撤销其绑定租约，不退回
// LatestTask——同租户另一浏览器后发起的抓取不能被本页无 id 取消误撤，
// 他人也不能借无 id 取消发起者的任务。任务状态落 canceled；未绑定
// taskID 时同样落 canceled 且 relayAsync 不再下发。无本会话任务
// （或旧无会话记录）返回 false。
func (s *Server) cancelRelayFetchLeaseForSession(deviceID, op string, identity browserIdentity) bool {
	if deviceID == "" {
		return false
	}
	relayProgressMu.Lock()
	var bestID string
	var bestSeq int64
	for id, j := range relayFetchJobs {
		if j.deviceID != deviceID || j.op != op || j.state != "active" || j.cancelled {
			continue
		}
		if !identity.mine(j.tenant, j.sessionHash) {
			continue
		}
		if bestID == "" || j.seq > bestSeq {
			bestID, bestSeq = id, j.seq
		}
	}
	relayProgressMu.Unlock()
	if bestID == "" {
		return false
	}
	jobOp, jobDevice, taskID, ok := markRelayFetchJobCancelled(bestID, identity, op)
	if !ok {
		return false
	}
	if taskID != "" {
		s.cancelRelayFetchLeaseByTask(taskID, jobDevice, jobOp)
	}
	return true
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
//   - kind=upload&id=<uploadId>：分片阶段删服务端 spool 并落 canceled 记录；
//     已进入服务端→设备段则落 canceled、切断 /dl/ 流并删中转制品，设备删临时文件；
//   - kind=fetch：任务落 canceled 并撤销绑定租约、删已收分片，
//     设备下一片收到 410 后停止上传；
//   - kind=gallery[&id=<fetchId>]：同 fetch；带 id 时先校验任务
//     归属/op，不误撤他人的抓取，未下发绑定也落 canceled 不再下发；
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
		chunkName := ""
		mediaChunkMu.Lock()
		if up, ok := mediaChunks[uploadID]; ok && identity.mine(up.tenant, up.sessionHash) {
			chunkName = up.name
			deleteMediaChunkLocked(uploadID)
			cancelled = true
		}
		mediaChunkMu.Unlock()
		if cancelled {
			// 分片阶段尚无中转登记时落 canceled 记录供轮询收尾；
			// 已有登记时不覆盖，下面 mark 落 canceled。
			recordRelayUploadCancelled(uploadID, identity, chunkName)
		}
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
			allowed := []string{"files_fetch", "rec_stop"}
			if req.Kind == "gallery" {
				allowed = []string{"gallery_fetch"}
			}
			// 先落 canceled 再撤销绑定租约：未绑定（尚未下发）也算
			// 取消成功且 relayAsync 不再下发；已终态/他人任务不改写。
			jobOp, jobDevice, jobTaskID, ok := markRelayFetchJobCancelled(id, identity, allowed...)
			if !ok {
				break
			}
			if jobTaskID != "" {
				s.cancelRelayFetchLeaseByTask(jobTaskID, jobDevice, jobOp)
			}
			cancelled = true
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
