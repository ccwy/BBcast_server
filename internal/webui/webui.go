package webui

import (
	"bytes"
	"encoding/json"
	"html"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Server 提供 webassets 目录下的静态资源。
// 支持子目录（如 css/app.css、js/core/auth.js、lib/bootstrap.min.css），并做好路径穿越防护。
type Server struct {
	dir string
	// Version 是构建时注入的服务端版本号；导航栏和启动日志共用同一份值。
	Version string

	i18nMu sync.RWMutex
	i18n   map[string]map[string]string

	// files 启动时全量预载的静态资源（总共不到 1MB）：页面点击不再读硬盘，
	// 机械硬盘/NAS 上不会每次点页面都听到寻道声。升级重启即刷新。
	files map[string]cachedFile
}

type cachedFile struct {
	data []byte
	mod  time.Time
}

func New(dir string) *Server {
	s := &Server{dir: dir, Version: "dev", i18n: map[string]map[string]string{}, files: map[string]cachedFile{}}
	_ = filepath.Walk(dir, func(full string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil {
			return nil
		}
		if b, err := os.ReadFile(full); err == nil {
			s.files[filepath.ToSlash(rel)] = cachedFile{data: b, mod: info.ModTime()}
		}
		return nil
	})
	return s
}

// readCached 优先读内存缓存，未命中才读盘（开发时改文件未重启的兜底）。
func (s *Server) readCached(clean string) ([]byte, time.Time, bool) {
	if f, ok := s.files[clean]; ok {
		return f.data, f.mod, true
	}
	full, ok := s.resolve(clean)
	if !ok {
		return nil, time.Time{}, false
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return nil, time.Time{}, false
	}
	info, _ := os.Stat(full)
	mod := time.Time{}
	if info != nil {
		mod = info.ModTime()
	}
	return b, mod, true
}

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
	".mp4":   "video/mp4",
}

func (s *Server) Serve(w http.ResponseWriter, r *http.Request, name string) bool {
	clean := strings.TrimPrefix(path.Clean("/"+name), "/")
	data, mod, ok := s.readCached(clean)
	if !ok {
		return false
	}
	ctype, ok := contentTypes[filepath.Ext(clean)]
	if !ok {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	// HTML（尤其 setup/login）不能缓存：服务端初始化状态会变化，缓存页会让用户
	// 停留在“首次使用”页反复提交。其余静态资源允许条件请求（304）但必须回源校验，
	// 避免升级后仍用旧版 app.js。
	if filepath.Ext(clean) == ".html" {
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeContent(w, r, filepath.Base(clean), mod, bytes.NewReader(data))
	return true
}

func (s *Server) ServeIndex(w http.ResponseWriter, r *http.Request) bool {
	return s.Serve(w, r, "pages/devices.html")
}

// ServePage 提供 pages/ 目录下的页面（如 location.html、install.html、devices.html）。
func (s *Server) ServePage(w http.ResponseWriter, r *http.Request, name string) bool {
	return s.Serve(w, r, path.Join("pages", name))
}

func escapeHTML(s string) string {
	return html.EscapeString(s)
}

var (
	includeRe = regexp.MustCompile(`<!--\s*@include\s+([A-Za-z0-9_./-]+)\s*-->`)
	activeRe  = regexp.MustCompile(`%ACTIVE:([a-zA-Z0-9_-]+)%`)

	i18nTextRe  = regexp.MustCompile(`(?s)(<[a-zA-Z][a-zA-Z0-9]*[^>]*\sdata-i18n="([^"]+)"[^>]*>)([^<]*)(</[a-zA-Z][a-zA-Z0-9]*>)`)
	i18nTitleRe = regexp.MustCompile(`(<[a-zA-Z][^>]*\sdata-i18n-title="([^"]+)"[^>]*>)`)
	i18nPhRe    = regexp.MustCompile(`(<[a-zA-Z][^>]*\sdata-i18n-ph="([^"]+)"[^>]*>)`)
	titleAttrRe = regexp.MustCompile(`\stitle="[^"]*"`)
	phAttrRe    = regexp.MustCompile(`\splaceholder="[^"]*"`)
	htmlLangRe  = regexp.MustCompile(`lang="zh-CN"`)
)

// langFromRequest 选择页面渲染语言：优先用户显式切换写入的 Cookie，其次浏览器 Accept-Language。
// 由服务端直接输出目标语言，避免英文模式先渲染中文再被 JS 替换造成的闪烁。
func langFromRequest(r *http.Request) string {
	if c, err := r.Cookie("bbcast-lang"); err == nil && (c.Value == "en" || c.Value == "zh") {
		return c.Value
	}
	al := strings.ToLower(r.Header.Get("Accept-Language"))
	if i := strings.Index(al, ","); i >= 0 {
		al = al[:i]
	}
	if al == "" || strings.HasPrefix(strings.TrimSpace(al), "zh") {
		return "zh"
	}
	return "en"
}

func (s *Server) dict(lang, scope string) map[string]string {
	name := lang
	if scope == "auth" {
		name += "-auth"
	}
	key := name
	s.i18nMu.RLock()
	d := s.i18n[key]
	s.i18nMu.RUnlock()
	if d != nil {
		return d
	}
	m := map[string]string{}
	if b, _, ok := s.readCached("i18n/" + name + ".json"); ok {
		_ = json.Unmarshal(b, &m)
	}
	s.i18nMu.Lock()
	s.i18n[key] = m
	s.i18nMu.Unlock()
	return m
}

func (s *Server) tr(lang, scope, key string) (string, bool) {
	if v, ok := s.dict(lang, scope)[key]; ok {
		return v, true
	}
	if lang != "zh" {
		if v, ok := s.dict("zh", scope)[key]; ok {
			return v, true
		}
	}
	return "", false
}

// localize 把页面里带 data-i18n* 标记的文案直接替换为目标语言，HTML 首包即为正确语言。
func (s *Server) localize(page, lang, scope string) string {
	if lang == "" {
		lang = "zh"
	}
	page = i18nTextRe.ReplaceAllStringFunc(page, func(m string) string {
		parts := i18nTextRe.FindStringSubmatch(m)
		if len(parts) != 5 {
			return m
		}
		if v, ok := s.tr(lang, scope, parts[2]); ok {
			return parts[1] + html.EscapeString(v) + parts[4]
		}
		return m
	})
	page = i18nTitleRe.ReplaceAllStringFunc(page, func(tag string) string {
		parts := i18nTitleRe.FindStringSubmatch(tag)
		if len(parts) != 3 {
			return tag
		}
		v, ok := s.tr(lang, scope, parts[2])
		if !ok {
			return tag
		}
		attr := ` title="` + html.EscapeString(v) + `"`
		if titleAttrRe.MatchString(tag) {
			return titleAttrRe.ReplaceAllString(tag, attr)
		}
		return strings.TrimSuffix(tag, ">") + attr + ">"
	})
	page = i18nPhRe.ReplaceAllStringFunc(page, func(tag string) string {
		parts := i18nPhRe.FindStringSubmatch(tag)
		if len(parts) != 3 {
			return tag
		}
		v, ok := s.tr(lang, scope, parts[2])
		if !ok {
			return tag
		}
		attr := ` placeholder="` + html.EscapeString(v) + `"`
		if phAttrRe.MatchString(tag) {
			return phAttrRe.ReplaceAllString(tag, attr)
		}
		return strings.TrimSuffix(tag, ">") + attr + ">"
	})
	if lang == "en" {
		page = htmlLangRe.ReplaceAllString(page, `lang="en"`)
	}
	return page
}

// renderPage 读取页面模板，把 <!-- @include partials/nav.html --> 展开为共享片段，
// 并按当前模块标记导航高亮。这样导航 HTML 随页面首包返回，无需等 JS 生成。
func (s *Server) renderPage(name, active string) ([]byte, bool) {
	raw, _, ok := s.readCached(path.Join("pages", name))
	if !ok {
		return nil, false
	}
	html := includeRe.ReplaceAllStringFunc(string(raw), func(m string) string {
		sub := includeRe.FindStringSubmatch(m)[1]
		b, _, ok := s.readCached(sub)
		if !ok {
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
	html = strings.ReplaceAll(html, "%SERVER_VERSION%", escapeHTML(s.Version))
	return []byte(html), true
}

// ServePageNav 返回展开共享片段后的页面；导航高亮、面包屑与语言由服务端一次性渲染。
func (s *Server) ServePageNav(w http.ResponseWriter, r *http.Request, name, active string) bool {
	b, ok := s.renderPage(name, active)
	if !ok {
		return false
	}
	page := s.localize(string(b), langFromRequest(r), "console")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(page))
	return true
}

// serveLocalized 读取静态页并按目标语言内联渲染（登录/初始化页同样不再闪中文）。
func (s *Server) serveLocalized(w http.ResponseWriter, r *http.Request, name, scope string) bool {
	raw, _, ok := s.readCached(name)
	if !ok {
		return false
	}
	page := s.localize(string(raw), langFromRequest(r), scope)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(page))
	return true
}

func (s *Server) ServeLogin(w http.ResponseWriter, r *http.Request) bool {
	return s.serveLocalized(w, r, "login.html", "auth")
}

func (s *Server) ServeSetup(w http.ResponseWriter, r *http.Request) bool {
	return s.serveLocalized(w, r, "setup.html", "auth")
}
