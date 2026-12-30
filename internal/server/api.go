package server

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/huexpub/blob_file_share/internal/analyze"
	"github.com/huexpub/blob_file_share/internal/auth"
	"github.com/huexpub/blob_file_share/internal/security"
	"github.com/huexpub/blob_file_share/internal/service"
)

const MaxBatchFiles = 20

// ---- Helpers ----

func clientIP(r *http.Request) string {
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		return strings.TrimSpace(strings.Split(fwd, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}

func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "127.0.0.1"
	}
	return scheme + "://" + host
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (a *App) checkRate(r *http.Request, bucket string, limit int) error {
	if limit <= 0 {
		limit = a.Settings.RateLimitPerMinute
	}
	if !a.Limiter.Hit(bucket+":"+clientIP(r), limit, time.Minute) {
		return service.NewError("rate_limited", "请求过于频繁，请稍后再试", 429)
	}
	return nil
}

func setShareHeaders(w http.ResponseWriter, share map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if st, ok := share["state"].(string); ok {
		w.Header().Set("X-Share-State", st)
	}
	rem := "-1"
	if v, ok := share["remaining"]; ok && v != nil {
		rem = fmt.Sprintf("%v", v)
	}
	w.Header().Set("X-Share-Remaining", rem)
}

func contentDisposition(fileName string) string {
	var ascii strings.Builder
	for _, r := range fileName {
		if r == '"' {
			continue
		}
		if r > 127 {
			ascii.WriteByte('?')
		} else {
			ascii.WriteRune(r)
		}
	}
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, ascii.String(), url.PathEscape(fileName))
}

func (a *App) unlocked(r *http.Request, shareID string) bool {
	c, err := r.Cookie(security.CookieName(shareID))
	if err != nil {
		return false
	}
	return security.VerifyTicket(a.Service.Secret, shareID, c.Value)
}

func (a *App) sessionSubject(r *http.Request) string {
	c, err := r.Cookie(auth.SessionCookie)
	if err != nil {
		return ""
	}
	return auth.SessionSubject(a.Service.Secret, c.Value)
}

func (a *App) requireAdmin(r *http.Request) (string, error) {
	if !a.Settings.GateEnabled() {
		return "anonymous", nil
	}
	sub := a.sessionSubject(r)
	if sub == "" {
		return "", service.NewError("unauthorized", "需要先登录", 401)
	}
	return sub, nil
}

// requireBearerOrAdmin accepts either a valid Bearer API token or an authenticated session cookie.
func (a *App) requireBearerOrAdmin(r *http.Request) (string, error) {
	if authHdr := r.Header.Get("Authorization"); authHdr != "" {
		parts := strings.SplitN(authHdr, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
			owner := a.Service.ResolveTokenOwner(strings.TrimSpace(parts[1]))
			if owner != "" {
				return owner, nil
			}
			return "", service.NewError("unauthorized", "API token 无效或已被撤销", 401)
		}
	}
	return a.requireAdmin(r)
}

func (a *App) setSessionCookie(w http.ResponseWriter, r *http.Request, subject string) {
	ttl := a.Settings.SessionTTLHours * 3600
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookie,
		Value:    auth.IssueSession(a.Service.Secret, subject, ttl),
		MaxAge:   ttl,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		Path:     "/",
	})
}

func deleteCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:   name,
		Value:  "",
		MaxAge: -1,
		Path:   "/",
	})
}

// ---- API Dispatcher ----

func (a *App) dispatchAPI(w http.ResponseWriter, r *http.Request, sub string) {
	switch {
	// OpenAPI docs & spec
	case sub == "/openapi.json" && r.Method == http.MethodGet:
		a.OpenAPI.ServeOpenAPIJSON(a.Settings)(w, r)
		return
	case (sub == "/docs" || sub == "/docs/") && r.Method == http.MethodGet:
		a.OpenAPI.ServeDocsHTML(a.Settings)(w, r)
		return

	// System
	case sub == "/healthz" && r.Method == http.MethodGet:
		a.handleHealthz(w, r)
		return
	case sub == "/limits" && r.Method == http.MethodGet:
		a.handleLimits(w, r)
		return

	// Analyze & Render
	case sub == "/render/markdown" && r.Method == http.MethodPost:
		a.handleRenderMarkdown(w, r)
		return
	case (sub == "/inspect" || sub == "/v1/inspect") && r.Method == http.MethodPost:
		a.handleInspect(w, r)
		return

	// Auth
	case sub == "/auth/session" && r.Method == http.MethodGet:
		a.handleAuthSession(w, r)
		return
	case sub == "/auth/login" && r.Method == http.MethodPost:
		a.handleAuthLogin(w, r)
		return
	case sub == "/auth/logout" && r.Method == http.MethodPost:
		a.handleAuthLogout(w, r)
		return
	case sub == "/auth/github/start" && r.Method == http.MethodGet:
		a.handleGitHubStart(w, r)
		return
	case sub == "/auth/github/callback" && r.Method == http.MethodGet:
		a.handleGitHubCallback(w, r)
		return
	case sub == "/auth/gitea/start" && r.Method == http.MethodGet:
		a.handleGiteaStart(w, r)
		return
	case sub == "/auth/gitea/callback" && r.Method == http.MethodGet:
		a.handleGiteaCallback(w, r)
		return

	// Tokens
	case sub == "/tokens" && r.Method == http.MethodGet:
		a.handleListTokens(w, r)
		return
	case sub == "/tokens" && r.Method == http.MethodPost:
		a.handleCreateToken(w, r)
		return
	case sub == "/tokens" && r.Method == http.MethodDelete:
		a.handleRevokeTokens(w, r)
		return

	// Shares static paths (must precede /shares/{id})
	case sub == "/shares" && r.Method == http.MethodPost:
		a.handleCreateShare(w, r)
		return
	case sub == "/shares/batch" && r.Method == http.MethodPost:
		a.handleBatchShare(w, r)
		return
	case sub == "/shares/mine" && r.Method == http.MethodGet:
		a.handleOwnedShares(w, r)
		return
	case sub == "/shares/mine" && r.Method == http.MethodDelete:
		a.handleClearOwnedShares(w, r)
		return
	case sub == "/shares/status" && r.Method == http.MethodPost:
		a.handleSharesStatus(w, r)
		return

	// OpenAPI v1 platform integration routes
	case sub == "/v1/shares" && r.Method == http.MethodPost:
		a.handleV1CreateShare(w, r)
		return
	case sub == "/v1/shares" && r.Method == http.MethodGet:
		a.handleV1ListShares(w, r)
		return
	case strings.HasPrefix(sub, "/v1/shares/"):
		shareID := strings.TrimPrefix(sub, "/v1/shares/")
		if shareID != "" && !strings.Contains(shareID, "/") {
			if r.Method == http.MethodGet {
				a.handleShareMeta(w, r, shareID)
				return
			}
			if r.Method == http.MethodDelete {
				a.handleV1DeleteShare(w, r, shareID)
				return
			}
		}
	}

	// Parameterized /shares/{id}/...
	if strings.HasPrefix(sub, "/shares/") {
		rest := strings.TrimPrefix(sub, "/shares/")
		parts := strings.Split(rest, "/")
		shareID := parts[0]
		if shareID == "" {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found", "message": "接口不存在"})
			return
		}
		switch len(parts) {
		case 1:
			switch r.Method {
			case http.MethodGet:
				a.handleShareMeta(w, r, shareID)
				return
			case http.MethodDelete:
				a.handleDeleteOwnedShare(w, r, shareID)
				return
			}
		case 2:
			action := parts[1]
			switch {
			case action == "unlock" && r.Method == http.MethodPost:
				a.handleUnlock(w, r, shareID)
				return
			case action == "claim" && r.Method == http.MethodPost:
				a.handleClaim(w, r, shareID)
				return
			case action == "commit" && r.Method == http.MethodPost:
				a.handleCommit(w, r, shareID)
				return
			case action == "content" && r.Method == http.MethodGet:
				a.handleShareContent(w, r, shareID)
				return
			case action == "render" && r.Method == http.MethodGet:
				a.handleShareRender(w, r, shareID)
				return
			case action == "download" && r.Method == http.MethodGet:
				a.handleShareDownload(w, r, shareID)
				return
			case action == "burn" && r.Method == http.MethodPost:
				a.handleBurn(w, r, shareID)
				return
			case action == "manage" && r.Method == http.MethodGet:
				a.handleManage(w, r, shareID)
				return
			case action == "ota" && r.Method == http.MethodPost:
				a.handleCreateOTA(w, r, shareID)
				return
			}
		case 3:
			if parts[1] == "file" && r.Method == http.MethodGet {
				idx, err := strconv.Atoi(parts[2])
				if err != nil {
					writeError(w, service.NewError("bad_param", "文件索引无效", 400))
					return
				}
				a.handleShareFile(w, r, shareID, idx)
				return
			}
		}
	}

	writeJSON(w, http.StatusNotFound, map[string]any{
		"error":   "not_found",
		"message": "接口不存在",
	})
}

// ---- System Handlers ----

func (a *App) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"service":      "bfs",
		"version":      Version,
		"prefix":       a.Settings.Prefix(),
		"share_prefix": a.Settings.SharePrefix(),
	})
}

func (a *App) handleLimits(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"max_file_bytes":    a.Settings.MaxFileBytes,
		"max_text_bytes":    a.Settings.MaxTextBytes,
		"default_ttl_hours": a.Settings.DefaultTTLHours,
		"max_ttl_hours":     a.Settings.MaxTTLHours,
		"default_max_reads": a.Settings.DefaultMaxReads,
		"max_reads":         a.Settings.MaxReadsLimit,
		"ota_default_uses":  a.Settings.OTADefaultUses,
		"prefix":            a.Settings.Prefix(),
		"share_prefix":      a.Settings.SharePrefix(),
	})
}

// ---- Auth Handlers ----

func (a *App) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	sub := a.sessionSubject(r)
	var subVal any
	if sub != "" {
		subVal = sub
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"gate":              a.Settings.GateEnabled(),
		"authenticated":     sub != "" || !a.Settings.GateEnabled(),
		"subject":           subVal,
		"username_required": a.Settings.AdminUser != "",
		"methods": map[string]any{
			"password": a.Settings.AdminPassword != "",
			"github":   a.Settings.GitHubReady(),
			"gitea":    a.Settings.GiteaReady(),
			"oauth":    a.Settings.OAuthEnabled(),
		},
		"login_path": a.Settings.LoginPath(),
	})
}

func (a *App) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body, 16*1024); err != nil {
		writeError(w, err)
		return
	}
	if len(body.Password) > 512 {
		writeError(w, service.NewError("bad_request", "密码过长", 422))
		return
	}
	if !a.Settings.GateEnabled() {
		writeError(w, service.NewError("gate_disabled", "服务未开启登录", 400))
		return
	}
	if a.Settings.AdminPassword == "" {
		writeError(w, service.NewError("password_disabled", "未配置密码登录，请用 GitHub 登录", 400))
		return
	}
	if err := a.checkRate(r, "login", 10); err != nil {
		writeError(w, err)
		return
	}
	if !auth.CheckPassword(a.Settings, body.Username, body.Password) {
		writeError(w, service.NewError("bad_credentials", "用户名或密码不正确", 401))
		return
	}
	subject := auth.PasswordSubject(a.Settings)
	a.setSessionCookie(w, r, subject)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "subject": subject})
}

func (a *App) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	deleteCookie(w, auth.SessionCookie)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *App) handleGitHubStart(w http.ResponseWriter, r *http.Request) {
	if !a.Settings.GitHubReady() {
		writeError(w, service.NewError("github_disabled", "未配置 GitHub 登录", 400))
		return
	}
	state := auth.NewState(a.Service.Secret)
	redirectURI := a.Settings.ExternalURL(requestBaseURL(r), a.Settings.OAuthCallbackPath())
	http.SetCookie(w, &http.Cookie{
		Name:     auth.StateCookie,
		Value:    state,
		MaxAge:   600,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		Path:     "/",
	})
	http.Redirect(w, r, auth.AuthorizeURL(a.Settings, redirectURI, state), http.StatusFound)
}

func (a *App) handleGitHubCallback(w http.ResponseWriter, r *http.Request) {
	loginURL := a.Settings.LoginPath()
	q := r.URL.Query()
	if q.Get("error") != "" {
		http.Redirect(w, r, loginURL+"?error=denied", http.StatusFound)
		return
	}
	state := q.Get("state")
	cookieState := ""
	if c, err := r.Cookie(auth.StateCookie); err == nil {
		cookieState = c.Value
	}
	if !auth.VerifyState(a.Service.Secret, state) || state != cookieState {
		http.Redirect(w, r, loginURL+"?error=state", http.StatusFound)
		return
	}
	redirectURI := a.Settings.ExternalURL(requestBaseURL(r), a.Settings.OAuthCallbackPath())
	login, err := a.OAuth.ExchangeGitHub(a.Settings, q.Get("code"), redirectURI)
	if err != nil {
		http.Redirect(w, r, loginURL+"?error=oauth", http.StatusFound)
		return
	}
	if !auth.AuthorizedGitHubUser(a.Settings, login) {
		http.Redirect(w, r, loginURL+"?error=not_allowed", http.StatusFound)
		return
	}
	a.setSessionCookie(w, r, "github:"+login)
	deleteCookie(w, auth.StateCookie)
	target := "/"
	if p := a.Settings.Prefix(); p != "" {
		target = p + "/"
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (a *App) handleGiteaStart(w http.ResponseWriter, r *http.Request) {
	if !a.Settings.GiteaReady() {
		writeError(w, service.NewError("gitea_disabled", "未配置 Gitea 登录", 400))
		return
	}
	state := auth.NewState(a.Service.Secret)
	redirectURI := a.Settings.ExternalURL(requestBaseURL(r), a.Settings.GiteaCallbackPath())
	http.SetCookie(w, &http.Cookie{
		Name:     auth.StateCookie,
		Value:    state,
		MaxAge:   600,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		Path:     "/",
	})
	http.Redirect(w, r, auth.GiteaAuthorizeURL(a.Settings, redirectURI, state), http.StatusFound)
}

func (a *App) handleGiteaCallback(w http.ResponseWriter, r *http.Request) {
	loginURL := a.Settings.LoginPath()
	q := r.URL.Query()
	if q.Get("error") != "" {
		http.Redirect(w, r, loginURL+"?error=denied", http.StatusFound)
		return
	}
	state := q.Get("state")
	cookieState := ""
	if c, err := r.Cookie(auth.StateCookie); err == nil {
		cookieState = c.Value
	}
	if !auth.VerifyState(a.Service.Secret, state) || state != cookieState {
		http.Redirect(w, r, loginURL+"?error=state", http.StatusFound)
		return
	}
	redirectURI := a.Settings.ExternalURL(requestBaseURL(r), a.Settings.GiteaCallbackPath())
	login, err := a.OAuth.ExchangeGitea(a.Settings, q.Get("code"), redirectURI)
	if err != nil {
		http.Redirect(w, r, loginURL+"?error=oauth", http.StatusFound)
		return
	}
	a.setSessionCookie(w, r, "gitea:"+login)
	deleteCookie(w, auth.StateCookie)
	target := "/"
	if p := a.Settings.Prefix(); p != "" {
		target = p + "/"
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// ---- Analyze / Render Handlers ----

func (a *App) handleRenderMarkdown(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	if err := decodeJSON(r, &body, 512*1024+4096); err != nil {
		writeError(w, err)
		return
	}
	if len(body.Text) > 512*1024 {
		writeError(w, service.NewError("too_large", "Markdown 内容超过 512 KB 上限", 413))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"html": analyze.RenderMarkdown(body.Text),
	})
}

func (a *App) handleInspect(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text     string  `json:"text"`
		Force    *string `json:"force"`
		Render   *bool   `json:"render"`
		Filename *string `json:"filename"`
	}
	if err := decodeJSON(r, &body, 4*1024*1024+4096); err != nil {
		writeError(w, err)
		return
	}
	text := analyze.Normalize(body.Text)
	if strings.TrimSpace(text) == "" {
		writeError(w, service.NewError("empty", "内容为空", 400))
		return
	}
	filename, force := "", ""
	if body.Filename != nil {
		filename = *body.Filename
	}
	if body.Force != nil {
		force = *body.Force
	}
	res := analyze.AnalyzeSafe(text, filename, force, analyze.DefaultAnalyzeTimeout)

	kinds := make([]map[string]string, 0, len(analyze.KindOrder))
	for _, k := range analyze.KindOrder {
		if k == analyze.KindImage || k == analyze.KindBinary {
			continue
		}
		kinds = append(kinds, map[string]string{
			"kind":  k,
			"label": analyze.KindLabels[k],
		})
	}

	payload := map[string]any{
		"detected": res.ToMap(),
		"kinds":    kinds,
	}
	shouldRender := true
	if body.Render != nil {
		shouldRender = *body.Render
	}
	if shouldRender {
		const previewLimit = 200 * 1024
		preview := text
		truncated := false
		if len(preview) > previewLimit {
			preview = preview[:previewLimit]
			truncated = true
		}
		payload["html"] = analyze.RenderHTMLSafe(preview, res)
		payload["truncated"] = truncated
	}
	writeJSON(w, http.StatusOK, payload)
}

// ---- Token Handlers ----

func (a *App) handleListTokens(w http.ResponseWriter, r *http.Request) {
	admin, err := a.requireAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if !a.Settings.OAuthEnabled() {
		writeError(w, service.NewError("oauth_required", "API token 需要启用 OAuth 登录", 403))
		return
	}
	items, err := a.Service.ListTokens(admin)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"owner": admin,
		"items": items,
		"max":   service.MaxTokensPerOwner,
	})
}

func (a *App) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	admin, err := a.requireAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if !a.Settings.OAuthEnabled() {
		writeError(w, service.NewError("oauth_required", "API token 需要启用 OAuth 登录", 403))
		return
	}
	var body struct {
		Label string `json:"label"`
	}
	if err := decodeJSON(r, &body, 4096); err != nil {
		writeError(w, err)
		return
	}
	if len(body.Label) > 64 {
		writeError(w, service.NewError("bad_param", "label 不能超过 64 字符", 422))
		return
	}
	created, err := a.Service.CreateToken(admin, body.Label)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (a *App) handleRevokeTokens(w http.ResponseWriter, r *http.Request) {
	admin, err := a.requireAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if !a.Settings.OAuthEnabled() {
		writeError(w, service.NewError("oauth_required", "API token 需要启用 OAuth 登录", 403))
		return
	}
	var label *string
	if r.URL.Query().Has("label") {
		v := r.URL.Query().Get("label")
		label = &v
	}
	n, err := a.Service.RevokeTokens(admin, label)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": n})
}

// ---- Share Creation & Batch Upload ----

func parseIntField(v string) (*int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return nil, service.NewError("bad_param", "数值参数格式不正确", 400)
	}
	return &n, nil
}

func parseBoolField(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}

func (a *App) createShareCommon(w http.ResponseWriter, r *http.Request, owner string, isV1 bool) {
	if err := a.checkRate(r, "create", 0); err != nil {
		writeError(w, err)
		return
	}
	if owner == "anonymous" {
		owner = ""
	}
	ct := r.Header.Get("Content-Type")
	base := requestBaseURL(r)

	var created *service.Created
	var err error
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeError(w, service.NewError("bad_request", "解析表单失败", 400))
			return
		}
		defer func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		}()
		fhs := r.MultipartForm.File["file"]
		rawText := strings.TrimSpace(r.FormValue("text"))
		if len(fhs) == 0 && rawText == "" {
			writeError(w, service.NewError("no_file", "至少需要一个 file 字段或 text 字段", 400))
			return
		}
		ttl, err := parseIntField(r.FormValue("ttl_hours"))
		if err != nil {
			writeError(w, err)
			return
		}
		maxReads, err := parseIntField(r.FormValue("max_reads"))
		if err != nil {
			writeError(w, err)
			return
		}
		var inputs []service.FileInput
		var closers []io.Closer
		for _, fh := range fhs {
			f, openErr := fh.Open()
			if openErr != nil {
				for _, c := range closers {
					_ = c.Close()
				}
				writeError(w, openErr)
				return
			}
			closers = append(closers, f)
			name := fh.Filename
			if name == "" {
				name = "download.bin"
			}
			ftype := fh.Header.Get("Content-Type")
			if ftype == "" {
				ftype = "application/octet-stream"
			}
			inputs = append(inputs, service.FileInput{
				FileName:    name,
				Reader:      f,
				ContentType: ftype,
			})
		}
		created, err = a.Service.CreateBundle(service.BundleOpts{
			Text:        r.FormValue("text"),
			Files:       inputs,
			TTLHours:    ttl,
			MaxReads:    maxReads,
			ExtractCode: strings.TrimSpace(r.FormValue("extract_code")),
			NoCode:      parseBoolField(r.FormValue("no_code")),
			Kind:        strings.TrimSpace(r.FormValue("kind")),
			IP:          clientIP(r),
			BaseURL:     base,
			OwnerID:     owner,
		})
		for _, c := range closers {
			_ = c.Close()
		}
		if err != nil {
			writeError(w, err)
			return
		}
	} else {
		var body struct {
			Text        string  `json:"text"`
			TTLHours    *int    `json:"ttl_hours"`
			MaxReads    *int    `json:"max_reads"`
			ExtractCode *string `json:"extract_code"`
			NoCode      bool    `json:"no_code"`
			Kind        *string `json:"kind"`
		}
		if err := decodeJSON(r, &body, a.Settings.MaxTextBytes+64*1024); err != nil {
			writeError(w, err)
			return
		}
		if body.Text == "" {
			writeError(w, service.NewError("empty", "内容不能为空", 422))
			return
		}
		ec, kind := "", ""
		if body.ExtractCode != nil {
			ec = *body.ExtractCode
		}
		if body.Kind != nil {
			kind = *body.Kind
		}
		created, err = a.Service.CreateBundle(service.BundleOpts{
			Text:        body.Text,
			TTLHours:    body.TTLHours,
			MaxReads:    body.MaxReads,
			ExtractCode: ec,
			NoCode:      body.NoCode,
			Kind:        kind,
			IP:          clientIP(r),
			BaseURL:     base,
			OwnerID:     owner,
		})
		if err != nil {
			writeError(w, err)
			return
		}
	}

	payload := make(map[string]any, len(created.Share)+4)
	for k, v := range created.Share {
		payload[k] = v
	}
	payload["manage_token"] = created.ManageToken
	payload["extract_code"] = created.ExtractCode
	payload["limits"] = map[string]any{
		"max_file_bytes": a.Settings.MaxFileBytes,
		"max_text_bytes": a.Settings.MaxTextBytes,
		"max_ttl_hours":  a.Settings.MaxTTLHours,
		"max_reads":      a.Settings.MaxReadsLimit,
	}
	if isV1 {
		payload["message"] = shareMessage(payload)
	}
	writeJSON(w, http.StatusCreated, payload)
}

func (a *App) handleCreateShare(w http.ResponseWriter, r *http.Request) {
	admin, err := a.requireAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	a.createShareCommon(w, r, admin, false)
}

func (a *App) handleV1CreateShare(w http.ResponseWriter, r *http.Request) {
	owner, err := a.requireBearerOrAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	a.createShareCommon(w, r, owner, true)
}

func (a *App) handleV1ListShares(w http.ResponseWriter, r *http.Request) {
	owner, err := a.requireBearerOrAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if owner == "" || owner == "anonymous" {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}})
		return
	}
	items, err := a.Service.ListOwnedShares([]string{owner}, requestBaseURL(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"owner": owner, "items": items})
}

func (a *App) handleV1DeleteShare(w http.ResponseWriter, r *http.Request, shareID string) {
	owner, err := a.requireBearerOrAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if owner == "" || owner == "anonymous" {
		writeError(w, service.NewError("forbidden", "需要身份凭证", 403))
		return
	}
	snap, err := a.Service.BurnOwnedShare([]string{owner}, shareID, clientIP(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (a *App) handleBatchShare(w http.ResponseWriter, r *http.Request) {
	if !a.Settings.OAuthEnabled() {
		writeError(w, service.NewError("oauth_required", "CI 上传需要启用 OAuth 登录（GitHub 或 Gitea）", 403))
		return
	}
	authHdr := r.Header.Get("Authorization")
	parts := strings.SplitN(authHdr, " ", 2)
	owner := ""
	if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
		owner = a.Service.ResolveTokenOwner(strings.TrimSpace(parts[1]))
	}
	if owner == "" {
		writeError(w, service.NewError("unauthorized", "API token 无效或已被撤销", 401))
		return
	}
	if err := a.checkRate(r, "api_batch", 0); err != nil {
		writeError(w, err)
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, service.NewError("bad_request", "解析表单失败", 400))
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	fhs := r.MultipartForm.File["file"]
	if len(fhs) == 0 {
		writeError(w, service.NewError("no_file", "至少上传一个 file 字段", 400))
		return
	}
	if len(fhs) > MaxBatchFiles {
		writeError(w, service.NewError("too_many_files", fmt.Sprintf("一次最多上传 %d 个文件", MaxBatchFiles), 413))
		return
	}

	ttl, err := parseIntField(r.FormValue("ttl_hours"))
	if err != nil {
		writeError(w, err)
		return
	}
	if ttl == nil {
		v := a.Settings.APIDefaultTTLHours
		ttl = &v
	}
	maxReads, err := parseIntField(r.FormValue("max_reads"))
	if err != nil {
		writeError(w, err)
		return
	}
	if maxReads == nil {
		v := -1
		maxReads = &v
	}

	var inputs []service.FileInput
	var closers []io.Closer
	for _, fh := range fhs {
		f, openErr := fh.Open()
		if openErr != nil {
			for _, c := range closers {
				_ = c.Close()
			}
			writeError(w, openErr)
			return
		}
		closers = append(closers, f)
		name := fh.Filename
		if name == "" {
			name = "download.bin"
		}
		ftype := fh.Header.Get("Content-Type")
		if ftype == "" {
			ftype = "application/octet-stream"
		}
		inputs = append(inputs, service.FileInput{
			FileName:    name,
			Reader:      f,
			ContentType: ftype,
		})
	}
	created, err := a.Service.CreateBundle(service.BundleOpts{
		Files:       inputs,
		TTLHours:    ttl,
		MaxReads:    maxReads,
		ExtractCode: strings.TrimSpace(r.FormValue("extract_code")),
		NoCode:      parseBoolField(r.FormValue("no_code")),
		IP:          clientIP(r),
		BaseURL:     requestBaseURL(r),
		OwnerID:     owner,
	})
	for _, c := range closers {
		_ = c.Close()
	}
	if err != nil {
		writeError(w, err)
		return
	}
	share := make(map[string]any, len(created.Share)+2)
	for k, v := range created.Share {
		share[k] = v
	}
	share["manage_token"] = created.ManageToken
	share["extract_code"] = created.ExtractCode
	writeJSON(w, http.StatusCreated, map[string]any{
		"share":   share,
		"message": shareMessage(share),
		"owner":   owner,
	})
}

func shareMessage(share map[string]any) string {
	count, _ := share["file_count"].(int)
	urlStr, _ := share["url"].(string)
	var lines []string
	if count > 1 {
		var names []string
		if files, ok := share["files"].([]map[string]any); ok {
			for _, f := range files {
				if n, ok := f["file_name"].(string); ok {
					names = append(names, n)
				}
			}
		}
		lines = append(lines, fmt.Sprintf("我分享给你一个包含 %d 个文件的分享：", count), urlStr)
		if len(names) > 0 {
			lines = append(lines, "（"+strings.Join(names, "、")+"）")
		}
	} else {
		name, _ := share["file_name"].(string)
		if name == "" {
			if det, ok := share["detected"].(map[string]any); ok {
				name, _ = det["kind_label"].(string)
			}
		}
		label := "一段内容"
		if count == 1 && name != "" {
			label = fmt.Sprintf("一个文件（%s）", name)
		}
		lines = append(lines, fmt.Sprintf("我分享给你%s：", label), urlStr)
	}
	if ec, ok := share["extract_code"].(*string); ok && ec != nil && *ec != "" {
		lines = append(lines, "分享码 "+*ec)
	} else if ecStr, ok := share["extract_code"].(string); ok && ecStr != "" {
		lines = append(lines, "分享码 "+ecStr)
	}
	if mr, ok := share["max_reads"].(int); ok && mr == 1 {
		lines = append(lines, "阅后即焚，打开看完就没了。")
	}
	return strings.Join(lines, "\n")
}

// ---- History & Status Handlers ----

func (a *App) handleOwnedShares(w http.ResponseWriter, r *http.Request) {
	admin, err := a.requireAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if !a.Settings.OAuthEnabled() {
		writeError(w, service.NewError("managed_history_disabled", "未启用 OAuth 登录", 403))
		return
	}
	items, err := a.Service.ListOwnedShares([]string{admin}, requestBaseURL(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"managed": true,
		"owner":   admin,
		"items":   items,
	})
}

func (a *App) handleClearOwnedShares(w http.ResponseWriter, r *http.Request) {
	admin, err := a.requireAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if !a.Settings.OAuthEnabled() {
		writeError(w, service.NewError("managed_history_disabled", "未启用 OAuth 登录", 403))
		return
	}
	n, err := a.Service.ClearOwnedShares([]string{admin}, clientIP(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"burned": n})
}

func (a *App) handleDeleteOwnedShare(w http.ResponseWriter, r *http.Request, shareID string) {
	admin, err := a.requireAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if !a.Settings.OAuthEnabled() {
		writeError(w, service.NewError("managed_history_disabled", "未启用 OAuth 登录", 403))
		return
	}
	snap, err := a.Service.BurnOwnedShare([]string{admin}, shareID, clientIP(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (a *App) handleSharesStatus(w http.ResponseWriter, r *http.Request) {
	admin, err := a.requireAdmin(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := decodeJSON(r, &body, 64*1024); err != nil {
		writeError(w, err)
		return
	}
	if len(body.IDs) > 200 {
		writeError(w, service.NewError("bad_param", "一次最多查询 200 条", 422))
		return
	}
	var owners []string
	if a.Settings.OAuthEnabled() {
		owners = []string{admin}
	}
	items, err := a.Service.StatusItems(owners, body.IDs)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// ---- Read / Unlock / Claim / Commit / Download Handlers ----

func (a *App) handleShareMeta(w http.ResponseWriter, r *http.Request, shareID string) {
	share, err := a.Service.Peek(shareID, requestBaseURL(r))
	if err != nil {
		writeError(w, err)
		return
	}
	share["unlocked"] = a.unlocked(r, shareID)
	writeJSON(w, http.StatusOK, share)
}

func (a *App) handleUnlock(w http.ResponseWriter, r *http.Request, shareID string) {
	var body struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(r, &body, 4096); err != nil {
		writeError(w, err)
		return
	}
	if err := a.checkRate(r, "unlock:"+shareID, 10); err != nil {
		writeError(w, err)
		return
	}
	res, err := a.Service.OpenShare(shareID, service.OpenOpts{
		Code:    body.Code,
		Consume: false,
		IP:      clientIP(r),
		BaseURL: requestBaseURL(r),
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if res.File != nil {
		a.Service.Release(res.File)
	}
	ttl := a.Settings.AccessTTLMinutes * 60
	ticket := security.IssueTicket(a.Service.Secret, shareID, ttl)
	http.SetCookie(w, &http.Cookie{
		Name:     security.CookieName(shareID),
		Value:    ticket,
		MaxAge:   ttl,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPS(r),
		Path:     "/",
	})
	res.View["unlocked"] = true
	writeJSON(w, http.StatusOK, res.View)
}

func serveStagedFile(w http.ResponseWriter, r *http.Request, svc *service.Service, fp *service.FilePayload) {
	defer svc.Release(fp)
	w.Header().Set("Content-Type", fp.ContentType)
	http.ServeFile(w, r, fp.Path)
}

func (a *App) handleClaim(w http.ResponseWriter, r *http.Request, shareID string) {
	res, err := a.Service.Claim(shareID, service.OpenOpts{
		Code:     r.URL.Query().Get("code"),
		Verified: a.unlocked(r, shareID),
		IP:       clientIP(r),
		BaseURL:  requestBaseURL(r),
	})
	if err != nil {
		writeError(w, err)
		return
	}

	setShareHeaders(w, res.View)
	w.Header().Set("X-Claim-Token", res.ClaimToken)

	if res.File != nil {
		w.Header().Set("Content-Disposition", "inline")
		serveStagedFile(w, r, a.Service, res.File)
		return
	}
	if res.Text == nil {
		txt, _ := a.Service.TextOf(shareID)
		writeJSON(w, http.StatusOK, map[string]any{
			"manifest": true,
			"share":    res.View,
			"text":     txt,
			"files":    res.View["files"],
		})
		return
	}
	if ct, ok := res.View["content_type"].(string); ok && ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(*res.Text))
}

func (a *App) handleShareFile(w http.ResponseWriter, r *http.Request, shareID string, idx int) {
	q := r.URL.Query()
	base := requestBaseURL(r)
	view, err := a.Service.Peek(shareID, base)
	if err != nil {
		writeError(w, err)
		return
	}
	hasCode, _ := view["has_extract_code"].(bool)
	live, _ := a.Service.IsLive(shareID)
	verified := a.unlocked(r, shareID) || a.Service.VerifyClaim(shareID, q.Get("claim_token")) || (!hasCode && live)
	if !verified {
		res, err := a.Service.OpenShare(shareID, service.OpenOpts{
			Code:    q.Get("code"),
			Consume: false,
			IP:      clientIP(r),
			BaseURL: base,
		})
		if err != nil {
			writeError(w, err)
			return
		}
		if res.File != nil {
			a.Service.Release(res.File)
		}
		view = res.View
	}
	fp, err := a.Service.StageFile(shareID, idx)
	if err != nil {
		writeError(w, err)
		return
	}
	setShareHeaders(w, view)
	if parseBoolField(q.Get("inline")) {
		w.Header().Set("Content-Disposition", "inline")
	} else {
		w.Header().Set("Content-Disposition", contentDisposition(fp.FileName))
	}
	serveStagedFile(w, r, a.Service, fp)
}

func (a *App) handleCommit(w http.ResponseWriter, r *http.Request, shareID string) {
	token := r.URL.Query().Get("claim_token")
	if token == "" {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
		var payload map[string]any
		if json.Unmarshal(raw, &payload) == nil {
			if t, ok := payload["claim_token"].(string); ok {
				token = t
			}
		}
	}
	if token == "" {
		writeError(w, service.NewError("bad_request", "缺少 claim_token", 400))
		return
	}
	view, err := a.Service.Commit(shareID, token, clientIP(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (a *App) handleShareContent(w http.ResponseWriter, r *http.Request, shareID string) {
	base := requestBaseURL(r)
	peeked, err := a.Service.Peek(shareID, base)
	if err != nil {
		writeError(w, err)
		return
	}
	if peeked["kind"] != "text" {
		writeError(w, service.NewError("wrong_kind", "这不是文本分享", 400))
		return
	}
	res, err := a.Service.OpenShare(shareID, service.OpenOpts{
		Code:     r.URL.Query().Get("code"),
		Consume:  true,
		Verified: a.unlocked(r, shareID),
		IP:       clientIP(r),
		BaseURL:  base,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	setShareHeaders(w, res.View)
	if ct, ok := res.View["content_type"].(string); ok && ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.WriteHeader(http.StatusOK)
	if res.Text != nil {
		_, _ = w.Write([]byte(*res.Text))
	}
}

func (a *App) handleShareRender(w http.ResponseWriter, r *http.Request, shareID string) {
	res, err := a.Service.OpenShare(shareID, service.OpenOpts{
		Code:     r.URL.Query().Get("code"),
		Consume:  true,
		Verified: a.unlocked(r, shareID),
		IP:       clientIP(r),
		BaseURL:  requestBaseURL(r),
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if res.File != nil {
		a.Service.Release(res.File)
		writeError(w, service.NewError("wrong_kind", "这是文件分享，请走下载", 400))
		return
	}
	rawText := ""
	if res.Text != nil {
		rawText = *res.Text
	}
	text := analyze.Normalize(rawText)
	detKind, detLang := "", ""
	if det, ok := res.View["detected"].(map[string]any); ok {
		detKind, _ = det["kind"].(string)
		detLang, _ = det["language"].(string)
	}
	analysis := analyze.AnalyzeSafe(text, "", detKind, analyze.DefaultAnalyzeTimeout)
	if detLang != "" && analysis.Kind == analyze.KindCode {
		analysis.Language = detLang
	}
	var textField any
	if len(text) <= 2*1024*1024 {
		textField = text
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"share":    res.View,
		"detected": analysis.ToMap(),
		"html":     analyze.RenderHTMLSafe(text, analysis),
		"text":     textField,
	})
}

func (a *App) handleShareDownload(w http.ResponseWriter, r *http.Request, shareID string) {
	q := r.URL.Query()
	base := requestBaseURL(r)
	peeked, err := a.Service.Peek(shareID, base)
	if err != nil {
		writeError(w, err)
		return
	}
	hasCode, _ := peeked["has_extract_code"].(bool)
	live, _ := a.Service.IsLive(shareID)
	verified := a.unlocked(r, shareID) || a.Service.VerifyClaim(shareID, q.Get("claim_token")) || (!hasCode && live)

	res, err := a.Service.OpenShare(shareID, service.OpenOpts{
		Code:     q.Get("code"),
		Consume:  true,
		Verified: verified,
		IP:       clientIP(r),
		BaseURL:  base,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if res.File != nil {
		setShareHeaders(w, res.View)
		if parseBoolField(q.Get("inline")) {
			w.Header().Set("Content-Disposition", "inline")
		} else {
			w.Header().Set("Content-Disposition", contentDisposition(res.File.FileName))
		}
		serveStagedFile(w, r, a.Service, res.File)
		return
	}
	if len(res.Files) > 0 || res.Text == nil {
		a.serveZipBundle(w, r, res)
		return
	}
	setShareHeaders(w, res.View)
	if ct, ok := res.View["content_type"].(string); ok && ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	fname, _ := res.View["file_name"].(string)
	if fname == "" {
		fname = shareID + ".txt"
	}
	w.Header().Set("Content-Disposition", contentDisposition(fname))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(*res.Text))
}

func uniqueName(used map[string]struct{}, name string) string {
	cand := name
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	suffix := 2
	for {
		key := strings.ToLower(cand)
		if _, exists := used[key]; !exists {
			used[key] = struct{}{}
			return cand
		}
		if ext != "" {
			cand = fmt.Sprintf("%s-%d%s", stem, suffix, ext)
		} else {
			cand = fmt.Sprintf("%s-%d", name, suffix)
		}
		suffix++
	}
}

func (a *App) serveZipBundle(w http.ResponseWriter, r *http.Request, res *service.OpenResult) {
	defer func() {
		for _, fp := range res.Files {
			a.Service.Release(fp)
		}
	}()
	view := res.View
	shareID, _ := view["id"].(string)
	if err := os.MkdirAll(a.Settings.TmpDir(), 0o755); err != nil {
		writeError(w, err)
		return
	}
	archivePath := filepath.Join(a.Settings.TmpDir(), "send-"+security.TokenHex(8)+".zip")
	f, err := os.Create(archivePath)
	if err != nil {
		writeError(w, err)
		return
	}
	defer os.Remove(archivePath)

	zw := zip.NewWriter(f)
	if res.Text != nil && *res.Text != "" {
		if entry, err := zw.Create("content.txt"); err == nil {
			_, _ = entry.Write([]byte(*res.Text))
		}
	}
	used := make(map[string]struct{})
	for _, fp := range res.Files {
		src, err := os.Open(fp.Path)
		if err != nil {
			_ = zw.Close()
			_ = f.Close()
			writeError(w, err)
			return
		}
		name := fp.FileName
		if name == "" {
			name = "file"
		}
		baseName := name
		for n := 2; ; n++ {
			if _, exists := used[name]; !exists {
				used[name] = struct{}{}
				break
			}
			ext := filepath.Ext(baseName)
			stem := strings.TrimSuffix(baseName, ext)
			name = fmt.Sprintf("%s-%d%s", stem, n, ext)
		}
		entry, err := zw.Create(name)
		if err != nil {
			_ = src.Close()
			_ = zw.Close()
			_ = f.Close()
			writeError(w, err)
			return
		}
		_, copyErr := io.Copy(entry, src)
		_ = src.Close()
		if copyErr != nil {
			_ = zw.Close()
			_ = f.Close()
			writeError(w, copyErr)
			return
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		writeError(w, err)
		return
	}
	if err := f.Close(); err != nil {
		writeError(w, err)
		return
	}
	setShareHeaders(w, view)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", contentDisposition(shareID+".zip"))
	http.ServeFile(w, r, archivePath)
}

func (a *App) handleBurn(w http.ResponseWriter, r *http.Request, shareID string) {
	if _, err := a.requireAdmin(r); err != nil {
		writeError(w, err)
		return
	}
	var body struct {
		ManageToken string `json:"manage_token"`
	}
	if err := decodeJSON(r, &body, 4096); err != nil {
		writeError(w, err)
		return
	}
	view, err := a.Service.Burn(shareID, body.ManageToken, clientIP(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (a *App) handleManage(w http.ResponseWriter, r *http.Request, shareID string) {
	if _, err := a.requireAdmin(r); err != nil {
		writeError(w, err)
		return
	}
	token := r.URL.Query().Get("manage_token")
	data, err := a.Service.Stats(shareID, token)
	if err != nil {
		writeError(w, err)
		return
	}
	if share, ok := data["share"].(map[string]any); ok {
		share["url"] = a.Settings.PublicURL(requestBaseURL(r), shareID)
	}
	writeJSON(w, http.StatusOK, data)
}

func (a *App) handleCreateOTA(w http.ResponseWriter, r *http.Request, shareID string) {
	if _, err := a.requireAdmin(r); err != nil {
		writeError(w, err)
		return
	}
	if err := a.checkRate(r, "ota", 0); err != nil {
		writeError(w, err)
		return
	}
	var body struct {
		ManageToken string  `json:"manage_token"`
		Label       *string `json:"label"`
		MaxUses     *int    `json:"max_uses"`
		TTLHours    *int    `json:"ttl_hours"`
	}
	if err := decodeJSON(r, &body, 4096); err != nil {
		writeError(w, err)
		return
	}
	label := ""
	if body.Label != nil {
		label = *body.Label
	}
	res, err := a.Service.CreateOTA(shareID, body.ManageToken, label, body.MaxUses, body.TTLHours, clientIP(r), requestBaseURL(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleOTAPull(w http.ResponseWriter, r *http.Request, token string) {
	if r.Method == http.MethodHead {
		share, err := a.Service.PeekOTA(token)
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%v", share["size"]))
		w.Header().Set("Content-Type", fmt.Sprintf("%v", share["content_type"]))
		w.Header().Set("X-Share-Sha256", fmt.Sprintf("%v", share["sha256"]))
		maxUses, _ := share["ota_max_uses"].(int)
		uses, _ := share["ota_uses"].(int)
		w.Header().Set("X-Ota-Remaining", strconv.Itoa(maxUses-uses))
		w.WriteHeader(http.StatusOK)
		return
	}
	view, fp, err := a.Service.ConsumeOTA(token, clientIP(r))
	if err != nil {
		writeError(w, err)
		return
	}
	setShareHeaders(w, view)
	w.Header().Set("Content-Disposition", contentDisposition(fp.FileName))
	w.Header().Set("X-Share-Sha256", fmt.Sprintf("%v", view["sha256"]))
	w.Header().Set("X-Share-Md5", fmt.Sprintf("%v", view["md5"]))
	w.Header().Set("X-Share-Crc32", fmt.Sprintf("%v", view["crc32"]))
	serveStagedFile(w, r, a.Service, fp)
}
