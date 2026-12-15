package media

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bbcast/server/internal/store"
)

// newTestStore 用临时目录里的真库建表，媒体索引与线上一致地落在 SQLite。
func newTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	m, err := New(filepath.Join(dir, "media"), filepath.Join(dir, "tmp"), st.DB())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestStoreSaveListGetDelete(t *testing.T) {
	s := newTestStore(t)
	it, err := s.Save("a.jpg", "photo", "camera", "jpg", strings.NewReader("hello"), 1<<20)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if it.ID == "" || it.Size != 5 || it.Kind != "photo" {
		t.Fatalf("unexpected item: %+v", it)
	}
	list := s.List("camera")
	if len(list) != 1 || list[0].ID != it.ID {
		t.Fatalf("list = %+v", list)
	}
	if got := s.List("gallery"); len(got) != 0 {
		t.Fatalf("source filter failed: %+v", got)
	}
	_, full, ok := s.Get(it.ID)
	if !ok {
		t.Fatal("get failed")
	}
	if !strings.HasSuffix(full, "."+it.Ext) {
		t.Fatalf("path = %s", full)
	}
	if !s.Delete(it.ID) {
		t.Fatal("delete failed")
	}
	if s.Delete(it.ID) {
		t.Fatal("second delete should fail")
	}
	if len(s.List("")) != 0 {
		t.Fatal("索引未清理")
	}
}

func TestStoreRejectsTooLargeAndBadKind(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Save("x", "photo", "camera", "jpg", bytes.NewReader(make([]byte, 32)), 8); err != ErrTooLarge {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
	if _, err := s.Save("x", "script", "camera", "mp3", strings.NewReader("x"), 8); err == nil {
		t.Fatal("bad kind should fail")
	}
	if _, err := s.Save("x", "photo", "camera", "../x", strings.NewReader("x"), 8); err == nil {
		t.Fatal("bad ext should fail")
	}
}

func TestAudioStoredInRecordingsSubdir(t *testing.T) {
	s := newTestStore(t)
	it, err := s.Save("r", "audio", "recording-device", "wav", strings.NewReader("hello"), 1<<20)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	_, full, ok := s.Get(it.ID)
	if !ok {
		t.Fatal("get failed")
	}
	if !strings.Contains(full, string(filepath.Separator)+"recordings"+string(filepath.Separator)) {
		t.Fatalf("audio path = %s, want recordings subdir", full)
	}
	if !s.Delete(it.ID) {
		t.Fatal("delete failed")
	}
}

func TestAudioUsesOriginalFileNameAndRenameMovesFile(t *testing.T) {
	s := newTestStore(t)
	it, err := s.Save("设备录音-20261211-120000.wav", "audio", "recording-device", "wav", strings.NewReader("hello"), 1<<20)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if it.Name != "设备录音-20261211-120000.wav" {
		t.Fatalf("name = %q", it.Name)
	}
	_, full, ok := s.Get(it.ID)
	if !ok {
		t.Fatal("get failed")
	}
	if got := filepath.Base(full); got != it.Name {
		t.Fatalf("disk name = %q, want %q", got, it.Name)
	}
	if !s.Rename(it.ID, "重命名后的录音.wav") {
		t.Fatal("rename failed")
	}
	// 直存录音重命名后 ID 随文件名变化，从列表取新 ID
	list := s.ListKind("audio")
	if len(list) != 1 || list[0].Name != "重命名后的录音.wav" {
		t.Fatalf("renamed list=%+v", list)
	}
	it2, full2, ok := s.Get(list[0].ID)
	if !ok || it2.Name != "重命名后的录音.wav" || filepath.Base(full2) != "重命名后的录音.wav" {
		t.Fatalf("renamed item=%+v path=%s", it2, full2)
	}
	if _, err := os.Stat(full); !os.IsNotExist(err) {
		t.Fatalf("old file still exists: %s", full)
	}
}

func TestAudioNameCollisionGetsSuffix(t *testing.T) {
	s := newTestStore(t)
	a, err := s.Save("同名录音.wav", "audio", "recording-server", "wav", strings.NewReader("a"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Save("同名录音.wav", "audio", "recording-server", "wav", strings.NewReader("b"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "同名录音.wav" || b.Name != "同名录音-2.wav" {
		t.Fatalf("names = %q, %q", a.Name, b.Name)
	}
}

func TestCameraSubdirAndGalleryTempCleanup(t *testing.T) {
	s := newTestStore(t)
	cam, err := s.Save("camera-1.jpg", "photo", "camera", "jpg", strings.NewReader("x"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	_, full, ok := s.Get(cam.ID)
	if !ok || !strings.Contains(full, filepath.Join("media", "camera")+string(filepath.Separator)) && !strings.Contains(full, "camera"+string(filepath.Separator)) {
		t.Fatalf("camera path = %s ok=%v", full, ok)
	}
	gal, err := s.Save("gallery-1.jpg", "photo", "gallery", "jpg", strings.NewReader("y"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	// 相册预览走内存，不落盘
	if _, data, ok := s.GetMem(gal.ID); !ok || string(data) != "y" {
		t.Fatalf("gallery mem preview ok=%v data=%q", ok, data)
	}
	if !s.Delete(gal.ID) {
		t.Fatal("gallery mem delete failed")
	}
	if _, _, ok := s.GetMem(gal.ID); ok {
		t.Fatal("gallery mem not deleted")
	}
	if _, _, ok := s.Get(cam.ID); !ok {
		t.Fatal("camera item wrongly cleaned")
	}
}

func TestMediaLazyCreateAndPreviewTmpUnified(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mediaDir := filepath.Join(dir, "media")
	tmpDir := filepath.Join(dir, "tmp")
	s, err := New(mediaDir, tmpDir, st.DB())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{mediaDir, tmpDir} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("New 不应预建 %s", d)
		}
	}
	// 预览超内存限额走统一 tmp/preview-*，不建 media/
	big := make([]byte, memPreviewCap+1)
	it, err := s.SaveSized("big.jpg", "photo", "gallery", "jpg", bytes.NewReader(big), int64(len(big)))
	if err != nil {
		t.Fatal(err)
	}
	_, full, ok := s.Get(it.ID)
	if !ok {
		t.Fatal("预览文件应可取")
	}
	if filepath.Dir(full) != tmpDir || !strings.HasPrefix(filepath.Base(full), "preview-") {
		t.Fatalf("预览溢出落点=%s, want %s/preview-*", full, tmpDir)
	}
	if _, err := os.Stat(mediaDir); !os.IsNotExist(err) {
		t.Fatal("预览溢出不应建 media/")
	}
	if !s.Delete(it.ID) {
		t.Fatal("删除预览应成功")
	}
	if _, err := os.Stat(full); !os.IsNotExist(err) {
		t.Fatal("删除后预览文件应不存在")
	}
	// 成品保存才懒建 media/camera
	if _, err := s.Save("a.jpg", "photo", "camera", "jpg", strings.NewReader("hi"), 1<<20); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(mediaDir, "camera")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("media/camera perm err=%v", err)
	}
}
