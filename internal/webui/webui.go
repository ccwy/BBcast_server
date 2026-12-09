package webui

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Server 提供 webassets 目录下的静态资源。
// 支持子目录（如 css/app.css、js/core/auth.js、lib/bootstrap.min.css），并做好路径穿越防护。
type Server struct {
	dir string
}

func New(dir string) *Server { return &Server{dir: dir} }

// resolve 将请求的相对路径安全地解析为磁盘文件路径。
// 允许子目录，但拒绝目录本身、越界路径（.. / 反斜杠）以及目录遍历。
func (s *Server) resolve(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	// 规范化：强制前导 /，Clean 会折叠 ..，再裁掉前导 /
	clean := strings.TrimPrefix(path.Clean("/"+name), "/")
	if clean == "" || clean == "." {
		return "", false
	}
	if strings.Contains(clean, "..") || strings.Contains(clean, "\\") {
		return "", false
	}
	full := filepath.Join(s.dir, filepath.FromSlash(clean))
	// 双保险：确保解析结果仍在静态目录内
	rel, err := filepath.Rel(s.dir, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", false
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		return "", false
	}
	return full, true
}

var contentTypes = map[string]string{
	".html":  "text/html; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".mjs":   "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".json":  "application/json; charset=utf-8",
	".png":   "image/png",
	".svg":   "image/svg+xml",
	".ico":   "image/x-icon",
	".map":   "application/json; charset=utf-8",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
}

func (s *Server) Serve(w http.ResponseWriter, r *http.Request, name string) bool {
	full, ok := s.resolve(name)
	if !ok {
		return false
	}
	ctype, ok := contentTypes[filepath.Ext(full)]
	if !ok {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	// HTML（尤其 setup/login）不能缓存：服务端初始化状态会变化，缓存页会让用户
	// 停留在“首次使用”页反复提交。其余静态资源允许条件请求（304）但必须回源校验，
	// 避免升级后仍用旧版 app.js。
	if filepath.Ext(full) == ".html" {
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeFile(w, r, full)
	return true
}

func (s *Server) ServeIndex(w http.ResponseWriter, r *http.Request) bool {
	return s.Serve(w, r, "pages/live.html")
}

// ServePage 提供 pages/ 目录下的页面（如 location.html、upload.html、devices.html）。
func (s *Server) ServePage(w http.ResponseWriter, r *http.Request, name string) bool {
	return s.Serve(w, r, path.Join("pages", name))
}

var (
	includeRe = regexp.MustCompile(`<!--\s*@include\s+([A-Za-z0-9_./-]+)\s*-->`)
	activeRe  = regexp.MustCompile(`%ACTIVE:([a-zA-Z0-9_-]+)%`)
)

// renderPage 读取页面模板，把 <!-- @include partials/nav.html --> 展开为共享片段，
// 并按当前模块标记导航高亮。这样导航 HTML 随页面首包返回，无需等 JS 生成。
func (s *Server) renderPage(name, active string) ([]byte, bool) {
	full, ok := s.resolve(path.Join("pages", name))
	if !ok {
		return nil, false
	}
	raw, err := os.ReadFile(full)
	if err != nil {
		return nil, false
	}
	html := includeRe.ReplaceAllStringFunc(string(raw), func(m string) string {
		sub := includeRe.FindStringSubmatch(m)[1]
		subFull, ok := s.resolve(sub)
		if !ok {
			return ""
		}
		b, err := os.ReadFile(subFull)
		if err != nil {
			return ""
		}
		return string(b)
	})
	html = activeRe.ReplaceAllStringFunc(html, func(m string) string {
		if activeRe.FindStringSubmatch(m)[1] == active {
			return "active"
		}
		return ""
	})
	html = strings.ReplaceAll(html, "%CRUMB%", "tab_"+active)
	return []byte(html), true
}

// ServePageNav 返回展开共享片段后的页面；导航高亮与面包屑由服务端一次性渲染。
func (s *Server) ServePageNav(w http.ResponseWriter, r *http.Request, name, active string) bool {
	b, ok := s.renderPage(name, active)
	if !ok {
		return false
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
	return true
}

func (s *Server) ServeLogin(w http.ResponseWriter, r *http.Request) bool {
	return s.Serve(w, r, "login.html")
}

func (s *Server) ServeSetup(w http.ResponseWriter, r *http.Request) bool {
	return s.Serve(w, r, "setup.html")
}
