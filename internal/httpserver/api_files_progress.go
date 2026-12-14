package httpserver

import (
	"net/http"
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
}

func (c *countingWriter) Write(p []byte) (int, error) {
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
