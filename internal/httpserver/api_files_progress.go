package httpserver

import (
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
// RTC 直传与浏览器↔服务端两段前端自己能计量，不走这里。

type relayUploadProgress struct {
	owner      string
	artifactID string
	size       int64
	served     int64
	cancelled  bool
	updated    time.Time
}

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
func recordRelayUpload(uploadID, owner, artifactID string, size int64) {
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
		owner: owner, artifactID: artifactID, size: size, updated: now,
	}
	relayProgressByArt[artifactID] = uploadID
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
//   - kind=fetch：当前设备最新 files_fetch 任务已接收字节（设备→服务端）；
//   - kind=upload&id=<uploadId>：设备已下载字节（服务端→设备），仅上传者本人可查。
func (s *Server) handleFilesTransferProgress(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	switch r.URL.Query().Get("kind") {
	case "fetch":
		deviceID, ok := s.currentDeviceID(sess)
		if !ok {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"active": false, "received": 0}})
			return
		}
		task, found := mediaLeases.LatestTask(deviceID, "files_fetch")
		if !found {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"active": false, "received": 0}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
			"active": true, "received": task.Received, "started": task.CreatedAt.UnixMilli(),
		}})
	case "upload":
		uploadID := strings.TrimSpace(r.URL.Query().Get("id"))
		owner := "browser:" + sess.TenantID + "\x00" + sess.UserID
		relayProgressMu.Lock()
		expireRelayProgressLocked(time.Now())
		p, found := relayProgressByUpload[uploadID]
		var served, size int64
		if found && p.owner == owner {
			served, size = p.served, p.size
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
			"active": true, "served": served, "size": size,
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

// handleFilesTransferCancel 浏览器取消文件管理中转传输，真正停掉并清理临时数据：
//   - kind=upload&id=<uploadId>：分片阶段删服务端 spool（内存/临时文件）；
//     已进入服务端→设备段则标记取消切断 /dl/ 流并删中转制品，设备删临时文件；
//   - kind=fetch：撤销当前设备 files_fetch 租约任务并删已收分片，
//     设备下一片收到 410 后停止上传。
//
// RTC 直传取消走 DataChannel file_cancel，不经这里。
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
	case "fetch":
		if deviceID, ok := s.currentDeviceID(sess); ok {
			if task, found := mediaLeases.LatestTask(deviceID, "files_fetch"); found {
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
				cancelled = true
			}
		}
	default:
		writeErr(w, http.StatusUnprocessableEntity, "bad kind")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"cancelled": cancelled}})
}
