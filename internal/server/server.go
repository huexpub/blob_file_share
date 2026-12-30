package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/huexpub/blob_file_share/internal/auth"
	"github.com/huexpub/blob_file_share/internal/config"
	"github.com/huexpub/blob_file_share/internal/openapi"
	"github.com/huexpub/blob_file_share/internal/ratelimit"
	"github.com/huexpub/blob_file_share/internal/service"
)

const Version = "0.2.0"

// App bundles all HTTP handlers, middleware, OpenAPI registry, and background janitor.
type App struct {
	Settings config.Settings
	Service  *service.Service
	Limiter  *ratelimit.SlidingWindow
	OpenAPI  *openapi.Registry
	OAuth    auth.OAuthExchanger

	mu           sync.RWMutex
	customRoutes map[string]http.HandlerFunc // key: "METHOD /full/path"

	janitorCancel context.CancelFunc
	janitorDone   chan struct{}
}

func NewApp(settings config.Settings, secret []byte) (*App, error) {
	svc, err := service.New(settings, secret)
	if err != nil {
		return nil, err
	}
	return &App{
		Settings:     settings,
		Service:      svc,
		Limiter:      ratelimit.New(),
		OpenAPI:      openapi.NewRegistry(Version),
		OAuth:        auth.DefaultExchanger{},
		customRoutes: make(map[string]http.HandlerFunc),
	}, nil
}

// RegisterOpenAPIRoute registers both an HTTP handler and its OpenAPI 3.0.3 documentation
// so external platform integrations can be added cleanly in one call.
func (a *App) RegisterOpenAPIRoute(doc openapi.EndpointDoc, handler http.HandlerFunc) {
	method := strings.ToUpper(doc.Method)
	a.mu.Lock()
	a.customRoutes[method+" "+doc.Path] = handler
	a.mu.Unlock()
	a.OpenAPI.Register(doc)
}

// StartJanitor launches the background purge goroutine.
func (a *App) StartJanitor() {
	interval := time.Duration(a.Settings.PurgeIntervalSeconds) * time.Second
	if interval < 30*time.Second {
		interval = 30 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	a.janitorCancel = cancel
	a.janitorDone = done

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				func() {
					defer func() {
						if r := recover(); r != nil {
							log.Printf("[janitor] panic recovered: %v", r)
						}
					}()
					if _, err := a.Service.Purge(0); err != nil {
						log.Printf("[janitor] purge error: %v", err)
					}
				}()
			}
		}
	}()
}

// Close stops the background janitor and closes SQLite cleanly.
func (a *App) Close() error {
	if a.janitorCancel != nil {
		a.janitorCancel()
		<-a.janitorDone
	}
	return a.Service.Close()
}

// Handler returns the root http.Handler wrapped with panic recovery and gzip compression.
func (a *App) Handler() http.Handler {
	return a.recoverMiddleware(gzipMiddleware(http.HandlerFunc(a.dispatch)))
}

func (a *App) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[http] panic recovered on %s %s: %v\n%s", r.Method, r.URL.Path, rec, debug.Stack())
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"error":   "internal_error",
					"message": "服务内部异常，请稍后重试",
				})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (a *App) dispatch(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path

	// 1. Check dynamically registered OpenAPI extension routes first.
	a.mu.RLock()
	custom, ok := a.customRoutes[r.Method+" "+p]
	a.mu.RUnlock()
	if ok {
		custom(w, r)
		return
	}

	prefix := a.Settings.Prefix()
	apiPrefix := a.Settings.APIPrefix()
	otaPrefix := prefix + "/ota/"

	// 2. API routes (/api/... or /<prefix>/api/...)
	if p == apiPrefix || strings.HasPrefix(p, apiPrefix+"/") {
		sub := strings.TrimPrefix(p, apiPrefix)
		a.dispatchAPI(w, r, sub)
		return
	}

	// 3. OTA direct pull routes (/ota/{token} or /<prefix>/ota/{token})
	if strings.HasPrefix(p, otaPrefix) {
		token := strings.TrimPrefix(p, otaPrefix)
		if token != "" && !strings.Contains(token, "/") {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				a.handleOTAPull(w, r, token)
				return
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
	}

	// 4. Web UI & static routes (GET / HEAD only)
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if a.dispatchWeb(w, r, p) {
			return
		}
	}

	writeJSON(w, http.StatusNotFound, map[string]any{
		"error":   "not_found",
		"message": "接口或页面不存在",
	})
}

func (a *App) dispatchWeb(w http.ResponseWriter, r *http.Request, p string) bool {
	prefix := a.Settings.Prefix()
	sharePrefix := a.Settings.SharePrefix()

	// Home page: "/" or "/bfs" or "/bfs/"
	if prefix == "" && p == "/" {
		a.servePage(w, "index.html")
		return true
	}
	if prefix != "" && (p == prefix || p == prefix+"/") {
		a.servePage(w, "index.html")
		return true
	}

	// Fixed pages
	if p == a.Settings.LoginPath() {
		a.servePage(w, "login.html")
		return true
	}
	if p == prefix+"/history" {
		a.servePage(w, "history.html")
		return true
	}
	if p == prefix+"/settings" {
		a.servePage(w, "settings.html")
		return true
	}
	if p == prefix+"/favicon.svg" {
		a.serveFavicon(w, r)
		return true
	}
	if strings.HasPrefix(p, prefix+"/static/") {
		rel := strings.TrimPrefix(p, prefix+"/static/")
		a.serveStatic(w, r, rel)
		return true
	}

	// Share page: /s/<id> or /bfs/<id> or /bfs/s/<id>
	if strings.HasPrefix(p, sharePrefix+"/") {
		rest := strings.TrimPrefix(p, sharePrefix+"/")
		if rest != "" && !strings.Contains(rest, "/") {
			a.servePage(w, "share.html")
			return true
		}
	}
	return false
}

// ---- GZip middleware (minimum 1024 bytes, matching FastAPI GZipMiddleware) ----

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	buf         []byte
	statusCode  int
	wroteHeader bool
	decided     bool
	compress    bool
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.statusCode = code
	g.wroteHeader = true
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.decided {
		if g.compress {
			return g.gz.Write(p)
		}
		return g.ResponseWriter.Write(p)
	}
	g.buf = append(g.buf, p...)
	if len(g.buf) < 1024 {
		return len(p), nil
	}
	if err := g.flush(true); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (g *gzipResponseWriter) flush(allowCompress bool) error {
	if g.decided {
		return nil
	}
	g.decided = true
	ct := g.Header().Get("Content-Type")
	// Skip compressing already-compressed binary payloads
	skip := strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "application/zip") || strings.HasPrefix(ct, "application/gzip") || g.Header().Get("Content-Encoding") != ""
	if allowCompress && !skip && len(g.buf) >= 1024 {
		g.compress = true
		g.Header().Set("Content-Encoding", "gzip")
		g.Header().Add("Vary", "Accept-Encoding")
		g.Header().Del("Content-Length")
		g.ResponseWriter.WriteHeader(g.statusCode)
		g.gz = gzip.NewWriter(g.ResponseWriter)
		_, err := g.gz.Write(g.buf)
		g.buf = nil
		return err
	}
	g.compress = false
	if g.wroteHeader {
		g.ResponseWriter.WriteHeader(g.statusCode)
	}
	if len(g.buf) > 0 {
		_, err := g.ResponseWriter.Write(g.buf)
		g.buf = nil
		return err
	}
	return nil
}

func (g *gzipResponseWriter) finish() {
	if !g.decided {
		_ = g.flush(false)
	}
	if g.gz != nil {
		_ = g.gz.Close()
	}
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		defer gw.finish()
		next.ServeHTTP(gw, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(data)
}

func writeError(w http.ResponseWriter, err error) {
	if se, ok := service.AsShareError(err); ok {
		w.Header().Set("Cache-Control", "no-store")
		if se.Code == "rate_limited" {
			w.Header().Set("Retry-After", "60")
		}
		writeJSON(w, se.Status, map[string]any{
			"error":   se.Code,
			"message": se.Message,
		})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"error":   "internal_error",
		"message": err.Error(),
	})
}

func decodeJSON(r *http.Request, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 8 * 1024 * 1024
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return service.NewError("bad_request", "读取请求体失败", 400)
	}
	if int64(len(raw)) > maxBytes {
		return service.NewError("too_large", "上传内容超过服务端上限", 413)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return service.NewError("bad_request", "JSON 格式不正确", 422)
	}
	return nil
}
