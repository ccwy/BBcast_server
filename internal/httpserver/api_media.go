package httpserver

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/media"
	"bbcast/server/internal/store"
)

const (
	// 单个媒体文件上限。设备按 8MB 分片上传，绕开网关单请求上限；
	// 但总大小必须有上限，否则未登录的伪造请求也能把磁盘写满。
	maxDeviceMediaBytes = int64(2) << 30
	mediaChunkBytes     = 8 << 20
	maxChunkUploads     = 64
	maxMediaUploads     = 3
	// 浏览器上传按分片转发（前端每片 2MB），单片上限放宽到 64MB，整体文件大小不再限制
	maxBrowserChunk = 64 << 20
)

type mediaUpload struct {
	deviceID string
	taskID   string
	path     string
	size     int64
	updated  time.Time
}

var (
	mediaChunkMu sync.Mutex
	mediaChunks  = map[string]*mediaUpload{}
	// 限制同时写入的整文件上传数量，避免大量并发请求占满磁盘 IO。
	mediaUploadSlots = make(chan struct{}, maxMediaUploads)
)

var mediaContentTypes = map[string]string{
	"jpg":  "image/jpeg",
	"jpeg": "image/jpeg",
	"png":  "image/png",
	"webp": "image/webp",
	"gif":  "image/gif",
	"mp4":  "video/mp4",
	"webm": "video/webm",
	"mkv":  "video/x-matroska",
	"3gp":  "video/3gpp",
	"mov":  "video/quicktime",
	"wav":  "audio/wav",
	"mp3":  "audio/mpeg",
	"m4a":  "audio/mp4",
	"aac":  "audio/aac",
	"ogg":  "audio/ogg",
	"opus": "audio/opus",
}

// handleMediaList 返回服务端媒体库（相机照片/录像、相册抓取的媒体）。
func (s *Server) handleMediaList(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	items := s.Media.List(source)
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleMediaFile 以内联方式返回媒体文件，供 <img>/<video> 直接播放（鉴权走会话 Cookie）。
func (s *Server) handleMediaFile(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/media/file/"), "/")
	if id == "" || strings.Contains(id, "/") {
		writeErr(w, http.StatusUnprocessableEntity, "missing id")
		return
	}
	// 相册/文件预览在内存里，直接 ServeContent 支持 Range 播放
	if it, data, ok := s.Media.GetMem(id); ok {
		ctype := mediaContentTypes[it.Ext]
		if ctype == "" {
			ctype = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ctype)
		disposition := "inline"
		if r.URL.Query().Get("download") != "" {
			disposition = "attachment"
		}
		w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": mediaDownloadName(it)}))
		w.Header().Set("Cache-Control", "private, max-age=300")
		http.ServeContent(w, r, mediaDownloadName(it), it.CreatedAt, bytes.NewReader(data))
		return
	}
	it, full, ok := s.Media.Get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	f, err := os.Open(full)
	if err != nil {
		writeErr(w, http.StatusNotFound, "file missing")
		return
	}
	defer f.Close()
	ctype := mediaContentTypes[it.Ext]
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	disposition := "inline"
	if r.URL.Query().Get("download") != "" {
		disposition = "attachment"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": mediaDownloadName(it)}))
	w.Header().Set("Cache-Control", "private, max-age=300")
	http.ServeContent(w, r, mediaDownloadName(it), it.CreatedAt, f)
}

func mediaDownloadName(it media.Item) string {
	name := strings.TrimSpace(it.Name)
	if name == "" {
		name = it.ID
	}
	ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(it.Ext)), ".")
	if ext != "" && !strings.HasSuffix(strings.ToLower(name), "."+ext) {
		name += "." + strings.TrimPrefix(it.Ext, ".")
	}
	return name
}

func (s *Server) handleMediaDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || req.ID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	if !s.Media.Delete(req.ID) {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// leaseErrorStatus 把内存租约错误映射成对设备可操作的 HTTP 状态：
// 410 表示任务已随服务端重启/撤销消失，客户端必须换新任务从头传；
// 401/403 表示租约缺失、设备或动作不匹配。
func leaseErrorStatus(err error) (int, string) {
	switch {
	case errors.Is(err, errLeaseMissing):
		return http.StatusUnauthorized, "lease required"
	case errors.Is(err, errTaskGone), errors.Is(err, errLeaseExpired):
		return http.StatusGone, "task expired, restart upload"
	case errors.Is(err, errLeaseInvalid):
		return http.StatusForbidden, "lease mismatch"
	case errors.Is(err, errTaskBusy):
		return http.StatusConflict, "task busy"
	default:
		return http.StatusInternalServerError, "lease error"
	}
}

// requireMediaLease 必须在读 body / 创建临时文件之前调用。
func (s *Server) requireMediaLease(w http.ResponseWriter, r *http.Request, deviceID string) (mediaTask, bool) {
	action := strings.TrimSpace(r.Header.Get("X-BB-Action"))
	if action == "" {
		writeErr(w, http.StatusUnauthorized, "lease action required")
		return mediaTask{}, false
	}
	task, err := mediaLeases.Validate(r.Header.Get("X-BB-Lease"), deviceID, action)
	if err != nil {
		code, reason := leaseErrorStatus(err)
		writeErr(w, code, reason)
		return mediaTask{}, false
	}
	return task, true
}

// handleMediaLeaseClaim 设备凭服务端下发的 taskId 换一张新租约。
// 任务只在内存里：服务端重启后 taskId 查不到，返回 410，客户端必须重新发起命令、从头上传。
func (s *Server) handleMediaLeaseClaim(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	deviceID := strings.TrimSpace(r.Header.Get("X-BB-Device"))
	sigB64 := strings.TrimSpace(r.Header.Get("X-BB-Sig"))
	if deviceID == "" || sigB64 == "" {
		writeErr(w, http.StatusUnauthorized, "device auth required")
		return
	}
	dev, ok := s.St.DeviceByID(deviceID)
	if !ok || dev.Revoked {
		writeErr(w, http.StatusUnauthorized, "unknown device")
		return
	}
	var req struct {
		TaskID string `json:"taskId"`
		Action string `json:"action"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil ||
		strings.TrimSpace(req.TaskID) == "" || strings.TrimSpace(req.Action) == "" {
		writeErr(w, http.StatusUnprocessableEntity, "bad request")
		return
	}
	req.TaskID = strings.TrimSpace(req.TaskID)
	req.Action = strings.TrimSpace(req.Action)
	pub, err := base64.StdEncoding.DecodeString(dev.PubKeyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		writeErr(w, http.StatusUnauthorized, "bad key")
		return
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), []byte(req.TaskID+"\n"+req.Action), sig) {
		writeErr(w, http.StatusForbidden, "bad signature")
		return
	}
	token, expires, err := mediaLeases.Claim(req.TaskID, deviceID, req.Action)
	if err != nil {
		code, reason := leaseErrorStatus(err)
		writeErr(w, code, reason)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"lease": token, "taskId": req.TaskID, "expiresAt": expires.UnixMilli(),
	})
}

// mediaUploadSigningPayload 绑定设备、任务、上传 ID、动作、offset、追加/结束标记和 body 摘要。
// 只签 body 会让中途篡改 offset/finish/upload 成为可能，因此这些元数据必须一起签名。
func mediaUploadSigningPayload(deviceID, taskID, uploadID, action string, offset int64, appendMode, finish bool, digest []byte) []byte {
	appendBit, finishBit := "0", "0"
	if appendMode {
		appendBit = "1"
	}
	if finish {
		finishBit = "1"
	}
	return []byte("bbcast-media-v2\n" + deviceID + "\n" + taskID + "\n" + uploadID + "\n" +
		action + "\n" + strconv.FormatInt(offset, 10) + "\n" + appendBit + "\n" + finishBit + "\n" +
		base64.StdEncoding.EncodeToString(digest))
}

// handleDeviceMediaUpload 接收设备直传的媒体文件（相机拍照/录像、相册按需抓取）。
// 默认拒绝：没有服务端下发的内存租约，不允许上传，也不创建临时文件。
func (s *Server) handleDeviceMediaUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	deviceID := r.Header.Get("X-BB-Device")
	sigB64 := r.Header.Get("X-BB-Sig")
	if deviceID == "" || sigB64 == "" {
		writeErr(w, http.StatusUnauthorized, "device auth required")
		return
	}
	dev, ok := s.St.DeviceByID(deviceID)
	if !ok || dev.Revoked {
		writeErr(w, http.StatusUnauthorized, "unknown device")
		return
	}
	task, ok := s.requireMediaLease(w, r, deviceID)
	if !ok {
		return
	}
	if task.UploadID != "" || task.Received > 0 {
		writeErr(w, http.StatusConflict, "task already has chunks")
		return
	}
	pub, err := base64.StdEncoding.DecodeString(dev.PubKeyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		writeErr(w, http.StatusUnauthorized, "bad key")
		return
	}

	if r.ContentLength > maxDeviceMediaBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "文件过大")
		return
	}
	select {
	case mediaUploadSlots <- struct{}{}:
		defer func() { <-mediaUploadSlots }()
	default:
		writeErr(w, http.StatusTooManyRequests, "上传任务过多，请稍后重试")
		return
	}

	tmp, err := os.CreateTemp(s.Media.TmpDir(), "bbcast-media-*")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "temp file failed")
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r.Body, maxDeviceMediaBytes+1))
	_ = tmp.Close()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	if n > maxDeviceMediaBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "文件过大")
		return
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	payload := mediaUploadSigningPayload(deviceID, task.ID, "", strings.TrimSpace(r.Header.Get("X-BB-Action")), 0, false, true, h.Sum(nil))
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), payload, sig) {
		writeErr(w, http.StatusForbidden, "bad signature")
		return
	}

	q := r.URL.Query()
	name := strings.TrimSpace(q.Get("name"))
	if len([]rune(name)) > 200 {
		name = string([]rune(name)[:200])
	}
	source := q.Get("source")
	switch source {
	case "gallery", "files", "recording-device", "screenshot":
	default:
		source = "camera"
	}
	f, err := os.Open(tmpName)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "open temp failed")
		return
	}
	defer f.Close()
	item, err := s.Media.Save(name, q.Get("kind"), source, q.Get("ext"), f, 0)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	mediaLeases.Complete(task.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"id": item.ID, "name": item.Name, "kind": item.Kind, "size": item.Size,
		"url": "/api/media/file/" + item.ID,
	})
}

// handleDeviceMediaChunk 设备分片上传媒体（避免网关对单请求体积的限制）：每片 8MB，按片签名。
// upload 为设备生成的唯一 ID；append=1 续写，finish=1 表示最后一片并落库。
func (s *Server) handleDeviceMediaChunk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	deviceID := r.Header.Get("X-BB-Device")
	sigB64 := r.Header.Get("X-BB-Sig")
	if deviceID == "" || sigB64 == "" {
		writeErr(w, http.StatusUnauthorized, "device auth required")
		return
	}
	dev, ok := s.St.DeviceByID(deviceID)
	if !ok || dev.Revoked {
		writeErr(w, http.StatusUnauthorized, "unknown device")
		return
	}
	// 先验租约，再读 body。租约失效时这里直接返回，不会创建/追加临时文件。
	task, ok := s.requireMediaLease(w, r, deviceID)
	if !ok {
		return
	}
	pub, err := base64.StdEncoding.DecodeString(dev.PubKeyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		writeErr(w, http.StatusUnauthorized, "bad key")
		return
	}
	q := r.URL.Query()
	uploadID := strings.TrimSpace(q.Get("upload"))
	if uploadID == "" || len(uploadID) > 80 || strings.ContainsAny(uploadID, "/\\") {
		writeErr(w, http.StatusBadRequest, "bad upload id")
		return
	}
	appendMode := q.Get("append") == "1"
	finish := q.Get("finish") == "1"
	offset := int64(0)
	if v := strings.TrimSpace(q.Get("offset")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "bad offset")
			return
		}
		offset = n
	} else if appendMode {
		// 旧客户端没有 offset；分片续传必须明确 offset，否则无法判断是否重复追加。
		writeErr(w, http.StatusBadRequest, "offset required")
		return
	}

	// 任务的第一个分片必须从 0 开始。服务端重启后任务不存在，客户端拿旧 task/uploadId
	// 过来时会走 410，必须重新创建任务、使用新的 uploadId 从 0 上传。
	if task.UploadID == "" {
		if appendMode || offset != 0 {
			writeErr(w, http.StatusGone, "task expired, restart upload")
			return
		}
	} else if task.UploadID != uploadID {
		writeErr(w, http.StatusConflict, "upload id mismatch")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, mediaChunkBytes+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	if len(body) > mediaChunkBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "分片过大")
		return
	}
	digest := sha256.Sum256(body)
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	payload := mediaUploadSigningPayload(deviceID, task.ID, uploadID, strings.TrimSpace(r.Header.Get("X-BB-Action")), offset, appendMode, finish, digest[:])
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), payload, sig) {
		writeErr(w, http.StatusForbidden, "bad signature")
		return
	}

	now := time.Now()
	mediaChunkMu.Lock()
	// 清理超过 30 分钟未完成的临时分片
	for id, up := range mediaChunks {
		if now.Sub(up.updated) > 30*time.Minute {
			_ = os.Remove(up.path)
			delete(mediaChunks, id)
		}
	}
	up := mediaChunks[uploadID]
	if up == nil {
		// 任务存在但内存分片状态没了，说明状态不一致（典型是服务端重启/被清理），
		// 不能把新分片直接 append 到一个不存在的文件，必须让客户端从头开始。
		if task.Received > 0 || appendMode || offset != 0 {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusGone, "upload state lost, restart upload")
			return
		}
		if len(mediaChunks) >= maxChunkUploads {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusTooManyRequests, "上传任务过多，请稍后重试")
			return
		}
		if err := mediaLeases.BindUpload(task.ID, uploadID); err != nil {
			mediaChunkMu.Unlock()
			code, reason := leaseErrorStatus(err)
			writeErr(w, code, reason)
			return
		}
		f, err := os.CreateTemp(s.Media.TmpDir(), "bbcast-media-*")
		if err != nil {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "temp file failed")
			return
		}
		_ = f.Close()
		up = &mediaUpload{deviceID: deviceID, taskID: task.ID, path: f.Name()}
		mediaChunks[uploadID] = up
	}
	if up.deviceID != deviceID || up.taskID != task.ID {
		mediaChunkMu.Unlock()
		writeErr(w, http.StatusForbidden, "device/task mismatch")
		return
	}
	if appendMode && offset != up.size {
		received := up.size
		mediaChunkMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"reason": "offset mismatch", "received": received})
		return
	}
	if !appendMode && up.size != 0 {
		mediaChunkMu.Unlock()
		writeErr(w, http.StatusConflict, "upload already started")
		return
	}
	if up.size+int64(len(body)) > maxDeviceMediaBytes {
		delete(mediaChunks, uploadID)
		mediaChunkMu.Unlock()
		_ = os.Remove(up.path)
		writeErr(w, http.StatusRequestEntityTooLarge, "文件过大")
		return
	}
	path := up.path
	if len(body) > 0 {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "open temp failed")
			return
		}
		_, werr := f.Write(body)
		_ = f.Close()
		if werr != nil {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "write failed")
			return
		}
	}
	up.size += int64(len(body))
	up.updated = now
	total := up.size
	mediaChunkMu.Unlock()
	mediaLeases.Progress(task.ID, total)

	if !finish {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "received": total})
		return
	}

	mediaChunkMu.Lock()
	delete(mediaChunks, uploadID)
	mediaChunkMu.Unlock()
	defer os.Remove(path)

	name := strings.TrimSpace(q.Get("name"))
	if len([]rune(name)) > 200 {
		name = string([]rune(name)[:200])
	}
	source := q.Get("source")
	switch source {
	case "gallery", "files", "recording-device", "screenshot":
	default:
		source = "camera"
	}
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "open temp failed")
		return
	}
	defer f.Close()
	// maxBytes 传 0 表示不限制大小
	item, err := s.Media.Save(name, q.Get("kind"), source, q.Get("ext"), f, 0)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	mediaLeases.Complete(task.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"id": item.ID, "name": item.Name, "kind": item.Kind, "size": item.Size,
		"url": "/api/media/file/" + item.ID,
	})
}

// handleFileUpload 浏览器上传文件到设备当前目录（二进制 HTTP，不再使用 Base64）。
// 支持分片：append=true 表示续写同一个文件；前端按 2MB 分片，因此不再限制单个文件大小。
// 元数据通过 query params 传递，文件内容走 HTTP 二进制 body。
// 服务端把分片写入临时文件，全部收完后让设备通过 HTTP 下载完整文件（二进制，无 Base64）。
func (s *Server) handleFileUpload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	dir := strings.TrimSpace(q.Get("path"))
	name := strings.TrimSpace(q.Get("name"))
	if name == "" || strings.ContainsAny(name, "/\\") {
		writeErr(w, http.StatusUnprocessableEntity, "文件名无效")
		return
	}
	appendMode := q.Get("append") == "1" || q.Get("append") == "true"
	finish := q.Get("finish") == "1" || q.Get("finish") == "true"
	uploadID := strings.TrimSpace(q.Get("upload"))
	if uploadID == "" {
		uploadID = name + "-" + sess.TenantID
	}

	// 读取二进制 body
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBrowserChunk))
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "read body failed")
		return
	}

	// 用临时文件存储分片（复用 mediaChunks 机制）
	now := time.Now()
	mediaChunkMu.Lock()
	for id, up := range mediaChunks {
		if now.Sub(up.updated) > 30*time.Minute {
			_ = os.Remove(up.path)
			delete(mediaChunks, id)
		}
	}
	up := mediaChunks[uploadID]
	if up == nil {
		if appendMode {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusConflict, "upload not started")
			return
		}
		if len(mediaChunks) >= maxChunkUploads {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusTooManyRequests, "上传任务过多，请稍后重试")
			return
		}
		f, err := os.CreateTemp(s.Media.TmpDir(), "bbcast-file-upload-*")
		if err != nil {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "temp file failed")
			return
		}
		_ = f.Close()
		up = &mediaUpload{deviceID: "", taskID: "", path: f.Name()}
		mediaChunks[uploadID] = up
	}
	if len(body) > 0 {
		f, err := os.OpenFile(up.path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "open temp failed")
			return
		}
		_, werr := f.Write(body)
		_ = f.Close()
		if werr != nil {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "write failed")
			return
		}
	}
	up.size += int64(len(body))
	up.updated = now
	total := up.size
	path := up.path
	mediaChunkMu.Unlock()

	if !finish {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "received": total})
		return
	}

	// 所有分片已收完：删除临时记录，让设备通过 HTTP 下载完整文件
	mediaChunkMu.Lock()
	delete(mediaChunks, uploadID)
	mediaChunkMu.Unlock()
	defer os.Remove(path)

	// 把临时文件放到媒体库，让设备通过 HTTP 二进制下载
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "open temp failed")
		return
	}
	defer f.Close()
	// 存为内容寻址制品，让设备用 /dl/<id> + 设备签名(X-BB-Device/X-BB-Sig) 下载。
	// 复用 APK 推送同一条“设备鉴权下载”链路；原来的 /api/media/file/<id> 只认浏览器会话，设备下载会 401。
	// 上传到设备的中转文件放 artifacts/tmp/ 临时目录，设备下载完成即清理
	sha, size, err := s.Art.SaveTemp(f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "保存文件失败")
		return
	}
	art := store.Artifact{ID: store.NewID(), TenantID: sess.TenantID, SHA256: sha, Size: size, Name: name, CreatedAt: time.Now(), CreatedBy: sess.UserID}
	if err := s.St.CreateArtifact(art); err != nil {
		writeErr(w, http.StatusInternalServerError, "登记文件失败")
		return
	}
	ok := s.relayData(w, r, sess, "files_write_url", map[string]any{
		"dir": dir, "name": name, "url": "/dl/" + art.ID, "artifactId": art.ID, "sha256": sha, "size": size,
	}, 120000)
	cleanup := func() {
		if a, found := s.St.DeleteArtifact(art.ID); found && !s.St.ArtifactSHAReferenced(a.SHA256, a.ID) {
			s.Art.Remove(a.SHA256)
		}
	}
	if ok {
		// 设备已下载写入完成，立即清理中转临时文件
		cleanup()
	} else {
		// 失败/超时设备可能还在下载，延时 10 分钟再清理
		time.AfterFunc(10*time.Minute, cleanup)
	}
}

func (s *Server) handleSMSSend(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Number string `json:"number"`
		Body   string `json:"body"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Number = strings.TrimSpace(req.Number)
	if req.Number == "" || len(req.Number) > 32 || strings.TrimSpace(req.Body) == "" || len([]rune(req.Body)) > 500 {
		writeErr(w, http.StatusUnprocessableEntity, "号码或内容无效")
		return
	}
	s.relayData(w, r, sess, "sms_send", map[string]any{"number": req.Number, "body": req.Body}, 20000)
}

func (s *Server) handleCameraPreview(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		On     bool   `json:"on"`
		Fps    int    `json:"fps"`
		Facing string `json:"facing"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	op := "camera_preview_stop"
	if req.On {
		op = "camera_preview_start"
	}
	facing := "back"
	if req.Facing == "front" {
		facing = "front"
	}
	// 首次可能需要等待用户在设备上授权相机，超时给足 60 秒
	s.relayData(w, r, sess, op, map[string]any{"fps": req.Fps, "facing": facing}, 60000)
}

func (s *Server) handleCameraRecord(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	op := "camera_record_stop"
	if req.Action == "start" {
		op = "camera_record_start"
	}
	s.relayData(w, r, sess, op, map[string]any{}, 60000)
}

// handleScreenshot 触发“设备端真截屏”：设备自己截屏（无障碍 takeScreenshot / 本机 ADB screencap），
// 截到的图片由设备走二进制分片上传（MediaUploader → /api/media/device/chunk，source=screenshot）直接存入
// 媒体库 <data>/media/screenshots/。这里只做指令中继，不再回传/解码 base64。
func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.relayData(w, r, sess, "screenshot", map[string]any{}, 60000)
}
