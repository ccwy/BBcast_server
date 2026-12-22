package httpserver

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 媒体上传的授权租约。所有状态只在内存里：服务端一重启，租约和未完成任务一起消失，
// 客户端不能拿旧 uploadId/offset 续传，只能重新发起任务、从头上传。
const (
	mediaLeaseInitialTTL = 15 * time.Minute
	mediaLeaseTTL        = 2 * time.Minute
	mediaTaskIdleTTL     = 10 * time.Minute
	mediaTaskMaxTTL      = 6 * time.Hour
)

var (
	errLeaseMissing = errors.New("lease missing")
	errLeaseInvalid = errors.New("lease invalid")
	errLeaseExpired = errors.New("lease expired")
	errTaskGone     = errors.New("task gone")
	errTaskBusy     = errors.New("task busy")
)

// mediaTask 是一次媒体上传的服务端内存状态。
// 它不落库；服务端重启后全部丢失，临时文件由启动清理删除。
type mediaTask struct {
	ID       string
	DeviceID string
	Action   string
	UploadID string
	TempPath string
	Total    int64
	Received int64
	Status   string // pending / uploading
	// 租约绑定的预期上传元数据：设备只能按服务端下发命令的 kind/source/ext 上传，
	// 不能拿 gallery_thumb 的租约往 camera/recordings 等持久目录写任意类型文件。
	ExpectKinds  []string
	ExpectSource string
	ExpectExts   []string // 空切片表示不限（仅 files_fetch 未知扩展名时）；含 "" 表示允许无扩展名
	CreatedAt    time.Time
	LastActive   time.Time
	ExpiresAt    time.Time
}

type mediaLease struct {
	TokenHash string
	TaskID    string
	DeviceID  string
	Action    string
	ExpiresAt time.Time
}

type mediaLeaseStore struct {
	mu     sync.Mutex
	leases map[string]*mediaLease
	tasks  map[string]*mediaTask
}

func newMediaLeaseStore() *mediaLeaseStore {
	return &mediaLeaseStore{
		leases: make(map[string]*mediaLease),
		tasks:  make(map[string]*mediaTask),
	}
}

// 进程级单例：当前服务端是单实例部署，租约不需要跨进程共享。
var mediaLeases = newMediaLeaseStore()

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败时不能退化成可预测 ID；直接 panic 由上层 500 处理。
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// CreateTask 在服务端下发“会产生上传的命令”时创建任务与初始租约。
func (s *mediaLeaseStore) CreateTask(deviceID, action string) (taskID, token string, expires time.Time) {
	now := time.Now()
	taskID = randomHex(16)
	token = randomToken()
	kinds, source, exts := mediaExpectation(action, nil)
	t := &mediaTask{
		ID: taskID, DeviceID: deviceID, Action: action,
		Status: "pending", CreatedAt: now, LastActive: now,
		ExpiresAt:    now.Add(mediaTaskIdleTTL),
		ExpectKinds:  kinds,
		ExpectSource: source,
		ExpectExts:   exts,
	}
	l := &mediaLease{
		TokenHash: hashToken(token), TaskID: taskID,
		DeviceID: deviceID, Action: action,
		ExpiresAt: now.Add(mediaLeaseInitialTTL),
	}
	s.mu.Lock()
	s.tasks[taskID] = t
	s.leases[l.TokenHash] = l
	s.mu.Unlock()
	return taskID, token, l.ExpiresAt
}

func (s *mediaLeaseStore) taskLocked(id string) (*mediaTask, bool) {
	t, ok := s.tasks[id]
	if !ok {
		return nil, false
	}
	return t, true
}

func (s *mediaLeaseStore) dropTaskLocked(id string) string {
	t, ok := s.tasks[id]
	if !ok {
		return ""
	}
	delete(s.tasks, id)
	for h, l := range s.leases {
		if l.TaskID == id {
			delete(s.leases, h)
		}
	}
	return t.TempPath
}

// DropDevice 删除设备时撤销其全部上传任务与租约并清临时文件：
// 设备已吊销，不能再拿旧租约往服务端上传。返回清理的任务数。
func (s *mediaLeaseStore) DropDevice(deviceID string) int {
	var paths []string
	s.mu.Lock()
	n := 0
	for id, t := range s.tasks {
		if t.DeviceID == deviceID {
			if p := s.dropTaskLocked(id); p != "" {
				paths = append(paths, p)
			}
			n++
		}
	}
	for h, l := range s.leases {
		if l.DeviceID == deviceID {
			delete(s.leases, h)
		}
	}
	s.mu.Unlock()
	for _, p := range paths {
		_ = os.Remove(p)
	}
	return n
}

// Validate 校验租约并顺带续约。它是所有设备上传请求的第一道门禁：
// 校验失败时调用方必须直接拒绝，不能先创建临时文件或读取 body。
func (s *mediaLeaseStore) Validate(token, deviceID, action string) (mediaTask, error) {
	if token == "" {
		return mediaTask{}, errLeaseMissing
	}
	now := time.Now()
	h := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.leases[h]
	if !ok {
		// 服务端重启后旧 token 全部查不到，对客户端表现为任务失效。
		return mediaTask{}, errTaskGone
	}
	t, ok := s.taskLocked(l.TaskID)
	if !ok {
		delete(s.leases, h)
		return mediaTask{}, errTaskGone
	}
	if l.DeviceID != deviceID || t.DeviceID != deviceID {
		return mediaTask{}, errLeaseInvalid
	}
	if action != "" && (l.Action != action || t.Action != action) {
		return mediaTask{}, errLeaseInvalid
	}
	if now.After(l.ExpiresAt) {
		delete(s.leases, h)
		return mediaTask{}, errLeaseExpired
	}
	if now.After(t.ExpiresAt) {
		path := s.dropTaskLocked(t.ID)
		if path != "" {
			_ = os.Remove(path)
		}
		return mediaTask{}, errTaskGone
	}
	// 活跃请求续租；空闲超时仍然会过期，避免客户端不发结束请求留下永久会话。
	l.ExpiresAt = now.Add(mediaLeaseTTL)
	t.LastActive = now
	next := now.Add(mediaTaskIdleTTL)
	max := t.CreatedAt.Add(mediaTaskMaxTTL)
	if next.After(max) {
		next = max
	}
	t.ExpiresAt = next
	return *t, nil
}

// Claim 在旧租约过期但任务还在内存时，给客户端换一张新租约。
// 如果任务已经不存在（典型是服务端重启），返回 errTaskGone，客户端必须从头开始。
func (s *mediaLeaseStore) Claim(taskID, deviceID, action string) (string, time.Time, error) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.taskLocked(taskID)
	if !ok {
		return "", time.Time{}, errTaskGone
	}
	if t.DeviceID != deviceID || t.Action != action {
		return "", time.Time{}, errLeaseInvalid
	}
	if now.After(t.ExpiresAt) {
		path := s.dropTaskLocked(t.ID)
		if path != "" {
			_ = os.Remove(path)
		}
		return "", time.Time{}, errTaskGone
	}
	token := randomToken()
	l := &mediaLease{
		TokenHash: hashToken(token), TaskID: t.ID,
		DeviceID: deviceID, Action: action,
		ExpiresAt: now.Add(mediaLeaseTTL),
	}
	// 一个任务同时只保留一张有效租约，旧 token 立即作废。
	for h, old := range s.leases {
		if old.TaskID == t.ID {
			delete(s.leases, h)
		}
	}
	s.leases[l.TokenHash] = l
	t.LastActive = now
	return token, l.ExpiresAt, nil
}

// BindUpload 把客户端生成的 uploadId 绑定到任务。一个任务只允许一个 uploadId。
func (s *mediaLeaseStore) BindUpload(taskID, uploadID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.taskLocked(taskID)
	if !ok {
		return errTaskGone
	}
	if t.UploadID != "" && t.UploadID != uploadID {
		return errTaskBusy
	}
	t.UploadID = uploadID
	return nil
}

// Progress 更新已接收字节数；分片本身也是续租活动。
func (s *mediaLeaseStore) Progress(taskID string, received int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.taskLocked(taskID)
	if !ok {
		return
	}
	t.Received = received
	t.LastActive = time.Now()
	next := time.Now().Add(mediaTaskIdleTTL)
	max := t.CreatedAt.Add(mediaTaskMaxTTL)
	if next.After(max) {
		next = max
	}
	t.ExpiresAt = next
}

// Complete 结束任务并删除该任务的所有租约，返回需要清理的临时文件。
func (s *mediaLeaseStore) Complete(taskID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropTaskLocked(taskID)
}

// Cancel 主动撤销任务（管理员停止/页面关闭）。
func (s *mediaLeaseStore) Cancel(taskID string) string {
	return s.Complete(taskID)
}

// Task 返回任务快照，供上传接口判断是否已有分片状态。
func (s *mediaLeaseStore) Task(taskID string) (mediaTask, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.taskLocked(taskID)
	if !ok {
		return mediaTask{}, false
	}
	return *t, true
}

// LatestTask 返回某设备某动作最新创建的任务快照（文件中转下载进度轮询用）。
func (s *mediaLeaseStore) LatestTask(deviceID, action string) (mediaTask, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var latest *mediaTask
	for _, t := range s.tasks {
		if t.DeviceID != deviceID || t.Action != action {
			continue
		}
		if latest == nil || t.CreatedAt.After(latest.CreatedAt) {
			latest = t
		}
	}
	if latest == nil {
		return mediaTask{}, false
	}
	return *latest, true
}

// Cleanup 定期清理过期任务、租约和临时文件。
// 服务端重启后内存本来就是空的，启动时另有 CleanupOrphanMediaUploads 扫临时目录。
func (s *mediaLeaseStore) Cleanup() {
	now := time.Now()
	var paths []string
	s.mu.Lock()
	for id, t := range s.tasks {
		if now.After(t.ExpiresAt) {
			if t.TempPath != "" {
				paths = append(paths, t.TempPath)
			}
			delete(s.tasks, id)
		}
	}
	for h, l := range s.leases {
		if now.After(l.ExpiresAt) {
			delete(s.leases, h)
			continue
		}
		if _, ok := s.tasks[l.TaskID]; !ok {
			delete(s.leases, h)
		}
	}
	s.mu.Unlock()

	for _, p := range paths {
		_ = os.Remove(p)
	}

	// 同步清掉过期分片与任务已消失的设备分片（清理临时文件）。
	// 浏览器上传没有 taskId，靠 30 分钟未更新过期，不能按任务不存在误删。
	mediaChunkMu.Lock()
	for id, up := range mediaChunks {
		if now.Sub(up.updated) > 30*time.Minute {
			deleteMediaChunkLocked(id)
			continue
		}
		if up.taskID != "" {
			if _, ok := s.Task(up.taskID); !ok {
				deleteMediaChunkLocked(id)
			}
		}
	}
	mediaChunkMu.Unlock()
}

var mediaLeaseJanitorOnce sync.Once

// StartMediaLeaseJanitor 启动进程内清理协程；单实例部署使用。
func StartMediaLeaseJanitor() {
	mediaLeaseJanitorOnce.Do(func() {
		go func() {
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for range t.C {
				mediaLeases.Cleanup()
				// 弃置的分片上传 spool（内存至多 64MB/个）到期主动清：
				// 原只在下一次分片请求时懒清，看完/传一半就走会
				// 无限期钉住常驻内存。
				mediaChunkMu.Lock()
				expireMediaChunksLocked(time.Now())
				mediaChunkMu.Unlock()
			}
		}()
	})
}

// relayTmpDir 中转临时文件目录（<data>/tmp）：放数据目录内，卸载删数据时一并清掉，
// 不写系统 /tmp 残留。未设置（测试）时退回 os.TempDir()。
var relayTmpDir string

// SetRelayTmpDir 由 main 在启动时注入统一临时目录 <data>/tmp（不预建，首次写入懒创建）。
func SetRelayTmpDir(dir string) { relayTmpDir = dir }

// ensureRelayTmpDir 懒创建统一临时目录（0700）。
func ensureRelayTmpDir() error {
	if relayTmpDir == "" {
		return nil
	}
	if err := os.MkdirAll(relayTmpDir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(relayTmpDir); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
		_ = os.Chmod(relayTmpDir, 0o700)
	}
	return nil
}

func relayTmpPath(name string) string {
	if relayTmpDir != "" {
		return filepath.Join(relayTmpDir, name)
	}
	return filepath.Join(os.TempDir(), name)
}

// CleanupOrphanMediaUploads 在服务端启动时清空统一临时目录 <data>/tmp 里的文件：
// 中转/推送分片/录音临时/预览溢出都是进程内任务，重启后没有任何任务能认领，全部作废。
// 同时清旧版本写在系统临时目录的 bbcast-media-*/bbcast-push-*.part 残留。
// 目录本身保留（已存在时），不存在不创建。
func CleanupOrphanMediaUploads() int {
	n := 0
	if relayTmpDir != "" && relayTmpDir != os.TempDir() {
		entries, _ := os.ReadDir(relayTmpDir)
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if err := os.Remove(filepath.Join(relayTmpDir, e.Name())); err == nil {
				n++
			}
		}
	}
	for _, pat := range []string{"bbcast-media-*", "bbcast-push-*.part"} {
		files, _ := filepath.Glob(filepath.Join(os.TempDir(), pat))
		for _, f := range files {
			if err := os.Remove(f); err == nil {
				n++
			}
		}
	}
	return n
}

// 会产生设备→服务端媒体上传的命令。只有这些命令在服务端下发时附带一次性任务租约；
// 其余客户端主动上传一律拒绝。
var mediaUploadOps = map[string]bool{
	"camera_photo":       true,
	"camera_record_stop": true,
	"screenshot":         true,
	"gallery_thumb":      true,
	"gallery_fetch":      true,
	"files_fetch":        true,
	"rec_stop":           true,
	"screen_record_stop": true,
}

// injectMediaLease 把 taskId 和初始租约塞进命令参数。客户端收到命令后才拿得到上传资格。
func injectMediaLease(deviceID, op string, args any) any {
	if !mediaUploadOps[op] {
		return args
	}
	base := map[string]any{}
	switch v := args.(type) {
	case map[string]any:
		for k, val := range v {
			base[k] = val
		}
	case nil:
	default:
		// 命令参数若是结构体，先转成 map，避免注入租约时把原有参数丢掉。
		if b, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(b, &base)
		}
	}
	// 服务端录制停止不上传成品（样本已实时上报、服务端封装落盘），不发租约；
	// client 模式与模式未知的无状态停止仍发租约供上传。
	if op == "screen_record_stop" && base["mode"] == "server" {
		return args
	}
	taskID, token, expires := mediaLeases.CreateTask(deviceID, op)
	mediaLeases.RefineExpectation(taskID, op, base)
	base["_taskId"] = taskID
	base["_lease"] = token
	base["_leaseExpires"] = expires.UnixMilli()
	return base
}

var (
	mediaImageExts = []string{"jpg", "jpeg", "png", "webp", "gif", "bmp", "heic", "heif", "avif", "tif", "tiff"}
	mediaVideoExts = []string{"mp4", "webm", "mkv", "mov", "3gp", "m4v", "ts", "avi"}
)

// mediaExpectation 按下发命令推导预期 kind/source/ext；args 含 video/path 时进一步收紧。
func mediaExpectation(op string, args map[string]any) (kinds []string, source string, exts []string) {
	switch op {
	case "camera_photo":
		return []string{"photo"}, "camera", []string{"jpg", "jpeg"}
	case "camera_record_stop":
		return []string{"video"}, "camera", []string{"mp4"}
	case "screenshot":
		return []string{"photo"}, "screenshot", []string{"jpg", "jpeg"}
	case "gallery_thumb":
		// 缩略图是临时预览，source 必须是 gallery-thumb（内存/临时目录），不进 camera 持久目录。
		return []string{"photo"}, "gallery-thumb", []string{"jpg", "jpeg"}
	case "gallery_fetch":
		if v, ok := args["video"].(bool); ok {
			if v {
				return []string{"video"}, "gallery", mediaVideoExts
			}
			return []string{"photo"}, "gallery", mediaImageExts
		}
		return []string{"photo", "video"}, "gallery", append(append([]string{}, mediaImageExts...), mediaVideoExts...)
	case "files_fetch":
		if p, ok := args["path"].(string); ok && p != "" {
			ext := strings.ToLower(strings.TrimPrefix(path.Ext(p), "."))
			if ext == "" {
				return []string{"file"}, "files", []string{""}
			}
			if isMediaExt(ext) {
				kind := "file"
				if containsStr(mediaImageExts, ext) {
					kind = "photo"
				} else if containsStr(mediaVideoExts, ext) {
					kind = "video"
				}
				return []string{kind}, "files", []string{ext}
			}
		}
		return []string{"photo", "video", "file"}, "files", nil
	case "rec_stop":
		return []string{"audio"}, "recording-device", []string{"wav"}
	case "screen_record_stop":
		// 客户端录屏成品：mp4 是 video、gif 是 photo，args.format 收紧预期。
		if f, ok := args["format"].(string); ok {
			if f == "gif" {
				return []string{"photo"}, "screen-recording", []string{"gif"}
			}
			if f == "mp4" {
				return []string{"video"}, "screen-recording", []string{"mp4"}
			}
		}
		return []string{"video", "photo"}, "screen-recording", []string{"mp4", "gif"}
	}
	return nil, "", nil
}

func isMediaExt(ext string) bool {
	if ext == "" || len(ext) > 8 {
		return false
	}
	for _, c := range ext {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func containsStr(list []string, v string) bool {
	for _, e := range list {
		if e == v {
			return true
		}
	}
	return false
}

// RefineExpectation 用命令参数（gallery 的 video、files 的 path）收紧任务预期。
func (s *mediaLeaseStore) RefineExpectation(taskID, op string, args map[string]any) {
	kinds, source, exts := mediaExpectation(op, args)
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.tasks[taskID]; ok {
		t.ExpectKinds, t.ExpectSource, t.ExpectExts = kinds, source, exts
	}
}

// ValidateUploadMeta 校验设备上报的 kind/source/ext 是否与租约预期一致。
// 返回规范化后的三元组；不一致返回 ok=false，调用方必须在读 body 前拒绝。
func (t mediaTask) ValidateUploadMeta(kind, source, ext string) (string, string, string, bool) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	source = strings.ToLower(strings.TrimSpace(source))
	ext = strings.ToLower(strings.Trim(strings.TrimSpace(ext), "."))
	kinds, wantSource, exts := t.ExpectKinds, t.ExpectSource, t.ExpectExts
	if wantSource == "" {
		kinds, wantSource, exts = mediaExpectation(t.Action, nil)
	}
	if wantSource == "" || source != wantSource || !containsStr(kinds, kind) {
		return "", "", "", false
	}
	if exts != nil && !containsStr(exts, ext) {
		return "", "", "", false
	}
	if ext != "" && !isMediaExt(ext) {
		return "", "", "", false
	}
	// kind 与 ext 类别必须一致（files_fetch 未知扩展名时也不能把 photo 配 mp4 之类）。
	switch kind {
	case "photo":
		if ext != "" && !containsStr(mediaImageExts, ext) {
			return "", "", "", false
		}
	case "video":
		if ext != "" && !containsStr(mediaVideoExts, ext) {
			return "", "", "", false
		}
	case "audio":
		if ext != "wav" {
			return "", "", "", false
		}
	}
	return kind, source, ext, true
}
