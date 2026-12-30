package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/huexpub/blob_file_share/internal/config"
	"github.com/huexpub/blob_file_share/internal/openapi"
	"github.com/huexpub/blob_file_share/internal/security"
)

func newTestApp(t *testing.T, mutate func(*config.Settings)) *App {
	t.Helper()
	cfg := config.DefaultSettings(t.TempDir())
	cfg.RateLimitPerMinute = 1000
	if mutate != nil {
		mutate(&cfg)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	secret, err := security.LoadSecret(cfg.SecretPath())
	if err != nil {
		t.Fatalf("LoadSecret: %v", err)
	}
	app, err := NewApp(cfg, secret)
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTextShareLifecycleAndBurn(t *testing.T) {
	app := newTestApp(t, nil)
	h := app.Handler()

	// 1. Health check
	rec := doJSON(t, h, http.MethodGet, "/api/healthz", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/healthz = %d, want 200", rec.Code)
	}

	// 2. Create text share (auto extract code enabled by default, max_reads=1)
	rec = doJSON(t, h, http.MethodPost, "/api/shares", map[string]any{
		"text":      "package main\nfunc main() { println(\"hi\") }\n",
		"max_reads": 1,
	}, nil)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("POST /api/shares = %d, body=%s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	id, _ := created["id"].(string)
	code, _ := created["extract_code"].(string)
	if id == "" || code == "" {
		t.Fatalf("expected id and auto extract_code, got %+v", created)
	}

	// 3. Peek share
	rec = doJSON(t, h, http.MethodGet, "/api/shares/"+id, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/shares/%s = %d, body=%s", id, rec.Code, rec.Body.String())
	}
	var peek map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &peek)
	if peek["has_extract_code"] != true {
		t.Fatalf("expected has_extract_code=true, got %+v", peek)
	}

	// 4. Wrong extract code -> 403
	rec = doJSON(t, h, http.MethodPost, "/api/shares/"+id+"/unlock", map[string]any{"code": "WRONG1"}, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong unlock code = %d, want 403", rec.Code)
	}

	// 5. Correct extract code -> 200 + unlock cookie
	rec = doJSON(t, h, http.MethodPost, "/api/shares/"+id+"/unlock", map[string]any{"code": code}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid unlock = %d, body=%s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected unlock cookie")
	}

	// 6. Read content -> 200 and burns after read
	rec = doJSON(t, h, http.MethodGet, "/api/shares/"+id+"/content", nil, nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET content = %d, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "package main") {
		t.Fatalf("unexpected text body: %q", rec.Body.String())
	}
	if rec.Header().Get("X-Share-Remaining") != "0" {
		t.Fatalf("expected X-Share-Remaining=0 after 1/1 read, got %q", rec.Header().Get("X-Share-Remaining"))
	}

	// 7. Second read -> 410 Gone
	rec = doJSON(t, h, http.MethodGet, "/api/shares/"+id+"/content", nil, nil, cookies...)
	if rec.Code != http.StatusGone {
		t.Fatalf("second read = %d, want 410", rec.Code)
	}
}

func TestMultiFileBundleAndZipDownload(t *testing.T) {
	app := newTestApp(t, func(c *config.Settings) {
		c.AutoExtractCode = false
	})
	h := app.Handler()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("max_reads", "1")
	fw1, _ := mw.CreateFormFile("file", "hello.txt")
	_, _ = fw1.Write([]byte("hello file one"))
	fw2, _ := mw.CreateFormFile("file", "notes.md")
	_, _ = fw2.Write([]byte("# Note Two"))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/shares", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("upload bundle = %d, body=%s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id := created["id"].(string)

	// Download single file (read 1 of 2)
	rec = doJSON(t, h, http.MethodGet, "/api/shares/"+id+"/file/0", nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello file one" {
		t.Fatalf("download file 0 = %d, body=%q", rec.Code, rec.Body.String())
	}

	// Download full ZIP (read 2 of 2 -> burns)
	rec = doJSON(t, h, http.MethodGet, "/api/shares/"+id+"/download", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("download zip = %d, body=%s", rec.Code, rec.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("invalid zip returned: %v", err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("expected 2 files in zip, got %d", len(zr.File))
	}

	// Subsequent download -> 410 Gone
	rec = doJSON(t, h, http.MethodGet, "/api/shares/"+id+"/download", nil, nil)
	if rec.Code != http.StatusGone {
		t.Fatalf("post-burn download = %d, want 410", rec.Code)
	}
}

func TestOTATokenHeadAndGet(t *testing.T) {
	app := newTestApp(t, func(c *config.Settings) {
		c.AutoExtractCode = false
	})
	h := app.Handler()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "firmware.bin")
	_, _ = fw.Write([]byte("BINPAYLOAD123456"))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/shares", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("upload firmware = %d, body=%s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id := created["id"].(string)
	manageToken := created["manage_token"].(string)

	// Issue OTA token with max_uses=1 using X-Manage-Token
	rec = doJSON(t, h, http.MethodPost, "/api/shares/"+id+"/ota", map[string]any{"manage_token": manageToken, "max_uses": 1}, nil)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("create OTA = %d, body=%s", rec.Code, rec.Body.String())
	}
	var ota map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &ota)
	token := ota["token"].(string)

	// HEAD must not consume uses
	rec = doJSON(t, h, http.MethodHead, "/ota/"+token, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD /ota/%s = %d, want 200", token, rec.Code)
	}

	// GET consumes the 1 use
	rec = doJSON(t, h, http.MethodGet, "/ota/"+token, nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "BINPAYLOAD123456" {
		t.Fatalf("GET /ota/%s = %d, body=%q", token, rec.Code, rec.Body.String())
	}

	// Second GET -> 410 Gone
	rec = doJSON(t, h, http.MethodGet, "/ota/"+token, nil, nil)
	if rec.Code != http.StatusGone {
		t.Fatalf("second GET /ota/%s = %d, want 410", token, rec.Code)
	}
}

func TestAuthGateTokensHistoryAndOpenAPIV1(t *testing.T) {
	app := newTestApp(t, func(c *config.Settings) {
		c.AdminPassword = "secret-admin-password"
		c.AdminUser = "admin"
		c.GitHubClientID = "gh-client-id"
		c.GitHubClientSecret = "gh-client-secret"
		c.GitHubAllowedUsers = "admin"
		c.AutoExtractCode = false
	})

	// Register a custom OpenAPI integration route to verify extensibility
	app.RegisterOpenAPIRoute(openapi.EndpointDoc{
		Method:      http.MethodPost,
		Path:        "/api/v1/integrations/webhook-test",
		Summary:     "Custom third-party platform webhook",
		Description: "Demonstrates adding a new OpenAPI endpoint in Go.",
		Tags:        []string{"Integrations"},
	}, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "platform": "custom"})
	})

	// Register a panicking route to verify global crash protection
	app.RegisterOpenAPIRoute(openapi.EndpointDoc{
		Method:  http.MethodGet,
		Path:    "/api/v1/test-panic",
		Summary: "Panic test",
		Tags:    []string{"Internal"},
	}, func(w http.ResponseWriter, r *http.Request) {
		panic("simulated crash")
	})

	h := app.Handler()

	// 1. Unauthenticated create -> 401
	rec := doJSON(t, h, http.MethodPost, "/api/shares", map[string]any{"text": "blocked"}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated create = %d, want 401", rec.Code)
	}

	// 2. Login via password
	rec = doJSON(t, h, http.MethodPost, "/api/auth/login", map[string]any{
		"username": "admin",
		"password": "secret-admin-password",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d, body=%s", rec.Code, rec.Body.String())
	}
	sessionCookies := rec.Result().Cookies()

	// 3. Create API token
	rec = doJSON(t, h, http.MethodPost, "/api/tokens", map[string]any{"label": "ci-bot"}, nil, sessionCookies...)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create api token = %d, body=%s", rec.Code, rec.Body.String())
	}
	var tokResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &tokResp)
	apiToken := tokResp["token"].(string)
	if !strings.HasPrefix(apiToken, "bfs_") {
		t.Fatalf("expected bfs_ prefix, got %q", apiToken)
	}

	// 4. Use Bearer token with OpenAPI v1 endpoints
	authHeader := map[string]string{"Authorization": "Bearer " + apiToken}
	rec = doJSON(t, h, http.MethodPost, "/api/v1/shares", map[string]any{
		"text":      `{"hello":"openapi"}`,
		"max_reads": 3,
	}, authHeader)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/shares = %d, body=%s", rec.Code, rec.Body.String())
	}
	var v1Share map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &v1Share)
	shareID := v1Share["id"].(string)

	// 5. Inspect endpoint (stateless content analysis)
	rec = doJSON(t, h, http.MethodPost, "/api/v1/inspect", map[string]any{
		"text": `{"key":"value"}`,
	}, authHeader)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/inspect = %d, body=%s", rec.Code, rec.Body.String())
	}
	var inspected map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &inspected)
	detected, _ := inspected["detected"].(map[string]any)
	if detected["kind"] != "json" {
		t.Fatalf("inspect detected.kind = %v, want json", detected["kind"])
	}

	// 6. Managed history: list via v1, delete via v1
	rec = doJSON(t, h, http.MethodGet, "/api/v1/shares", nil, authHeader)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), shareID) {
		t.Fatalf("GET /api/v1/shares = %d, body=%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, h, http.MethodDelete, "/api/v1/shares/"+shareID, nil, authHeader)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/shares/%s = %d, body=%s", shareID, rec.Code, rec.Body.String())
	}

	// 7. OpenAPI spec and Swagger UI docs
	rec = doJSON(t, h, http.MethodGet, "/api/openapi.json", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/openapi.json = %d", rec.Code)
	}
	var spec map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &spec); err != nil {
		t.Fatalf("invalid openapi.json: %v", err)
	}
	if spec["openapi"] != "3.0.3" {
		t.Fatalf("openapi version = %v, want 3.0.3", spec["openapi"])
	}
	paths, _ := spec["paths"].(map[string]any)
	if _, ok := paths["/api/v1/integrations/webhook-test"]; !ok {
		t.Fatalf("custom OpenAPI route missing from /api/openapi.json")
	}

	rec = doJSON(t, h, http.MethodGet, "/api/docs", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "swagger-ui") {
		t.Fatalf("GET /api/docs = %d", rec.Code)
	}

	// 8. Custom integration route works
	rec = doJSON(t, h, http.MethodPost, "/api/v1/integrations/webhook-test", map[string]any{}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("custom route = %d", rec.Code)
	}

	// 9. Panic recovery returns 500 without crashing server
	rec = doJSON(t, h, http.MethodGet, "/api/v1/test-panic", nil, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic route = %d, want 500", rec.Code)
	}
	rec = doJSON(t, h, http.MethodGet, "/api/healthz", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("server unhealthy after panic: %d", rec.Code)
	}
}

func TestSubPathDeploymentInjection(t *testing.T) {
	app := newTestApp(t, func(c *config.Settings) {
		c.PathPrefix = "bfs"
		c.ShareSegment = "d"
		c.FooterHTML = "CUSTOM FOOTER"
	})
	h := app.Handler()

	rec := doJSON(t, h, http.MethodGet, "/bfs/", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /bfs/ = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`window.__BFS_BASE__="/bfs"`,
		`window.__BFS_SHARE_PREFIX__="/bfs/d"`,
		`window.__BFS_API_PREFIX__="/bfs/api"`,
		`CUSTOM FOOTER`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in injected index.html", want)
		}
	}

	rec = doJSON(t, h, http.MethodGet, "/bfs/api/openapi.json", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /bfs/api/openapi.json = %d", rec.Code)
	}
}

func TestCryptoCompatibility(t *testing.T) {
	hash, salt := security.HashExtractCode("AB12CD")
	if !security.VerifyExtractCode("AB12CD", hash, salt) {
		t.Fatalf("PBKDF2 VerifyExtractCode failed for matching code")
	}
	if security.VerifyExtractCode("WRONG1", hash, salt) {
		t.Fatalf("PBKDF2 VerifyExtractCode succeeded for wrong code")
	}

	secret := []byte("0123456789abcdef0123456789abcdef")
	ticket := security.IssueTicket(secret, "share123", 60)
	if !security.VerifyTicket(secret, "share123", ticket) {
		t.Fatalf("VerifyTicket failed")
	}
	if security.VerifyTicket(secret, "other", ticket) {
		t.Fatalf("VerifyTicket accepted wrong share id")
	}
}
