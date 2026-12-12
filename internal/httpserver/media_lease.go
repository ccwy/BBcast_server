package httpserver

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	ID         string
	DeviceID   string
	Action     string
	UploadID   string
	TempPath   string
	Total      int64
	Received   int64
	Status     string // pending / uploading
	CreatedAt  time.Time
	LastActive time.Time
	ExpiresAt  time.Time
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
	t := &mediaTask{
		ID: taskID, DeviceID: deviceID, Action: action,
		Status: "pending", CreatedAt: now, LastActive: now,
		ExpiresAt: now.Add(mediaTaskIdleTTL),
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

	// 同步清掉没有任务的 uploadId 映射和临时文件。
	mediaChunkMu.Lock()
	for id, up := range mediaChunks {
		if _, ok := s.Task(up.taskID); !ok {
			_ = os.Remove(up.path)
			delete(mediaChunks, id)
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
			}
		}()
	})
}

// CleanupOrphanMediaUploads 在服务端启动时删除上一次进程留下的上传临时文件。
// 纯内存方案下，重启后没有任何任务能认领这些文件，必须全部作废。
func CleanupOrphanMediaUploads() int {
	files, _ := filepath.Glob(filepath.Join(os.TempDir(), "bbcast-media-*"))
	n := 0
	for _, f := range files {
		if err := os.Remove(f); err == nil {
			n++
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
	taskID, token, expires := mediaLeases.CreateTask(deviceID, op)
	base["_taskId"] = taskID
	base["_lease"] = token
	base["_leaseExpires"] = expires.UnixMilli()
	return base
}
