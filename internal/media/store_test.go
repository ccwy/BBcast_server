package media

import (
	"bytes"
	"strings"
	"testing"
)

func TestStoreSaveListGetDelete(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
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
	if !strings.HasSuffix(full, it.ID+"."+it.Ext) {
		t.Fatalf("path = %s", full)
	}
	if !s.Delete(it.ID) {
		t.Fatal("delete failed")
	}
	if s.Delete(it.ID) {
		t.Fatal("second delete should fail")
	}
	if len(s.List("")) != 0 {
		t.Fatal("index not cleaned")
	}
}

func TestStoreRejectsTooLargeAndBadKind(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save("x", "photo", "camera", "jpg", bytes.NewReader(make([]byte, 32)), 8); err != ErrTooLarge {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
	if _, err := s.Save("x", "audio", "camera", "mp3", strings.NewReader("x"), 8); err == nil {
		t.Fatal("bad kind should fail")
	}
	if _, err := s.Save("x", "photo", "camera", "../x", strings.NewReader("x"), 8); err == nil {
		t.Fatal("bad ext should fail")
	}
}
