package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/store"
)

// 服务端文件页：URL 下载在内存合并后落持久化目录 <data>/downloads，
// 文件列表/读取/重命名/删除都直接操作该目录，不建数据库索引或缓存。
const (
	serverFileWorkers = 2 // 单任务 2 线程分段下载
	maxServerFileJobs = 3 // 同时最多 3 个下载任务，其余排队等待
)

var serverFileJobs = &softwareJobStore{jobs: make(map[string]*softwareJob), maxRunning: maxServerFileJobs, queue: true}

// serverFileSem 与 maxServerFileJobs 同宽：前 3 个任务立即执行，
// 第 4 个起在 goroutine 里等名额，任一任务完成/取消后自动开始。
var serverFileSem = make(chan struct{}, maxServerFileJobs)

func (s *Server) downloadsDir() string {
	if s.Cfg != nil && s.Cfg.DownloadsDir != "" {
		return s.Cfg.DownloadsDir
	}
	if s.Cfg != nil && s.Cfg.DataDir != "" {
		return filepath.Join(s.Cfg.DataDir, "downloads")
	}
	return filepath.Join("data", "downloads")
}

// cleanServerRelPath 清洗前端相对路径（斜杠分隔）。根目录返回 ""。
func cleanServerRelPath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.ContainsRune(raw, '\x00') || strings.Contains(raw, "\\") {
		return "", fmt.Errorf("路径无效")
	}
	raw = strings.Trim(raw, "/")
	if raw == "" || raw == "." {
		return "", nil
	}
	clean := path.Clean(raw)
	if clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return "", fmt.Errorf("路径无效")
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("路径无效")
		}
	}
	return clean, nil
}

func (s *Server) serverFilesRoot() (string, error) {
	root := s.downloadsDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		abs = eval
	}
	return abs, nil
}

// resolveServerPath 把相对路径解析到 downloads 根内。父级任一符号链接都拒绝，
// 防止链接逃逸；followFinal=false 时允许对最终符号链接本身做删除/重命名。
func (s *Server) resolveServerPath(raw string, followFinal bool) (string, string, error) {
	rel, err := cleanServerRelPath(raw)
	if err != nil {
		return "", "", err
	}
	root, err := s.serverFilesRoot()
	if err != nil {
		return "", "", err
	}
	if rel == "" {
		return root, "", nil
	}
	parts := strings.Split(rel, "/")
	cur := root
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				// 不存在段之后不可能再有符号链接，剩余路径直接拼接即可。
				for _, rest := range parts[i+1:] {
					cur = filepath.Join(cur, rest)
				}
				return cur, rel, nil
			}
			return "", "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if i == len(parts)-1 && !followFinal {
				return cur, rel, nil
			}
			return "", "", fmt.Errorf("不允许通过符号链接访问服务端文件")
		}
		if i < len(parts)-1 && !info.IsDir() {
			return "", "", fmt.Errorf("路径不是文件夹")
		}
	}
	return cur, rel, nil
}

func (s *Server) ensureServerDir(raw string) (string, string, error) {
	rel, err := cleanServerRelPath(raw)
	if err != nil {
		return "", "", err
	}
	root, err := s.serverFilesRoot()
	if err != nil {
		return "", "", err
	}
	if rel == "" {
		return root, "", nil
	}
	cur := root
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if !os.IsNotExist(err) {
				return "", "", err
			}
			if err := os.Mkdir(cur, 0o700); err != nil {
				return "", "", err
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("不允许通过符号链接访问服务端文件")
		}
		if !info.IsDir() {
			return "", "", fmt.Errorf("同名文件已存在，不能创建文件夹")
		}
	}
	return cur, rel, nil
}

type serverFileEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
	Size int64  `json:"size"`
	Time int64  `json:"time"`
	Type string `json:"type"`
}

func (s *Server) listServerFiles(raw string) (string, []serverFileEntry, error) {
	abs, rel, err := s.resolveServerPath(raw, true)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", nil, err
	}
	if !info.IsDir() {
		return "", nil, fmt.Errorf("路径不是文件夹")
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", nil, err
	}
	out := make([]serverFileEntry, 0, len(entries))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".download-") || strings.HasPrefix(e.Name(), ".upload-") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		child := e.Name()
		if rel != "" {
			child = rel + "/" + e.Name()
		}
		typ := "file"
		if e.IsDir() {
			typ = "dir"
		} else if ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(e.Name())), "."); ext != "" {
			typ = ext
		}
		out = append(out, serverFileEntry{
			Name: e.Name(), Path: child, Dir: e.IsDir(), Size: fi.Size(),
			Time: fi.ModTime().UnixMilli(), Type: typ,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return rel, out, nil
}

func (s *Server) handleServerFiles(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rel, entries, err := s.listServerFiles(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	parent := ""
	if rel != "" {
		parent = path.Dir(rel)
		if parent == "." {
			parent = ""
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": rel, "parent": parent, "entries": entries,
		"tasks": serverFileJobs.list(),
	})
}

func (s *Server) handleServerFilesDownloadStart(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		URL  string `json:"url"`
		Path string `json:"path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	raw := strings.TrimSpace(req.URL)
	if raw == "" {
		writeErr(w, http.StatusUnprocessableEntity, "请填写下载地址")
		return
	}
	if err := validateDownloadURL(r.Context(), raw, s.downloadAllowPrivate); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	dir, rel, err := s.ensureServerDir(req.Path)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	job, ctx, cancel := serverFileJobs.createWithPath(raw, rel)
	if job == nil {
		writeErr(w, http.StatusInternalServerError, "创建下载任务失败")
		return
	}
	go func() {
		defer cancel()
		select {
		case serverFileSem <- struct{}{}:
			defer func() { <-serverFileSem }()
		case <-ctx.Done():
			return
		}
		if !serverFileJobs.markRunning(job.ID) {
			return
		}
		name, err := s.downloadServerFiles(ctx, job.ID, raw, dir)
		if err != nil {
			serverFileJobs.finish(job.ID, "error", name, err)
			return
		}
		serverFileJobs.finish(job.ID, "done", name, nil)
		if s.St != nil {
			s.St.Audit("server_files.download", map[string]any{"url": raw, "path": rel, "name": name})
		}
	}()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": job.ID})
}

func (s *Server) downloadServerFiles(ctx context.Context, jobID, raw, dir string) (string, error) {
	assets, err := resolveServerFileAssets(ctx, raw, s.downloadAllowPrivate)
	if err != nil {
		return "", err
	}
	if len(assets) == 0 {
		return "", fmt.Errorf("没有可下载文件")
	}
	cleanupStaleDownloadTmp(dir)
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
			serverFileJobs.progress(jobID, off+read, t, stage)
		}
		name, size, e := s.downloadOneAssetToMemoryAny(ctx, a, dir, serverFileWorkers, progress, func(n string) {
			serverFileJobs.setName(jobID, n)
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
		serverFileJobs.progress(jobID, baseRead, baseTotal, "downloading")
	}
	return strings.Join(names, ", "), nil
}

func (s *Server) handleServerFilesDownloadCancel(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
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
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "canceled": serverFileJobs.cancel(id)})
}

// handleServerFileContent 直接下载服务端文件到本机，支持 Range。
func (s *Server) handleServerFileContent(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	abs, rel, err := s.resolveServerPath(r.URL.Query().Get("path"), true)
	if err != nil || rel == "" {
		writeErr(w, http.StatusUnprocessableEntity, "文件路径无效")
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		writeErr(w, http.StatusUnprocessableEntity, "不是文件")
		return
	}
	name := filepath.Base(abs)
	ctype := mime.TypeByExtension(filepath.Ext(name))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, info.ModTime(), f)
}

func validServerFileName(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && name != "." && name != ".." && len([]rune(name)) <= 200 &&
		!strings.ContainsAny(name, "/\\\x00")
}

func (s *Server) handleServerFilesRename(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validServerFileName(name) {
		writeErr(w, http.StatusUnprocessableEntity, "文件名无效")
		return
	}
	abs, rel, err := s.resolveServerPath(req.Path, false)
	if err != nil || rel == "" {
		writeErr(w, http.StatusUnprocessableEntity, "文件路径无效")
		return
	}
	if _, err := os.Lstat(abs); err != nil {
		writeErr(w, http.StatusNotFound, "文件不存在")
		return
	}
	dst := filepath.Join(filepath.Dir(abs), name)
	if dst != abs {
		if _, err := os.Lstat(dst); err == nil {
			writeErr(w, http.StatusConflict, "同名文件已存在")
			return
		}
		if err := os.Rename(abs, dst); err != nil {
			writeErr(w, http.StatusInternalServerError, "重命名失败")
			return
		}
	}
	newRel := name
	if dir := path.Dir(rel); dir != "." && dir != "" {
		newRel = dir + "/" + name
	}
	if s.St != nil {
		s.St.Audit("server_files.rename", map[string]any{"from": rel, "to": newRel})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": newRel})
}

func (s *Server) handleServerFilesDelete(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil || len(req.Paths) == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "no files")
		return
	}
	deleted := 0
	failed := []string{}
	for _, raw := range req.Paths {
		abs, rel, err := s.resolveServerPath(raw, false)
		if err != nil || rel == "" {
			failed = append(failed, raw)
			continue
		}
		if err := os.RemoveAll(abs); err != nil {
			failed = append(failed, rel)
			continue
		}
		deleted++
	}
	if s.St != nil {
		s.St.Audit("server_files.delete", map[string]any{"deleted": deleted, "failed": failed})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted, "failed": failed})
}

func (s *Server) handleServerFilesMkdir(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	_, rel, err := s.ensureServerDir(req.Path)
	if err != nil || rel == "" {
		writeErr(w, http.StatusUnprocessableEntity, "文件夹路径无效")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": rel})
}

// handleServerFilesUpload 本机文件/文件夹逐文件原始流上传到服务端目录。
// 同目录临时文件写完 fsync 后 rename，同名覆盖；取消/失败不留半成品。
func (s *Server) handleServerFilesUpload(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rel, err := cleanServerRelPath(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		writeErr(w, http.StatusUnprocessableEntity, "文件路径无效")
		return
	}
	parentRel := path.Dir(rel)
	if parentRel == "." {
		parentRel = ""
	}
	parentAbs, _, err := s.ensureServerDir(parentRel)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	final := filepath.Join(parentAbs, path.Base(rel))
	if info, err := os.Lstat(final); err == nil && info.IsDir() {
		writeErr(w, http.StatusConflict, "同名文件夹已存在")
		return
	}
	tmp, err := os.CreateTemp(parentAbs, ".upload-*")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "创建文件失败")
		return
	}
	tmpName := tmp.Name()
	size, copyErr := io.Copy(tmp, r.Body)
	if copyErr == nil {
		copyErr = tmp.Chmod(0o600)
	}
	if copyErr == nil {
		copyErr = tmp.Sync()
	}
	if cerr := tmp.Close(); copyErr == nil {
		copyErr = cerr
	}
	if copyErr != nil {
		os.Remove(tmpName)
		writeErr(w, http.StatusInternalServerError, "上传保存失败")
		return
	}
	if r.ContentLength >= 0 && size != r.ContentLength {
		os.Remove(tmpName)
		writeErr(w, http.StatusUnprocessableEntity, "上传不完整")
		return
	}
	if err := os.Rename(tmpName, final); err != nil {
		os.Remove(tmpName)
		writeErr(w, http.StatusInternalServerError, "上传保存失败")
		return
	}
	if s.St != nil {
		s.St.Audit("server_files.upload", map[string]any{"path": rel, "size": size})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": rel, "size": size})
}

type serverFileExpandItem struct {
	Path     string `json:"path"`
	Relative string `json:"relative"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
}

// expandServerFiles 把选中的文件/文件夹展开为文件清单（相对路径保留选中根目录名）。
func (s *Server) expandServerFiles(paths []string) ([]serverFileExpandItem, int64, int, error) {
	seen := map[string]bool{}
	var out []serverFileExpandItem
	var total int64
	emptyDirs := 0
	for _, raw := range paths {
		abs, rel, err := s.resolveServerPath(raw, true)
		if err != nil || rel == "" {
			return nil, 0, 0, fmt.Errorf("文件路径无效: %s", raw)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("文件不存在: %s", rel)
		}
		if !info.IsDir() {
			if !seen[rel] {
				seen[rel] = true
				out = append(out, serverFileExpandItem{Path: rel, Relative: path.Base(rel), Name: path.Base(rel), Size: info.Size()})
				total += info.Size()
			}
			continue
		}
		rootName := path.Base(rel)
		found := 0
		err = filepath.WalkDir(abs, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("不允许通过符号链接访问服务端文件")
			}
			if d.IsDir() {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			relToRoot, err := filepath.Rel(abs, p)
			if err != nil {
				return err
			}
			childRel := rel + "/" + filepath.ToSlash(relToRoot)
			found++
			if seen[childRel] {
				return nil
			}
			seen[childRel] = true
			relative := rootName + "/" + filepath.ToSlash(relToRoot)
			out = append(out, serverFileExpandItem{Path: childRel, Relative: relative, Name: d.Name(), Size: fi.Size()})
			total += fi.Size()
			return nil
		})
		if err != nil {
			return nil, 0, 0, err
		}
		if found == 0 {
			emptyDirs++
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Relative < out[j].Relative })
	return out, total, emptyDirs, nil
}

func (s *Server) handleServerFilesExpand(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil || len(req.Paths) == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "no files")
		return
	}
	files, total, emptyDirs, err := s.expandServerFiles(req.Paths)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "files": files, "total": total, "emptyDirs": emptyDirs})
}

// handleServerFilesUploadToDevice 把一个服务端文件上传到当前设备目录。
// 前端逐文件调用并轮询既有 /api/files/transfer/progress 显示进度/速度。
func (s *Server) handleServerFilesUploadToDevice(w http.ResponseWriter, r *http.Request, sess *auth.Session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Path     string `json:"path"`
		Relative string `json:"relative"`
		Dir      string `json:"dir"`
		UploadID string `json:"uploadId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "bad json")
		return
	}
	abs, rel, err := s.resolveServerPath(req.Path, true)
	if err != nil || rel == "" {
		writeErr(w, http.StatusUnprocessableEntity, "文件路径无效")
		return
	}
	info, err := os.Stat(abs)
	if err != nil || info.IsDir() {
		writeErr(w, http.StatusUnprocessableEntity, "不是文件")
		return
	}
	relative, err := cleanServerRelPath(req.Relative)
	if err != nil || relative == "" {
		relative = path.Base(rel)
	}
	uploadID := strings.TrimSpace(req.UploadID)
	if uploadID == "" {
		uploadID = randomHex(16)
	}
	if len(uploadID) > 80 || strings.ContainsAny(uploadID, "/\\") {
		writeErr(w, http.StatusBadRequest, "bad upload id")
		return
	}
	deviceID, ok := s.currentDeviceID(sess)
	if !ok || s.H == nil || !s.H.IsOnline(deviceID) {
		writeErr(w, http.StatusConflict, "device offline")
		return
	}
	if s.Art == nil || s.St == nil {
		writeErr(w, http.StatusInternalServerError, "文件服务未就绪")
		return
	}
	sha, size, err := s.Art.AdoptLocalFile(abs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取服务端文件失败")
		return
	}
	name := path.Base(relative)
	art := store.Artifact{
		ID: store.NewID(), TenantID: sess.TenantID, SHA256: sha, Size: size, Name: name,
		CreatedAt: time.Now(), CreatedBy: sess.UserID,
	}
	if err := s.St.CreateArtifact(art); err != nil {
		if !s.St.ArtifactSHAReferenced(sha, art.ID) {
			s.Art.Remove(sha)
		}
		writeErr(w, http.StatusInternalServerError, "登记文件失败")
		return
	}
	cleanup := func() {
		if a, found := s.St.DeleteArtifact(art.ID); found && !s.St.ArtifactSHAReferenced(a.SHA256, a.ID) {
			s.Art.Remove(a.SHA256)
		}
	}
	identity := browserIdentityOf(sess)
	if !recordRelayUploadFor(uploadID, identity, art.ID, size, deviceID, relative) {
		cleanup()
		writeErr(w, http.StatusConflict, "传输任务 ID 冲突")
		return
	}
	deviceDir := strings.TrimSpace(req.Dir)
	if deviceDir == "" {
		deviceDir = "/sdcard/Download"
	}
	if parent := path.Dir(relative); parent != "." && parent != "" {
		deviceDir = strings.TrimRight(deviceDir, "/") + "/" + parent
	}
	s.relayAsync(deviceID, "files_write_url", map[string]any{
		"dir": deviceDir, "name": name, "url": "/dl/" + art.ID,
		"artifactId": art.ID, "sha256": sha, "size": size,
	}, 3600000, func(ok bool, _ map[string]any, reason string) {
		finishRelayUpload(uploadID, ok, reason)
		if ok || relayCancelled(art.ID) {
			cleanup()
		} else {
			time.AfterFunc(10*time.Minute, cleanup)
		}
	})
	if s.St != nil {
		s.St.Audit("server_files.upload_to_device", map[string]any{"path": rel, "deviceId": deviceID, "dir": deviceDir})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uploadId": uploadID, "size": size, "name": name, "relative": relative,
	})
}
