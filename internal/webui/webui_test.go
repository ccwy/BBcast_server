package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 页面里的 include 注释必须被展开，且只有当前模块的导航项高亮。
func TestServePageNavInjectsPartial(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "partials", "nav.html"),
		`<nav><a class="nav-link %ACTIVE:camera%" data-i18n="%CRUMB%">camera</a>`+
			`<a class="nav-link %ACTIVE:sms%" data-i18n="tab_sms">sms</a></nav>`)
	writeFile(t, filepath.Join(dir, "pages", "camera.html"),
		`<div><!-- @include partials/nav.html --></div>`)

	s := New(dir)
	rec := httptest.NewRecorder()
	if !s.ServePageNav(rec, httptest.NewRequest("GET", "/camera", nil), "camera.html", "camera") {
		t.Fatal("camera 页面应可渲染")
	}
	body := rec.Body.String()
	if strings.Contains(body, "@include") {
		t.Fatal("include 注释未被展开")
	}
	if !strings.Contains(body, `class="nav-link active"`) {
		t.Fatalf("当前导航项未高亮：%s", body)
	}
	if strings.Count(body, "active") != 1 {
		t.Fatalf("只应有一个导航项高亮：%s", body)
	}
	if !strings.Contains(body, `data-i18n="tab_camera"`) {
		t.Fatalf("面包屑语言键不正确：%s", body)
	}
}

func TestServePageNavMissingPage(t *testing.T) {
	s := New(t.TempDir())
	rec := httptest.NewRecorder()
	if s.ServePageNav(rec, httptest.NewRequest("GET", "/missing", nil), "missing.html", "missing") {
		t.Fatal("不存在的页面应返回 false")
	}
}

// 英文页面必须由服务端直接输出英文，避免浏览器先看到中文再被 JS 替换。
func TestLocalizeEnglish(t *testing.T) {
	s := New("../../webassets")
	page := `<html lang="zh-CN"><span data-i18n="tab_install">文件上传</span>` +
		`<select data-i18n-title="select_device"></select>` +
		`<input data-i18n-ph="apps_search" placeholder="搜索"></html>`
	out := s.localize(page, "en", "console")
	for _, want := range []string{"Install", "Select device", "Search app or package", `lang="en"`} {
		if !strings.Contains(out, want) {
			t.Errorf("英文渲染缺少 %q：%s", want, out)
		}
	}
	if strings.Contains(out, "文件上传") {
		t.Errorf("英文渲染残留中文：%s", out)
	}
}

func TestLocalizeChineseKeepsText(t *testing.T) {
	s := New("../../webassets")
	page := `<span data-i18n="tab_install">安装软件</span>`
	out := s.localize(page, "zh", "console")
	if !strings.Contains(out, "安装软件") {
		t.Fatalf("中文渲染异常：%s", out)
	}
}

func TestLangFromRequest(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	if lang := langFromRequest(r); lang != "zh" {
		t.Fatalf("want zh, got %s", lang)
	}
	r.Header.Set("Accept-Language", "en-US,en;q=0.9")
	if lang := langFromRequest(r); lang != "en" {
		t.Fatalf("want en, got %s", lang)
	}
	r.AddCookie(&http.Cookie{Name: "bbcast-lang", Value: "en"})
	if lang := langFromRequest(r); lang != "en" {
		t.Fatalf("cookie should win, got %s", lang)
	}
}

// favicon.ico 必须能以图标类型下发，且所有页面 head 都引用它。
func TestFaviconServedAndLinked(t *testing.T) {
	s := New("../../webassets")
	rec := httptest.NewRecorder()
	if !s.Serve(rec, httptest.NewRequest("GET", "/favicon.ico", nil), "favicon.ico") {
		t.Fatal("favicon.ico 应可下发")
	}
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/x-icon" {
		t.Fatalf("favicon 响应异常：%d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Body.Len() == 0 {
		t.Fatal("favicon 内容为空")
	}
	pages, err := filepath.Glob("../../webassets/pages/*.html")
	if err != nil || len(pages) == 0 {
		t.Fatalf("页面清单异常：%v %v", pages, err)
	}
	pages = append(pages, "../../webassets/login.html", "../../webassets/setup.html")
	for _, p := range pages {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `<link rel="icon" href="/favicon.ico"`) {
			t.Errorf("%s 未引用 favicon", p)
		}
	}
}
