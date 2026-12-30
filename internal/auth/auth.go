package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/huexpub/blob_file_share/internal/config"
	"github.com/huexpub/blob_file_share/internal/security"
)

const (
	SessionCookie = "bfs_session"
	StateCookie   = "bfs_oauth_state"

	githubAuthorizeURL = "https://github.com/login/oauth/authorize"
	githubTokenURL     = "https://github.com/login/oauth/access_token"
	githubUserURL      = "https://api.github.com/user"
)

var httpClient = &http.Client{Timeout: 15 * time.Second}

// OAuthError represents a failure during upstream OAuth exchange.
type OAuthError struct {
	Msg string
}

func (e *OAuthError) Error() string { return e.Msg }

func b64(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

func unb64(value string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(value)
}

func sign(secret []byte, payload string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload))
	return b64(mac.Sum(nil))
}

// IssueSession creates a stateless HMAC-signed session cookie value compatible with Python bfs/auth.py.
func IssueSession(secret []byte, subject string, ttlSeconds int) string {
	expires := time.Now().Unix() + int64(ttlSeconds)
	token := b64([]byte(subject))
	sig := sign(secret, fmt.Sprintf("session:%d.%s", expires, subject))
	return fmt.Sprintf("%d.%s.%s", expires, token, sig)
}

// SessionSubject verifies the session cookie and returns the authenticated subject, or "".
func SessionSubject(secret []byte, raw string) string {
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return ""
	}
	expires, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return ""
	}
	if expires < time.Now().Unix() {
		return ""
	}
	subBytes, err := unb64(parts[1])
	if err != nil {
		return ""
	}
	subject := string(subBytes)
	expected := sign(secret, fmt.Sprintf("session:%d.%s", expires, subject))
	if !hmac.Equal([]byte(expected), []byte(parts[2])) {
		return ""
	}
	return subject
}

func PasswordSubject(s config.Settings) string {
	if s.AdminUser != "" {
		return s.AdminUser
	}
	return "admin"
}

func CheckPassword(s config.Settings, username, password string) bool {
	if s.AdminPassword == "" {
		return false
	}
	if s.AdminUser != "" {
		if !hmac.Equal([]byte(strings.ToLower(s.AdminUser)), []byte(strings.ToLower(strings.TrimSpace(username)))) {
			return false
		}
	}
	return hmac.Equal([]byte(s.AdminPassword), []byte(password))
}

func NewState(secret []byte) string {
	nonce := security.TokenURLSafe(16)
	return fmt.Sprintf("%s.%s", nonce, sign(secret, "state:"+nonce))
}

func VerifyState(secret []byte, state string) bool {
	dot := strings.IndexByte(state, '.')
	if dot <= 0 {
		return false
	}
	nonce := state[:dot]
	mac := state[dot+1:]
	return hmac.Equal([]byte(sign(secret, "state:"+nonce)), []byte(mac))
}

func AuthorizeURL(s config.Settings, redirectURI, state string) string {
	q := url.Values{}
	q.Set("client_id", s.GitHubClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", "read:user")
	q.Set("state", state)
	q.Set("allow_signup", "false")
	return githubAuthorizeURL + "?" + q.Encode()
}

func AuthorizedGitHubUser(s config.Settings, login string) bool {
	allowed := s.GitHubAllowedSet()
	_, ok := allowed[strings.ToLower(strings.TrimSpace(login))]
	return ok
}

func GiteaAuthorizeURL(s config.Settings, redirectURI, state string) string {
	q := url.Values{}
	q.Set("client_id", s.GiteaClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", "read:user")
	q.Set("state", state)
	return s.GiteaURL + "/login/oauth/authorize?" + q.Encode()
}

// OAuthExchanger allows tests to override OAuth network calls cleanly.
type OAuthExchanger interface {
	ExchangeGitHub(s config.Settings, code, redirectURI string) (string, error)
	ExchangeGitea(s config.Settings, code, redirectURI string) (string, error)
}

type DefaultExchanger struct{}

func (DefaultExchanger) ExchangeGitHub(s config.Settings, code, redirectURI string) (string, error) {
	return exchangeOAuthCode(githubTokenURL, githubUserURL, s.GitHubClientID, s.GitHubClientSecret, code, redirectURI)
}

func (DefaultExchanger) ExchangeGitea(s config.Settings, code, redirectURI string) (string, error) {
	return exchangeOAuthCode(
		s.GiteaURL+"/login/oauth/access_token",
		s.GiteaURL+"/api/v1/user",
		s.GiteaClientID,
		s.GiteaClientSecret,
		code,
		redirectURI,
	)
}

func providerRequest(targetURL string, formBody string, extraHeaders map[string]string) (map[string]any, error) {
	method := http.MethodGet
	var body io.Reader
	if formBody != "" {
		method = http.MethodPost
		body = strings.NewReader(formBody)
	}
	req, err := http.NewRequest(method, targetURL, body)
	if err != nil {
		return nil, &OAuthError{Msg: fmt.Sprintf("OAuth provider request failed: %v", err)}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "bfs")
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, &OAuthError{Msg: fmt.Sprintf("OAuth provider request failed: %v", err)}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, &OAuthError{Msg: fmt.Sprintf("OAuth provider request failed: %v", err)}
	}
	if resp.StatusCode >= 400 {
		return nil, &OAuthError{Msg: fmt.Sprintf("OAuth provider HTTP %d", resp.StatusCode)}
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, &OAuthError{Msg: "OAuth provider returned invalid JSON"}
	}
	return payload, nil
}

func exchangeOAuthCode(tokenURL, userURL, clientID, clientSecret, code, redirectURI string) (string, error) {
	if code == "" {
		return "", &OAuthError{Msg: "missing code"}
	}
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("grant_type", "authorization_code")

	tokenPayload, err := providerRequest(tokenURL, form.Encode(), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	if err != nil {
		return "", err
	}
	token, _ := tokenPayload["access_token"].(string)
	if token == "" {
		return "", &OAuthError{Msg: "OAuth provider did not return an access token"}
	}
	profile, err := providerRequest(userURL, "", map[string]string{
		"Authorization": "Bearer " + token,
	})
	if err != nil {
		return "", err
	}
	login, _ := profile["login"].(string)
	if login == "" {
		login, _ = profile["username"].(string)
	}
	if login == "" {
		return "", &OAuthError{Msg: "OAuth provider did not return a username"}
	}
	return login, nil
}

func IsOAuthError(err error) bool {
	var oe *OAuthError
	return errors.As(err, &oe)
}
