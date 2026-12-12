package artifact

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
)

type Store struct {
	dir string
}

func New(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

func (s *Store) Save(r io.Reader) (sha string, size int64, err error) {
	return s.save(r, s.dir)
}

// SaveTemp 把中转文件存入 artifacts/tmp/ 临时目录，用完由调用方 Remove 清理。
func (s *Store) SaveTemp(r io.Reader) (sha string, size int64, err error) {
	dir := filepath.Join(s.dir, "tmp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	return s.save(r, dir)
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
