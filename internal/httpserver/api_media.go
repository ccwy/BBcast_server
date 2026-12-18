package httpserver

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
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
	// 设备按 8MB 分片上传，绕开网关单请求上限；总大小不设上限。
	mediaChunkBytes = 8 << 20
	maxChunkUploads = 64
	maxMediaUploads = 3
	// 浏览器上传按分片转发（前端每片 2MB），单片上限 64MB，总大小不设上限。
	maxBrowserChunk = 64 << 20
	// 上传中转先放内存（服务端是中转不是存储）；超过该阈值的大文件
	// 流式写入临时文件，避免整文件占用内存。阈值只是内存/临时文件分界，
	// 不是文件大小上限。
	uploadMemThreshold = 64 << 20
)

// mediaUpload 中转分片内存缓冲：服务端只是中转，分片不落持久化目录。
type mediaUpload struct {
	deviceID string
	taskID   string
	// owner 上传所有者绑定：设备为 device:<id>，浏览器为 browser:<tenant>\x00<user>。
	// uploadId 由客户端生成、可能碰撞或被猜测，只有所有者能续写/完成该上传。
	owner string
	// tenant/sessionHash 浏览器上传的共享可见与取消绑定（见 browserIdentity）；
	// 设备分片为空。旧无会话记录 sessionHash 为空、不可被他人取消。
	tenant      string
	sessionHash string
	// 浏览器上传绑定的目标目录与文件名，中途不得更换。
	dir     string
	name    string
	spool   *uploadSpool
	updated time.Time
}

var (
	mediaChunkMu sync.Mutex
	mediaChunks  = map[string]*mediaUpload{}
	// 限制同时写入的整文件上传数量，避免大量并发请求占满磁盘 IO。
	mediaUploadSlots = make(chan struct{}, maxMediaUploads)
)

// uploadSpool 上传中转缓冲：阈值内放内存，超过后流式落临时文件。
// 总大小不限，内存占用有界（单上传至多约 uploadMemThreshold + 一个分片）。
type uploadSpool struct {
	buf  []byte
	file *os.File
	path string
	size int64
	hash hash.Hash
}

func newUploadSpool() *uploadSpool {
	return &uploadSpool{hash: sha256.New()}
}

func (sp *uploadSpool) appendChunk(body []byte) error {
	if sp.file == nil && sp.size+int64(len(body)) > uploadMemThreshold {
		if err := ensureRelayTmpDir(); err != nil {
			return err
		}
		f, err := os.CreateTemp(relayTmpDir, "bbcast-media-*")
		if err != nil {
			return err
		}
		if _, err := f.Write(sp.buf); err != nil {
			f.Close()
			os.Remove(f.Name())
			return err
		}
		sp.file, sp.path, sp.buf = f, f.Name(), nil
	}
	if sp.file != nil {
		if _, err := sp.file.Write(body); err != nil {
			return err
		}
	} else {
		sp.buf = append(sp.buf, body...)
	}
	sp.hash.Write(body)
	sp.size += int64(len(body))
	return nil
}

// writeFrom 流式写入整个 reader（整文件上传），不整文件进内存。
func (sp *uploadSpool) writeFrom(r io.Reader) error {
	buf := make([]byte, 256<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if e := sp.appendChunk(buf[:n]); e != nil {
				return e
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (sp *uploadSpool) digest() []byte { return sp.hash.Sum(nil) }
func (sp *uploadSpool) shaHex() string { return hex.EncodeToString(sp.digest()) }

// discard 关闭并删除临时文件（过期/失败清理）。
func (sp *uploadSpool) discard() {
	if sp == nil {
		return
	}
	if sp.file != nil {
		sp.file.Close()
		sp.file = nil
	}
	if sp.path != "" {
		os.Remove(sp.path)
		sp.path = ""
	}
	sp.buf = nil
}

// open 返回可读流与清理函数。临时文件在清理时删除；
// 调用方若已把临时文件改名接管（AdoptTempFile），清理只删不存在的旧路径，无副作用。
func (sp *uploadSpool) open() (io.ReadCloser, error) {
	if sp.path == "" {
		return io.NopCloser(bytes.NewReader(sp.buf)), nil
	}
	if sp.file != nil {
		if err := sp.file.Close(); err != nil {
			return nil, err
		}
		sp.file = nil
	}
	return os.Open(sp.path)
}

// deleteMediaChunkLocked 删除分片并清理其临时文件。调用方须持有 mediaChunkMu。
func deleteMediaChunkLocked(id string) *mediaUpload {
	up, ok := mediaChunks[id]
	if !ok {
		return nil
	}
	delete(mediaChunks, id)
	up.spool.discard()
	return up
}

// detachMediaChunkLocked 只摘除分片映射：finish 后 spool 交给调用方保存并清理。
func detachMediaChunkLocked(id string) *mediaUpload {
	up := mediaChunks[id]
	delete(mediaChunks, id)
	return up
}

// dropMediaChunksForDevice 删除设备时清其未完成分片上传缓冲与临时文件。
func dropMediaChunksForDevice(deviceID string) int {
	mediaChunkMu.Lock()
	defer mediaChunkMu.Unlock()
	n := 0
	for id, up := range mediaChunks {
		if up.deviceID == deviceID {
			deleteMediaChunkLocked(id)
			n++
		}
	}
	return n
}

func expireMediaChunksLocked(now time.Time) {
	for id, up := range mediaChunks {
		if now.Sub(up.updated) > 30*time.Minute {
			deleteMediaChunkLocked(id)
		}
	}
}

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
	"m4v":  "video/mp4",
	"ts":   "video/mp2t",
	"avi":  "video/x-msvideo",
	"bmp":  "image/bmp",
	"heic": "image/heic",
	"heif": "image/heif",
	"avif": "image/avif",
	"tif":  "image/tiff",
	"tiff": "image/tiff",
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
	writeJSON(w, http.StatusOK, map[string]any{"items": s.mediaViews(sess, items)})
}

// mediaItemView 媒体条目 + 所属设备名（按设备分目录后前端要能区分归属）。
type mediaItemView struct {
	media.Item
	DeviceName string `json:"deviceName,omitempty"`
}

// deviceNames 当前租户设备 ID→名称；已删设备/旧混放 unknown 查不到，留空由前端标注。
func (s *Server) deviceNames(sess *auth.Session) map[string]string {
	names := map[string]string{}
	if s.St == nil || sess == nil {
		return names
	}
	for _, d := range s.St.DevicesByTenant(sess.TenantID) {
		names[d.ID] = d.Name
	}
	return names
}

func (s *Server) mediaViews(sess *auth.Session, items []media.Item) []mediaItemView {
	names := s.deviceNames(sess)
	out := make([]mediaItemView, 0, len(items))
	for _, it := range items {
		out = append(out, mediaItemView{Item: it, DeviceName: names[it.DeviceID]})
	}
	return out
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

// handleDeviceRecordingStatus 设备核对一份设备录音是否已在服务端落盘。
// 上传最后一片的响应丢失时客户端无法区分「已保存」与「没传完」：
// 凭名称+大小+SHA-256 查询，找到才删本地文件，找不到才重试上传。
// 签名覆盖设备、名称、大小与哈希，防冒名探测其他设备录音。
func (s *Server) handleDeviceRecordingStatus(w http.ResponseWriter, r *http.Request) {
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
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil ||
		strings.TrimSpace(req.Name) == "" || req.Size <= 0 || len(req.SHA256) != 64 {
		writeErr(w, http.StatusUnprocessableEntity, "bad request")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.SHA256 = strings.ToLower(strings.TrimSpace(req.SHA256))
	pub, err := base64.StdEncoding.DecodeString(dev.PubKeyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		writeErr(w, http.StatusUnauthorized, "bad key")
		return
	}
	payload := "bbcast-rec-status-v1\n" + deviceID + "\n" + req.Name + "\n" +
		strconv.FormatInt(req.Size, 10) + "\n" + req.SHA256
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), []byte(payload), sig) {
		writeErr(w, http.StatusForbidden, "bad signature")
		return
	}
	if s.Media == nil {
		writeJSON(w, http.StatusOK, map[string]any{"found": false})
		return
	}
	item, found := s.Media.FindRecording(deviceID, req.Name, req.Size, req.SHA256)
	if !found {
		writeJSON(w, http.StatusOK, map[string]any{"found": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"found": true, "id": item.ID, "name": item.Name, "size": item.Size,
		"sha256": req.SHA256, "url": "/api/media/file/" + item.ID,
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
	q := r.URL.Query()
	kind, source, ext, metaOK := task.ValidateUploadMeta(q.Get("kind"), q.Get("source"), q.Get("ext"))
	if !metaOK {
		writeErr(w, http.StatusForbidden, "upload metadata mismatch")
		return
	}
	pub, err := base64.StdEncoding.DecodeString(dev.PubKeyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		writeErr(w, http.StatusUnauthorized, "bad key")
		return
	}

	select {
	case mediaUploadSlots <- struct{}{}:
		defer func() { <-mediaUploadSlots }()
	default:
		writeErr(w, http.StatusTooManyRequests, "上传任务过多，请稍后重试")
		return
	}
	// 整文件流式写入中转缓冲（阈值内内存、超阈值临时文件）并同步算摘要验签，
	// 总大小不限、内存有界；验签通过前不进媒体库。
	spool := newUploadSpool()
	defer spool.discard()
	if err := spool.writeFrom(r.Body); err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	payload := mediaUploadSigningPayload(deviceID, task.ID, "", strings.TrimSpace(r.Header.Get("X-BB-Action")), 0, false, true, spool.digest())
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), payload, sig) {
		writeErr(w, http.StatusForbidden, "bad signature")
		return
	}
	name := strings.TrimSpace(q.Get("name"))
	if len([]rune(name)) > 200 {
		name = string([]rune(name)[:200])
	}
	rc, err := spool.open()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "read upload failed")
		return
	}
	item, err := s.Media.SaveSized(deviceID, name, kind, source, ext, rc, spool.size)
	rc.Close()
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	mediaLeases.Complete(task.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"id": item.ID, "name": item.Name, "kind": item.Kind, "size": item.Size,
		"sha256": spool.shaHex(), "url": "/api/media/file/" + item.ID,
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
	kind, source, ext, metaOK := task.ValidateUploadMeta(q.Get("kind"), q.Get("source"), q.Get("ext"))
	if !metaOK {
		writeErr(w, http.StatusForbidden, "upload metadata mismatch")
		return
	}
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
	expireMediaChunksLocked(now)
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
		up = &mediaUpload{deviceID: deviceID, taskID: task.ID, owner: "device:" + deviceID, spool: newUploadSpool()}
		mediaChunks[uploadID] = up
	}
	if up.owner != "device:"+deviceID || up.deviceID != deviceID || up.taskID != task.ID {
		mediaChunkMu.Unlock()
		writeErr(w, http.StatusForbidden, "device/task mismatch")
		return
	}
	if appendMode && offset != up.spool.size {
		received := up.spool.size
		mediaChunkMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"reason": "offset mismatch", "received": received})
		return
	}
	if !appendMode && up.spool.size != 0 {
		// 同一 uploadId 重试首片（响应丢失/整轮重试）：回已接收字节，
		// 客户端跳到该 offset 续传，不重复追加也不整份重传。
		received := up.spool.size
		mediaChunkMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"reason": "offset mismatch", "received": received})
		return
	}
	if err := up.spool.appendChunk(body); err != nil {
		deleteMediaChunkLocked(uploadID)
		mediaChunkMu.Unlock()
		writeErr(w, http.StatusInternalServerError, "保存分片失败")
		return
	}
	up.updated = now
	total := up.spool.size
	mediaChunkMu.Unlock()
	mediaLeases.Progress(task.ID, total)

	if !finish {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "received": total})
		return
	}

	mediaChunkMu.Lock()
	detachMediaChunkLocked(uploadID)
	mediaChunkMu.Unlock()
	defer up.spool.discard()

	name := strings.TrimSpace(q.Get("name"))
	if len([]rune(name)) > 200 {
		name = string([]rune(name)[:200])
	}
	rc, err := up.spool.open()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "read upload failed")
		return
	}
	item, err := s.Media.SaveSized(deviceID, name, kind, source, ext, rc, total)
	rc.Close()
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	mediaLeases.Complete(task.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"id": item.ID, "name": item.Name, "kind": item.Kind, "size": item.Size,
		"sha256": up.spool.shaHex(), "url": "/api/media/file/" + item.ID,
	})
}

// handleFileUpload 浏览器上传文件到设备当前目录（二进制 HTTP，不再使用 Base64）。
// 支持分片：append=true 表示续写同一个文件；前端按 2MB 分片。
// 总大小不设上限、单片上限 64MB，单片超限明确回 413，绝不静默截断后当完整文件下发。
// uploadId 绑定所有者（租户+用户）与目标目录/文件名，他人不能续写或冒领完成。
// 服务端中转分片（阈值内内存、超阈值流式临时文件），收完后让设备通过 HTTP 下载完整文件。
func (s *Server) handleFileUpload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	dir := strings.TrimSpace(q.Get("path"))
	name := strings.TrimSpace(q.Get("name"))
	if name == "" || len([]rune(name)) > 200 || strings.ContainsAny(name, "/\\") || len(dir) > 1024 {
		writeErr(w, http.StatusUnprocessableEntity, "文件名无效")
		return
	}
	appendMode := q.Get("append") == "1" || q.Get("append") == "true"
	finish := q.Get("finish") == "1" || q.Get("finish") == "true"
	uploadID := strings.TrimSpace(q.Get("upload"))
	if uploadID == "" {
		if appendMode {
			writeErr(w, http.StatusConflict, "upload not started")
			return
		}
		uploadID = randomHex(16)
	}
	if len(uploadID) > 80 || strings.ContainsAny(uploadID, "/\\") {
		writeErr(w, http.StatusBadRequest, "bad upload id")
		return
	}
	identity := browserIdentityOf(sess)
	owner := identity.owner

	// 读取二进制 body：多读 1 字节判定超限，超限 413 而不是截断。
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBrowserChunk+1))
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "read body failed")
		return
	}
	if int64(len(body)) > maxBrowserChunk {
		writeErr(w, http.StatusRequestEntityTooLarge, "分片过大")
		return
	}

	now := time.Now()
	mediaChunkMu.Lock()
	expireMediaChunksLocked(now)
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
		up = &mediaUpload{owner: owner, tenant: identity.tenant, sessionHash: identity.sessionHash, dir: dir, name: name, spool: newUploadSpool()}
		mediaChunks[uploadID] = up
	} else {
		if up.owner != owner {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusForbidden, "upload owner mismatch")
			return
		}
		if up.dir != dir || up.name != name {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusConflict, "upload target mismatch")
			return
		}
		if !appendMode && up.spool.size > 0 {
			mediaChunkMu.Unlock()
			writeErr(w, http.StatusConflict, "upload already started")
			return
		}
	}
	if err := up.spool.appendChunk(body); err != nil {
		deleteMediaChunkLocked(uploadID)
		mediaChunkMu.Unlock()
		writeErr(w, http.StatusInternalServerError, "保存分片失败")
		return
	}
	up.updated = now
	total := up.spool.size
	if !finish {
		mediaChunkMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "received": total})
		return
	}
	detachMediaChunkLocked(uploadID)
	mediaChunkMu.Unlock()
	defer up.spool.discard()

	// 存为内容寻址制品，让设备用 /dl/<id> + 设备签名(X-BB-Device/X-BB-Sig) 下载。
	// 复用 APK 推送同一条“设备鉴权下载”链路；原来的 /api/media/file/<id> 只认浏览器会话，设备下载会 401。
	// 中转文件：内存中的存内存制品，临时文件直接改名接管（不整文件读进内存），
	// 设备下载完成即清理。
	var sha string
	var size int64
	if up.spool.path != "" {
		if up.spool.file != nil {
			err = up.spool.file.Close()
			up.spool.file = nil
		}
		if err == nil {
			sha, size, err = s.Art.AdoptTempFile(up.spool.path, up.spool.shaHex(), total)
		}
	} else {
		sha, size, err = s.Art.SaveTemp(bytes.NewReader(up.spool.buf))
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "保存文件失败")
		return
	}
	art := store.Artifact{ID: store.NewID(), TenantID: sess.TenantID, SHA256: sha, Size: size, Name: name, CreatedAt: time.Now(), CreatedBy: sess.UserID}
	if err := s.St.CreateArtifact(art); err != nil {
		// 制品元数据没登记上：清掉刚存的内容文件（同内容被其它制品
		// 引用时保留），不留无主文件。
		if !s.St.ArtifactSHAReferenced(sha, art.ID) {
			s.Art.Remove(sha)
		}
		writeErr(w, http.StatusInternalServerError, "登记文件失败")
		return
	}
	deviceID, devOK := s.currentDeviceID(sess)
	cleanup := func() {
		if a, found := s.St.DeleteArtifact(art.ID); found && !s.St.ArtifactSHAReferenced(a.SHA256, a.ID) {
			s.Art.Remove(a.SHA256)
		}
	}
	// 登记中转进度：设备经 /dl/ 下载的字节数前端可按 uploadId 轮询（服务端→设备段速度/进度）；
	// deviceId/name 供共享状态列表让另一个浏览器看到该传输。撞 ID
	// （另一浏览器/同会话进行中同 uploadId）拒绝登记：清掉本次刚建的
	// 制品回 409，不下发、不 finishRelayUpload 碰原任务状态。
	if !recordRelayUploadFor(uploadID, identity, art.ID, size, deviceID, name) {
		cleanup()
		writeErr(w, http.StatusConflict, "传输任务 ID 冲突")
		return
	}
	if !devOK || !s.H.IsOnline(deviceID) {
		finishRelayUpload(uploadID, false, "device offline")
		cleanup()
		writeErr(w, http.StatusConflict, "device offline")
		return
	}
	// 异步等设备下载写入完成，最后一片请求立即返回：大文件第二段可达分钟级，
	// 阻塞请求会被反代 proxy_read_timeout 先断回 504，而文件其实已写入设备。
	// 前端轮询 progress 的 state 收尾；取消走 transfer/cancel 切断 /dl/ 流。
	s.relayAsync(deviceID, "files_write_url", map[string]any{
		"dir": dir, "name": name, "url": "/dl/" + art.ID, "artifactId": art.ID, "sha256": sha, "size": size,
	}, 3600000, func(ok bool, _ map[string]any, reason string) {
		finishRelayUpload(uploadID, ok, reason)
		if ok || relayCancelled(art.ID) {
			// 设备已写入完成（或已取消）：立即清理中转临时文件
			cleanup()
		} else {
			// 失败/超时设备可能还在下载，延时 10 分钟再清理
			time.AfterFunc(10*time.Minute, cleanup)
		}
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": map[string]any{
		"accepted": true, "received": total,
	}})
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

// handleCameraPreview 相机预览启停，支持 viewerId 观看者租约（多浏览器共享）：
// 已在预览且朝向相同时加入/续租观看者、不重复下发 start；任一浏览器停止
// 都真停并清全部观看者，另一浏览器靠 share state 同步停。
// 请求体 deviceId 带了按目标设备处理（校验属本租户），不带按会话当前设备：
// 前端续租/stop 带目标 deviceId 防切设备竞态误停/误续新设备。
func (s *Server) handleCameraPreview(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		On       bool   `json:"on"`
		Fps      int    `json:"fps"`
		Facing   string `json:"facing"`
		ViewerID string `json:"viewerId"`
		DeviceID string `json:"deviceId"`
		// JoinOnly 接管/续租只加入已在跑的预览（B 打开页面同步显示、
		// 观看者续租）：另一端已停/已换朝向/代次不符回 409，绝不
		// 拉起新预览、不停录像——开停以最新明确指令为准。
		JoinOnly bool   `json:"joinOnly"`
		Gen      uint64 `json:"gen"`
		// LeaveOnly 只退出本人观看者（开启等帧超时/启动失败清缓存）：
		// 不真停其他浏览器在看的预览；最后一个观看者退出时立即
		// 兜底停并清 preview 缓存，下次开启真下发 start 触发设备。
		LeaveOnly bool `json:"leaveOnly"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	facing := "back"
	if req.Facing == "front" {
		facing = "front"
	}
	viewer := validViewerID(req.ViewerID)
	deviceID, valid := s.targetDeviceID(sess, req.DeviceID)
	if !valid {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	if !req.On && req.LeaveOnly {
		if s.cameraLeaveOnly(sess.TenantID, deviceID, viewer) {
			// 最后一个观看者退出：同步兜底停清缓存，响应返回前
			// preview 已清，下次开启不会 join 幽灵缓存。
			s.cameraShareSnapshot(sess.TenantID, deviceID)
		}
		preview, recording, curFacing := s.cameraRecordingState(sess.TenantID, deviceID)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":   true,
			"data": map[string]any{"preview": preview, "recording": recording, "facing": curFacing, "gen": s.cameraPreviewGen(sess.TenantID, deviceID)},
		})
		return
	}
	if req.On && req.JoinOnly {
		preview, recording, curFacing := s.cameraRecordingState(sess.TenantID, deviceID)
		gen := s.cameraPreviewGen(sess.TenantID, deviceID)
		if preview && facing == curFacing && (req.Gen == 0 || req.Gen == gen || s.cameraViewerRegistered(sess.TenantID, deviceID, viewer)) &&
			deviceID != "" && s.H != nil && s.H.IsOnline(deviceID) {
			if joined, viewers := s.cameraJoin(sess.TenantID, deviceID, facing, viewer, false); joined {
				writeJSON(w, http.StatusOK, map[string]any{
					"ok": true, "shared": true,
					"data": map[string]any{"preview": true, "recording": recording, "facing": facing, "viewers": viewers, "gen": gen},
				})
				return
			}
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "reason": "预览已关闭",
			"data": map[string]any{"preview": preview, "recording": recording, "facing": curFacing, "gen": gen},
		})
		return
	}
	// 开停以最新指令为准、任一停全停：录像中停预览/切朝向不拦截，
	// 先停录像保存文件再执行最新预览指令，避免停预览关引擎丢录像；
	// 同朝向 preview on 是接管/续租，不停录像、放行 join。停录像
	// 失败时停预览仍全停（cameraLeave 置 stopPending 失败重试），
	// 切朝向则回报失败、不静默杀录像。
	if preview, recording, curFacing := s.cameraRecordingState(sess.TenantID, deviceID); recording &&
		(!req.On || !preview || facing != curFacing) {
		res, code, reason := s.relayTo(r, deviceID, "camera_record_stop", map[string]any{}, 60000)
		if code == http.StatusOK && (res.OK || strings.Contains(resultText(res), "当前没有进行中的录像")) {
			s.noteCameraRecording(sess.TenantID, deviceID, false)
		} else if req.On {
			writeRelayData(w, res, code, reason)
			return
		}
	}
	if req.On {
		// 已预览同朝向：登记观看者直接接管，不重启设备采集；
		// 设备已离线时不接管，走下面转发明确报错，不假装预览中。
		if deviceID != "" && s.H != nil && s.H.IsOnline(deviceID) {
			if joined, viewers := s.cameraJoin(sess.TenantID, deviceID, facing, viewer, true); joined {
				writeJSON(w, http.StatusOK, map[string]any{
					"ok": true, "shared": true,
					"data": map[string]any{"preview": true, "facing": facing, "viewers": viewers, "gen": s.cameraPreviewGen(sess.TenantID, deviceID)},
				})
				return
			}
		}
		// 首次可能需要等待用户在设备上授权相机，超时给足 60 秒
		if s.relayDataTo(w, r, deviceID, "camera_preview_start", map[string]any{"fps": req.Fps, "facing": facing}, 60000) {
			s.noteCameraPreview(sess.TenantID, deviceID, true, facing, viewer)
		}
		return
	}
	// 任一浏览器停预览都真停：清全部观看者后恒转发 stop。
	s.cameraLeave(sess.TenantID, deviceID, viewer)
	if s.relayDataTo(w, r, deviceID, "camera_preview_stop", map[string]any{"fps": req.Fps, "facing": facing}, 60000) {
		s.noteCameraPreview(sess.TenantID, deviceID, false, facing, viewer)
	}
}

// handleCameraRecord 相机录像启停。请求体 deviceId 带了按目标设备处理
// （校验属本租户），不带按会话当前设备：启停在途切设备不得误记/
// 误停刚切换的新设备，共享状态也记目标设备。
func (s *Server) handleCameraRecord(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Action   string `json:"action"`
		ViewerID string `json:"viewerId"`
		DeviceID string `json:"deviceId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	deviceID, valid := s.targetDeviceID(sess, req.DeviceID)
	if !valid || deviceID == "" {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	on := req.Action == "start"
	// 已在录像时重复开始（双浏览器同时点/状态同步窗口内再点）直接
	// 同步成功、不重复下发；停止恒下发，任一浏览器可停、最新指令为准。
	if on {
		if _, recording, _ := s.cameraRecordingState(sess.TenantID, deviceID); recording {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "shared": true,
				"data": map[string]any{"recording": true},
			})
			return
		}
	}
	op := "camera_record_stop"
	if on {
		op = "camera_record_start"
	}
	// 录像无引用计数（任一浏览器可停），成功后更新共享状态供另一浏览器同步。
	res, code, reason := s.relayTo(r, deviceID, op, map[string]any{}, 60000)
	if code == http.StatusOK && res.OK {
		s.noteCameraRecording(sess.TenantID, deviceID, on, validViewerID(req.ViewerID))
	} else if on && code == http.StatusOK && strings.Contains(resultText(res), "正在录像") {
		// 服务端状态滞后但设备已在录像：同步状态并回成功，不报错打架。
		s.noteCameraRecording(sess.TenantID, deviceID, true, validViewerID(req.ViewerID))
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "shared": true,
			"data": map[string]any{"recording": true},
		})
		return
	} else if !on && code == http.StatusOK && strings.Contains(resultText(res), "当前没有进行中的录像") {
		// 设备明确无录像（引擎已关/录像已被带走）：清共享残留，
		// 不让 recording=true 永久挡住预览；离线/超时不明确则保留。
		s.noteCameraRecording(sess.TenantID, deviceID, false)
	}
	writeRelayData(w, res, code, reason)
}

// handleScreenshot 触发“设备端真截屏”：设备自己截屏（无障碍 takeScreenshot / 本机 ADB screencap），
// 截到的图片由设备走二进制分片上传（MediaUploader → /api/media/device/chunk，source=screenshot）直接存入
// 媒体库 <data>/media/<deviceId>/screenshots/。这里只做指令中继，不再回传/解码 base64。
func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.relayData(w, r, sess, "screenshot", map[string]any{}, 60000)
}

func (s *Server) handleDevicePower(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	action := r.URL.Query().Get("action")
	if action != "reboot" && action != "shutdown" {
		writeErr(w, http.StatusBadRequest, "bad action")
		return
	}
	s.relayData(w, r, sess, "device_power", map[string]any{"action": action}, 15000)
}
