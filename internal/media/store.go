package media

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Item 是一份服务端媒体文件（相机拍照/录像，或从设备相册按需抓取的媒体）。
type Item struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`   // photo | video
	Source    string    `json:"source"` // camera | gallery
	Ext       string    `json:"ext"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"createdAt"`
}

// Store 把媒体文件与索引持久化到数据目录，索引写盘采用临时文件 + rename，避免半截 JSON。
type Store struct {
	dir   string
	mu    sync.Mutex
	items map[string]Item
}

var ErrTooLarge = errors.New("文件过大")

func New(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, items: map[string]Item{}}
	if b, err := os.ReadFile(filepath.Join(dir, "index.json")); err == nil {
		_ = json.Unmarshal(b, &s.items)
	}
	return s, nil
}

func (s *Store) saveIndexLocked() error {
	b, err := json.MarshalIndent(s.items, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "index.json.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, "index.json"))
}

// Save 把数据写入媒体目录并登记索引。kind 允许 photo/video/file，ext 仅保留字母数字。
func (s *Store) Save(name, kind, source, ext string, r io.Reader, maxBytes int64) (Item, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "photo" && kind != "video" && kind != "file" {
		return Item{}, errors.New("kind 无效")
	}
	ext = strings.ToLower(strings.Trim(strings.TrimSpace(ext), "."))
	if ext == "" {
		switch kind {
		case "photo":
			ext = "jpg"
		case "video":
			ext = "mp4"
		default:
			ext = "bin"
		}
	}
	if !isAlnum(ext) || len(ext) > 8 {
		return Item{}, errors.New("扩展名无效")
	}
	id := newID()
	full := filepath.Join(s.dir, id+"."+ext)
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
	s.mu.Lock()
	s.items[id] = item
	err = s.saveIndexLocked()
	s.mu.Unlock()
	if err != nil {
		_ = os.Remove(full)
		return Item{}, err
	}
	return item, nil
}

// List 按创建时间倒序返回媒体列表；source 非空时只返回该来源。
func (s *Store) List(source string) []Item {
	s.mu.Lock()
	out := make([]Item, 0, len(s.items))
	for _, it := range s.items {
		if source == "" || it.Source == source {
			out = append(out, it)
		}
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// Get 返回媒体元数据与磁盘路径。
func (s *Store) Get(id string) (Item, string, bool) {
	s.mu.Lock()
	it, ok := s.items[id]
	s.mu.Unlock()
	if !ok {
		return Item{}, "", false
	}
	return it, filepath.Join(s.dir, it.ID+"."+it.Ext), true
}

func (s *Store) Delete(id string) bool {
	s.mu.Lock()
	it, ok := s.items[id]
	if ok {
		delete(s.items, id)
		_ = s.saveIndexLocked()
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	_ = os.Remove(filepath.Join(s.dir, it.ID+"."+it.Ext))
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
