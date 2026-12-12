package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sync"
)

type Store struct {
	dir string

	// mem 中转文件内存存储：服务端只是中转不是存储，上传/下载中转不落盘。
	// 总量限额 512MB，超限才走 tmp 目录兜底。
	mu       sync.Mutex
	mem      map[string][]byte
	memBytes int64
}

const memRelayCap = 512 << 20

func New(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

func (s *Store) Save(r io.Reader) (sha string, size int64, err error) {
	return s.save(r, s.dir)
}

// SaveTemp 中转文件存内存（服务端只是中转），用完由调用方 Remove 清理；超限走 tmp 兜底。
func (s *Store) SaveTemp(r io.Reader) (sha string, size int64, err error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return "", 0, err
	}
	sum := sha256.Sum256(data)
	sha = hex.EncodeToString(sum[:])
	s.mu.Lock()
	if s.memBytes+int64(len(data)) <= memRelayCap {
		if s.mem == nil {
			s.mem = map[string][]byte{}
		}
		if old, ok := s.mem[sha]; ok {
			s.memBytes -= int64(len(old))
		}
		s.mem[sha] = data
		s.memBytes += int64(len(data))
		s.mu.Unlock()
		return sha, int64(len(data)), nil
	}
	s.mu.Unlock()
	dir := filepath.Join(s.dir, "tmp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	return s.save(bytes.NewReader(data), dir)
}

// OpenMem 返回内存中转内容。
func (s *Store) OpenMem(sha string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.mem[sha]
	return data, ok
}

func (s *Store) save(r io.Reader, dir string) (sha string, size int64, err error) {
	tmp, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			os.Remove(tmpName)
		}
	}()
	h := sha256.New()
	size, err = io.Copy(io.MultiWriter(tmp, h), r)
	if err != nil {
		tmp.Close()
		return "", 0, err
	}
	if err = tmp.Close(); err != nil {
		return "", 0, err
	}
	sha = hex.EncodeToString(h.Sum(nil))
	if err = os.Rename(tmpName, filepath.Join(dir, sha)); err != nil {
		return "", 0, err
	}
	return sha, size, nil
}

// Remove 删除制品文件（正式目录与 tmp 临时目录都清）。
func (s *Store) Remove(sha string) {
	s.mu.Lock()
	if data, ok := s.mem[sha]; ok {
		s.memBytes -= int64(len(data))
		delete(s.mem, sha)
	}
	s.mu.Unlock()
	_ = os.Remove(s.Path(sha))
	_ = os.Remove(filepath.Join(s.dir, "tmp", sha))
}

func (s *Store) Path(sha string) string {
	return filepath.Join(s.dir, sha)
}

func (s *Store) Open(sha string) (*os.File, error) {
	f, err := os.Open(s.Path(sha))
	if err == nil {
		return f, nil
	}
	return os.Open(filepath.Join(s.dir, "tmp", sha))
}

func (s *Store) Exists(sha string) bool {
	if _, err := os.Stat(s.Path(sha)); err == nil {
		return true
	}
	_, err := os.Stat(filepath.Join(s.dir, "tmp", sha))
	return err == nil
}
