package httpserver

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bbcast/server/internal/config"
)

func TestDownloadClientAPKDirect(t *testing.T) {
	payload := bytes.Repeat([]byte{0x50, 0x4b, 0x03, 0x04}, 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-1.4.9.apk"`)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}}
	name, size, err := s.downloadClientAPK(context.Background(), srv.URL+"/download")
	if err != nil {
		t.Fatal(err)
	}
	if name != "BBcast-1.4.9.apk" || size != int64(len(payload)) {
		t.Fatalf("name=%q size=%d", name, size)
	}
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("saved payload mismatch: %v", err)
	}
}

func TestSafeAPKName(t *testing.T) {
	cases := map[string]string{
		"BBcast 1.4.9.apk": "BBcast-1.4.9.apk",
		"../../evil":       "evil.apk",
		"":                 "",
	}
	for in, want := range cases {
		if got := safeAPKName(in); want != "" && got != want {
			t.Errorf("safeAPKName(%q)=%q want %q", in, got, want)
		}
	}
}

func TestResolveClientDownloadMirrorLatest(t *testing.T) {
	if os.Getenv("BB_TEST_NETWORK") == "" {
		t.Skip("set BB_TEST_NETWORK=1 to run network test")
	}
	target, name, err := resolveClientDownload(context.Background(), "https://gh-proxy.com/https://github.com/termux/termux-app/releases/latest")
	if err != nil {
		t.Fatal(err)
	}
	if name == "" || len(name) < 4 || name[len(name)-4:] != ".apk" {
		t.Fatalf("unexpected asset name %q", name)
	}
	if !strings.HasPrefix(target, "https://gh-proxy.com/https://github.com/") {
		t.Fatalf("target did not stay on mirror: %q", target)
	}
	t.Logf("resolved %s -> %s", name, target)
}

func TestDownloadClientAPKProgress(t *testing.T) {
	payload := bytes.Repeat([]byte{0x50, 0x4b, 0x03, 0x04}, 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "16384")
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-progress.apk"`)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}}
	var lastRead, lastTotal int64
	name, size, err := s.downloadClientAPKProgress(context.Background(), srv.URL+"/download", func(read, total int64) {
		lastRead, lastTotal = read, total
	})
	if err != nil {
		t.Fatal(err)
	}
	if name != "BBcast-progress.apk" || size != int64(len(payload)) {
		t.Fatalf("name=%q size=%d", name, size)
	}
	if lastRead != int64(len(payload)) || lastTotal != int64(len(payload)) {
		t.Fatalf("progress read=%d total=%d", lastRead, lastTotal)
	}
}
