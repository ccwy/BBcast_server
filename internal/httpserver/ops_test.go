package httpserver

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 每个页面路由都必须有对应的模板文件，避免新模块漏放模板后在线上 404。
func TestPageRoutesHaveTemplates(t *testing.T) {
	want := []string{"/install", "/camera", "/gallery", "/sms", "/calls", "/contacts", "/files", "/apps"}
	for _, p := range want {
		file, ok := pageRoutes[p]
		if !ok {
			t.Errorf("页面路由缺失：%s", p)
			continue
		}
		full := filepath.Join("..", "..", "webassets", "pages", file)
		if _, err := os.Stat(full); err != nil {
			t.Errorf("模板不存在：%s -> %s", p, full)
		}
	}
}

func TestClampLimit(t *testing.T) {
	cases := []struct{ in, def, max, want int }{
		{0, 30, 200, 30},
		{-5, 30, 200, 30},
		{10, 30, 200, 10},
		{999, 30, 200, 200},
	}
	for _, c := range cases {
		if got := clampLimit(c.in, c.def, c.max); got != c.want {
			t.Errorf("clampLimit(%d,%d,%d)=%d，期望 %d", c.in, c.def, c.max, got, c.want)
		}
	}
}

func TestQueryLimit(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/sms?limit=500", nil)
	if got := queryLimit(r, 30, 200); got != 200 {
		t.Errorf("limit 应被夹到 200，实际 %d", got)
	}
	r = httptest.NewRequest(http.MethodGet, "/api/sms?limit=abc", nil)
	if got := queryLimit(r, 30, 200); got != 30 {
		t.Errorf("非法 limit 应回退默认值 30，实际 %d", got)
	}
}

// 参数缺失/方法错误时必须在触达设备前就返回，避免无意义的等待。
func TestNewHandlersValidateEarly(t *testing.T) {
	s := &Server{}

	rec := httptest.NewRecorder()
	s.handleCameraPhoto(rec, httptest.NewRequest(http.MethodGet, "/api/camera/photo", nil), nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("camera GET 应为 405，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.handleGalleryThumb(rec, httptest.NewRequest(http.MethodGet, "/api/gallery/thumb", nil), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("缺少 id 应为 422，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	s.handleFileDownload(rec, httptest.NewRequest(http.MethodGet, "/api/files/download", nil), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("缺少 path 应为 422，实际 %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/apps/open", strings.NewReader(`{"package":"  "}`))
	s.handleAppOpen(rec, req, nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("空包名应为 422，实际 %d", rec.Code)
	}
}
