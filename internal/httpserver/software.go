package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"bbcast/server/internal/apkmeta"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/store"
)

// 安装页服务端下载软件：Go 后端多任务下载（单任务 2 线程分段），
// 内存合并完成后落持久化目录 <data>/software 原始文件；列表直接读目录，
// 外部删/加文件前端下次轮询同步，不维护文件元数据。
const (
	softwareWorkers     = 2
	maxSoftwareJobs     = 8
	softwareJobKeepDone = 30 * time.Minute
)

type softwareJob struct {
	ID      string
	URL     string
	Name    string
	Path    string // 目标相对路径（服务端文件下载用，安装页为空）
	Status  string // queued|downloading|done|error|canceled
	Stage   string // queued|resolving|downloading|verifying|done|error|canceled
	Error   string
	Read    int64
	Total   int64
	Speed   int64
	Started time.Time
	Seq     int64 // 添加顺序序号，同毫秒添加也不乱序
	Updated time.Time
	Cancel  context.CancelFunc

	speedRead int64
	speedAt   time.Time
}

type softwareJobStore struct {
	mu         sync.Mutex
	jobs       map[string]*softwareJob
	maxRunning int  // 0=默认 maxSoftwareJobs
	queue      bool // true=超过 maxRunning 的任务排队等待，不拒绝
	seq        int64
}

var softwareJobs = &softwareJobStore{jobs: make(map[string]*softwareJob)}

func (s *softwareJobStore) create(url string) (*softwareJob, context.Context, context.CancelFunc) {
	return s.createWithPath(url, "")
}

func (s *softwareJobStore) createWithPath(url, path string) (*softwareJob, context.Context, context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := 0
	for id, j := range s.jobs {
		if j.Status != "downloading" && j.Status != "queued" && time.Since(j.Updated) > softwareJobKeepDone {
			delete(s.jobs, id)
			continue
		}
		if j.Status == "downloading" {
			running++
		}
	}
	limit := s.maxRunning
	if limit <= 0 {
		limit = maxSoftwareJobs
	}
	queued := running >= limit
	if queued && !s.queue {
		return nil, nil, nil
	}
	// ctx 与任务同锁创建：取消不可能落在 create 与 setCancel 之间丢取消
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	status, stage := "downloading", "resolving"
	if queued {
		status, stage = "queued", "queued"
	}
	s.seq++
	j := &softwareJob{ID: newClientDownloadJobID(), URL: url, Path: path, Status: status, Stage: stage, Started: time.Now(), Seq: s.seq, Updated: time.Now(), Cancel: cancel}
	s.jobs[j.ID] = j
	return j, ctx, cancel
}

// preset 预置资产名与声明大小，排队任务也能显示文件名与总大小。
func (s *softwareJobStore) preset(id, name string, total int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil {
		if name != "" {
			j.Name = name
		}
		if total > 0 {
			j.Total = total
		}
		j.Updated = time.Now()
	}
}

func (s *softwareJobStore) progress(id string, read, total int64, stage string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil || j.Status != "downloading" {
		return
	}
	now := time.Now()
	if stage == "downloading" {
		switch {
		case j.speedAt.IsZero() || read < j.speedRead:
			j.speedRead, j.speedAt = read, now
			if read < j.Read {
				j.Speed = 0
			}
		default:
			if dt := now.Sub(j.speedAt).Seconds(); dt >= 0.2 {
				j.Speed = int64(float64(read-j.speedRead) / dt)
				j.speedRead, j.speedAt = read, now
			}
		}
	} else {
		j.Speed = 0
		j.speedRead, j.speedAt = read, now
	}
	j.Read, j.Total, j.Stage, j.Updated = read, total, stage, now
}

func (s *softwareJobStore) setName(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil && name != "" {
		j.Name, j.Updated = name, time.Now()
	}
}

// markRunning 排队任务拿到执行名额后转下载中；已取消返回 false。
func (s *softwareJobStore) markRunning(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil || j.Status == "canceled" {
		return false
	}
	if j.Status == "queued" {
		j.Status, j.Stage, j.Updated = "downloading", "resolving", time.Now()
	}
	return j.Status == "downloading"
}

func (s *softwareJobStore) finish(id, status, name string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[id]
	if j == nil || j.Status == "canceled" {
		return
	}
	j.Status, j.Stage, j.Speed, j.Updated = status, status, 0, time.Now()
	if name != "" {
		j.Name = name
	}
	if err != nil {
		j.Error = err.Error()
	}
	if status == "done" && j.Total > 0 {
		j.Read = j.Total
	}
}

// cancel 取消单个（id 非空）或全部进行中任务，返回取消数。
func (s *softwareJobStore) cancel(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, j := range s.jobs {
		if (j.Status != "downloading" && j.Status != "queued") || (id != "" && j.ID != id) {
			continue
		}
		if j.Cancel != nil {
			j.Cancel()
		}
		j.Status, j.Stage, j.Error, j.Speed, j.Updated = "canceled", "canceled", "已取消", 0, time.Now()
		n++
	}
	return n
}

// jobGroup 排序分组：下载中（含校验）置顶，解析中其次，排队中最后，终态垫底。
func jobGroup(j *softwareJob) int {
	switch {
	case j.Status == "downloading" && j.Stage != "resolving":
		return 0
	case j.Status == "downloading": // resolving
		return 1
	case j.Status == "queued":
		return 2
	default:
		return 3
	}
}

func (s *softwareJobStore) list() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	jobs := make([]*softwareJob, 0, len(s.jobs))
	for _, j := range s.jobs {
		jobs = append(jobs, j)
	}
	// 组内按添加时间倒序（Seq 递增即添加顺序），状态变化只换组不乱跳。
	sort.Slice(jobs, func(i, k int) bool {
		gi, gk := jobGroup(jobs[i]), jobGroup(jobs[k])
		if gi != gk {
			return gi < gk
		}
		return jobs[i].Seq > jobs[k].Seq
	})
	out := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		speed := j.Speed
		if j.Status == "downloading" && j.Stage == "downloading" && !j.speedAt.IsZero() && j.Read >= j.speedRead {
			if dt := time.Since(j.speedAt).Seconds(); dt >= 0.2 {
				speed = int64(float64(j.Read-j.speedRead) / dt)
			}
		}
		out = append(out, map[string]any{
			"id": j.ID, "url": j.URL, "name": j.Name, "path": j.Path, "status": j.Status, "stage": j.Stage,
			"error": j.Error, "read": j.Read, "total": j.Total, "speed": speed,
			"started": j.Started.UnixMilli(),
		})
	}
	return out
}

func (s *Server) softwareDir() string {
	if s.Cfg.SoftwareDir != "" {
		return s.Cfg.SoftwareDir
	}
	return filepath.Join(s.Cfg.DataDir, "software")
}

// listSoftwareFiles 直接读目录原始文件（不缓存）：外部删文件立即反映。
func (s *Server) listSoftwareFiles() []map[string]any {
	entries, err := os.ReadDir(s.softwareDir())
	if err != nil {
		return []map[string]any{}
	}
	type it struct {
		name string
		size int64
		mod  time.Time
	}
	var list []it
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		list = append(list, it{e.Name(), info.Size(), info.ModTime()})
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].mod.Equal(list[j].mod) {
			return list[i].mod.After(list[j].mod)
		}
		return list[i].name < list[j].name
	})
	out := make([]map[string]any, 0, len(list))
	for _, x := range list {
		out = append(out, map[string]any{"name": x.name, "size": x.size, "time": x.mod.UnixMilli()})
	}
	return out
}

func (s *Server) handleSoftware(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "files": s.listSoftwareFiles(), "tasks": softwareJobs.list()})
}

func (s *Server) handleSoftwareDownload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	raw := strings.TrimSpace(req.URL)
	if raw == "" {
		writeErr(w, http.StatusUnprocessableEntity, "请填写软件下载地址")
		return
	}
	if err := validateDownloadURL(r.Context(), raw, s.downloadAllowPrivate); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	job, ctx, cancel := softwareJobs.create(raw)
	if job == nil {
		writeErr(w, http.StatusTooManyRequests, fmt.Sprintf("下载任务过多（上限 %d 个），请等任务完成或取消", maxSoftwareJobs))
		return
	}
	go func() {
		defer cancel()
		name, err := s.downloadSoftware(ctx, job.ID, raw)
		if err != nil {
			softwareJobs.finish(job.ID, "error", name, err)
			return
		}
		softwareJobs.finish(job.ID, "done", name, nil)
		s.St.Audit("software.download", map[string]any{"url": raw, "name": name})
	}()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": job.ID})
}

// downloadSoftware 解析资产（直链/GitHub Release）逐个下载到 software 目录，
// 单资产 2 线程分段下载到内存，全部完成合并校验后一次性落盘；取消/失败不落盘。
func (s *Server) downloadSoftware(ctx context.Context, jobID, raw string) (string, error) {
	assets, err := resolveClientDownloadAssets(ctx, raw, s.downloadAllowPrivate)
	if err != nil {
		return "", err
	}
	if len(assets) == 0 {
		return "", fmt.Errorf("没有可下载的 .apk 资产")
	}
	if len(assets) > maxClientAssets {
		return "", fmt.Errorf("APK 资产过多（%d 个），上限 %d 个", len(assets), maxClientAssets)
	}
	cleanupStaleDownloadTmp(s.softwareDir())
	var names []string
	var baseRead, baseTotal int64
	for _, a := range assets {
		baseTotal += a.Size
	}
	for _, a := range assets {
		if err := ctx.Err(); err != nil {
			return strings.Join(names, ", "), err
		}
		off := baseRead
		progress := func(read, total int64, stage string) {
			t := baseTotal
			if t <= 0 {
				t = total
			}
			softwareJobs.progress(jobID, off+read, t, stage)
		}
		name, size, e := s.downloadOneAssetToMemory(ctx, a, s.softwareDir(), softwareWorkers, progress, func(n string) {
			softwareJobs.setName(jobID, n)
		})
		if e != nil {
			if len(names) > 0 {
				return strings.Join(names, ", "), fmt.Errorf("%w（已保存 %s）", e, strings.Join(names, ", "))
			}
			return "", e
		}
		names = append(names, name)
		baseRead += size
		if baseTotal < baseRead {
			baseTotal = baseRead
		}
		softwareJobs.progress(jobID, baseRead, baseTotal, "downloading")
	}
	return strings.Join(names, ", "), nil
}

func (s *Server) handleSoftwareCancel(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ID  string `json:"id"`
		All bool   `json:"all"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req)
	id := strings.TrimSpace(req.ID)
	if id == "" && !req.All {
		writeErr(w, http.StatusUnprocessableEntity, "missing id")
		return
	}
	if req.All {
		id = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "canceled": softwareJobs.cancel(id)})
}

func softwareNameOK(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return "", false
	}
	return name, true
}

func (s *Server) handleSoftwareDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Names []string `json:"names"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || len(req.Names) == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "no files")
		return
	}
	deleted, failed := 0, []string{}
	for _, raw := range req.Names {
		name, ok := softwareNameOK(raw)
		if !ok {
			failed = append(failed, raw)
			continue
		}
		if err := os.Remove(filepath.Join(s.softwareDir(), name)); err != nil {
			failed = append(failed, name)
			continue
		}
		deleted++
	}
	s.St.Audit("software.delete", map[string]any{"deleted": deleted, "failed": failed})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted, "failed": failed, "files": s.listSoftwareFiles()})
}

// handleSoftwareInstall 把已下载软件（多选）下发当前选中设备安装，复用 push 制品链路。
func (s *Server) handleSoftwareInstall(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Names  []string `json:"names"`
		Silent bool     `json:"silent"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || len(req.Names) == 0 || len(req.Names) > 100 {
		writeErr(w, http.StatusUnprocessableEntity, "no files")
		return
	}
	id, ok := s.currentDeviceID(sess)
	if !ok {
		writeErr(w, http.StatusNotFound, "no device")
		return
	}
	if !s.H.IsOnline(id) {
		writeErr(w, http.StatusConflict, "device offline")
		return
	}
	results := make([]map[string]any, 0, len(req.Names))
	for _, raw := range req.Names {
		name, ok := softwareNameOK(raw)
		if !ok || !strings.HasSuffix(strings.ToLower(name), ".apk") {
			results = append(results, map[string]any{"name": raw, "error": "不是 APK 文件"})
			continue
		}
		path := filepath.Join(s.softwareDir(), name)
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			results = append(results, map[string]any{"name": name, "error": "文件不存在"})
			continue
		}
		sha, size, err := s.Art.AdoptLocalFile(path)
		if err != nil {
			results = append(results, map[string]any{"name": name, "error": "保存制品失败"})
			continue
		}
		pkg, ver := apkmeta.PackageName(path)
		art := store.Artifact{
			ID: store.NewID(), TenantID: sess.TenantID, SHA256: sha, Size: size, Name: name,
			Pkg: pkg, VerName: ver, CreatedAt: time.Now(), CreatedBy: sess.UserID,
		}
		if err := s.St.CreateArtifact(art); err != nil {
			results = append(results, map[string]any{"name": name, "error": "登记制品失败"})
			continue
		}
		s.Art.Retain(sha)
		pid := store.NewID()
		if err := s.St.CreatePush(store.PushRecord{
			ID: pid, TenantID: sess.TenantID, DeviceID: id, ArtifactID: art.ID, Name: name, Size: size,
			Status: store.PushUploaded, Silent: req.Silent, CreatedAt: time.Now(),
		}); err != nil {
			results = append(results, map[string]any{"name": name, "error": "创建推送记录失败"})
			continue
		}
		s.H.SendFrame(id, map[string]any{
			"t": "artifact", "artifactId": art.ID, "pushId": pid, "url": "/dl/" + art.ID,
			"sha256": sha, "size": size, "name": name, "silent": req.Silent,
		})
		log.Printf("[软件安装] 已下发 %s（%d 字节）到设备 %s，静默=%v", name, size, id, req.Silent)
		results = append(results, map[string]any{"name": name, "pushId": pid, "size": size})
	}
	s.St.Audit("software.install", map[string]any{"deviceId": id, "count": len(results)})
	s.fanoutDeviceState(id, sess.TenantID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})
}
