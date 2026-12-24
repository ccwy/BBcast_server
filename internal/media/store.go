package media

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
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
	Kind      string    `json:"kind"`               // photo | video | file | audio
	Source    string    `json:"source"`             // camera | gallery | recording-device | recording-server
	DeviceID  string    `json:"deviceId,omitempty"` // 所属设备；旧混放文件迁移后为 unknown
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

// memPreviewCap 内存预览总量上限：只是内存分界，超限走 tmp 磁盘预览。
// 常驻回收靠 memPreviewTTL 定时扫除释放，不靠调低上限——
// 上限调低只会让大图/视频更早落盘、拖慢预览。
const memPreviewCap = 256 << 20

// memPreviewTTL 内存预览过期时间：到期由定时清理主动释放，
// 不再只靠下一次预览/读取时懒清理（看完就走会无限期钉住）。
const memPreviewTTL = 10 * time.Minute

// sweepMemExpired 清掉过期内存预览，返回释放字节数。
func (s *Store) sweepMemExpired(now time.Time) int64 {
	s.memMu.Lock()
	defer s.memMu.Unlock()
	var freed int64
	for id, m := range s.mem {
		if now.Sub(m.at) > memPreviewTTL {
			s.memBytes -= int64(len(m.data))
			freed += int64(len(m.data))
			delete(s.mem, id)
		}
	}
	return freed
}

// memFree 返回内存预览当前可用额度（已过期条目先顺手清掉）。
func (s *Store) memFree() int64 {
	s.sweepMemExpired(time.Now())
	s.memMu.Lock()
	defer s.memMu.Unlock()
	if free := int64(memPreviewCap) - s.memBytes; free > 0 {
		return free
	}
	return 0
}

func (s *Store) saveMem(item Item, data []byte) (Item, bool) {
	s.sweepMemExpired(time.Now())
	s.memMu.Lock()
	defer s.memMu.Unlock()
	now := time.Now()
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

// GetMem 返回内存预览文件内容。读取刷新过期计时：视频分段
// 请求播放超过 TTL 时不被中途清掉，看完停读后到期自动释放。
func (s *Store) GetMem(id string) (Item, []byte, bool) {
	s.memMu.Lock()
	defer s.memMu.Unlock()
	m, ok := s.mem[id]
	if !ok || time.Since(m.at) > memPreviewTTL {
		if ok {
			s.memBytes -= int64(len(m.data))
			delete(s.mem, id)
		}
		return Item{}, nil, false
	}
	m.at = time.Now()
	s.mem[id] = m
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
		it.DeviceID = deviceIDFromRel(it.FileName)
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
	for _, sub := range []string{"", "recordings", "camera", "screenshots", "screen-recordings"} {
		p := filepath.Join(dir, sub)
		if fi, err := os.Lstat(p); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
			_ = os.Chmod(p, 0o700)
		}
	}
	// 已存在的设备目录一并收紧 0700
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if !e.IsDir() || isReservedSeg(e.Name()) {
				continue
			}
			for _, sub := range []string{"", "recordings", "camera", "screenshots", "screen-recordings"} {
				p := filepath.Join(dir, e.Name(), sub)
				if fi, err := os.Lstat(p); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
					_ = os.Chmod(p, 0o700)
				}
			}
		}
	}
	s := &Store{dir: dir, tmpDir: tmpDir, db: db}
	s.importLegacyIndex()
	s.migrateLegacyMixed()
	// 相册预览临时文件定时清理：启动先清一轮，之后每 10 分钟清超过 1 小时的；
	// 内存预览每分钟扫过期主动释放，不等下一次预览才懒清理。
	s.CleanupGalleryTemp(time.Hour)
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		n := 0
		for range t.C {
			s.sweepMemExpired(time.Now())
			n++
			if n%10 == 0 {
				s.CleanupGalleryTemp(time.Hour)
			}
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
func (s *Store) Save(deviceID, name, kind, source, ext string, r io.Reader, maxBytes int64) (Item, error) {
	return s.saveSized(deviceID, name, kind, source, ext, r, maxBytes, -1)
}

// SaveSized 同 Save，但已知总大小且不设上限：大预览文件直接流式落 tmp，
// 不整文件读进内存。size<0 表示未知。
func (s *Store) SaveSized(deviceID, name, kind, source, ext string, r io.Reader, size int64) (Item, error) {
	return s.saveSized(deviceID, name, kind, source, ext, r, 0, size)
}

func (s *Store) saveSized(deviceID, name, kind, source, ext string, r io.Reader, maxBytes, size int64) (Item, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "photo" && kind != "video" && kind != "file" && kind != "audio" {
		return Item{}, errors.New("kind 无效")
	}
	source = strings.ToLower(strings.TrimSpace(source))
	switch source {
	case "camera", "gallery", "gallery-thumb", "files", "screenshot", "recording-device", "recording-server", "screen-recording":
	default:
		return Item{}, errors.New("source 无效")
	}
	devSeg, err := deviceSeg(deviceID)
	if err != nil {
		return Item{}, err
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
	// 按当前可用额度判定——已知大小超过可用额度直接流式落 tmp，
	// 未知大小最多在内存累积到可用额度+1 字节判定，不先整文件读进来
	// 再发现放不下。maxBytes 上限判定独立于内存额度（超限仍须报错，
	// 不能因为走 tmp 就绕过）。
	if source == "gallery" || source == "gallery-thumb" || source == "files" {
		item := Item{Name: strings.TrimSpace(name), Kind: kind, Source: source,
			DeviceID: devSeg, Ext: ext, CreatedAt: time.Now()}
		if item.Name == "" {
			item.Name = "preview." + ext
		}
		free := s.memFree()
		if size < 0 || size <= free {
			limit := free + 1
			if maxBytes > 0 && maxBytes+1 < limit {
				limit = maxBytes + 1
			}
			// maxBytes 大于可用额度时不在内存里判定超限：
			// 超出部分走 tmp 拼接，落盘拷贝段同样按 maxBytes+1 判定。
			data, err := io.ReadAll(io.LimitReader(r, limit))
			if err != nil {
				return Item{}, err
			}
			if maxBytes > 0 && int64(len(data)) > maxBytes {
				return Item{}, ErrTooLarge
			}
			if int64(len(data)) <= free {
				// 精确拷贝再钉进内存表：ReadAll 翻倍扩容，
				// cap 可达 len 两倍，直接存会常驻多余容量。
				exact := make([]byte, len(data))
				copy(exact, data)
				data = exact
				if saved, ok := s.saveMem(item, data); ok {
					return saved, nil
				}
			}
			// 内存放不下：已读部分与剩余流拼接，流式落 tmp，不再整文件进内存。
			r = io.MultiReader(bytes.NewReader(data), r)
		}
		// 已知大文件/内存额度不足：r 原样流式落 tmp（下方 io.Copy，
		// maxBytes 在落盘拷贝时同样判定）。
	}
	id := newID()
	fileName := id + "." + ext
	var full string
	// 成品按设备分目录：media/<deviceId>/{recordings,camera,screenshots}/，
	// 多台设备不再混放、无法区分归属。
	if kind == "audio" || source == "screenshot" || source == "camera" || source == "screen-recording" {
		sub := "camera"
		if kind == "audio" {
			sub = "recordings"
		} else if source == "screenshot" {
			sub = "screenshots"
		} else if source == "screen-recording" {
			sub = "screen-recordings"
		}
		dir := filepath.Join(s.dir, devSeg, sub)
		if err := s.ensureDeviceDir(devSeg, sub); err != nil {
			return Item{}, err
		}
		if sub == "camera" || sub == "screen-recordings" {
			fileName = filepath.ToSlash(filepath.Join(devSeg, sub, fileName))
			full = filepath.Join(dir, id+"."+ext)
		} else {
			base, path := uniqueFileName(dir, audioFileName(name, ext), "")
			fileName, full = filepath.ToSlash(filepath.Join(devSeg, sub, base)), path
		}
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
		DeviceID: devSeg, Ext: ext, FileName: fileName, Size: n, CreatedAt: time.Now(),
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

// unknownDeviceSeg 旧混放文件（无法区分设备）迁移后的归属目录。
const unknownDeviceSeg = "unknown"

var mediaSubs = []string{"recordings", "camera", "screenshots", "screen-recordings"}

// isReservedSeg 媒体根目录下的保留名：旧混放子目录与临时目录名不能当设备目录。
func isReservedSeg(seg string) bool {
	switch seg {
	case "recordings", "camera", "screenshots", "screen-recordings", "tmp":
		return true
	}
	return false
}

// deviceSeg 校验设备 ID 可作单级目录名。生产设备 ID 是 32 位 hex；
// 空表示归属未知，进 unknown/。非法字符直接报错，不静默改名落错目录。
func deviceSeg(deviceID string) (string, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return unknownDeviceSeg, nil
	}
	if len(deviceID) > 64 || isReservedSeg(deviceID) {
		return "", errors.New("deviceId 无效")
	}
	for _, c := range deviceID {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return "", errors.New("deviceId 无效")
		}
	}
	return deviceID, nil
}

// ensureDeviceDir 懒创建 media/<deviceId>/<sub>，每一级都收紧 0700。
func (s *Store) ensureDeviceDir(devSeg, sub string) error {
	if err := ensureMediaDir(s.dir); err != nil {
		return err
	}
	if err := ensureMediaDir(filepath.Join(s.dir, devSeg)); err != nil {
		return err
	}
	return ensureMediaDir(filepath.Join(s.dir, devSeg, sub))
}

// parseDirectRel 解析直存相对路径：新版 <deviceId>/<sub>/<base>，
// 旧版混放 <sub>/<base>（deviceId 记 unknown）。拒绝路径穿透与多级目录。
func parseDirectRel(rel string) (devSeg, sub, base string, ok bool) {
	if strings.Contains(rel, "\\") || strings.ContainsRune(rel, 0) {
		return "", "", "", false
	}
	parts := strings.Split(rel, "/")
	switch len(parts) {
	case 2:
		devSeg, sub, base = unknownDeviceSeg, parts[0], parts[1]
	case 3:
		devSeg, sub, base = parts[0], parts[1], parts[2]
		if _, err := deviceSeg(devSeg); err != nil {
			return "", "", "", false
		}
	default:
		return "", "", "", false
	}
	if !isReservedSeg(sub) || sub == "tmp" {
		return "", "", "", false
	}
	if base == "" || base == "." || base == ".." {
		return "", "", "", false
	}
	return devSeg, sub, base, true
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
	if _, _, _, ok := parseDirectRel(rel); !ok {
		return "", false
	}
	return rel, true
}

// deviceIDFromRel 从相对路径派生所属设备：<deviceId>/<sub>/... 取首段，
// 旧混放 <sub>/... 记 unknown，其余（预览 tmp 等）为空。
func deviceIDFromRel(rel string) string {
	if devSeg, _, _, ok := parseDirectRel(rel); ok {
		return devSeg
	}
	return ""
}

// resolveDirect 把直存相对路径落到磁盘：旧版混放 ID 先找迁移后的
// unknown/<sub>/<base>，没有再找原混放位置（迁移失败/手工放回时仍可读）。
func (s *Store) resolveDirect(rel string) (full, canonical string) {
	devSeg, sub, base, _ := parseDirectRel(rel)
	canonical = filepath.ToSlash(filepath.Join(devSeg, sub, base))
	full = filepath.Join(s.dir, filepath.FromSlash(canonical))
	if _, err := os.Stat(full); err == nil {
		return full, canonical
	}
	if legacy := filepath.Join(s.dir, sub, base); legacy != full {
		if _, err := os.Stat(legacy); err == nil {
			return legacy, filepath.ToSlash(filepath.Join(sub, base))
		}
	}
	return full, canonical
}

// migrateLegacyMixed 把旧版混放的 media/{recordings,camera,screenshots}/*
// 迁到 media/unknown/<sub>/（无法区分设备），同名加后缀不覆盖；
// 数据库 file_name 同步改前缀。幂等：旧目录空了就只剩空目录，不再动。
func (s *Store) migrateLegacyMixed() {
	moved := 0
	for _, sub := range mediaSubs {
		srcDir := filepath.Join(s.dir, sub)
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if err := s.ensureDeviceDir(unknownDeviceSeg, sub); err != nil {
				log.Printf("[媒体] 旧混放迁移建目录失败: %v", err)
				return
			}
			dstDir := filepath.Join(s.dir, unknownDeviceSeg, sub)
			base, dst := uniqueFileName(dstDir, e.Name(), "")
			if err := os.Rename(filepath.Join(srcDir, e.Name()), dst); err != nil {
				log.Printf("[媒体] 旧混放文件迁移失败 %s/%s: %v", sub, e.Name(), err)
				continue
			}
			// 截屏等走数据库索引的记录同步改 file_name；直存文件无索引、靠扫目录。
			_, _ = s.db.Exec(`UPDATE media SET file_name=? WHERE file_name=?`,
				filepath.ToSlash(filepath.Join(unknownDeviceSeg, sub, base)),
				filepath.ToSlash(filepath.Join(sub, e.Name())))
			moved++
		}
	}
	// 极旧版录音索引 file_name 为空、文件在 recordings/<id>.<ext>：
	// 上面已把文件迁到 unknown/recordings/，索引补上新路径才不会被当缺失清理。
	if rows, err := s.db.Query(`SELECT id,ext FROM media WHERE kind='audio' AND COALESCE(file_name,'')=''`); err == nil {
		type row struct{ id, ext string }
		var list []row
		for rows.Next() {
			var r row
			if rows.Scan(&r.id, &r.ext) == nil {
				list = append(list, r)
			}
		}
		rows.Close()
		for _, r := range list {
			rel := filepath.ToSlash(filepath.Join(unknownDeviceSeg, "recordings", r.id+"."+r.ext))
			if _, err := os.Stat(filepath.Join(s.dir, filepath.FromSlash(rel))); err == nil {
				_, _ = s.db.Exec(`UPDATE media SET file_name=? WHERE id=?`, rel, r.id)
			}
		}
	}
	if moved > 0 {
		log.Printf("[媒体] 已把旧混放的 %d 个文件迁到 media/%s/（无法区分设备）", moved, unknownDeviceSeg)
		s.invalidate()
	}
}

// scanDirect 扫文件夹生成列表（录音/相机/截屏直存，不查数据库）：
// 遍历每个设备目录 media/<deviceId>/<sub>/，旧混放 media/<sub>/ 残留
// （迁移失败或手工放回）一并扫出、归属记 unknown。
func (s *Store) scanDirect(sub, kind, source string) []Item {
	out := []Item{}
	scanDir := func(devSeg, dir string, legacy bool) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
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
			rel := filepath.ToSlash(filepath.Join(devSeg, sub, e.Name()))
			if legacy {
				rel = filepath.ToSlash(filepath.Join(sub, e.Name()))
			}
			out = append(out, Item{
				ID: directID(rel), Name: e.Name(), Kind: k, Source: source,
				DeviceID: devSeg, Ext: ext, FileName: rel, Size: info.Size(), CreatedAt: info.ModTime(),
			})
		}
	}
	if entries, err := os.ReadDir(s.dir); err == nil {
		for _, e := range entries {
			if !e.IsDir() || isReservedSeg(e.Name()) {
				continue
			}
			if _, err := deviceSeg(e.Name()); err != nil {
				continue
			}
			scanDir(e.Name(), filepath.Join(s.dir, e.Name(), sub), false)
		}
	}
	scanDir(unknownDeviceSeg, filepath.Join(s.dir, sub), true)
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
		// 相机页只显示相机文件夹；截屏文件夹已改到录屏页显示。
		return s.scanDirect("camera", "", "camera")
	}
	out := make([]Item, 0, 16)
	for _, it := range s.allItems() {
		if source == "" || it.Source == source {
			out = append(out, it)
		}
	}
	out = s.pruneMissing(out)
	if source == "screen-recording" {
		// 录屏页同时显示截屏文件夹（直读扫目录，同原相机页口径：
		// 截屏虽有数据库索引，列表 ID 编码相对路径，删除/读取走直存路径）。
		out = append(out, s.scanDirect("screenshots", "photo", "screenshot")...)
		sort.Slice(out, func(i, j int) bool {
			if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
				return out[i].CreatedAt.After(out[j].CreatedAt)
			}
			return out[i].ID < out[j].ID
		})
	}
	return out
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
		full, canonical := s.resolveDirect(rel)
		if !s.withinMedia(full) {
			return Item{}, "", false
		}
		info, err := os.Stat(full)
		if err != nil || info.IsDir() {
			return Item{}, "", false
		}
		devSeg, sub, base, _ := parseDirectRel(canonical)
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(base)), ".")
		kind := "file"
		source := ""
		switch sub {
		case "recordings":
			kind, source = "audio", "recording-server"
		case "screenshots":
			kind, source = "photo", "screenshot"
		case "camera":
			source = "camera"
			if ext == "mp4" || ext == "mov" || ext == "webm" {
				kind = "video"
			} else {
				kind = "photo"
			}
		}
		return Item{ID: id, Name: base, Kind: kind, Source: source, DeviceID: devSeg,
			Ext: ext, FileName: canonical, Size: info.Size(), CreatedAt: info.ModTime()}, full, true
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
	it.DeviceID = deviceIDFromRel(it.FileName)
	full := s.pathFor(it)
	if _, err := os.Stat(full); err != nil {
		// 兼容旧版本：录音曾平铺在 media/ 根目录，随后混放 recordings/，
		// 现按设备分目录、旧混放迁到 unknown/recordings/。
		var legacy []string
		if it.Kind == "audio" {
			legacy = append(legacy,
				filepath.Join(s.dir, unknownDeviceSeg, "recordings", it.ID+"."+it.Ext),
				filepath.Join(s.dir, "recordings", it.ID+"."+it.Ext))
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

// filePath 旧索引（file_name 为空）的回退路径：旧录音已迁到
// media/unknown/recordings/，其它媒体仍在 media/ 根目录。
func (s *Store) filePath(kind, id, ext string) string {
	if kind == "audio" {
		return filepath.Join(s.dir, unknownDeviceSeg, "recordings", id+"."+ext)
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

// FindRecording 按设备+名称+大小+SHA-256 确认一份设备录音是否已落盘。
// 设备录音上传的最后一片响应可能丢失（服务端已保存、客户端没收到），
// 客户端凭哈希向服务端核对：找到才删本地文件，找不到才重试上传，
// 避免重复上传同一份录音或误删未保存的本地文件。名称允许落盘时
// uniqueFileName 生成的「stem-2.wav」重名后缀。
func (s *Store) FindRecording(deviceID, name string, size int64, shaHex string) (Item, bool) {
	if size <= 0 || len(shaHex) != 64 {
		return Item{}, false
	}
	base := audioFileName(name, "wav")
	stem := strings.TrimSuffix(base, ".wav")
	for _, it := range s.ListKind("audio") {
		if it.DeviceID != deviceID || it.Size != size {
			continue
		}
		if it.Name != base {
			suffix := strings.TrimSuffix(strings.TrimPrefix(it.Name, stem+"-"), ".wav")
			if suffix == it.Name || suffix == "" {
				continue
			}
			digits := true
			for _, c := range suffix {
				if c < '0' || c > '9' {
					digits = false
					break
				}
			}
			if !digits {
				continue
			}
		}
		_, full, ok := s.Get(it.ID)
		if !ok {
			continue
		}
		f, err := os.Open(full)
		if err != nil {
			continue
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, f)
		f.Close()
		if copyErr == nil && hex.EncodeToString(h.Sum(nil)) == strings.ToLower(shaHex) {
			return it, true
		}
	}
	return Item{}, false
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
	// 只在原所属设备目录内改名，不跨设备搬动。
	recDir := filepath.Dir(oldPath)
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
	relPath, err := filepath.Rel(s.dir, newPath)
	if err != nil {
		return false
	}
	rel := filepath.ToSlash(relPath)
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
		full, _ := s.resolveDirect(rel)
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
		// 兼容旧版：unknown/recordings/<id>.wav、混放 recordings/<id>.wav
		// 或平铺在 media/ 根目录。
		_ = os.Remove(filepath.Join(s.dir, unknownDeviceSeg, "recordings", id+"."+ext))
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
