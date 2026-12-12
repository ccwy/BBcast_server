package media

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	m, err := New(dir, st.DB())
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
	_, gfull, ok := s.Get(gal.ID)
	if !ok || !strings.Contains(gfull, "tmp"+string(filepath.Separator)) {
		t.Fatalf("gallery tmp path = %s ok=%v", gfull, ok)
	}
	s.CleanupGalleryTemp(-time.Hour) // cutoff in future: everything expired
	if _, _, ok := s.Get(gal.ID); ok {
		t.Fatal("gallery temp not cleaned")
	}
	if _, err := os.Stat(gfull); !os.IsNotExist(err) {
		t.Fatal("gallery temp file still exists")
	}
	if _, _, ok := s.Get(cam.ID); !ok {
		t.Fatal("camera item wrongly cleaned")
	}
}
