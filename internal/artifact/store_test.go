package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	// 内存制品未落盘也算存在：网页「重新推送」按钮据此判定，
	// 只查磁盘会把内存里的包误判丢失、按钮被藏掉。
	if !s.Exists(sha) {
		t.Fatal("Exists 应认内存制品")
	}
	if s.Exists("0000000000000000000000000000000000000000000000000000000000000000") {
		t.Fatal("Exists 不应认不存在的 sha")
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

// 闲置内存制品落 tmp 释放内存，内容经 Open 回退仍可读（重试不断）。
func TestSpillIdleReleasesMemory(t *testing.T) {
	base := t.TempDir()
	s, err := New(filepath.Join(base, "artifacts"), filepath.Join(base, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte("a"), 1<<20)
	sha, _, err := s.SaveTemp(bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	// 精确切片：cap 不得大于 len（Buffer 翻倍容量不得常驻）
	s.mu.Lock()
	e := s.mem[sha]
	if e == nil || cap(e.data) != len(e.data) {
		s.mu.Unlock()
		t.Fatalf("内存条目 cap 应等于 len，实际 %+v", e)
	}
	e.lastUse = e.lastUse.Add(-memIdleTTL - time.Minute)
	s.mu.Unlock()

	if n := s.spillDue(time.Now()); n != 1 {
		t.Fatalf("spillDue 应落盘 1 个，实际 %d", n)
	}
	if _, ok := s.OpenMem(sha); ok {
		t.Fatal("落盘后内存条目应已释放")
	}
	s.mu.Lock()
	left := s.memBytes
	s.mu.Unlock()
	if left != 0 {
		t.Fatalf("memBytes 应归零，实际 %d", left)
	}
	f, err := s.Open(sha)
	if err != nil {
		t.Fatalf("落盘后 Open 应走 tmp 回退: %v", err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("落盘内容不一致 err=%v len=%d", err, len(got))
	}
	// 未闲置的条目不落盘
	sha2, _, err := s.SaveTemp(strings.NewReader("fresh"))
	if err != nil {
		t.Fatal(err)
	}
	if n := s.spillDue(time.Now()); n != 0 {
		t.Fatalf("新鲜条目不应落盘，实际 %d", n)
	}
	if _, ok := s.OpenMem(sha2); !ok {
		t.Fatal("新鲜条目应仍在内存")
	}
}

// 安装成功立即落盘 / 失败定时落盘 / Retain 保留 10 分钟超时落盘。
func TestSpillNowSpillAtRetain(t *testing.T) {
	base := t.TempDir()
	s, err := New(filepath.Join(base, "artifacts"), filepath.Join(base, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	sha, _, err := s.SaveTemp(strings.NewReader("pkg-success"))
	if err != nil {
		t.Fatal(err)
	}
	s.SpillNow(sha)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := s.OpenMem(sha); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("SpillNow 后内存条目应释放")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if f, err := s.Open(sha); err != nil {
		t.Fatalf("落盘后 Open 应走 tmp: %v", err)
	} else {
		f.Close()
	}

	sha2, _, err := s.SaveTemp(strings.NewReader("pkg-failed"))
	if err != nil {
		t.Fatal(err)
	}
	// 失败保留窗口未到：闲置再久也不落（spillAt 优先于闲置兜底）
	s.SpillAt(sha2, time.Now().Add(10*time.Minute))
	s.mu.Lock()
	s.mem[sha2].lastUse = time.Now().Add(-time.Hour)
	s.mu.Unlock()
	if n := s.spillDue(time.Now()); n != 0 {
		t.Fatalf("失败保留窗口内不应落盘，实际 %d", n)
	}
	// 窗口到期落盘
	if n := s.spillDue(time.Now().Add(11 * time.Minute)); n != 1 {
		t.Fatalf("失败窗口到期应落盘 1 个，实际 %d", n)
	}
	if _, ok := s.OpenMem(sha2); ok {
		t.Fatal("到期落盘后内存应释放")
	}

	// Retain（下发/重试）：覆盖原定时，保留 10 分钟，未点安装超时落盘；
	// 期间下载读取刷新 lastUse 不延长到期时刻。
	sha3, _, err := s.SaveTemp(strings.NewReader("pkg-retry"))
	if err != nil {
		t.Fatal(err)
	}
	s.SpillAt(sha3, time.Now().Add(time.Minute))
	retainAt := time.Now()
	s.Retain(sha3)
	if n := s.spillDue(retainAt.Add(2 * time.Minute)); n != 0 {
		t.Fatalf("Retain 后不应按原定时落盘，实际 %d", n)
	}
	if _, ok := s.OpenMem(sha3); !ok {
		t.Fatal("Retain 后条目应仍在内存")
	}
	s.mu.Lock()
	s.mem[sha3].lastUse = retainAt.Add(9 * time.Minute)
	s.mu.Unlock()
	if n := s.spillDue(retainAt.Add(11 * time.Minute)); n != 1 {
		t.Fatalf("Retain 10 分钟超时应落盘，实际 %d", n)
	}
	if _, ok := s.OpenMem(sha3); ok {
		t.Fatal("超时落盘后内存应释放")
	}
	if f, err := s.Open(sha3); err != nil {
		t.Fatalf("超时落盘后 Open 应走 tmp: %v", err)
	} else {
		f.Close()
	}
}

func TestAdoptLocalFileNoMemory(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "artifacts"), filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte("y"), 1<<20)
	src := filepath.Join(t.TempDir(), "BBcast-full.apk")
	if err := os.WriteFile(src, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sha, size, err := s.AdoptLocalFile(src)
	if err != nil || size != int64(len(content)) {
		t.Fatalf("AdoptLocalFile sha=%q size=%d err=%v", sha, size, err)
	}
	if _, ok := s.OpenMem(sha); ok {
		t.Fatal("升级包不应进内存表")
	}
	if !s.Exists(sha) {
		t.Fatal("Exists 应认 tmp 硬链接本体")
	}
	// 源文件被新下载 rename 替换不影响已链接的旧包；Remove 只删链接不伤源。
	repl := src + ".new"
	if err := os.WriteFile(repl, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(repl, src); err != nil {
		t.Fatal(err)
	}
	f, err := s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Equal(got, content) {
		t.Fatal("硬链接内容应保持旧包")
	}
	s.Remove(sha)
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("Remove 不应删源文件: %v", err)
	}
}

func TestSaveTempSizedHintMismatch(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "artifacts"), filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	// hint 小于实际：剩余字节不能被截断。
	sha, size, err := s.SaveTempSized(strings.NewReader("hello world"), 5)
	if err != nil || size != 11 {
		t.Fatalf("SaveTempSized sha=%q size=%d err=%v", sha, size, err)
	}
	data, ok := s.OpenMem(sha)
	if !ok || string(data) != "hello world" {
		t.Fatalf("OpenMem ok=%v data=%q", ok, data)
	}
}
