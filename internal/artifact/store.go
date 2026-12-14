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

	// mem 中转文件内存存储：服务端只是中转不是存储，上传/下载中转优先内存。
	// 内存总量限额 512MB 只是内存分界（不是文件大小上限），超限走 tmp 流式兜底。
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

// SaveTemp 中转文件存内存（服务端只是中转），用完由调用方 Remove 清理。
// 流式读取：先在内存阈值内累积，超过后转临时文件继续流式写并算摘要，
// 总大小不限、内存有界；最终能放进内存限额的才留内存，其余留 tmp。
func (s *Store) SaveTemp(r io.Reader) (sha string, size int64, err error) {
	const memThreshold = 64 << 20
	var buf bytes.Buffer
	h := sha256.New()
	var tmp *os.File
	var tmpName string
	cleanup := func() {
		if tmp != nil {
			tmp.Close()
		}
		if tmpName != "" {
			os.Remove(tmpName)
		}
	}
	chunk := make([]byte, 256<<10)
	for {
		n, rerr := r.Read(chunk)
		if n > 0 {
			h.Write(chunk[:n])
			size += int64(n)
			if tmp == nil && size > memThreshold {
				dir := filepath.Join(s.dir, "tmp")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return "", 0, err
				}
				tmp, err = os.CreateTemp(dir, "upload-*")
				if err != nil {
					return "", 0, err
				}
				tmpName = tmp.Name()
				if _, err := tmp.Write(buf.Bytes()); err != nil {
					cleanup()
					return "", 0, err
				}
				buf.Reset()
			}
			if tmp != nil {
				if _, err := tmp.Write(chunk[:n]); err != nil {
					cleanup()
					return "", 0, err
				}
			} else {
				buf.Write(chunk[:n])
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			cleanup()
			return "", 0, rerr
		}
	}
	sha = hex.EncodeToString(h.Sum(nil))
	if tmp == nil {
		data := buf.Bytes()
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
			return sha, size, nil
		}
		s.mu.Unlock()
		dir := filepath.Join(s.dir, "tmp")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", 0, err
		}
		return s.save(bytes.NewReader(data), dir)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", 0, err
	}
	tmp = nil
	dest := filepath.Join(s.dir, "tmp", sha)
	if err := os.Rename(tmpName, dest); err != nil {
		os.Remove(tmpName)
		return "", 0, err
	}
	return sha, size, nil
}

// AdoptTempFile 接管已流式写好的临时文件作为中转制品：直接改名到 tmp/<sha>，
// 不整文件读进内存。sha/size 由调用方在写入时同步计算。
func (s *Store) AdoptTempFile(path, sha string, size int64) (string, int64, error) {
	dir := filepath.Join(s.dir, "tmp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	dest := filepath.Join(dir, sha)
	if filepath.Clean(path) != filepath.Clean(dest) {
		if err := os.Rename(path, dest); err != nil {
			// 跨文件系统改名失败时流式复制兜底，仍不整文件进内存。
			src, e := os.Open(path)
			if e != nil {
				return "", 0, err
			}
			_, _, e = s.save(src, dir)
			src.Close()
			if e != nil {
				return "", 0, e
			}
			os.Remove(path)
		}
	}
	return sha, size, nil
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
