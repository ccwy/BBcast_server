package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bbcast/server/internal/artifact"
	"bbcast/server/internal/auth"
	"bbcast/server/internal/config"
)

func serverFilesTestServer(t *testing.T) (*Server, string, *auth.Session) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "downloads")
	s := &Server{
		Cfg:                  &config.Config{DownloadsDir: dir},
		downloadAllowPrivate: true,
	}
	return s, dir, &auth.Session{Token: "token-a", TenantID: "t1", UserID: "u1", Role: "owner"}
}

func TestDownloadServerFileAnyTypeAndList(t *testing.T) {
	payload := []byte("hello server file")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''%E6%B5%8B%E8%AF%95.txt")
		http.ServeContent(w, r, "x.txt", time.Now(), bytes.NewReader(payload))
	}))
	defer srv.Close()

	s, dir, _ := serverFilesTestServer(t)
	job, _, _ := serverFileJobs.create(srv.URL + "/x.txt")
	if job == nil {
		t.Fatal("create job")
	}
	defer serverFileJobs.cancel(job.ID)
	name, err := s.downloadServerAsset(context.Background(), job.ID, clientAssetRef{URL: srv.URL + "/x.txt"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if name != "测试.txt" {
		t.Fatalf("name=%q", name)
	}
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("saved mismatch %v", err)
	}
	_, entries, err := s.listServerFiles("")
	if err != nil || len(entries) != 1 || entries[0].Name != name || entries[0].Type != "txt" {
		t.Fatalf("entries=%v err=%v", entries, err)
	}
	// 外部删文件后列表直接同步（不缓存）。
	if err := os.Remove(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	if _, entries, err := s.listServerFiles(""); err != nil || len(entries) != 0 {
		t.Fatalf("after external delete entries=%v err=%v", entries, err)
	}
}

func TestServerFilesUploadRenameDeleteAndRange(t *testing.T) {
	s, dir, sess := serverFilesTestServer(t)

	upload := func(path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleServerFilesUpload(rec, httptest.NewRequest(http.MethodPost,
			"/api/server-files/upload?path="+url.QueryEscape(path), strings.NewReader(body)), sess)
		return rec
	}
	if rec := upload("folder/sub/a.bin", "0123456789"); rec.Code != http.StatusOK {
		t.Fatalf("upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := upload("folder/empty.txt", ""); rec.Code != http.StatusOK {
		t.Fatalf("empty upload code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(dir, "folder", "sub", "a.bin")); err != nil || string(got) != "0123456789" {
		t.Fatalf("uploaded=%q err=%v", got, err)
	}

	// 下载到本机：Range + 文件名编码。
	req := httptest.NewRequest(http.MethodGet, "/api/server-files/file?path="+url.QueryEscape("folder/sub/a.bin"), nil)
	req.Header.Set("Range", "bytes=2-5")
	rec := httptest.NewRecorder()
	s.handleServerFileContent(rec, req, sess)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "2345" {
		t.Fatalf("range code=%d body=%q", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "filename*=UTF-8''a.bin") {
		t.Fatalf("content-disposition=%q", cd)
	}

	// 重命名冲突明确报错、不覆盖。
	rec = httptest.NewRecorder()
	s.handleServerFilesRename(rec, httptest.NewRequest(http.MethodPost, "/api/server-files/rename",
		strings.NewReader(`{"path":"folder/sub/a.bin","name":"empty.txt"}`)), sess)
	// a.bin 与 empty.txt 不在同目录，先改到同目录已有名验证冲突路径。
	if rec.Code != http.StatusOK {
		t.Fatalf("rename code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.handleServerFilesRename(rec, httptest.NewRequest(http.MethodPost, "/api/server-files/rename",
		strings.NewReader(`{"path":"folder/empty.txt","name":"empty.txt"}`)), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename same code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := upload("folder/other.txt", "x"); rec.Code != http.StatusOK {
		t.Fatalf("upload other code=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.handleServerFilesRename(rec, httptest.NewRequest(http.MethodPost, "/api/server-files/rename",
		strings.NewReader(`{"path":"folder/other.txt","name":"empty.txt"}`)), sess)
	if rec.Code != http.StatusConflict {
		t.Fatalf("rename conflict code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 批量删除文件+文件夹。
	rec = httptest.NewRecorder()
	s.handleServerFilesDelete(rec, httptest.NewRequest(http.MethodPost, "/api/server-files/delete",
		strings.NewReader(`{"paths":["folder/other.txt","folder/sub"]}`)), sess)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"deleted":2`) {
		t.Fatalf("delete code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "folder", "sub")); !os.IsNotExist(err) {
		t.Fatalf("folder/sub should be deleted, err=%v", err)
	}
}

func TestServerFilesPathTraversalAndSymlink(t *testing.T) {
	s, dir, sess := serverFilesTestServer(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	for _, path := range []string{"../outside.txt", "/etc/passwd", "link.txt"} {
		rec := httptest.NewRecorder()
		s.handleServerFileContent(rec, httptest.NewRequest(http.MethodGet,
			"/api/server-files/file?path="+url.QueryEscape(path), nil), sess)
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "secret") {
			t.Fatalf("path %q should be rejected, code=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	// 删除符号链接本身允许，但不能删目标。
	rec := httptest.NewRecorder()
	s.handleServerFilesDelete(rec, httptest.NewRequest(http.MethodPost, "/api/server-files/delete",
		strings.NewReader(`{"paths":["link.txt"]}`)), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete link code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside target must remain: %v", err)
	}
}

func TestExpandServerFilesFolder(t *testing.T) {
	s, dir, _ := serverFilesTestServer(t)
	for rel, body := range map[string]string{
		"pack/a.txt":     "a",
		"pack/sub/b.bin": "bb",
		"single.txt":     "ccc",
	} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	files, total, emptyDirs, err := s.expandServerFiles([]string{"pack", "pack/a.txt", "single.txt", "empty"})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 || total != 6 || emptyDirs != 1 {
		t.Fatalf("files=%v total=%d emptyDirs=%d", files, total, emptyDirs)
	}
	rels := map[string]bool{}
	for _, f := range files {
		rels[f.Relative] = true
	}
	for _, want := range []string{"pack/a.txt", "pack/sub/b.bin", "single.txt"} {
		if !rels[want] {
			t.Fatalf("missing relative %q in %v", want, files)
		}
	}
}

func TestGitHubReleaseAssetsAnyType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"assets":[` +
			`{"name":"app.apk","browser_download_url":"https://example.com/app.apk","size":1},` +
			`{"name":"server.tar.gz","browser_download_url":"https://example.com/server.tar.gz","size":2},` +
			`{"name":"notes.txt","browser_download_url":"https://example.com/notes.txt","size":3}]}`))
	}))
	defer srv.Close()
	assets, err := githubReleaseAssetsFromAPI(context.Background(), srv.URL, true, false)
	if err != nil || len(assets) != 3 {
		t.Fatalf("assets=%v err=%v", assets, err)
	}
	apkOnly, err := githubReleaseAssetsFromAPI(context.Background(), srv.URL, true, true)
	if err != nil || len(apkOnly) != 1 || apkOnly[0].Name != "app.apk" {
		t.Fatalf("apkOnly=%v err=%v", apkOnly, err)
	}
	html := []byte(`<a href="/o/r/releases/download/v1/server.tar.gz">tar</a>` +
		`<a href="/o/r/releases/download/v1/app.apk">apk</a>`)
	if got := parseHTMLDownloadLinks(html, "o", "r", map[string]bool{}, nil, false); len(got) != 2 {
		t.Fatalf("html any=%v", got)
	}
	if got := parseHTMLDownloadLinks(html, "o", "r", map[string]bool{}, nil, true); len(got) != 1 {
		t.Fatalf("html apk=%v", got)
	}
}

func TestUploadServerFileToDeviceDispatch(t *testing.T) {
	resetRelayGlobals(t)
	s, _, sess := shareTestServer(t)
	dir := filepath.Join(t.TempDir(), "downloads")
	s.Cfg = &config.Config{DownloadsDir: dir}
	s.downloadAllowPrivate = true
	if err := os.MkdirAll(filepath.Join(dir, "pack", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack", "sub", "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	art, err := artifact.New(filepath.Join(t.TempDir(), "artifacts"), filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	s.Art = art
	dev := startFakeShareDevice(t, s)

	rec := httptest.NewRecorder()
	s.handleServerFilesUploadToDevice(rec, httptest.NewRequest(http.MethodPost,
		"/api/server-files/upload-to-device",
		strings.NewReader(`{"path":"pack/sub/a.txt","relative":"pack/sub/a.txt","dir":"/sdcard/Download","uploadId":"srv-up-1"}`)), sess)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload-to-device code=%d body=%s", rec.Code, rec.Body.String())
	}
	var j struct {
		UploadID string `json:"uploadId"`
		Size     int64  `json:"size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil || j.UploadID != "srv-up-1" || j.Size != 5 {
		t.Fatalf("resp=%+v err=%v body=%s", j, err, rec.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for dev.count("files_write_url") == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if dev.count("files_write_url") != 1 {
		t.Fatalf("files_write_url count=%d", dev.count("files_write_url"))
	}
	_, args := dev.frames()
	if len(args) != 1 || args[0]["dir"] != "/sdcard/Download/pack/sub" || args[0]["name"] != "a.txt" {
		t.Fatalf("args=%v", args)
	}
	// 进度登记存在（前端轮询口径）。
	relayProgressMu.Lock()
	p := relayProgressByUpload["srv-up-1"]
	relayProgressMu.Unlock()
	if p == nil {
		t.Fatal("relay upload progress not registered")
	}
}

func TestServerFileJobsMaxThreeAndCancelOne(t *testing.T) {
	store := &softwareJobStore{jobs: make(map[string]*softwareJob), maxRunning: maxServerFileJobs, queue: true}
	var ids []string
	for i := 0; i < maxServerFileJobs; i++ {
		job, _, cancel := store.createWithPath("https://example.com/a.bin", "folder")
		if job == nil {
			t.Fatalf("job %d should be created", i)
		}
		defer cancel()
		ids = append(ids, job.ID)
	}
	fourth, _, cancelFourth := store.createWithPath("https://example.com/b.bin", "")
	if fourth == nil || fourth.Status != "queued" || fourth.Stage != "queued" {
		t.Fatalf("4th job should queue, got %+v", fourth)
	}
	defer cancelFourth()
	if n := store.cancel(ids[0]); n != 1 {
		t.Fatalf("cancel one n=%d", n)
	}
	if !store.markRunning(fourth.ID) || fourth.Status != "downloading" {
		t.Fatalf("queued job should start after a slot frees, got %+v", fourth)
	}
	job, _, cancel := store.createWithPath("https://example.com/c.bin", "sub")
	if job == nil || job.Status != "queued" {
		t.Fatalf("new job while 3 running should queue, got %+v", job)
	}
	defer cancel()
	if n := store.cancel(job.ID); n != 1 {
		t.Fatalf("cancel queued n=%d", n)
	}
	if store.markRunning(job.ID) {
		t.Fatal("canceled queued job must not start")
	}
	foundPath := false
	for _, item := range store.list() {
		if item["id"] == job.ID && item["path"] == "sub" {
			foundPath = true
		}
	}
	if !foundPath {
		t.Fatal("job list should carry target path")
	}
}

func TestServerFileDownloadStartQueuesFourth(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		http.ServeContent(w, r, "a.bin", time.Now(), bytes.NewReader([]byte("data")))
	}))
	defer srv.Close()
	s, _, sess := serverFilesTestServer(t)
	defer serverFileJobs.cancel("")
	for i := 0; i < 4; i++ {
		body := strings.NewReader(`{"url":"` + srv.URL + `/a.bin","path":""}`)
		rec := httptest.NewRecorder()
		s.handleServerFilesDownloadStart(rec, httptest.NewRequest(http.MethodPost, "/api/server-files/download", body), sess)
		if rec.Code != http.StatusOK {
			t.Fatalf("start %d code=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	counts := func() (int, int) {
		downloading, queued := 0, 0
		for _, task := range serverFileJobs.list() {
			switch task["status"] {
			case "downloading":
				downloading++
			case "queued":
				queued++
			}
		}
		return downloading, queued
	}
	if d, q := counts(); d != 3 || q != 1 {
		t.Fatalf("downloading=%d queued=%d, want 3/1", d, q)
	}
	close(release)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if d, q := counts(); d == 0 && q == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	d, q := counts()
	t.Fatalf("tasks did not finish: downloading=%d queued=%d", d, q)
}

func TestServerFileJobsSortOrder(t *testing.T) {
	store := &softwareJobStore{jobs: make(map[string]*softwareJob), maxRunning: maxServerFileJobs, queue: true}
	mk := func(name string) *softwareJob {
		job, _, cancel := store.createWithPath("https://example.com/"+name, "")
		if job == nil {
			t.Fatal("create " + name)
		}
		defer cancel()
		store.preset(job.ID, name, 0)
		return job
	}
	a := mk("a.bin") // 下载中（最早）
	b := mk("b.bin") // 解析中
	c := mk("c.bin") // 下载中（较晚）
	d := mk("d.bin") // 排队
	e := mk("e.bin") // 排队（较晚）
	store.progress(a.ID, 1, 10, "downloading")
	store.progress(c.ID, 1, 10, "downloading")
	_ = b
	want := []string{"c.bin", "a.bin", "b.bin", "e.bin", "d.bin"}
	list := store.list()
	if len(list) != len(want) {
		t.Fatalf("len=%d", len(list))
	}
	for i, name := range want {
		if list[i]["name"] != name {
			t.Fatalf("order[%d]=%v want %s (full=%v)", i, list[i]["name"], name, list)
		}
	}
	_ = d
	_ = e
}
