package server

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"strings"

	"github.com/huexpub/blob_file_share/web"
)

var explicitMediaTypes = map[string]string{
	".js":    "text/javascript; charset=utf-8",
	".mjs":   "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".html":  "text/html; charset=utf-8",
	".svg":   "image/svg+xml",
	".json":  "application/json",
	".woff2": "font/woff2",
}

func mediaTypeFor(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if mt, ok := explicitMediaTypes[ext]; ok {
		return mt
	}
	if mt := mime.TypeByExtension(ext); mt != "" {
		return mt
	}
	return "application/octet-stream"
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (a *App) servePage(w http.ResponseWriter, name string) {
	raw, err := fs.ReadFile(web.StaticFS, "static/"+name)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	html := string(raw)
	base := a.Settings.Prefix()
	inject := fmt.Sprintf(
		`<script>window.__BFS_BASE__=%s;window.__BFS_SHARE_PREFIX__=%s;window.__BFS_API_PREFIX__=%s;window.__BFS_LOGIN_PATH__=%s;window.__BFS_GATE__=%s;</script>`,
		mustJSON(base),
		mustJSON(a.Settings.SharePrefix()),
		mustJSON(a.Settings.APIPrefix()),
		mustJSON(a.Settings.LoginPath()),
		mustJSON(a.Settings.GateEnabled()),
	)
	html = strings.ReplaceAll(html, "__BASE__", base)
	html = strings.ReplaceAll(html, "__FOOTER__", a.Settings.Footer())
	html = strings.Replace(html, `<link rel="stylesheet"`, inject+"\n    "+`<link rel="stylesheet"`, 1)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(html))
}

func (a *App) serveFavicon(w http.ResponseWriter, r *http.Request) {
	raw, err := fs.ReadFile(web.StaticFS, "static/favicon.svg")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(raw)
}

func (a *App) serveStatic(w http.ResponseWriter, r *http.Request, relPath string) {
	clean := path.Clean("/" + relPath)
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" || strings.Contains(clean, "..") {
		a.redirectHome(w, r)
		return
	}
	raw, err := fs.ReadFile(web.StaticFS, "static/"+clean)
	if err != nil {
		a.redirectHome(w, r)
		return
	}
	w.Header().Set("Content-Type", mediaTypeFor(clean))
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(raw)
}

func (a *App) redirectHome(w http.ResponseWriter, r *http.Request) {
	target := "/"
	if p := a.Settings.Prefix(); p != "" {
		target = p + "/"
	}
	http.Redirect(w, r, target, http.StatusTemporaryRedirect)
}
