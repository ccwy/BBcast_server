package httpserver

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true} // httptest 回环源，测试放行 SSRF 校验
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
	target, name, err := resolveClientDownload(context.Background(), "https://gh-proxy.com/https://github.com/termux/termux-app/releases/latest", false)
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
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true} // httptest 回环源，测试放行 SSRF 校验
	var lastRead, lastTotal int64
	name, size, err := s.downloadClientAPKProgress(context.Background(), srv.URL+"/download", func(read, total int64) {
		lastRead, lastTotal = read, total
	}, func(string) {})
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

// TestClientDownloadJobRunsInBackground 验证：下载任务在服务端后台 goroutine 中运行，
// 不依赖发起请求的连接存活——调用方拿到 job id 后即可“离开”，任务仍继续推进直到完成，
// 之后可随时用 id 通过 status 查询进度。这正是“下载中离开页面，下载继续、回来能看到进度”的服务端保证。
func TestClientDownloadJobRunsInBackground(t *testing.T) {
	payload := bytes.Repeat([]byte{0x50, 0x4b, 0x03, 0x04}, 8192)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-bg.apk"`)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true} // httptest 回环源，测试放行 SSRF 校验
	id, ok := s.startClientDownloadJob(srv.URL + "/download")                        // 立即返回 id，下载与调用方解耦
	if !ok || id == "" {
		t.Fatal("empty job id")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		j, ok := clientDownloadJobs.get(id)
		if !ok {
			t.Fatal("job not found")
		}
		switch j.Status {
		case "done":
			if j.Size != int64(len(payload)) {
				t.Fatalf("size=%d want %d", j.Size, len(payload))
			}
			got, err := os.ReadFile(filepath.Join(dir, j.Name))
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("saved file mismatch: %v", err)
			}
			return
		case "error":
			t.Fatalf("job error: %s", j.Error)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("download job did not finish in time")
}

func TestValidateDownloadURLBlocksPrivate(t *testing.T) {
	for _, raw := range []string{
		"http://127.0.0.1:23676/admin",
		"http://10.0.0.5/app.apk",
		"http://192.168.1.1/app.apk",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/app.apk",
		"http://[fe80::1]/app.apk",
		"http://100.64.0.1/app.apk",
		"https://user:pass@203.0.113.10/app.apk",
		"ftp://203.0.113.10/app.apk",
	} {
		if err := validateDownloadURL(context.Background(), raw, false); err == nil {
			t.Errorf("应拒绝 SSRF 地址 %s", raw)
		}
	}
	if err := validateDownloadURL(context.Background(), "https://203.0.113.10/app.apk", false); err == nil {
		// 203.0.113.0/24 是 TEST-NET-3 保留段，同样拒绝
		t.Error("保留段地址应拒绝")
	}
	if err := validateDownloadURL(context.Background(), "https://8.8.8.8/app.apk", false); err != nil {
		t.Errorf("公网地址不应拒绝: %v", err)
	}
}

// APK 下载经出站代理：代理在回环（局域网代理同理）也要能拨通，
// 且代理不能绕过 SSRF 目标校验。
func TestSafeDownloadClientViaProxy(t *testing.T) {
	hit := ""
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = r.URL.String() // http 目标经代理时是绝对 URI
		_, _ = w.Write([]byte("apk-bytes"))
	}))
	defer proxy.Close()
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("HTTP_PROXY", proxy.URL)

	// 目标域名不真实解析：请求被代理截获，证明走了代理且代理端点放行拨号。
	resp, err := safeDownloadClient(5*time.Second, true).Get("http://downloads.example.test/app.apk")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hit != "http://downloads.example.test/app.apk" {
		t.Fatalf("proxy hit=%q", hit)
	}

	// SSRF：目标是内网时，即使有代理也在发请求前拒绝，代理不被命中。
	hit = ""
	if _, err := safeDownloadClient(5*time.Second, false).Get("http://192.168.1.1/app.apk"); err == nil {
		t.Fatal("内网目标经代理应拒绝")
	}
	if hit != "" {
		t.Fatalf("内网目标不应到达代理: %q", hit)
	}
}
