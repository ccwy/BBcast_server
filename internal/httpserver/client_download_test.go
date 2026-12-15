package httpserver

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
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
	"bbcast/server/internal/outproxy"
)

// withSynologyProxy 把群晖代理配置指向 host:port（测试用 proxy.conf）。
func withSynologyProxy(t *testing.T, hostPort string) {
	t.Helper()
	host, port := hostPort, ""
	if i := strings.LastIndex(hostPort, ":"); i >= 0 {
		host, port = hostPort[:i], hostPort[i+1:]
	}
	path := filepath.Join(t.TempDir(), "proxy.conf")
	content := "proxy_enabled=yes\nhttp_host=" + host + "\nhttp_port=" + port +
		"\nhttps_host=" + host + "\nhttps_port=" + port + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(outproxy.SetSynologyProxyConfPathForTest(path))
}

// makeTestAPK 生成结构合法的 ZIP（APK 形态），大小约 size 字节。
func makeTestAPK(t *testing.T, size int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: "classes.dex", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(bytes.Repeat([]byte{0x50, 0x4b, 0x03, 0x04}, size/4)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDownloadClientAPKDirect(t *testing.T) {
	payload := makeTestAPK(t, 8192)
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
	assets, err := resolveClientDownloadAssets(context.Background(), "https://gh-proxy.com/https://github.com/termux/termux-app/releases/latest", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(assets) == 0 || !strings.HasSuffix(assets[0].Name, ".apk") {
		t.Fatalf("unexpected assets %+v", assets)
	}
	if !strings.HasPrefix(assets[0].URL, "https://gh-proxy.com/https://github.com/") {
		t.Fatalf("target did not stay on mirror: %q", assets[0].URL)
	}
	t.Logf("resolved %s -> %s", assets[0].Name, assets[0].URL)
}

func TestDownloadClientAPKProgress(t *testing.T) {
	payload := makeTestAPK(t, 16384)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-progress.apk"`)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true} // httptest 回环源，测试放行 SSRF 校验
	var stages []string
	var last clientDownloadProgress
	name, size, err := s.downloadClientAPKProgress(context.Background(), srv.URL+"/download", func(pr clientDownloadProgress) {
		last = pr
		stages = append(stages, pr.Stage)
	}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if name != "BBcast-progress.apk" || size != int64(len(payload)) {
		t.Fatalf("name=%q size=%d", name, size)
	}
	if last.Read != int64(len(payload)) || last.Total != int64(len(payload)) || last.Stage != "verifying" {
		t.Fatalf("progress %+v", last)
	}
	if len(stages) == 0 || stages[0] != "resolving" {
		t.Fatalf("stages=%v, want resolving first", stages)
	}
}

// TestClientDownloadJobRunsInBackground 验证：下载任务在服务端后台 goroutine 中运行，
// 不依赖发起请求的连接存活——调用方拿到 job id 后即可“离开”，任务仍继续推进直到完成，
// 之后可随时用 id 通过 status 查询进度。这正是“下载中离开页面，下载继续、回来能看到进度”的服务端保证。
func TestClientDownloadJobRunsInBackground(t *testing.T) {
	payload := makeTestAPK(t, 32768)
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
	withSynologyProxy(t, strings.TrimPrefix(proxy.URL, "http://"))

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

// 服务端宣称支持 Range 却对 Range 请求返回 200（镜像常见）时，
// 分段失败应退回单流重下成功，而不是整单失败。
func TestDownloadRangedFallbackToSingleStream(t *testing.T) {
	payload := makeTestAPK(t, 5<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-v1.0.28-full.apk"`)
		_, _ = w.Write(payload) // 不处理 Range，恒 200 全量
	}))
	defer srv.Close()
	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	name, size, err := s.downloadClientAPK(context.Background(), srv.URL+"/app.apk")
	if err != nil {
		t.Fatal(err)
	}
	if name != "BBcast-v1.0.28-full.apk" || size != int64(len(payload)) {
		t.Fatalf("name=%q size=%d", name, size)
	}
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("saved payload mismatch: %v", err)
	}
}

// 截断的 ZIP（只有 PK 头）必须被完整性校验拦下，不落盘成坏包。
func TestDownloadRejectsTruncatedAPK(t *testing.T) {
	payload := makeTestAPK(t, 8192)
	truncated := payload[:len(payload)/2]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-bad.apk"`)
		_, _ = w.Write(truncated)
	}))
	defer srv.Close()
	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	if _, _, err := s.downloadClientAPK(context.Background(), srv.URL+"/app.apk"); err == nil {
		t.Fatal("截断 APK 应被拒绝")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("坏包不应落盘: %v", entries)
	}
}

// 走代理时不做本地 DNS 解析校验（fake-IP/DNS 污染环境不误杀），
// 但内网 IP 字面量仍拒绝。
func TestValidateDownloadURLViaProxySkipsLocalDNS(t *testing.T) {
	withSynologyProxy(t, "127.0.0.1:7890")
	// 该域名本地无法解析，走代理时不应因本地解析失败被拒。
	if err := validateDownloadURL(context.Background(), "https://downloads.example.invalid/app.apk", false); err != nil {
		t.Fatalf("走代理不应本地解析目标域名: %v", err)
	}
	if err := validateDownloadURL(context.Background(), "http://192.168.1.1/app.apk", false); err == nil {
		t.Fatal("内网 IP 字面量经代理仍应拒绝")
	}
	if err := validateDownloadURL(context.Background(), "http://localhost/app.apk", false); err == nil {
		t.Fatal("localhost 经代理仍应拒绝")
	}
}

// 默认升级包选择：同版本 full 优先于后下载的 wsonly，高版本优先。
func TestAPKLessPrefersFullAndHigherVersion(t *testing.T) {
	older := time.Now().Add(-time.Hour)
	newer := time.Now()
	if !apkLess("BBcast-v1.0.28-full.apk", older, "BBcast-v1.0.28-wsonly.apk", newer) {
		t.Fatal("同版本 full 应优先于 wsonly")
	}
	if !apkLess("BBcast-v1.0.28-wsonly.apk", older, "BBcast-v1.0.27-full.apk", newer) {
		t.Fatal("高版本应优先")
	}
	if !apkLess("custom.apk", newer, "BBcast-v1.0.28-full.apk", older) {
		t.Fatal("无版本号的新包应按修改时间优先")
	}
}

// TestChromeDownloadHeaders 文件下载请求头与真实 Chrome 导航一致，
// 且服务端回 gzip 时透明解压不影响落盘。
func TestChromeDownloadHeaders(t *testing.T) {
	payload := makeTestAPK(t, 8192)
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-chrome.apk"`)
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = gz.Write(payload)
		_ = gz.Close()
	}))
	defer srv.Close()
	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	name, _, err := s.downloadClientAPK(context.Background(), srv.URL+"/BBcast-chrome.apk")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || !bytes.Equal(saved, payload) {
		t.Fatalf("gzip 解压落盘不一致: %v", err)
	}
	want := map[string]string{
		"User-Agent":                chromeUserAgent,
		"Accept-Language":           "zh-CN,zh;q=0.9,en;q=0.8",
		"Accept-Encoding":           "gzip, deflate, br, zstd",
		"Upgrade-Insecure-Requests": "1",
		"Sec-Fetch-Dest":            "document",
		"Sec-Fetch-Mode":            "navigate",
		"Sec-Fetch-Site":            "cross-site",
		"Sec-Fetch-User":            "?1",
		"Sec-Ch-Ua":                 chromeSecChUA,
		"Sec-Ch-Ua-Mobile":          "?0",
		"Sec-Ch-Ua-Platform":        `"Windows"`,
		"Priority":                  "u=0, i",
	}
	for k, v := range want {
		if got.Get(k) != v {
			t.Errorf("请求头 %s=%q want %q", k, got.Get(k), v)
		}
	}
	if !strings.Contains(got.Get("Accept"), "text/html") || !strings.Contains(chromeUserAgent, "Chrome/159.0.0.0") {
		t.Errorf("Accept/UA 不像 Chrome: %q %q", got.Get("Accept"), chromeUserAgent)
	}
}

// TestDownloadBrFallback 服务端回 br（Go 解不了）时改 gzip/deflate 重发成功。
func TestDownloadBrFallback(t *testing.T) {
	payload := makeTestAPK(t, 8192)
	var encodings []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encodings = append(encodings, r.Header.Get("Accept-Encoding"))
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-br.apk"`)
		if strings.Contains(r.Header.Get("Accept-Encoding"), "br") {
			w.Header().Set("Content-Encoding", "br")
			_, _ = w.Write([]byte("not-really-brotli"))
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	name, _, err := s.downloadClientAPK(context.Background(), srv.URL+"/BBcast-br.apk")
	if err != nil {
		t.Fatal(err)
	}
	saved, _ := os.ReadFile(filepath.Join(dir, name))
	if !bytes.Equal(saved, payload) {
		t.Fatal("br 回退后落盘不一致")
	}
	if len(encodings) != 2 || encodings[1] != "gzip, deflate" {
		t.Fatalf("Accept-Encoding 序列=%v", encodings)
	}
}

// TestGitHubAPIHeadersDistinct API 请求保留 API 头，不模拟浏览器。
func TestGitHubAPIHeadersDistinct(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"assets":[{"name":"BBcast-v1.apk","browser_download_url":"https://example.com/BBcast-v1.apk","size":1}]}`))
	}))
	defer srv.Close()
	assets, err := githubReleaseAssetsFromAPI(context.Background(), srv.URL+"/repos/a/b/releases/latest", true)
	if err != nil || len(assets) != 1 {
		t.Fatalf("assets=%v err=%v", assets, err)
	}
	if got.Get("Accept") != "application/vnd.github+json" ||
		got.Get("X-Github-Api-Version") != "2022-11-28" ||
		got.Get("User-Agent") != "BBcast-server" ||
		got.Get("Sec-Fetch-Mode") != "" || got.Get("Sec-Ch-Ua") != "" {
		t.Fatalf("API 请求头不对: %v", got)
	}
}

// TestDownloadOverwriteSameName 同名直接覆盖；下载失败不破坏旧文件。
func TestDownloadOverwriteSameName(t *testing.T) {
	old := makeTestAPK(t, 4096)
	payload := makeTestAPK(t, 8192)
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-same.apk"`)
		if fail {
			_, _ = w.Write([]byte("not an apk, long enough to pass size check ................................................................................"))
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	dir := t.TempDir()
	final := filepath.Join(dir, "BBcast-same.apk")
	if err := os.WriteFile(final, old, 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	if _, _, err := s.downloadClientAPK(context.Background(), srv.URL+"/x.apk"); err != nil {
		t.Fatal(err)
	}
	saved, _ := os.ReadFile(final)
	if !bytes.Equal(saved, payload) {
		t.Fatal("同名文件未被新包覆盖")
	}
	fail = true
	if _, _, err := s.downloadClientAPK(context.Background(), srv.URL+"/x.apk"); err == nil {
		t.Fatal("坏包下载应失败")
	}
	saved, _ = os.ReadFile(final)
	if !bytes.Equal(saved, payload) {
		t.Fatal("下载失败破坏了已有同名文件")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".download-") {
			t.Fatalf("临时文件残留: %s", e.Name())
		}
	}
}

// TestDownloadProgressAggregatesAssets 两包顺序下载时进度按合计报：
// 第一个包下完/校验时不能是 100%（旧逻辑按单包报，卡在 100% 再下第二包）。
func TestDownloadProgressAggregatesAssets(t *testing.T) {
	payload := makeTestAPK(t, 16384)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "api.github.com"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"assets":[` +
				`{"name":"BBcast-full.apk","browser_download_url":"https://github.com/o/r/releases/download/v1/BBcast-full.apk","size":` + strconv.Itoa(len(payload)) + `},` +
				`{"name":"BBcast-wsonly.apk","browser_download_url":"https://github.com/o/r/releases/download/v1/BBcast-wsonly.apk","size":` + strconv.Itoa(len(payload)) + `}]}`))
		case strings.HasSuffix(r.URL.Path, ".apk"):
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	var events []clientDownloadProgress
	raw := srv.URL + "/https://github.com/o/r/releases/latest"
	name, size, err := s.downloadClientAPKProgress(context.Background(), raw, func(pr clientDownloadProgress) {
		events = append(events, pr)
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(2*len(payload)) || !strings.Contains(name, "BBcast-full.apk") {
		t.Fatalf("name=%q size=%d", name, size)
	}
	grand := int64(2 * len(payload))
	sawVerifyingFirst := false
	for _, e := range events {
		if e.Total != 0 && e.Total != grand {
			t.Fatalf("total not aggregated: %+v", e)
		}
		if e.Index == 1 && e.Read >= grand {
			t.Fatalf("first asset already at 100%%: %+v", e)
		}
		if e.Index == 1 && e.Stage == "verifying" {
			sawVerifyingFirst = true
			if e.Read != int64(len(payload)) {
				t.Fatalf("verifying first read=%d want %d", e.Read, len(payload))
			}
		}
	}
	if !sawVerifyingFirst {
		t.Fatalf("no verifying stage for first asset: %+v", events)
	}
	last := events[len(events)-1]
	if last.Stage != "verifying" || last.Read != grand || last.Index != 2 || last.Count != 2 {
		t.Fatalf("last event %+v", last)
	}
}
