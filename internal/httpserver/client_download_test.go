package httpserver

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"bbcast/server/internal/auth"
	"bbcast/server/internal/config"
)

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

// makeTestAPKVariant 生成同大小、内容不同的合法 ZIP，模拟远程文件
// 同大小更换（只看总大小/Content-Range 发现不了的拼包场景）。
func makeTestAPKVariant(t *testing.T, size int, fill byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: "classes.dex", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(bytes.Repeat([]byte{fill}, size)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// serveTestRange 按 Range 头回 206 分段；无 Range 返回 false。
func serveTestRange(w http.ResponseWriter, r *http.Request, payload []byte) bool {
	rng := r.Header.Get("Range")
	if rng == "" {
		return false
	}
	var start, end int64
	if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
		http.Error(w, "bad range", http.StatusBadRequest)
		return true
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(payload[start : end+1])
	return true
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
	sess := &auth.Session{Token: "token-a", TenantID: "t1", UserID: "u1"}
	id, ok := s.startClientDownloadJob(srv.URL+"/download", sess) // 立即返回 id，下载与调用方解耦
	if !ok || id == "" {
		t.Fatal("empty job id")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		j, ok := clientDownloadJobs.getFor(id, clientDownloadOwner(sess))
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

// APK 下载直连不走代理：即使环境里设了 HTTP_PROXY 也不经它，
// 且内网目标仍在发请求前拒绝。
func TestSafeDownloadClientDirectNoProxy(t *testing.T) {
	hit := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		_, _ = w.Write([]byte("via-proxy"))
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)

	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("direct"))
	}))
	defer direct.Close()
	resp, err := safeDownloadClient(5*time.Second, true).Get(direct.URL + "/app.apk")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hit {
		t.Fatal("下载不应经环境代理")
	}
	if _, err := safeDownloadClient(5*time.Second, false).Get("http://192.168.1.1/app.apk"); err == nil {
		t.Fatal("内网目标应拒绝")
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

// 分段期间远程文件同大小更换：首响应 ETag=v1，分段带 If-Range，
// 服务端发现不匹配回 200 新版本。分段结果必须作废、单流整包重下
// 新版本，落盘不能是 v1/v2 拼接的混合包。
func TestDownloadRangedVersionChangedIfRange(t *testing.T) {
	v1 := makeTestAPKVariant(t, 5<<20, 'A')
	v2 := makeTestAPKVariant(t, 5<<20, 'B')
	if len(v1) != len(v2) {
		t.Fatalf("variant sizes differ: %d vs %d", len(v1), len(v2))
	}
	var mu sync.Mutex
	fullReqs := 0
	var ifRanges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-ver.apk"`)
		if r.Header.Get("Range") == "" {
			mu.Lock()
			fullReqs++
			n := fullReqs
			mu.Unlock()
			if n == 1 {
				w.Header().Set("ETag", `"v1"`)
				w.Header().Set("Content-Length", strconv.Itoa(len(v1)))
				_, _ = w.Write(v1)
			} else {
				w.Header().Set("ETag", `"v2"`)
				w.Header().Set("Content-Length", strconv.Itoa(len(v2)))
				_, _ = w.Write(v2)
			}
			return
		}
		mu.Lock()
		ifRanges = append(ifRanges, r.Header.Get("If-Range"))
		mu.Unlock()
		var start, end int64
		_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
		if start == 0 {
			w.Header().Set("ETag", `"v1"`)
			serveTestRange(w, r, v1)
			return
		}
		// 文件已换成 v2：If-Range "v1" 不匹配，按 RFC 回 200 全量新版本。
		w.Header().Set("ETag", `"v2"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(v2)))
		_, _ = w.Write(v2)
	}))
	defer srv.Close()
	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	name, _, err := s.downloadClientAPK(context.Background(), srv.URL+"/app.apk")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || !bytes.Equal(got, v2) {
		t.Fatalf("落盘应为整包新版本 v2，实际混合/旧版: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if fullReqs != 2 {
		t.Fatalf("fullReqs=%d want 2（首响应+单流整包重下）", fullReqs)
	}
	if len(ifRanges) == 0 {
		t.Fatal("分段请求未带 If-Range")
	}
	for _, v := range ifRanges {
		if v != `"v1"` {
			t.Fatalf("If-Range=%q want %q", v, `"v1"`)
		}
	}
}

// 首响应无校验头时，以分段响应校验头为基线逐段核对：各段 ETag
// 不一致（同大小更换/节点版本不一致）即作废分段，单流整包重下。
func TestDownloadRangedNoInitialValidatorInconsistentSegments(t *testing.T) {
	v1 := makeTestAPKVariant(t, 5<<20, 'A')
	v2 := makeTestAPKVariant(t, 5<<20, 'B')
	var mu sync.Mutex
	fullReqs := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-ver2.apk"`)
		if r.Header.Get("Range") == "" {
			mu.Lock()
			fullReqs++
			n := fullReqs
			mu.Unlock()
			if n == 1 {
				// 首响应不带 ETag/Last-Modified。
				w.Header().Set("Content-Length", strconv.Itoa(len(v1)))
				_, _ = w.Write(v1)
			} else {
				w.Header().Set("ETag", `"v2"`)
				w.Header().Set("Content-Length", strconv.Itoa(len(v2)))
				_, _ = w.Write(v2)
			}
			return
		}
		var start, end int64
		_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
		if start == 0 {
			w.Header().Set("ETag", `"v1"`)
			serveTestRange(w, r, v1)
		} else {
			w.Header().Set("ETag", `"v2"`)
			serveTestRange(w, r, v2)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	name, _, err := s.downloadClientAPK(context.Background(), srv.URL+"/app.apk")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || !bytes.Equal(got, v2) {
		t.Fatalf("落盘应为整包新版本 v2，实际混合/旧版: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if fullReqs != 2 {
		t.Fatalf("fullReqs=%d want 2（首响应+单流整包重下）", fullReqs)
	}
}

// 弱 ETag 不能用于 If-Range：有 Last-Modified 时改用日期做
// If-Range，弱 ETag 仍逐段核对一致，分段正常完成不回退单流。
func TestDownloadRangedWeakETagUsesLastModifiedIfRange(t *testing.T) {
	payload := makeTestAPKVariant(t, 5<<20, 'C')
	const lastModified = "Wed, 21 Oct 2015 07:28:00 GMT"
	var mu sync.Mutex
	fullReqs := 0
	var ifRanges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `W/"v1"`)
		w.Header().Set("Last-Modified", lastModified)
		w.Header().Set("Content-Disposition", `attachment; filename="BBcast-weak.apk"`)
		if r.Header.Get("Range") == "" {
			mu.Lock()
			fullReqs++
			mu.Unlock()
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
			return
		}
		mu.Lock()
		ifRanges = append(ifRanges, r.Header.Get("If-Range"))
		mu.Unlock()
		serveTestRange(w, r, payload)
	}))
	defer srv.Close()
	dir := t.TempDir()
	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	name, _, err := s.downloadClientAPK(context.Background(), srv.URL+"/app.apk")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("saved payload mismatch: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if fullReqs != 1 {
		t.Fatalf("fullReqs=%d want 1（分段成功不回退单流）", fullReqs)
	}
	if len(ifRanges) == 0 {
		t.Fatal("分段请求未带 If-Range")
	}
	for _, v := range ifRanges {
		if v != lastModified {
			t.Fatalf("If-Range=%q want Last-Modified %q", v, lastModified)
		}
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
		"User-Agent":                "Mozilla/5.0 (Linux; Android 16; Pixel 10) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Mobile Safari/537.36",
		"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,image/jxl,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7",
		"Accept-Language":           "zh-CN,zh;q=0.9",
		"Accept-Encoding":           "gzip, deflate, br, zstd",
		"Cache-Control":             "no-cache",
		"Dnt":                       "1",
		"Pragma":                    "no-cache",
		"Upgrade-Insecure-Requests": "1",
		"Sec-Fetch-Dest":            "document",
		"Sec-Fetch-Mode":            "navigate",
		"Sec-Fetch-Site":            "same-origin",
		"Sec-Fetch-User":            "?1",
		"Sec-Ch-Ua":                 `"Google Chrome";v="159", "Not(A)Brand";v="8", "Chromium";v="159"`,
		"Sec-Ch-Ua-Mobile":          "?1",
		"Sec-Ch-Ua-Platform":        `"Android"`,
		"Priority":                  "u=0, i",
		"Cookie":                    "",
	}
	for k, v := range want {
		if got.Get(k) != v {
			t.Errorf("请求头 %s=%q want %q", k, got.Get(k), v)
		}
	}
	if chromeUserAgent != want["User-Agent"] || chromeSecChUA != want["Sec-Ch-Ua"] {
		t.Errorf("Chrome 常量与截图不一致: %q %q", chromeUserAgent, chromeSecChUA)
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
	assets, err := githubReleaseAssetsFromAPI(context.Background(), srv.URL+"/repos/a/b/releases/latest", true, true)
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

// TestGitHubReleaseAssetsFromHTMLExpandedFragment GitHub 页面资产在
// expanded_assets 懒加载片段里，主页面无下载链接；解析须抓片段，
// 实际有几个 APK 就解析几个。镜像页面时片段走同一镜像前缀。
func TestGitHubReleaseAssetsFromHTMLExpandedFragment(t *testing.T) {
	var fragPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases/latest"):
			_, _ = w.Write([]byte(`<include-fragment src="/o/r/releases/expanded_assets/v1"></include-fragment>`))
		case strings.Contains(r.URL.Path, "/releases/expanded_assets/v1"):
			fragPaths = append(fragPaths, r.URL.Path)
			_, _ = w.Write([]byte(
				`<a href="/o/r/releases/download/v1/BBcast-v1-full.apk">full</a>` +
					`<a href='/o/r/releases/download/v1/BBcast-v1-wsonly.apk'>wsonly</a>` +
					`<a href="/o/r/releases/download/v1/server.tar.gz">tar</a>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	assets, err := githubReleaseAssetsFromHTML(context.Background(), srv.URL+"/o/r/releases/latest", "o", "r", true, true)
	if err != nil || len(assets) != 2 {
		t.Fatalf("assets=%v err=%v", assets, err)
	}
	if assets[0].Name != "BBcast-v1-full.apk" || assets[1].Name != "BBcast-v1-wsonly.apk" {
		t.Fatalf("assets=%v", assets)
	}

	// 镜像形态：page 里嵌 github.com 地址，片段请求应保留镜像前缀路径。
	assets, err = githubReleaseAssetsFromHTML(context.Background(),
		srv.URL+"/https://github.com/o/r/releases/latest", "o", "r", true, true)
	if err != nil || len(assets) != 2 {
		t.Fatalf("mirror assets=%v err=%v", assets, err)
	}
	last := fragPaths[len(fragPaths)-1]
	if last != "/https://github.com/o/r/releases/expanded_assets/v1" {
		t.Fatalf("镜像片段路径=%q", last)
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

// TestDownloadProgressParallelAssets 两包同时下载：先完成的包先校验
// 保存，不等另一个；进度含各文件独立快照，聚合分母为两包合计。
func TestDownloadProgressParallelAssets(t *testing.T) {
	payload := makeTestAPK(t, 16384)
	dir := t.TempDir()
	releaseFull := make(chan struct{})
	fullStarted := make(chan struct{}, 1)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "api.github.com"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"assets":[` +
				`{"name":"BBcast-full.apk","browser_download_url":"https://github.com/o/r/releases/download/v1/BBcast-full.apk","size":` + strconv.Itoa(len(payload)) + `},` +
				`{"name":"BBcast-wsonly.apk","browser_download_url":"https://github.com/o/r/releases/download/v1/BBcast-wsonly.apk","size":` + strconv.Itoa(len(payload)) + `}]}`))
		case strings.HasSuffix(r.URL.Path, "BBcast-full.apk"):
			select {
			case fullStarted <- struct{}{}:
			default:
			}
			<-releaseFull // full 包故意拖住，验证 wsonly 先完成先保存
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		case strings.HasSuffix(r.URL.Path, "BBcast-wsonly.apk"):
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	var mu sync.Mutex
	var events []clientDownloadProgress
	type outcome struct {
		name string
		size int64
		err  error
	}
	doneCh := make(chan outcome, 1)
	go func() {
		name, size, err := s.downloadClientAPKProgress(context.Background(),
			srv.URL+"/https://github.com/o/r/releases/latest",
			func(pr clientDownloadProgress) {
				mu.Lock()
				events = append(events, pr)
				mu.Unlock()
			}, nil)
		doneCh <- outcome{name, size, err}
	}()

	// full 已开始下载（并行而非排队），且 wsonly 在 full 完成前已落盘。
	select {
	case <-fullStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("full download did not start")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if got, err := os.ReadFile(filepath.Join(dir, "BBcast-wsonly.apk")); err == nil && bytes.Equal(got, payload) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("wsonly was not saved while full still downloading")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(dir, "BBcast-full.apk")); !os.IsNotExist(err) {
		t.Fatalf("full saved before its download finished: %v", err)
	}
	close(releaseFull)

	var out outcome
	select {
	case out = <-doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("download did not finish")
	}
	if out.err != nil {
		t.Fatal(out.err)
	}
	if out.size != int64(2*len(payload)) || !strings.Contains(out.name, "BBcast-full.apk") || !strings.Contains(out.name, "BBcast-wsonly.apk") {
		t.Fatalf("name=%q size=%d", out.name, out.size)
	}
	for _, file := range []string{"BBcast-full.apk", "BBcast-wsonly.apk"} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("saved %s mismatch: %v", file, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	sawWsonlyDoneFirst := false
	for _, e := range events {
		if e.Count != 2 || len(e.Files) != 2 {
			continue
		}
		if e.Total != int64(2*len(payload)) {
			t.Fatalf("aggregate total is not sum of assets: %+v", e)
		}
		if e.Files[0].Name != "BBcast-full.apk" || e.Files[1].Name != "BBcast-wsonly.apk" {
			t.Fatalf("file order/name mismatch: %+v", e.Files)
		}
		if e.Files[1].Stage == "done" && e.Files[0].Stage != "done" {
			sawWsonlyDoneFirst = true
			if e.Index != 1 {
				t.Fatalf("saved count index=%d want 1: %+v", e.Index, e)
			}
		}
	}
	if !sawWsonlyDoneFirst {
		t.Fatalf("no snapshot with wsonly done before full: %+v", events)
	}
	last := events[len(events)-1]
	if last.Index != 2 || last.Count != 2 || last.Read != int64(2*len(payload)) ||
		last.Files[0].Stage != "done" || last.Files[1].Stage != "done" {
		t.Fatalf("last event %+v", last)
	}
}

// TestDownloadParallelPartialFailure 一包失败不回滚另一包已保存文件，
// 错误明示已成功下载的包。
func TestDownloadParallelPartialFailure(t *testing.T) {
	payload := makeTestAPK(t, 16384)
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "api.github.com"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"assets":[` +
				`{"name":"BBcast-full.apk","browser_download_url":"https://github.com/o/r/releases/download/v1/BBcast-full.apk","size":` + strconv.Itoa(len(payload)) + `},` +
				`{"name":"BBcast-wsonly.apk","browser_download_url":"https://github.com/o/r/releases/download/v1/BBcast-wsonly.apk","size":` + strconv.Itoa(len(payload)) + `}]}`))
		case strings.HasSuffix(r.URL.Path, "BBcast-wsonly.apk"):
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := &Server{Cfg: &config.Config{ClientAPKDir: dir}, downloadAllowPrivate: true}
	name, size, err := s.downloadClientAPKProgress(context.Background(),
		srv.URL+"/https://github.com/o/r/releases/latest", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "已成功下载 BBcast-wsonly.apk") {
		t.Fatalf("err=%v", err)
	}
	if name != "BBcast-wsonly.apk" || size != int64(len(payload)) {
		t.Fatalf("name=%q size=%d", name, size)
	}
	got, rerr := os.ReadFile(filepath.Join(dir, "BBcast-wsonly.apk"))
	if rerr != nil || !bytes.Equal(got, payload) {
		t.Fatalf("saved wsonly rolled back or corrupted: %v", rerr)
	}
	if _, serr := os.Stat(filepath.Join(dir, "BBcast-full.apk")); !os.IsNotExist(serr) {
		t.Fatalf("failed full should not be saved: %v", serr)
	}
}

// TestClientDownloadSpeedSamplingBaseline 回归：进度回调远密于 0.2 秒
// 采样间隔时，速度分子必须是整个采样间隔的增量。旧实现采样间隔内的
// 回调把显示 Read 推到最新，下次采样只剩最后几毫秒增量除以 0.2 秒，
// 已下载量跑得快而速度显示很慢。
func TestClientDownloadSpeedSamplingBaseline(t *testing.T) {
	store := &clientDownloadJobStore{jobs: make(map[string]*clientDownloadJob)}
	job := store.create("t1", "hash-a")
	if job == nil {
		t.Fatal("create job")
	}
	// 基线在 1 秒前、已下 0；首个回调下到 1MB，速度应约 1MB/s。
	store.mu.Lock()
	job.speedRead, job.speedAt = 0, time.Now().Add(-time.Second)
	store.mu.Unlock()
	store.progress(job.ID, clientDownloadProgress{Stage: "downloading", Read: 1_000_000, Total: 10_000_000})
	got, ok := store.getFor(job.ID, "t1")
	if !ok || got.Speed < 900_000 || got.Speed > 1_100_000 {
		t.Fatalf("first sample speed=%d ok=%v, want ~1e6", got.Speed, ok)
	}
	// 采样间隔内密集回调：显示 Read 立即更新，基线不动、速度不塌。
	for read := int64(1_100_000); read <= 1_900_000; read += 100_000 {
		store.progress(job.ID, clientDownloadProgress{Stage: "downloading", Read: read, Total: 10_000_000})
	}
	got, _ = store.getFor(job.ID, "t1")
	if got.Read != 1_900_000 {
		t.Fatalf("display read=%d, want 1900000", got.Read)
	}
	if got.Speed < 900_000 {
		t.Fatalf("speed collapsed during dense callbacks: %d", got.Speed)
	}
	// 模拟又过 1 秒、再下 1MB：分子含间隔内全部增量，速度仍约 1MB/s，
	// 而不是最后一次回调的 100KB 除以整个间隔。
	store.mu.Lock()
	job.speedAt = time.Now().Add(-time.Second)
	store.mu.Unlock()
	store.progress(job.ID, clientDownloadProgress{Stage: "downloading", Read: 2_000_000, Total: 10_000_000})
	got, _ = store.getFor(job.ID, "t1")
	if got.Speed < 900_000 || got.Speed > 1_100_000 {
		t.Fatalf("second sample speed=%d, want ~1e6", got.Speed)
	}
	// 停滞衰减：无新回调时 get 现算，基线越旧速度越低，不冻结。
	store.mu.Lock()
	job.speedAt = time.Now().Add(-10 * time.Second)
	store.mu.Unlock()
	got, _ = store.getFor(job.ID, "t1")
	if got.Speed > 10_000 {
		t.Fatalf("stalled speed should decay, got %d", got.Speed)
	}
}

// 客户端下载是服务端下载：同租户异会话（同用户另一浏览器/不同用户）
// 可见进度 mine=false 且任一端可取消；跨租户不可见（list/status）、不可取消。
// 取消后状态落 canceled，迟到的 fail/done 不覆盖。
func TestClientDownloadTenantIsolation(t *testing.T) {
	cancelled := false
	now := time.Now()
	initiator := &auth.Session{Token: "token-a", TenantID: "t1", UserID: "u1"}
	clientDownloadJobs.mu.Lock()
	clientDownloadJobs.jobs["dl-t1"] = &clientDownloadJob{
		ID: "dl-t1", Owner: "t1", SessionHash: browserIdentityOf(initiator).sessionHash,
		Status: "downloading", Stage: "downloading",
		Read: 40, Total: 100, Name: "bbcast.apk", Started: now, Updated: now,
		Cancel: func() { cancelled = true },
	}
	clientDownloadJobs.jobs["dl-t2"] = &clientDownloadJob{
		ID: "dl-t2", Owner: "t2", Status: "downloading", Stage: "downloading",
		Name: "other.apk", Started: now, Updated: now,
	}
	clientDownloadJobs.mu.Unlock()
	t.Cleanup(func() {
		clientDownloadJobs.mu.Lock()
		delete(clientDownloadJobs.jobs, "dl-t1")
		delete(clientDownloadJobs.jobs, "dl-t2")
		clientDownloadJobs.mu.Unlock()
	})

	// 同用户另一浏览器（异会话）与同租户不同用户都只看进度。
	sameUserOtherBrowser := &auth.Session{Token: "token-b", TenantID: "t1", UserID: "u1"}
	sameTenantOtherUser := &auth.Session{Token: "token-c", TenantID: "t1", UserID: "u2"}
	otherTenant := &auth.Session{Token: "token-a", TenantID: "t2", UserID: "u1"}

	if active := clientDownloadJobs.listActiveFor(clientDownloadOwner(sameUserOtherBrowser)); len(active) != 1 || active[0].ID != "dl-t1" {
		t.Fatalf("同租户 listActiveFor 应只含本租户任务: %+v", active)
	}
	if _, ok := clientDownloadJobs.getFor("dl-t1", clientDownloadOwner(otherTenant)); ok {
		t.Fatal("跨租户不应查到任务")
	}
	if _, ok := clientDownloadJobs.getFor("dl-t1", clientDownloadOwner(sameTenantOtherUser)); !ok {
		t.Fatal("同租户不同用户应能查进度")
	}

	s := &Server{}
	status := func(sess *auth.Session) (int, map[string]any) {
		rec := httptest.NewRecorder()
		s.handleClientDownloadStatus(rec, httptest.NewRequest(http.MethodGet, "/api/client/download/status?id=dl-t1", nil), sess)
		var j map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &j)
		return rec.Code, j
	}
	if code, _ := status(otherTenant); code != http.StatusNotFound {
		t.Fatalf("跨租户 status 应 404，实际 %d", code)
	}
	if code, j := status(sameUserOtherBrowser); code != http.StatusOK || j["mine"] != false {
		t.Fatalf("同租户异会话 status 应 200 mine=false，实际 %d %v", code, j)
	}
	if code, j := status(initiator); code != http.StatusOK || j["mine"] != true {
		t.Fatalf("发起会话 status 应 200 mine=true，实际 %d %v", code, j)
	}
	// 会话哈希/明文不得下发。
	if _, j := status(initiator); strings.Contains(fmt.Sprint(j), browserIdentityOf(initiator).sessionHash) {
		t.Fatal("status 不得下发会话哈希")
	}

	cancel := func(sess *auth.Session) bool {
		rec := httptest.NewRecorder()
		s.handleClientDownloadCancel(rec, httptest.NewRequest(http.MethodPost, "/api/client/download/cancel?id=dl-t1", nil), sess)
		return strings.Contains(rec.Body.String(), `"ok":true`)
	}
	// 跨租户不能取消，任务继续。
	if cancel(otherTenant) || cancelled {
		t.Fatal("跨租户不应能取消")
	}
	if j, _ := clientDownloadJobs.getFor("dl-t1", "t1"); j.Status != "downloading" {
		t.Fatalf("跨租户取消失败后任务应继续下载，实际 %s", j.Status)
	}
	// 同用户另一浏览器（异会话）可取消：服务端下载任一端可取消。
	if !cancel(sameUserOtherBrowser) || !cancelled {
		t.Fatal("同租户异会话应能取消客户端下载")
	}
	if j, _ := clientDownloadJobs.getFor("dl-t1", "t1"); j.Status != "canceled" || j.Stage != "canceled" {
		t.Fatalf("取消后状态应为 canceled，实际 %+v", j)
	}
	// 迟到的 fail/done 不得把 canceled 覆盖回 error/done。
	clientDownloadJobs.fail("dl-t1", fmt.Errorf("context canceled"))
	clientDownloadJobs.done("dl-t1", "bbcast.apk", 100)
	if j, _ := clientDownloadJobs.getFor("dl-t1", "t1"); j.Status != "canceled" {
		t.Fatalf("迟到完成回调不应覆盖 canceled，实际 %s", j.Status)
	}
	// 同租户不同用户也可取消另一任务；发起会话当然可取消自己的。
	for id, sess := range map[string]*auth.Session{"dl-t1b": sameTenantOtherUser, "dl-t1c": initiator} {
		cancelled = false
		clientDownloadJobs.mu.Lock()
		clientDownloadJobs.jobs[id] = &clientDownloadJob{
			ID: id, Owner: "t1", SessionHash: browserIdentityOf(initiator).sessionHash,
			Status: "downloading", Stage: "downloading", Started: now, Updated: now,
			Cancel: func() { cancelled = true },
		}
		clientDownloadJobs.mu.Unlock()
		t.Cleanup(func() {
			clientDownloadJobs.mu.Lock()
			delete(clientDownloadJobs.jobs, id)
			clientDownloadJobs.mu.Unlock()
		})
		rec := httptest.NewRecorder()
		s.handleClientDownloadCancel(rec, httptest.NewRequest(http.MethodPost, "/api/client/download/cancel?id="+id, nil), sess)
		if !strings.Contains(rec.Body.String(), `"ok":true`) || !cancelled {
			t.Fatalf("同租户 %s 应能取消 %s: %s", sess.UserID, id, rec.Body.String())
		}
	}
}
