package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const EnvPrefix = "BFS_"

// Settings holds runtime configuration loaded from BFS_* environment variables.
type Settings struct {
	DataDir              string
	Host                 string
	Port                 int
	MaxFileBytes         int64
	MaxTextBytes         int64
	DefaultTTLHours      int
	MaxTTLHours          int
	DefaultMaxReads      int
	MaxReadsLimit        int
	AccessTTLMinutes     int
	RateLimitPerMinute   int
	OTATTLHours          int
	OTADefaultUses       int
	BaseURL              string
	PathPrefix           string
	ShareSegment         string
	TombstoneHours       int
	PurgeIntervalSeconds int
	AutoExtractCode      bool
	Audit                bool
	FooterHTML           string

	// Admin gate & OAuth
	AdminPassword       string
	AdminUser           string
	SessionTTLHours     int
	GitHubClientID      string
	GitHubClientSecret  string
	GitHubAllowedUsers  string
	GiteaURL            string
	GiteaClientID       string
	GiteaClientSecret   string
	APIDefaultTTLHours  int
}

func DefaultSettings(dataDir string) Settings {
	if dataDir == "" {
		dataDir = "./data"
	}
	return Settings{
		DataDir:              dataDir,
		Host:                 "127.0.0.1",
		Port:                 8000,
		MaxFileBytes:         100 * 1024 * 1024,
		MaxTextBytes:         2 * 1024 * 1024,
		DefaultTTLHours:      24,
		MaxTTLHours:          24 * 30,
		DefaultMaxReads:      1,
		MaxReadsLimit:        100,
		AccessTTLMinutes:     30,
		RateLimitPerMinute:   30,
		OTATTLHours:          24,
		OTADefaultUses:       1,
		TombstoneHours:       24 * 7,
		PurgeIntervalSeconds: 600,
		AutoExtractCode:      true,
		Audit:                true,
		SessionTTLHours:      24 * 7,
		APIDefaultTTLHours:   0,
	}
}

func envStr(name string) (string, bool) {
	v, ok := os.LookupEnv(EnvPrefix + name)
	if !ok {
		return "", false
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return "", false
	}
	return v, true
}

func envInt(name string, def int) (int, error) {
	raw, ok := envStr(name)
	if !ok {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("环境变量 %s%s 需要整数，当前为 %q", EnvPrefix, name, raw)
	}
	return n, nil
}

func envBool(name string, def bool) bool {
	raw, ok := envStr(name)
	if !ok {
		return def
	}
	switch strings.ToLower(raw) {
	case "0", "false", "off":
		return false
	default:
		return true
	}
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") || p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// FromEnv loads Settings from BFS_* environment variables.
func FromEnv() (Settings, error) {
	dataDir := "./data"
	if v, ok := envStr("DATA_DIR"); ok {
		dataDir = expandHome(v)
	}
	s := DefaultSettings(dataDir)

	if v, ok := envStr("HOST"); ok {
		s.Host = v
	}
	var err error
	if s.Port, err = envInt("PORT", 8000); err != nil {
		return s, err
	}
	maxFileMB, err := envInt("MAX_FILE_MB", 100)
	if err != nil {
		return s, err
	}
	s.MaxFileBytes = int64(maxFileMB) * 1024 * 1024

	maxTextKB, err := envInt("MAX_TEXT_KB", 2048)
	if err != nil {
		return s, err
	}
	s.MaxTextBytes = int64(maxTextKB) * 1024

	if s.DefaultTTLHours, err = envInt("DEFAULT_TTL_HOURS", 24); err != nil {
		return s, err
	}
	if s.MaxTTLHours, err = envInt("MAX_TTL_HOURS", 24*30); err != nil {
		return s, err
	}
	if s.DefaultMaxReads, err = envInt("DEFAULT_MAX_READS", 1); err != nil {
		return s, err
	}
	if s.MaxReadsLimit, err = envInt("MAX_READS", 100); err != nil {
		return s, err
	}
	if s.AccessTTLMinutes, err = envInt("ACCESS_TTL_MINUTES", 30); err != nil {
		return s, err
	}
	if s.RateLimitPerMinute, err = envInt("RATE_LIMIT_PER_MINUTE", 30); err != nil {
		return s, err
	}
	if s.OTATTLHours, err = envInt("OTA_TTL_HOURS", 24); err != nil {
		return s, err
	}
	if s.OTADefaultUses, err = envInt("OTA_DEFAULT_USES", 1); err != nil {
		return s, err
	}
	if v, ok := envStr("BASE_URL"); ok {
		s.BaseURL = strings.TrimRight(v, "/")
	}
	if v, ok := envStr("PATH_PREFIX"); ok {
		s.PathPrefix = v
	}
	if v, ok := envStr("SHARE_SEGMENT"); ok {
		s.ShareSegment = v
	}
	if s.TombstoneHours, err = envInt("TOMBSTONE_HOURS", 24*7); err != nil {
		return s, err
	}
	if s.PurgeIntervalSeconds, err = envInt("PURGE_INTERVAL_SECONDS", 600); err != nil {
		return s, err
	}
	s.AutoExtractCode = envBool("AUTO_EXTRACT_CODE", true)
	s.Audit = envBool("AUDIT", true)

	if v, ok := envStr("ADMIN_PASSWORD"); ok {
		s.AdminPassword = v
	}
	if v, ok := envStr("ADMIN_USER"); ok {
		s.AdminUser = v
	}
	if s.SessionTTLHours, err = envInt("SESSION_TTL_HOURS", 24*7); err != nil {
		return s, err
	}
	if v, ok := envStr("GITHUB_CLIENT_ID"); ok {
		s.GitHubClientID = v
	}
	if v, ok := envStr("GITHUB_CLIENT_SECRET"); ok {
		s.GitHubClientSecret = v
	}
	if v, ok := envStr("GITHUB_ALLOWED_USERS"); ok {
		s.GitHubAllowedUsers = v
	}
	if v, ok := envStr("GITEA_URL"); ok {
		s.GiteaURL = strings.TrimRight(v, "/")
	}
	if v, ok := envStr("GITEA_CLIENT_ID"); ok {
		s.GiteaClientID = v
	}
	if v, ok := envStr("GITEA_CLIENT_SECRET"); ok {
		s.GiteaClientSecret = v
	}
	if s.APIDefaultTTLHours, err = envInt("API_DEFAULT_TTL_HOURS", 0); err != nil {
		return s, err
	}
	if v, ok := envStr("FOOTER_HTML"); ok {
		s.FooterHTML = v
	}
	return s, nil
}

func (s Settings) Footer() string {
	if strings.TrimSpace(s.FooterHTML) != "" {
		return strings.TrimSpace(s.FooterHTML)
	}
	return "BLOB FILE SHARING @ 2026"
}

func (s Settings) DBPath() string     { return filepath.Join(s.DataDir, "bfs.sqlite3") }
func (s Settings) BlobDir() string    { return filepath.Join(s.DataDir, "blobs") }
func (s Settings) TmpDir() string     { return filepath.Join(s.DataDir, "tmp") }
func (s Settings) SecretPath() string { return filepath.Join(s.DataDir, "secret.key") }

func (s Settings) EnsureDirs() error {
	for _, p := range []string{s.DataDir, s.BlobDir(), s.TmpDir()} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func (s Settings) Prefix() string {
	raw := strings.Trim(strings.TrimSpace(s.PathPrefix), "/")
	if raw == "" {
		return ""
	}
	return "/" + raw
}

func (s Settings) SharePrefix() string {
	raw := strings.Trim(strings.TrimSpace(s.ShareSegment), "/")
	if raw != "" {
		return s.Prefix() + "/" + raw
	}
	if p := s.Prefix(); p != "" {
		return p
	}
	return "/s"
}

func (s Settings) APIPrefix() string {
	return s.Prefix() + "/api"
}

func (s Settings) SharePath(shareID string) string {
	return s.SharePrefix() + "/" + shareID
}

func (s Settings) root(base string) string {
	r := s.BaseURL
	if r == "" {
		r = base
	}
	r = strings.TrimRight(r, "/")
	prefix := s.Prefix()
	if prefix != "" && strings.HasSuffix(r, prefix) {
		r = r[:len(r)-len(prefix)]
	}
	return r
}

func (s Settings) ExternalURL(base, path string) string {
	return s.root(base) + path
}

func (s Settings) PublicURL(base, shareID string) string {
	return s.ExternalURL(base, s.SharePath(shareID))
}

func (s Settings) GitHubReady() bool {
	return s.GitHubClientID != "" && s.GitHubClientSecret != "" && strings.TrimSpace(s.GitHubAllowedUsers) != ""
}

func (s Settings) GiteaReady() bool {
	return s.GiteaURL != "" && s.GiteaClientID != "" && s.GiteaClientSecret != ""
}

func (s Settings) GateEnabled() bool {
	return s.AdminPassword != "" || s.GitHubReady() || s.GiteaReady()
}

func (s Settings) OAuthEnabled() bool {
	return s.GitHubReady() || s.GiteaReady()
}

func (s Settings) GitHubAllowedSet() map[string]struct{} {
	res := make(map[string]struct{})
	replaced := strings.ReplaceAll(s.GitHubAllowedUsers, ";", ",")
	for _, part := range strings.Split(replaced, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p != "" {
			res[p] = struct{}{}
		}
	}
	return res
}

func (s Settings) LoginPath() string {
	return s.Prefix() + "/login"
}

func (s Settings) OAuthCallbackPath() string {
	return s.APIPrefix() + "/auth/github/callback"
}

func (s Settings) GiteaCallbackPath() string {
	return s.APIPrefix() + "/auth/gitea/callback"
}
