package media

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Item 是一份服务端媒体文件（相机拍照/录像、相册抓取，或通话/麦克风录音）。
type Item struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`   // photo | video | file | audio
	Source    string    `json:"source"` // camera | gallery | recording-device | recording-server
	Ext       string    `json:"ext"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"createdAt"`
}

// Store 管理媒体文件与索引：文件本体落在 <data>/media/，索引写 SQLite 的 media 表。
// 早期版本把索引单独存成 media/index.json，重启后只靠这个 JSON 恢复，现在统一由数据库负责。
type Store struct {
	dir string
	db  *sql.DB
}

var ErrTooLarge = errors.New("文件过大")

// New 绑定数据目录与 SQLite 连接；索引表由 store 的建表逻辑创建。
func New(dir string, db *sql.DB) (*Store, error) {
	if db == nil {
		return nil, errors.New("media: 缺少 SQLite 连接")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, db: db}
	s.importLegacyIndex()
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
func (s *Store) Save(name, kind, source, ext string, r io.Reader, maxBytes int64) (Item, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "photo" && kind != "video" && kind != "file" && kind != "audio" {
		return Item{}, errors.New("kind 无效")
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
	id := newID()
	full := s.filePath(kind, id, ext)
	if kind == "audio" {
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return Item{}, err
		}
	}
	f, err := os.Create(full)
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
		Ext: ext, Size: n, CreatedAt: time.Now(),
	}
	if item.Name == "" {
		item.Name = id + "." + ext
	}
	if _, err := s.db.Exec(
		`INSERT INTO media(id,name,kind,source,ext,size,created_at) VALUES(?,?,?,?,?,?,?)`,
		item.ID, item.Name, item.Kind, item.Source, item.Ext, item.Size, item.CreatedAt.UnixMilli()); err != nil {
		_ = os.Remove(full)
		return Item{}, err
	}
	return item, nil
}

// List 按创建时间倒序返回媒体列表；source 非空时只返回该来源。
func (s *Store) List(source string) []Item {
	q := `SELECT id,COALESCE(name,''),COALESCE(kind,''),COALESCE(source,''),ext,size,created_at FROM media`
	args := []any{}
	if source != "" {
		q += ` WHERE source=?`
		args = append(args, source)
	}
	q += ` ORDER BY created_at DESC`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		log.Printf("[媒体] 读取索引失败: %v", err)
		return []Item{}
	}
	defer rows.Close()
	out := make([]Item, 0, 16)
	for rows.Next() {
		var it Item
		var ms int64
		if err := rows.Scan(&it.ID, &it.Name, &it.Kind, &it.Source, &it.Ext, &it.Size, &ms); err != nil {
			log.Printf("[媒体] 解析索引失败: %v", err)
			continue
		}
		it.CreatedAt = time.UnixMilli(ms)
		out = append(out, it)
	}
	return out
}

// Get 返回媒体元数据与磁盘路径。
func (s *Store) Get(id string) (Item, string, bool) {
	var it Item
	var ms int64
	err := s.db.QueryRow(
		`SELECT id,COALESCE(name,''),COALESCE(kind,''),COALESCE(source,''),ext,size,created_at FROM media WHERE id=?`, id).
		Scan(&it.ID, &it.Name, &it.Kind, &it.Source, &it.Ext, &it.Size, &ms)
	if err != nil {
		return Item{}, "", false
	}
	it.CreatedAt = time.UnixMilli(ms)
	full := s.filePath(it.Kind, it.ID, it.Ext)
	if _, err := os.Stat(full); err != nil {
		// 兼容 03f0cd8 之前平铺在 media/ 根目录的录音；新录音统一写入 media/recordings/。
		legacy := filepath.Join(s.dir, it.ID+"."+it.Ext)
		if _, statErr := os.Stat(legacy); statErr == nil {
			full = legacy
		}
	}
	return it, full, true
}

// filePath 按媒体类型决定落盘目录：录音统一放到 media/recordings/，其它媒体仍在 media/ 根目录。
func (s *Store) filePath(kind, id, ext string) string {
	if kind == "audio" {
		return filepath.Join(s.dir, "recordings", id+"."+ext)
	}
	return filepath.Join(s.dir, id+"."+ext)
}

// ListKind 按类型返回媒体列表，供录音页等专用列表使用。
func (s *Store) ListKind(kind string) []Item {
	q := `SELECT id,COALESCE(name,''),COALESCE(kind,''),COALESCE(source,''),ext,size,created_at FROM media WHERE kind=? ORDER BY created_at DESC`
	rows, err := s.db.Query(q, kind)
	if err != nil {
		log.Printf("[媒体] 读取 %s 列表失败: %v", kind, err)
		return []Item{}
	}
	defer rows.Close()
	out := make([]Item, 0, 16)
	for rows.Next() {
		var it Item
		var ms int64
		if err := rows.Scan(&it.ID, &it.Name, &it.Kind, &it.Source, &it.Ext, &it.Size, &ms); err != nil {
			log.Printf("[媒体] 解析 %s 列表失败: %v", kind, err)
			continue
		}
		it.CreatedAt = time.UnixMilli(ms)
		out = append(out, it)
	}
	return out
}

// Rename 只改显示名，不改磁盘文件名（磁盘名始终用 id，避免路径穿越）。
func (s *Store) Rename(id, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 200 {
		return false
	}
	res, err := s.db.Exec(`UPDATE media SET name=? WHERE id=?`, name, id)
	if err != nil {
		log.Printf("[媒体] 重命名失败 id=%s: %v", id, err)
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// Delete 删除索引与磁盘文件；返回是否确实删掉了记录。
func (s *Store) Delete(id string) bool {
	var ext, kind string
	if err := s.db.QueryRow(`SELECT kind,ext FROM media WHERE id=?`, id).Scan(&kind, &ext); err != nil {
		return false
	}
	if _, err := s.db.Exec(`DELETE FROM media WHERE id=?`, id); err != nil {
		log.Printf("[媒体] 删除索引失败 id=%s: %v", id, err)
		return false
	}
	_ = os.Remove(s.filePath(kind, id, ext))
	if kind == "audio" {
		// 兼容旧版平铺在 media/ 根目录的录音。
		_ = os.Remove(filepath.Join(s.dir, id+"."+ext))
	}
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
