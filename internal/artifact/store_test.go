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
	s, err := New(t.TempDir())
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
	s, err := New(t.TempDir())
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
