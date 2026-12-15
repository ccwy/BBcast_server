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
	// dir 持久制品目录 <data>/artifacts：仅离线排队/跨重启补发的推送包落这里，懒创建。
	dir string
	// tmpDir 统一临时目录 <data>/tmp：在线推送/中转超内存阈值时落这里，懒创建。
	tmpDir string

	// mem 中转文件内存存储：服务端只是中转不是存储，上传/下载中转优先内存。
	// 内存总量限额 512MB 只是内存分界（不是文件大小上限），超限走 tmp 流式兜底。
	mu       sync.Mutex
	mem      map[string][]byte
	memBytes int64
}

const memRelayCap = 512 << 20

// New 只登记目录不预建：artifacts/tmp 都在首次真正写入时懒创建（0700）。
func New(dir, tmpDir string) (*Store, error) {
	return &Store{dir: dir, tmpDir: tmpDir}, nil
}

// ensureDir 懒创建目录并收紧 0700；已存在目录一并收紧（符号链接不 chmod 目标）。
func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
		_ = os.Chmod(dir, 0o700)
	}
	return nil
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
				dir := s.tmpDir
				if err := ensureDir(dir); err != nil {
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
		dir := s.tmpDir
		if err := ensureDir(dir); err != nil {
			return "", 0, err
		}
		return s.save(bytes.NewReader(data), dir)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", 0, err
	}
	tmp = nil
	dest := filepath.Join(s.tmpDir, sha)
	if err := os.Rename(tmpName, dest); err != nil {
		os.Remove(tmpName)
		return "", 0, err
	}
	return sha, size, nil
}

// AdoptTempFile 接管已流式写好的临时文件作为中转制品：直接改名到统一临时目录 <data>/tmp/<sha>，
// 不整文件读进内存。sha/size 由调用方在写入时同步计算。
func (s *Store) AdoptTempFile(path, sha string, size int64) (string, int64, error) {
	dir := s.tmpDir
	if err := ensureDir(dir); err != nil {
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
	if err := ensureDir(dir); err != nil {
		return "", 0, err
	}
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

// Remove 删除制品文件（持久目录与统一临时目录都清）。
func (s *Store) Remove(sha string) {
	s.mu.Lock()
	if data, ok := s.mem[sha]; ok {
		s.memBytes -= int64(len(data))
		delete(s.mem, sha)
	}
	s.mu.Unlock()
	_ = os.Remove(s.Path(sha))
	_ = os.Remove(filepath.Join(s.tmpDir, sha))
}

func (s *Store) Path(sha string) string {
	return filepath.Join(s.dir, sha)
}

func (s *Store) Open(sha string) (*os.File, error) {
	f, err := os.Open(s.Path(sha))
	if err == nil {
		return f, nil
	}
	return os.Open(filepath.Join(s.tmpDir, sha))
}

func (s *Store) Exists(sha string) bool {
	if _, err := os.Stat(s.Path(sha)); err == nil {
		return true
	}
	_, err := os.Stat(filepath.Join(s.tmpDir, sha))
	return err == nil
}

// LocalPath 返回制品在磁盘上的路径（持久目录优先，其次统一临时目录）；
// 内存制品或不存在时返回持久路径（调用方读不到即按无包名处理）。
func (s *Store) LocalPath(sha string) string {
	if _, err := os.Stat(s.Path(sha)); err == nil {
		return s.Path(sha)
	}
	return filepath.Join(s.tmpDir, sha)
}
