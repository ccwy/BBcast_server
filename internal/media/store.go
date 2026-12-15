package media

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Item 是一份服务端媒体文件（相机拍照/录像、相册抓取，或通话/麦克风录音）。
type Item struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`   // photo | video | file | audio
	Source    string    `json:"source"` // camera | gallery | recording-device | recording-server
	Ext       string    `json:"ext"`
	FileName  string    `json:"-"` // 相对 <data>/media/ 的实际存储路径；空表示旧版 id.ext
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"createdAt"`
}

// Store 管理媒体文件与索引：文件本体落在 <data>/media/，索引写 SQLite 的 media 表。
// 早期版本把索引单独存成 media/index.json，重启后只靠这个 JSON 恢复，现在统一由数据库负责。
type Store struct {
	// dir 媒体持久目录 <data>/media，懒创建（首次保存成品时）。
	dir string
	// tmpDir 统一临时目录 <data>/tmp：预览溢出文件放这里（preview-*），懒创建。
	tmpDir string
	db     *sql.DB

	// items 媒体索引内存缓存：列表查询走内存，Save/Delete/Rename/清理时失效重载。
	mu     sync.Mutex
	items  []Item
	loaded bool

	// mem 相册/文件预览内存存储：预览不是下载，不落持久化目录；
	// 总量限额内放内存，超限才走磁盘临时目录兜底。10 分钟过期。
	memMu    sync.Mutex
	mem      map[string]memItem
	memBytes int64
}

type memItem struct {
	item Item
	data []byte
	at   time.Time
}

const memPreviewCap = 256 << 20

func (s *Store) saveMem(item Item, data []byte) (Item, bool) {
	s.memMu.Lock()
	defer s.memMu.Unlock()
	now := time.Now()
	for id, m := range s.mem {
		if now.Sub(m.at) > 10*time.Minute {
			s.memBytes -= int64(len(m.data))
			delete(s.mem, id)
		}
	}
	if s.memBytes+int64(len(data)) > memPreviewCap {
		return item, false
	}
	if s.mem == nil {
		s.mem = map[string]memItem{}
	}
	item.ID = "m_" + newID()
	item.Size = int64(len(data))
	s.mem[item.ID] = memItem{item: item, data: data, at: now}
	s.memBytes += int64(len(data))
	return item, true
}

// GetMem 返回内存预览文件内容。
func (s *Store) GetMem(id string) (Item, []byte, bool) {
	s.memMu.Lock()
	defer s.memMu.Unlock()
	m, ok := s.mem[id]
	if !ok || time.Since(m.at) > 10*time.Minute {
		if ok {
			s.memBytes -= int64(len(m.data))
			delete(s.mem, id)
		}
		return Item{}, nil, false
	}
	return m.item, m.data, true
}

func (s *Store) invalidate() {
	s.mu.Lock()
	s.loaded = false
	s.items = nil
	s.mu.Unlock()
}

func (s *Store) allItems() []Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded {
		return append([]Item(nil), s.items...)
	}
	rows, err := s.db.Query(`SELECT id,COALESCE(name,''),COALESCE(kind,''),COALESCE(source,''),ext,COALESCE(file_name,''),size,created_at FROM media ORDER BY created_at DESC, id`)
	if err != nil {
		return []Item{}
	}
	defer rows.Close()
	out := make([]Item, 0, 16)
	for rows.Next() {
		var it Item
		var ms int64
		if err := rows.Scan(&it.ID, &it.Name, &it.Kind, &it.Source, &it.Ext, &it.FileName, &it.Size, &ms); err != nil {
			continue
		}
		it.CreatedAt = time.UnixMilli(ms)
		out = append(out, it)
	}
	s.items = out
	s.loaded = true
	return append([]Item(nil), out...)
}

var ErrTooLarge = errors.New("文件过大")

// New 绑定数据目录与 SQLite 连接；索引表由 store 的建表逻辑创建。
// ensureMediaDir 媒体目录一律 0700：里面有相机照片/录音/截屏，不能让同机其他用户读。
// 已存在的宽松目录也收紧；符号链接目录不 chmod 目标（用户自管外部目录时只建不改权限）。
func ensureMediaDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// New 只登记目录不预建 media/：首次保存成品时才懒创建；已存在的旧目录收紧 0700。
func New(dir, tmpDir string, db *sql.DB) (*Store, error) {
	if db == nil {
		return nil, errors.New("media: 缺少 SQLite 连接")
	}
	for _, sub := range []string{"", "recordings", "camera", "screenshots"} {
		p := filepath.Join(dir, sub)
		if fi, err := os.Lstat(p); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
			_ = os.Chmod(p, 0o700)
		}
	}
	s := &Store{dir: dir, tmpDir: tmpDir, db: db}
	s.importLegacyIndex()
	// 相册预览临时文件定时清理：启动先清一轮，之后每 10 分钟清超过 1 小时的
	s.CleanupGalleryTemp(time.Hour)
	go func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for range t.C {
			s.CleanupGalleryTemp(time.Hour)
		}
	}()
	return s, nil
}

// importLegacyIndex 把旧版 media/index.json 一次性导入 media 表，成功后删除旧索引文件。
// 只迁元数据，<data>/media/ 里的照片/录像文件一个都不动。
func (s *Store) importLegacyIndex() {
	path := filepath.Join(s.dir, "index.json")
	b, err := os.ReadFile(path)
	if err != nil {
		_ = os.Remove(filepath.Join(s.dir, "index.json.tmp"))
		return
	}
	var legacy map[string]Item
	if err := json.Unmarshal(b, &legacy); err != nil {
		log.Printf("[媒体] 旧 media/index.json 解析失败（保留文件，索引仍以文件为准）: %v", err)
		return
	}
	n := 0
	for _, it := range legacy {
		if it.ID == "" || it.Ext == "" {
			continue
		}
		if _, err := s.db.Exec(
			`INSERT OR IGNORE INTO media(id,name,kind,source,ext,size,created_at) VALUES(?,?,?,?,?,?,?)`,
			it.ID, it.Name, it.Kind, it.Source, it.Ext, it.Size, it.CreatedAt.UnixMilli()); err != nil {
			log.Printf("[媒体] 旧 media/index.json 迁移失败（保留文件）: %v", err)
			return
		}
		n++
	}
	_ = os.Remove(filepath.Join(s.dir, "index.json.tmp"))
	if err := os.Remove(path); err != nil {
		log.Printf("[媒体] 已导入 %d 条索引，但删除旧文件失败: %v", n, err)
		return
	}
	log.Printf("[媒体] 已把 media/index.json 的 %d 条索引导入 SQLite，旧文件已删除；媒体文件本体不变", n)
}

// Save 把数据写入媒体目录并登记索引。kind 允许 photo/video/file，ext 仅保留字母数字。
// maxBytes>0 时为大小上限（仅服务端录音等内部用途）；上传路径传 0 表示不设上限。
func (s *Store) Save(name, kind, source, ext string, r io.Reader, maxBytes int64) (Item, error) {
	return s.saveSized(name, kind, source, ext, r, maxBytes, -1)
}

// SaveSized 同 Save，但已知总大小且不设上限：大预览文件直接流式落 tmp，
// 不整文件读进内存。size<0 表示未知。
func (s *Store) SaveSized(name, kind, source, ext string, r io.Reader, size int64) (Item, error) {
	return s.saveSized(name, kind, source, ext, r, 0, size)
}

func (s *Store) saveSized(name, kind, source, ext string, r io.Reader, maxBytes, size int64) (Item, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "photo" && kind != "video" && kind != "file" && kind != "audio" {
		return Item{}, errors.New("kind 无效")
	}
	source = strings.ToLower(strings.TrimSpace(source))
	switch source {
	case "camera", "gallery", "gallery-thumb", "files", "screenshot", "recording-device", "recording-server":
	default:
		return Item{}, errors.New("source 无效")
	}
	ext = strings.ToLower(strings.Trim(strings.TrimSpace(ext), "."))
	if ext == "" {
		switch kind {
		case "photo":
			ext = "jpg"
		case "video":
			ext = "mp4"
		case "audio":
			ext = "wav"
		default:
			ext = "bin"
		}
	}
	if !isAlnum(ext) || len(ext) > 8 {
		return Item{}, errors.New("扩展名无效")
	}
	// kind 与 ext 类别一致性：photo 不能配 html/mp4 等，避免借媒体库存任意类型再以内联方式下发。
	switch kind {
	case "photo":
		switch ext {
		case "jpg", "jpeg", "png", "webp", "gif", "bmp", "heic", "heif", "avif", "tif", "tiff":
		default:
			return Item{}, errors.New("扩展名与 kind 不匹配")
		}
	case "video":
		switch ext {
		case "mp4", "webm", "mkv", "mov", "3gp", "m4v", "ts", "avi":
		default:
			return Item{}, errors.New("扩展名与 kind 不匹配")
		}
	case "audio":
		switch ext {
		case "wav", "mp3", "m4a", "aac", "ogg", "opus", "flac", "amr":
		default:
			return Item{}, errors.New("扩展名与 kind 不匹配")
		}
	}
	// 相册/缩略图/文件预览是临时中转：优先内存，内存放不下才落 tmp 临时目录
	// 定时清理，绝不进 camera 等持久目录。内存限额只是分界、不是大小上限：
	// 已知大文件直接流式落 tmp，未知大小最多在内存累积到限额+1 字节判定。
	if source == "gallery" || source == "gallery-thumb" || source == "files" {
		item := Item{Name: strings.TrimSpace(name), Kind: kind, Source: source,
			Ext: ext, CreatedAt: time.Now()}
		if item.Name == "" {
			item.Name = "preview." + ext
		}
		if size < 0 || size <= memPreviewCap {
			limit := int64(memPreviewCap) + 1
			if maxBytes > 0 && maxBytes+1 < limit {
				limit = maxBytes + 1
			}
			data, err := io.ReadAll(io.LimitReader(r, limit))
			if err != nil {
				return Item{}, err
			}
			if maxBytes > 0 && int64(len(data)) > maxBytes {
				return Item{}, ErrTooLarge
			}
			if int64(len(data)) <= memPreviewCap {
				if saved, ok := s.saveMem(item, data); ok {
					return saved, nil
				}
			}
			// 内存放不下：已读部分与剩余流拼接，流式落 tmp，不再整文件进内存。
			r = io.MultiReader(bytes.NewReader(data), r)
		}
		// 已知大文件：r 原样流式落 tmp（下方 io.Copy）。
	}
	id := newID()
	fileName := id + "." + ext
	var full string
	if kind == "audio" {
		dir := filepath.Join(s.dir, "recordings")
		if err := ensureMediaDir(dir); err != nil {
			return Item{}, err
		}
		base, path := uniqueFileName(dir, audioFileName(name, ext), "")
		fileName, full = filepath.ToSlash(filepath.Join("recordings", base)), path
	} else if source == "screenshot" {
		// 截屏单独放在 <data>/media/screenshots/ 子目录（“截屏文件夹”）。
		dir := filepath.Join(s.dir, "screenshots")
		if err := ensureMediaDir(dir); err != nil {
			return Item{}, err
		}
		base, path := uniqueFileName(dir, audioFileName(name, ext), "")
		fileName, full = filepath.ToSlash(filepath.Join("screenshots", base)), path
	} else if source == "camera" {
		// 相机拍照/录像单独放在 <data>/media/camera/ 子目录，不与媒体根目录混放。
		dir := filepath.Join(s.dir, "camera")
		if err := ensureMediaDir(dir); err != nil {
			return Item{}, err
		}
		fileName = filepath.ToSlash(filepath.Join("camera", fileName))
		full = filepath.Join(dir, id+"."+ext)
	} else if source == "gallery" || source == "gallery-thumb" || source == "files" {
		// 相册预览/缩略图与文件管理器下载/预览抓取是临时文件，放统一临时目录
		// <data>/tmp/preview-*，预览关闭时前端主动删，另有定时清理兜底。
		// file_name 记 tmp/preview-<id>.<ext>，pathFor 据此映射到 tmpDir。
		if err := ensureMediaDir(s.tmpDir); err != nil {
			return Item{}, err
		}
		fileName = filepath.ToSlash(filepath.Join("tmp", "preview-"+fileName))
		full = filepath.Join(s.tmpDir, "preview-"+id+"."+ext)
	} else {
		full = filepath.Join(s.dir, fileName)
	}
	if err := ensureMediaDir(filepath.Dir(full)); err != nil {
		return Item{}, err
	}
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Item{}, err
	}
	var n int64
	if maxBytes > 0 {
		n, err = io.Copy(f, io.LimitReader(r, maxBytes+1))
	} else {
		n, err = io.Copy(f, r)
	}
	cerr := f.Close()
	if err != nil {
		_ = os.Remove(full)
		return Item{}, err
	}
	if cerr != nil {
		_ = os.Remove(full)
		return Item{}, cerr
	}
	if maxBytes > 0 && n > maxBytes {
		_ = os.Remove(full)
		return Item{}, ErrTooLarge
	}
	item := Item{
		ID: id, Name: strings.TrimSpace(name), Kind: kind, Source: source,
		Ext: ext, FileName: fileName, Size: n, CreatedAt: time.Now(),
	}
	if kind == "audio" || source == "screenshot" {
		// 录音/截屏的文件名直接使用处理过的原始名称（已做安全处理并保证不重名），
		// 列表、下载与磁盘上的文件名保持一致，不再使用随机 ID。
		item.Name = filepath.Base(fileName)
	}
	if item.Name == "" {
		item.Name = fileName
	}
	if kind == "audio" || source == "camera" {
		// 录音/相机文件直接存储，不记数据库；列表扫文件夹，ID 编码相对路径。
		item.ID = directID(fileName)
		return item, nil
	}
	if _, err := s.db.Exec(
		`INSERT INTO media(id,name,kind,source,ext,file_name,size,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		item.ID, item.Name, item.Kind, item.Source, item.Ext, item.FileName, item.Size, item.CreatedAt.UnixMilli()); err != nil {
		_ = os.Remove(full)
		return Item{}, err
	}
	s.invalidate()
	return item, nil
}

// withinMedia 校验解析后的真实路径仍在媒体目录内（防符号链接逃逸）。
func (s *Store) withinMedia(full string) bool {
	realDir, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		realDir = s.dir
	}
	realFull, err := filepath.EvalSymlinks(full)
	if err != nil {
		realFull = full
	}
	rel, err := filepath.Rel(realDir, realFull)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func directID(rel string) string {
	return "f_" + base64.RawURLEncoding.EncodeToString([]byte(rel))
}

func decodeDirectID(id string) (string, bool) {
	if !strings.HasPrefix(id, "f_") {
		return "", false
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, "f_"))
	if err != nil {
		return "", false
	}
	rel := string(b)
	// 只允许 recordings/ 与 camera/ 下的单个文件名，拒绝任何路径穿透：
	// 不接受 ..、绝对路径、反斜杠、多级子目录。
	if !strings.HasPrefix(rel, "recordings/") && !strings.HasPrefix(rel, "camera/") && !strings.HasPrefix(rel, "screenshots/") {
		return "", false
	}
	base := rel[strings.Index(rel, "/")+1:]
	if base == "" || strings.Contains(base, "/") || strings.Contains(base, "\\") ||
		base == "." || base == ".." || strings.ContainsRune(base, 0) {
		return "", false
	}
	return rel, true
}

// scanDirect 扫文件夹生成列表（录音 recordings/、相机 camera/），不查数据库。
func (s *Store) scanDirect(sub, kind, source string) []Item {
	entries, err := os.ReadDir(filepath.Join(s.dir, sub))
	if err != nil {
		return []Item{}
	}
	out := make([]Item, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(e.Name())), ".")
		k := kind
		if k == "" {
			switch ext {
			case "jpg", "jpeg", "png", "webp":
				k = "photo"
			case "mp4", "mov", "webm":
				k = "video"
			default:
				k = "file"
			}
		}
		rel := filepath.ToSlash(filepath.Join(sub, e.Name()))
		out = append(out, Item{
			ID: directID(rel), Name: e.Name(), Kind: k, Source: source,
			Ext: ext, FileName: rel, Size: info.Size(), CreatedAt: info.ModTime(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// List 按创建时间倒序返回媒体列表；相机走文件夹直读，其余走内存缓存。
func (s *Store) List(source string) []Item {
	if source == "camera" {
		// 相机页已保存媒体同时加载截屏文件夹，合并按时间倒序
		out := append(s.scanDirect("camera", "", "camera"), s.scanDirect("screenshots", "photo", "screenshot")...)
		sort.Slice(out, func(i, j int) bool {
			if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
				return out[i].CreatedAt.After(out[j].CreatedAt)
			}
			return out[i].ID < out[j].ID
		})
		return out
	}
	out := make([]Item, 0, 16)
	for _, it := range s.allItems() {
		if source == "" || it.Source == source {
			out = append(out, it)
		}
	}
	return s.pruneMissing(out)
}

// pruneMissing 清理文件已被外部删除的记录：列表只返回真实存在的文件，
// 前端自动刷新时不存在的记录随之消失。
func (s *Store) pruneMissing(out []Item) []Item {
	kept := out[:0]
	for _, it := range out {
		if _, err := os.Stat(s.pathFor(it)); err != nil {
			_, _ = s.db.Exec(`DELETE FROM media WHERE id=?`, it.ID)
			s.invalidate()
			continue
		}
		kept = append(kept, it)
	}
	return kept
}

// Get 返回媒体元数据与磁盘路径。
func (s *Store) Get(id string) (Item, string, bool) {
	if rel, ok := decodeDirectID(id); ok {
		full := filepath.Join(s.dir, filepath.FromSlash(rel))
		if !s.withinMedia(full) {
			return Item{}, "", false
		}
		info, err := os.Stat(full)
		if err != nil || info.IsDir() {
			return Item{}, "", false
		}
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(rel)), ".")
		kind := "file"
		source := ""
		if strings.HasPrefix(rel, "recordings/") {
			kind, source = "audio", "recording-server"
		} else if strings.HasPrefix(rel, "screenshots/") {
			kind, source = "photo", "screenshot"
		} else if strings.HasPrefix(rel, "camera/") {
			source = "camera"
			if ext == "mp4" || ext == "mov" || ext == "webm" {
				kind = "video"
			} else {
				kind = "photo"
			}
		}
		return Item{ID: id, Name: filepath.Base(rel), Kind: kind, Source: source,
			Ext: ext, FileName: rel, Size: info.Size(), CreatedAt: info.ModTime()}, full, true
	}
	var it Item
	var ms int64
	err := s.db.QueryRow(
		`SELECT id,COALESCE(name,''),COALESCE(kind,''),COALESCE(source,''),ext,COALESCE(file_name,''),size,created_at FROM media WHERE id=?`, id).
		Scan(&it.ID, &it.Name, &it.Kind, &it.Source, &it.Ext, &it.FileName, &it.Size, &ms)
	if err != nil {
		return Item{}, "", false
	}
	it.CreatedAt = time.UnixMilli(ms)
	full := s.pathFor(it)
	if _, err := os.Stat(full); err != nil {
		// 兼容旧版本：录音曾平铺在 media/ 根目录，随后改为 media/<id>.wav。
		var legacy []string
		if it.Kind == "audio" {
			legacy = append(legacy, filepath.Join(s.dir, "recordings", it.ID+"."+it.Ext))
		}
		legacy = append(legacy, filepath.Join(s.dir, it.ID+"."+it.Ext))
		for _, p := range legacy {
			if _, statErr := os.Stat(p); statErr == nil {
				full = p
				break
			}
		}
	}
	return it, full, true
}

// pathFor 返回媒体实际路径：优先使用数据库记录的 file_name，旧记录回退到 id.ext。
func (s *Store) pathFor(it Item) string {
	if name := strings.TrimSpace(it.FileName); name != "" {
		// 预览临时文件记 tmp/preview-*，实际在统一临时目录 <data>/tmp。
		if strings.HasPrefix(name, "tmp/preview-") {
			base := filepath.Base(filepath.FromSlash(name))
			return filepath.Join(s.tmpDir, base)
		}
		full := filepath.Join(s.dir, filepath.FromSlash(name))
		if rel, err := filepath.Rel(s.dir, full); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return full
		}
	}
	return s.filePath(it.Kind, it.ID, it.Ext)
}

// audioFileName 把录音原始名称变成安全的文件名；保留中文和扩展名。
func audioFileName(name, ext string) string {
	name = strings.TrimSpace(name)
	name = filepath.Base(name)
	name = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '-'
		}
		return r
	}, name)
	name = strings.Trim(name, ". ")
	if name == "" {
		name = "录音-" + time.Now().Format("20060102-150405")
	}
	ext = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(ext)), ".")
	if ext != "" && !strings.HasSuffix(strings.ToLower(name), "."+ext) {
		name += "." + ext
	}
	if utf8.RuneCountInString(name) > 120 {
		suffix := "." + ext
		stem := strings.TrimSuffix(name, suffix)
		r := []rune(stem)
		if len(r) > 110 {
			r = r[:110]
		}
		name = string(r) + suffix
	}
	return name
}

// uniqueFileName 在目录内生成不重名的文件名；excludeFull 用于重命名时跳过当前文件。
func uniqueFileName(dir, base, excludeFull string) (string, string) {
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 1; ; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d%s", stem, i, ext)
		}
		full := filepath.Join(dir, name)
		if excludeFull != "" && filepath.Clean(full) == filepath.Clean(excludeFull) {
			return name, full
		}
		if _, err := os.Stat(full); os.IsNotExist(err) {
			return name, full
		}
	}
}

// filePath 按媒体类型决定落盘目录：录音统一放到 media/recordings/，其它媒体仍在 media/ 根目录。
func (s *Store) filePath(kind, id, ext string) string {
	if kind == "audio" {
		return filepath.Join(s.dir, "recordings", id+"."+ext)
	}
	return filepath.Join(s.dir, id+"."+ext)
}

// ListKind 按类型返回媒体列表，供录音页等专用列表使用。走内存缓存。
func (s *Store) ListKind(kind string) []Item {
	if kind == "audio" {
		return s.scanDirect("recordings", "audio", "recording-server")
	}
	out := make([]Item, 0, 16)
	for _, it := range s.allItems() {
		if it.Kind == kind {
			out = append(out, it)
		}
	}
	return s.pruneMissing(out)
}

// Rename 修改显示名；录音同时把磁盘文件改成同名文件，保证下载名与存储名一致。
func (s *Store) Rename(id, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 200 {
		return false
	}
	it, oldPath, ok := s.Get(id)
	if !ok {
		return false
	}
	if it.Kind != "audio" {
		res, err := s.db.Exec(`UPDATE media SET name=? WHERE id=?`, name, id)
		if err != nil {
			log.Printf("[媒体] 重命名失败 id=%s: %v", id, err)
			return false
		}
		n, _ := res.RowsAffected()
		return n > 0
	}
	// 录音按原始名称落盘；重命名后同步移动文件，避免磁盘名与列表名再次不一致。
	recDir := filepath.Join(s.dir, "recordings")
	if err := ensureMediaDir(recDir); err != nil {
		return false
	}
	newBase, newPath := uniqueFileName(recDir, audioFileName(name, it.Ext), oldPath)
	moved := false
	if filepath.Clean(oldPath) != filepath.Clean(newPath) {
		if _, err := os.Stat(oldPath); err == nil {
			if err := os.Rename(oldPath, newPath); err != nil {
				log.Printf("[媒体] 重命名录音文件失败 id=%s: %v", id, err)
				return false
			}
			moved = true
		}
	}
	if _, direct := decodeDirectID(id); direct {
		return true // 直存录音只改文件名，不记数据库
	}
	rel := filepath.ToSlash(filepath.Join("recordings", newBase))
	res, err := s.db.Exec(`UPDATE media SET name=?,file_name=? WHERE id=?`, newBase, rel, id)
	if err != nil {
		log.Printf("[媒体] 重命名失败 id=%s: %v", id, err)
		if moved {
			_ = os.Rename(newPath, oldPath)
		}
		return false
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		s.invalidate()
	}
	return n > 0
}

// TmpDir 返回统一临时目录 <data>/tmp（懒创建）。
func (s *Store) TmpDir() string {
	_ = ensureMediaDir(s.tmpDir)
	return s.tmpDir
}

// CleanupGalleryTemp 清理超过 maxAge 的相册/文件预览下载临时文件（索引 + 磁盘 + tmp 目录孤儿文件）。
func (s *Store) CleanupGalleryTemp(maxAge time.Duration) int {
	cutoff := time.Now().Add(-maxAge)
	rows, err := s.db.Query(`SELECT id FROM media WHERE source IN ('gallery','gallery-thumb','files') AND created_at < ?`, cutoff.UnixMilli())
	if err == nil {
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		for _, id := range ids {
			s.Delete(id)
		}
		if len(ids) > 0 {
			log.Printf("[媒体] 定时清理预览/下载临时文件 %d 个", len(ids))
		}
	}
	// 统一临时目录里没有索引的 preview-* 孤儿文件（崩溃遗留）同样按年龄清；
	// 目录与中转/录音/推送共用，只认 preview- 前缀，不误删别人的临时文件。
	n := 0
	entries, _ := os.ReadDir(s.tmpDir)
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "preview-") {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			if os.Remove(filepath.Join(s.tmpDir, e.Name())) == nil {
				n++
			}
		}
	}
	return n
}

// Delete 删除索引与磁盘文件；返回是否确实删掉了记录。
func (s *Store) Delete(id string) bool {
	if strings.HasPrefix(id, "m_") {
		s.memMu.Lock()
		m, ok := s.mem[id]
		if ok {
			s.memBytes -= int64(len(m.data))
			delete(s.mem, id)
		}
		s.memMu.Unlock()
		return ok
	}
	if rel, direct := decodeDirectID(id); direct {
		full := filepath.Join(s.dir, filepath.FromSlash(rel))
		if !s.withinMedia(full) {
			return false
		}
		return os.Remove(full) == nil
	}
	var ext, kind, fileName string
	if err := s.db.QueryRow(`SELECT kind,ext,COALESCE(file_name,'') FROM media WHERE id=?`, id).Scan(&kind, &ext, &fileName); err != nil {
		return false
	}
	if _, err := s.db.Exec(`DELETE FROM media WHERE id=?`, id); err != nil {
		log.Printf("[媒体] 删除索引失败 id=%s: %v", id, err)
		return false
	}
	_ = os.Remove(s.pathFor(Item{ID: id, Kind: kind, Ext: ext, FileName: fileName}))
	if kind == "audio" {
		// 兼容旧版：可能是 recordings/<id>.wav，也可能平铺在 media/ 根目录。
		_ = os.Remove(filepath.Join(s.dir, "recordings", id+"."+ext))
		_ = os.Remove(filepath.Join(s.dir, id+"."+ext))
	}
	s.invalidate()
	return true
}

func newID() string {
	b := make([]byte, 9)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func isAlnum(s string) bool {
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return s != ""
}
