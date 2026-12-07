package webui

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
)

type Server struct {
	dir string
}

func New(dir string) *Server { return &Server{dir: dir} }

var validName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func (s *Server) has(name string) bool {
	if !validName.MatchString(name) {
		return false
	}
	info, err := os.Stat(filepath.Join(s.dir, name))
	return err == nil && !info.IsDir()
}

var contentTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".json": "application/json; charset=utf-8",
	".png":  "image/png",
	".svg":  "image/svg+xml",
	".ico":  "image/x-icon",
	".map":  "application/json; charset=utf-8",
}

func (s *Server) Serve(w http.ResponseWriter, r *http.Request, name string) bool {
	if !s.has(name) {
		return false
	}
	ctype, ok := contentTypes[filepath.Ext(name)]
	if !ok {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	http.ServeFile(w, r, filepath.Join(s.dir, name))
	return true
}

func (s *Server) ServeIndex(w http.ResponseWriter, r *http.Request) bool {
	return s.Serve(w, r, "index.html")
}

func (s *Server) ServeLogin(w http.ResponseWriter, r *http.Request) bool {
	return s.Serve(w, r, "login.html")
}

func (s *Server) ServeSetup(w http.ResponseWriter, r *http.Request) bool {
	return s.Serve(w, r, "setup.html")
}
