package httpserver

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/media"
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

// handleDeviceMediaUpload 接收设备直传的媒体文件（相机拍照/录像、相册按需抓取）。
// 设备用长期 Ed25519 私钥对 body 的 SHA-256 签名，避免媒体被任意第三方写入。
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

	tmp, err := os.CreateTemp("", "bbcast-media-*")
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
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), h.Sum(nil), sig) {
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
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), digest[:], sig) {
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
	if !appendMode || up == nil {
		if len(mediaChunks) >= maxChunkUploads {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusTooManyRequests, "上传任务过多，请稍后重试")
			return
		}
		if up != nil {
			_ = os.Remove(up.path) // 同一 upload id 重新开始：清掉旧临时文件
		}
		f, err := os.CreateTemp("", "bbcast-media-*")
		if err != nil {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusInternalServerError, "temp file failed")
			return
		}
		_ = f.Close()
		up = &mediaUpload{deviceID: deviceID, path: f.Name()}
		mediaChunks[uploadID] = up
	}
	if up.deviceID != deviceID {
		mediaChunkMu.Unlock()
		writeErr(w, http.StatusForbidden, "device mismatch")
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
	writeJSON(w, http.StatusOK, map[string]any{
		"id": item.ID, "name": item.Name, "kind": item.Kind, "size": item.Size,
		"url": "/api/media/file/" + item.ID,
	})
}

// handleFileUpload 浏览器上传文件到设备当前目录（base64 经设备中继写入）。
// 支持分片：append=true 表示续写同一个文件；前端按 2MB 分片，因此不再限制单个文件大小。
func (s *Server) handleFileUpload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Path   string `json:"path"`
		Name   string `json:"name"`
		Base64 string `json:"base64"`
		Append bool   `json:"append"`
		Finish bool   `json:"finish"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBrowserChunk)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || strings.ContainsAny(req.Name, "/\\") {
		writeErr(w, http.StatusUnprocessableEntity, "文件名无效")
		return
	}
	if req.Base64 == "" {
		writeErr(w, http.StatusUnprocessableEntity, "文件为空")
		return
	}
	s.relayData(w, r, sess, "files_write", map[string]any{
		"dir": req.Path, "name": req.Name, "base64": req.Base64,
		"append": req.Append, "finish": req.Finish,
	}, 60000)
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
		On  bool `json:"on"`
		Fps int  `json:"fps"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	op := "camera_preview_stop"
	if req.On {
		op = "camera_preview_start"
	}
	// 首次可能需要等待用户在设备上授权相机，超时给足 60 秒
	s.relayData(w, r, sess, op, map[string]any{"fps": req.Fps}, 60000)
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
