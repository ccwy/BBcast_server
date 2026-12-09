package webui

import (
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
