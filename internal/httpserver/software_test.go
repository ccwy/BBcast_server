package httpserver

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bbcast/server/internal/config"
)

func TestDownloadSoftwareToDirAndList(t *testing.T) {
	payload := makeTestAPK(t, 5<<20) // >4MB 走 Range 分段（2 线程）
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="soft.apk"`)
		http.ServeContent(w, r, "soft.apk", time.Now(), bytes.NewReader(payload))
	}))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "software")
	s := &Server{Cfg: &config.Config{SoftwareDir: dir}, downloadAllowPrivate: true}
	job, _, _ := softwareJobs.create(srv.URL + "/soft.apk")
	if job == nil {
		t.Fatal("create job")
	}
	name, err := s.downloadSoftware(context.Background(), job.ID, srv.URL+"/soft.apk")
	if err != nil {
		t.Fatal(err)
	}
	if name != "soft.apk" {
		t.Fatalf("name=%q", name)
	}
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("saved mismatch %v", err)
	}
	files := s.listSoftwareFiles()
	if len(files) != 1 || files[0]["name"] != "soft.apk" {
		t.Fatalf("files=%v", files)
	}
	// 外部删文件后列表直接同步
	os.Remove(filepath.Join(dir, name))
	if files := s.listSoftwareFiles(); len(files) != 0 {
		t.Fatalf("after external delete files=%v", files)
	}
	softwareJobs.cancel(job.ID)
}

func TestSoftwareCancelAll(t *testing.T) {
	j1, _, _ := softwareJobs.create("https://example.com/a.apk")
	j2, _, _ := softwareJobs.create("https://example.com/b.apk")
	if j1 == nil || j2 == nil {
		t.Fatal("create")
	}
	if n := softwareJobs.cancel(""); n < 2 {
		t.Fatalf("cancel all n=%d", n)
	}
	for _, j := range softwareJobs.list() {
		if (j["id"] == j1.ID || j["id"] == j2.ID) && j["status"] != "canceled" {
			t.Fatalf("job not canceled %v", j)
		}
	}
}
