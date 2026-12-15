package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveTempSmallStaysInMemory(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "artifacts"), filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	sha, size, err := s.SaveTemp(strings.NewReader("hello"))
	if err != nil || size != 5 {
		t.Fatalf("SaveTemp sha=%q size=%d err=%v", sha, size, err)
	}
	data, ok := s.OpenMem(sha)
	if !ok || string(data) != "hello" {
		t.Fatalf("OpenMem ok=%v data=%q", ok, data)
	}
}

func TestAdoptTempFile(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "artifacts"), filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte("x"), 1<<20)
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	src := filepath.Join(t.TempDir(), "spool.part")
	if err := os.WriteFile(src, content, 0o600); err != nil {
		t.Fatal(err)
	}
	gotSHA, size, err := s.AdoptTempFile(src, sha, int64(len(content)))
	if err != nil || gotSHA != sha || size != int64(len(content)) {
		t.Fatalf("AdoptTempFile sha=%q size=%d err=%v", gotSHA, size, err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("接管后源临时文件应不存在, err=%v", err)
	}
	f, err := s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.Size() != int64(len(content)) {
		t.Fatalf("Open size err=%v fi=%v", err, fi)
	}
}

func TestLazyCreateAndPerm0700(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "artifacts")
	tmpDir := filepath.Join(base, "tmp")
	s, err := New(dir, tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, tmpDir} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("New 不应预建 %s", d)
		}
	}
	// 在线内存：不建任何目录
	if _, _, err := s.SaveTemp(strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, tmpDir} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("内存保存不应建 %s", d)
		}
	}
	// 持久保存：懒建 artifacts 且 0700，不建 tmp
	sha, _, err := s.Save(strings.NewReader("persist"))
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("artifacts perm=%v err=%v", fi.Mode().Perm(), err)
	}
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatal("持久保存不应建 tmp")
	}
	if !s.Exists(sha) {
		t.Fatal("持久制品应存在")
	}
	// 大中转走统一 tmp（>64MB 阈值用 AdoptTempFile 验证落点即可）
	src := filepath.Join(base, "spool.part")
	content := []byte("adopt")
	if err := os.WriteFile(src, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	asha := hex.EncodeToString(sum[:])
	if _, _, err := s.AdoptTempFile(src, asha, int64(len(content))); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, asha)); err != nil {
		t.Fatalf("AdoptTempFile 应落统一 tmp: %v", err)
	}
	if fi, err := os.Stat(tmpDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("tmp perm=%v err=%v", fi.Mode().Perm(), err)
	}
}
