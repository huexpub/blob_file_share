package service

import (
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/huexpub/blob_file_share/internal/analyze"
	"github.com/huexpub/blob_file_share/internal/config"
	"github.com/huexpub/blob_file_share/internal/db"
	"github.com/huexpub/blob_file_share/internal/security"
)

const ClaimTTLSeconds = 180

// ShareError represents a structured business error mapped directly to HTTP JSON.
type ShareError struct {
	Code    string
	Message string
	Status  int
}

func (e *ShareError) Error() string { return e.Message }

func NewError(code, message string, status int) *ShareError {
	if status == 0 {
		status = 400
	}
	return &ShareError{Code: code, Message: message, Status: status}
}

func AsShareError(err error) (*ShareError, bool) {
	var se *ShareError
	if errors.As(err, &se) {
		return se, true
	}
	return nil, false
}

type Created struct {
	Share       map[string]any
	ExtractCode *string
	ManageToken string
}

type FilePayload struct {
	Path        string
	FileName    string
	ContentType string
	Size        int64
}

type FileInput struct {
	FileName    string
	Reader      io.Reader
	ContentType string
}

type BundleOpts struct {
	Text        string
	Files       []FileInput
	TTLHours    *int
	MaxReads    *int
	ExtractCode string
	NoCode      bool
	Kind        string
	IP          string
	BaseURL     string
	OwnerID     string
	Markdown    bool
}

type OpenOpts struct {
	Code     string
	Consume  bool
	Verified bool
	IP       string
	BaseURL  string
}

type ClaimResult struct {
	View       map[string]any
	Text       *string
	File       *FilePayload
	ClaimToken string
}

type OpenResult struct {
	View  map[string]any
	Text  *string
	File  *FilePayload
	Files []*FilePayload
}

type shareRow struct {
	ID             string
	Kind           string
	FileName       sql.NullString
	ContentType    string
	Size           int64
	SHA256         string
	MD5            string
	CRC32          string
	Blob           sql.NullString
	TextContent    sql.NullString
	Markdown       int
	DetectedKind   sql.NullString
	Language       sql.NullString
	ExtractHash    sql.NullString
	ExtractSalt    sql.NullString
	ManageToken    string
	CreatedAt      int64
	ExpiresAt      sql.NullInt64
	MaxReads       int
	ReadCount      int
	LastReadAt     sql.NullInt64
	BurnedAt       sql.NullInt64
	ClaimToken     sql.NullString
	ClaimExpiresAt sql.NullInt64
	OwnerID        sql.NullString
	FileCount      int
}

type FileRow struct {
	Idx          int
	FileName     string
	ContentType  string
	Size         int64
	SHA256       string
	MD5          string
	CRC32        string
	Blob         string
	DetectedKind sql.NullString
	Language     sql.NullString
}

type otaRow struct {
	Token      string
	ShareID    string
	Label      sql.NullString
	MaxUses    int
	Uses       int
	CreatedAt  int64
	ExpiresAt  sql.NullInt64
	LastUsedAt sql.NullInt64
}

type Service struct {
	Settings config.Settings
	DB       *db.DB
	Secret   []byte
}

func New(settings config.Settings, secret []byte) (*Service, error) {
	if err := settings.EnsureDirs(); err != nil {
		return nil, err
	}
	database, err := db.Open(settings.DBPath())
	if err != nil {
		return nil, err
	}
	if len(secret) == 0 {
		secret, err = security.LoadSecret(settings.SecretPath())
		if err != nil {
			_ = database.Close()
			return nil, err
		}
	}
	return &Service{
		Settings: settings,
		DB:       database,
		Secret:   secret,
	}, nil
}

func (s *Service) Close() error {
	return s.DB.Close()
}

func nowUnix() int64 { return time.Now().Unix() }

func expiresAtPtr(ttlHours int) *int64 {
	if ttlHours <= 0 {
		return nil
	}
	v := nowUnix() + int64(ttlHours)*3600
	return &v
}

func clampInt(val, low, high int) int {
	if val < low {
		return low
	}
	if val > high {
		return high
	}
	return val
}

func computeDigests(data []byte) (string, string, string) {
	s := sha256.Sum256(data)
	m := md5.Sum(data)
	c := crc32.ChecksumIEEE(data)
	return hex.EncodeToString(s[:]), hex.EncodeToString(m[:]), fmt.Sprintf("%08x", c)
}

var imageSuffixes = map[string]struct{}{
	".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {},
	".webp": {}, ".bmp": {}, ".svg": {}, ".avif": {}, ".ico": {},
}

func binaryKind(fileName, contentType string) string {
	if strings.HasPrefix(strings.ToLower(contentType), "image/") {
		return analyze.KindImage
	}
	if fileName != "" {
		ext := strings.ToLower(filepath.Ext(fileName))
		if _, ok := imageSuffixes[ext]; ok {
			return analyze.KindImage
		}
	}
	return analyze.KindBinary
}

func (s *Service) audit(q db.Queryer, kind string, shareID, ip, detail string) {
	if !s.Settings.Audit {
		return
	}
	_, _ = q.Exec(
		`INSERT INTO events (at, share_id, kind, ip, detail) VALUES (?,?,?,?,?)`,
		nowUnix(), nullStr(shareID), kind, nullStr(ip), nullStr(detail),
	)
}

func nullStr(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func (s *Service) blobPath(relative string) (string, error) {
	root, err := filepath.Abs(s.Settings.BlobDir())
	if err != nil {
		return "", NewError("bad_blob", "存储路径异常", 500)
	}
	target, err := filepath.Abs(filepath.Join(root, filepath.FromSlash(relative)))
	if err != nil {
		return "", NewError("bad_blob", "存储路径异常", 500)
	}
	if !strings.HasPrefix(target, root+string(filepath.Separator)) {
		return "", NewError("bad_blob", "存储路径异常", 500)
	}
	return target, nil
}

func scanShareRow(r *sql.Row) (*shareRow, error) {
	var row shareRow
	err := r.Scan(
		&row.ID, &row.Kind, &row.FileName, &row.ContentType, &row.Size,
		&row.SHA256, &row.MD5, &row.CRC32, &row.Blob, &row.TextContent,
		&row.Markdown, &row.DetectedKind, &row.Language, &row.ExtractHash,
		&row.ExtractSalt, &row.ManageToken, &row.CreatedAt, &row.ExpiresAt,
		&row.MaxReads, &row.ReadCount, &row.LastReadAt, &row.BurnedAt,
		&row.ClaimToken, &row.ClaimExpiresAt, &row.OwnerID, &row.FileCount,
	)
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func scanShareRows(rows *sql.Rows) ([]*shareRow, error) {
	var list []*shareRow
	for rows.Next() {
		var row shareRow
		if err := rows.Scan(
			&row.ID, &row.Kind, &row.FileName, &row.ContentType, &row.Size,
			&row.SHA256, &row.MD5, &row.CRC32, &row.Blob, &row.TextContent,
			&row.Markdown, &row.DetectedKind, &row.Language, &row.ExtractHash,
			&row.ExtractSalt, &row.ManageToken, &row.CreatedAt, &row.ExpiresAt,
			&row.MaxReads, &row.ReadCount, &row.LastReadAt, &row.BurnedAt,
			&row.ClaimToken, &row.ClaimExpiresAt, &row.OwnerID, &row.FileCount,
		); err != nil {
			return nil, err
		}
		list = append(list, &row)
	}
	return list, rows.Err()
}

const selectShareCols = `id, kind, file_name, content_type, size, sha256, md5, crc32,
	blob, text_content, markdown, detected_kind, language, extract_hash, extract_salt,
	manage_token, created_at, expires_at, max_reads, read_count, last_read_at,
	burned_at, claim_token, claim_expires_at, owner_id, file_count`

func (s *Service) getRow(q db.Queryer, shareID string) (*shareRow, error) {
	row, err := scanShareRow(q.QueryRow(`SELECT `+selectShareCols+` FROM shares WHERE id = ?`, shareID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, NewError("not_found", "链接不存在或已被焚毁", 404)
	}
	if err != nil {
		return nil, err
	}
	return row, nil
}

func (s *Service) burnRow(q db.Queryer, row *shareRow, reason, ip string) {
	if row.BurnedAt.Valid {
		return
	}
	rows, err := q.Query(`SELECT blob FROM share_files WHERE share_id = ?`, row.ID)
	if err == nil {
		for rows.Next() {
			var rel string
			if err := rows.Scan(&rel); err == nil && rel != "" {
				if p, err := s.blobPath(rel); err == nil {
					_ = os.Remove(p)
				}
			}
		}
		_ = rows.Close()
	}
	if row.Blob.Valid && row.Blob.String != "" {
		if p, err := s.blobPath(row.Blob.String); err == nil {
			_ = os.Remove(p)
		}
	}
	_, _ = q.Exec(`DELETE FROM share_files WHERE share_id = ?`, row.ID)
	_, _ = q.Exec(
		`UPDATE shares SET text_content = NULL, blob = NULL, burned_at = ?,
		 claim_token = NULL, claim_expires_at = NULL, file_count = 0 WHERE id = ?`,
		nowUnix(), row.ID,
	)
	_, _ = q.Exec(`DELETE FROM ota_tokens WHERE share_id = ?`, row.ID)
	s.audit(q, "burn", row.ID, ip, reason)
}

func (s *Service) deleteRow(q db.Queryer, shareID string) {
	_, _ = q.Exec(`DELETE FROM share_files WHERE share_id = ?`, shareID)
	_, _ = q.Exec(`DELETE FROM ota_tokens WHERE share_id = ?`, shareID)
	_, _ = q.Exec(`DELETE FROM events WHERE share_id = ?`, shareID)
	_, _ = q.Exec(`DELETE FROM shares WHERE id = ?`, shareID)
}

func remainingOf(row *shareRow) any {
	if row.MaxReads < 0 {
		return nil
	}
	rem := row.MaxReads - row.ReadCount
	if rem < 0 {
		rem = 0
	}
	return rem
}

func stateOf(row *shareRow) string {
	if row.BurnedAt.Valid {
		return "burned"
	}
	if row.ExpiresAt.Valid && row.ExpiresAt.Int64 <= nowUnix() {
		return "expired"
	}
	if row.MaxReads >= 0 && row.ReadCount >= row.MaxReads {
		return "exhausted"
	}
	return "active"
}

func stateError(state string) (string, string) {
	switch state {
	case "burned":
		return "burned", "内容已焚毁"
	case "expired":
		return "expired", "链接已过期"
	case "exhausted":
		return "exhausted", "内容已焚毁（次数用尽）"
	default:
		return "gone", "内容不可用"
	}
}

func (s *Service) viewOf(row *shareRow, baseURL string, files []map[string]any) map[string]any {
	state := stateOf(row)
	kind := row.DetectedKind.String
	if kind == "" {
		if row.Kind == "text" {
			kind = analyze.KindText
		} else {
			kind = analyze.KindBinary
		}
	}
	kindLabel := analyze.KindLabels[kind]
	if kindLabel == "" {
		kindLabel = kind
	}
	var lang any
	if row.Language.Valid && row.Language.String != "" {
		lang = row.Language.String
	}
	var fileName any
	if row.FileName.Valid {
		fileName = row.FileName.String
	}
	var expiresAt any
	if row.ExpiresAt.Valid {
		expiresAt = row.ExpiresAt.Int64
	}
	if files == nil {
		files = []map[string]any{}
	}
	pubURL := ""
	if baseURL != "" {
		pubURL = s.Settings.PublicURL(baseURL, row.ID)
	}
	return map[string]any{
		"id":               row.ID,
		"kind":             row.Kind,
		"file_name":        fileName,
		"content_type":     row.ContentType,
		"size":             row.Size,
		"sha256":           row.SHA256,
		"md5":              row.MD5,
		"crc32":            row.CRC32,
		"created_at":       row.CreatedAt,
		"expires_at":       expiresAt,
		"max_reads":        row.MaxReads,
		"read_count":       row.ReadCount,
		"remaining":        remainingOf(row),
		"state":            state,
		"has_extract_code": row.ExtractHash.Valid && row.ExtractHash.String != "",
		"markdown":         row.Markdown != 0,
		"file_count":       row.FileCount,
		"files":            files,
		"detected": map[string]any{
			"kind":       kind,
			"kind_label": kindLabel,
			"language":   lang,
		},
		"url": pubURL,
	}
}

func (s *Service) filesOf(q db.Queryer, shareID string) ([]map[string]any, error) {
	rows, err := q.Query(
		`SELECT idx, file_name, content_type, size, sha256, md5, crc32, detected_kind, language
		 FROM share_files WHERE share_id = ? ORDER BY idx`, shareID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []map[string]any{}
	for rows.Next() {
		var idx int
		var fileName, ctype, sha, m5, crc string
		var size int64
		var detKind, lang sql.NullString
		if err := rows.Scan(&idx, &fileName, &ctype, &size, &sha, &m5, &crc, &detKind, &lang); err != nil {
			return nil, err
		}
		k := detKind.String
		if k == "" {
			k = analyze.KindBinary
		}
		kLabel := analyze.KindLabels[k]
		if kLabel == "" {
			kLabel = k
		}
		var langVal any
		if lang.Valid && lang.String != "" {
			langVal = lang.String
		}
		out = append(out, map[string]any{
			"idx":          idx,
			"file_name":    fileName,
			"content_type": ctype,
			"size":         size,
			"sha256":       sha,
			"md5":          m5,
			"crc32":        crc,
			"detected": map[string]any{
				"kind":       k,
				"kind_label": kLabel,
				"language":   langVal,
			},
		})
	}
	return out, rows.Err()
}

func (s *Service) FileRows(q db.Queryer, shareID string) ([]FileRow, error) {
	if q == nil {
		q = s.DB.SQL()
	}
	rows, err := q.Query(
		`SELECT idx, file_name, content_type, size, sha256, md5, crc32, blob, detected_kind, language
		 FROM share_files WHERE share_id = ? ORDER BY idx`, shareID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []FileRow
	for rows.Next() {
		var f FileRow
		if err := rows.Scan(
			&f.Idx, &f.FileName, &f.ContentType, &f.Size,
			&f.SHA256, &f.MD5, &f.CRC32, &f.Blob, &f.DetectedKind, &f.Language,
		); err != nil {
			return nil, err
		}
		list = append(list, f)
	}
	return list, rows.Err()
}

func (s *Service) resolveExtractCode(code string) *string {
	c := strings.TrimSpace(code)
	if c != "" {
		return &c
	}
	if s.Settings.AutoExtractCode {
		gen := security.RandomExtractCode(4)
		return &gen
	}
	return nil
}

func (s *Service) resolveTTL(ttlHours *int) *int64 {
	hours := s.Settings.DefaultTTLHours
	if ttlHours != nil {
		hours = *ttlHours
	}
	hours = clampInt(hours, 0, s.Settings.MaxTTLHours)
	return expiresAtPtr(hours)
}

func (s *Service) resolveReads(maxReads *int) int {
	reads := s.Settings.DefaultMaxReads
	if maxReads != nil {
		reads = *maxReads
	}
	if reads < 0 {
		return -1
	}
	return clampInt(reads, 1, s.Settings.MaxReadsLimit)
}

func (s *Service) newID() (string, error) {
	for i := 0; i < 8; i++ {
		cand := security.NewShareID()
		var dummy int
		err := s.DB.SQL().QueryRow(`SELECT 1 FROM shares WHERE id = ?`, cand).Scan(&dummy)
		if errors.Is(err, sql.ErrNoRows) {
			return cand, nil
		}
	}
	return "", NewError("id_exhausted", "生成短 ID 失败，请重试", 500)
}

type storedBlob struct {
	Idx          int
	Relative     string
	FileName     string
	ContentType  string
	Size         int64
	SHA256       string
	MD5          string
	CRC32        string
	DetectedKind string
	Language     string
}

func (s *Service) writeBlob(target string, reader io.Reader, fileName, contentType string) (storedBlob, error) {
	f, err := os.Create(target)
	if err != nil {
		return storedBlob{}, err
	}
	defer f.Close()

	sha := sha256.New()
	m5 := md5.New()
	crc := crc32.NewIEEE()
	var size int64
	head := make([]byte, 0, analyze.TextSniffBytes)
	buf := make([]byte, 64*1024)

	for {
		n, rErr := reader.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			size += int64(n)
			if size > s.Settings.MaxFileBytes {
				return storedBlob{}, NewError(
					"too_large",
					fmt.Sprintf("文件超过 %d MB 上限", s.Settings.MaxFileBytes/(1024*1024)),
					413,
				)
			}
			if len(head) < analyze.TextSniffBytes {
				need := analyze.TextSniffBytes - len(head)
				if need > len(chunk) {
					need = len(chunk)
				}
				head = append(head, chunk[:need]...)
			}
			_, _ = sha.Write(chunk)
			_, _ = m5.Write(chunk)
			_, _ = crc.Write(chunk)
			if _, wErr := f.Write(chunk); wErr != nil {
				return storedBlob{}, wErr
			}
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			return storedBlob{}, rErr
		}
	}

	if size == 0 {
		return storedBlob{}, NewError("empty", "文件是空的", 400)
	}

	detKind := binaryKind(fileName, contentType)
	lang := ""
	if res := analyze.AnalyzeFileSafe(head, fileName, contentType, analyze.DefaultAnalyzeTimeout); res != nil {
		detKind = res.Kind
		lang = res.Language
	}
	return storedBlob{
		FileName:     fileName,
		ContentType:  contentType,
		Size:         size,
		SHA256:       hex.EncodeToString(sha.Sum(nil)),
		MD5:          hex.EncodeToString(m5.Sum(nil)),
		CRC32:        fmt.Sprintf("%08x", crc.Sum32()),
		DetectedKind: detKind,
		Language:     lang,
	}, nil
}

// CreateBundle creates a share containing optional text and/or multiple files.
func (s *Service) CreateBundle(opts BundleOpts) (*Created, error) {
	body := opts.Text
	if strings.TrimSpace(body) == "" && len(opts.Files) == 0 {
		return nil, NewError("empty", "内容不能为空", 400)
	}
	if body != "" && int64(len(body)) > s.Settings.MaxTextBytes {
		return nil, NewError(
			"too_large",
			fmt.Sprintf("文本超过 %d KB 上限", s.Settings.MaxTextBytes/1024),
			413,
		)
	}

	var extractCode *string
	if !opts.NoCode {
		extractCode = s.resolveExtractCode(opts.ExtractCode)
	}
	ttl := s.resolveTTL(opts.TTLHours)
	reads := s.resolveReads(opts.MaxReads)
	shareID, err := s.newID()
	if err != nil {
		return nil, err
	}
	manageToken := security.NewManageToken()

	var textAnalysis *analyze.Analysis
	if strings.TrimSpace(body) != "" {
		res := analyze.AnalyzeSafe(body, "", opts.Kind, analyze.DefaultAnalyzeTimeout)
		textAnalysis = &res
	}
	isMarkdown := opts.Markdown || (textAnalysis != nil && textAnalysis.Kind == analyze.KindMarkdown)

	var written []string
	cleanup := func() {
		for _, p := range written {
			_ = os.Remove(p)
		}
	}

	stored := make([]storedBlob, 0, len(opts.Files))
	for i, entry := range opts.Files {
		name := entry.FileName
		if name == "" {
			name = fmt.Sprintf("file-%d.bin", i+1)
		}
		ctype := entry.ContentType
		if ctype == "" {
			ctype = "application/octet-stream"
		}
		suffix := ""
		if i > 0 {
			suffix = fmt.Sprintf("-%d", i)
		}
		relative := fmt.Sprintf("%s/%s%s", shareID[:2], shareID, suffix)
		target, err := s.blobPath(relative)
		if err != nil {
			cleanup()
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			cleanup()
			return nil, err
		}
		written = append(written, target)
		sb, err := s.writeBlob(target, entry.Reader, name, ctype)
		if err != nil {
			cleanup()
			return nil, err
		}
		sb.Idx = i
		sb.Relative = relative
		stored = append(stored, sb)
	}

	var codeHash, codeSalt any
	if extractCode != nil && *extractCode != "" {
		h, salt := security.HashExtractCode(*extractCode)
		codeHash, codeSalt = h, salt
	}

	var totalSize int64 = int64(len(body))
	for _, item := range stored {
		totalSize += item.Size
	}

	var topName any
	var topType, topSHA, topMD5, topCRC string
	switch {
	case len(stored) == 1:
		topName = stored[0].FileName
		topType = stored[0].ContentType
		topSHA = stored[0].SHA256
		topMD5 = stored[0].MD5
		topCRC = stored[0].CRC32
	case len(stored) > 1:
		topName = fmt.Sprintf("%d 个文件", len(stored))
		topType = "application/octet-stream"
	default:
		topName = nil
		topType = "text/plain; charset=utf-8"
		topSHA, topMD5, topCRC = computeDigests([]byte(body))
	}

	var detKind, lang string
	if textAnalysis != nil {
		detKind = textAnalysis.Kind
		lang = textAnalysis.Language
	} else if len(stored) > 0 {
		detKind = stored[0].DetectedKind
		lang = stored[0].Language
	}

	shareKind := "text"
	if len(stored) > 0 {
		shareKind = "file"
	}
	mdInt := 0
	if isMarkdown {
		mdInt = 1
	}
	var expiresVal any
	if ttl != nil {
		expiresVal = *ttl
	}

	var createdRow *shareRow
	var filesView []map[string]any
	err = s.DB.Transaction(func(q db.Queryer) error {
		_, err := q.Exec(
			`INSERT INTO shares
			 (id, kind, file_name, content_type, size, sha256, md5, crc32,
			  blob, text_content, markdown, detected_kind, language,
			  extract_hash, extract_salt, manage_token, created_at,
			  expires_at, max_reads, read_count, owner_id, file_count)
			 VALUES (?,?,?,?,?,?,?,?,NULL,?,?,?,?,?,?,?,?,?,?,0,?,?)`,
			shareID, shareKind, topName, topType, totalSize, topSHA, topMD5, topCRC,
			nullStr(body), mdInt, nullStr(detKind), nullStr(lang),
			codeHash, codeSalt, manageToken, nowUnix(),
			expiresVal, reads, nullStr(opts.OwnerID), len(stored),
		)
		if err != nil {
			return err
		}
		for _, item := range stored {
			_, err := q.Exec(
				`INSERT INTO share_files
				 (share_id, idx, file_name, content_type, size, sha256,
				  md5, crc32, blob, detected_kind, language)
				 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				shareID, item.Idx, item.FileName, item.ContentType, item.Size,
				item.SHA256, item.MD5, item.CRC32, item.Relative,
				nullStr(item.DetectedKind), nullStr(item.Language),
			)
			if err != nil {
				return err
			}
		}
		detail := fmt.Sprintf("%dB text", totalSize)
		if len(stored) > 0 {
			detail = fmt.Sprintf("%d files %dB", len(stored), totalSize)
		}
		s.audit(q, "create", shareID, opts.IP, detail)
		createdRow, err = s.getRow(q, shareID)
		if err != nil {
			return err
		}
		filesView, err = s.filesOf(q, shareID)
		return err
	})
	if err != nil {
		cleanup()
		return nil, err
	}

	view := s.viewOf(createdRow, opts.BaseURL, filesView)
	if textAnalysis != nil {
		detMap := view["detected"].(map[string]any)
		for k, v := range textAnalysis.ToMap() {
			detMap[k] = v
		}
	}
	return &Created{
		Share:       view,
		ExtractCode: extractCode,
		ManageToken: manageToken,
	}, nil
}

// Peek reads share metadata without consuming reads.
func (s *Service) Peek(shareID, baseURL string) (map[string]any, error) {
	row, err := s.getRow(s.DB.SQL(), shareID)
	if err != nil {
		return nil, err
	}
	return s.viewOf(row, baseURL, nil), nil
}

func (s *Service) expireClaimIfNeeded(q db.Queryer, row *shareRow, ip string) {
	if row.BurnedAt.Valid {
		return
	}
	if !row.ClaimToken.Valid || row.ClaimToken.String == "" || !row.ClaimExpiresAt.Valid || row.ClaimExpiresAt.Int64 > nowUnix() {
		return
	}
	readCount := row.ReadCount + 1
	exhausted := row.MaxReads >= 0 && readCount >= row.MaxReads
	_, _ = q.Exec(
		`UPDATE shares SET read_count = ?, last_read_at = ?, claim_token = NULL, claim_expires_at = NULL WHERE id = ?`,
		readCount, nowUnix(), row.ID,
	)
	s.audit(q, "claim_timeout", row.ID, ip, "")
	if updated, err := s.getRow(q, row.ID); err == nil {
		if exhausted || stateOf(updated) == "exhausted" {
			s.burnRow(q, updated, "exhausted", ip)
		}
	}
}

func (s *Service) stage(source string) (string, error) {
	if err := os.MkdirAll(s.Settings.TmpDir(), 0o755); err != nil {
		return "", err
	}
	staged := filepath.Join(s.Settings.TmpDir(), "send-"+security.TokenHex(8))
	if err := os.Link(source, staged); err == nil {
		return staged, nil
	}
	// Cross-device fallback: copy file
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.Create(staged)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(staged)
		return "", err
	}
	return staged, out.Close()
}

func (s *Service) filePayloadFromRow(f FileRow) (*FilePayload, error) {
	if f.Blob == "" {
		return nil, NewError("gone", "内容已被焚毁", 410)
	}
	src, err := s.blobPath(f.Blob)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(src); err != nil {
		return nil, NewError("gone", "内容已被焚毁", 410)
	}
	staged, err := s.stage(src)
	if err != nil {
		return nil, err
	}
	name := f.FileName
	if name == "" {
		name = "download.bin"
	}
	return &FilePayload{
		Path:        staged,
		FileName:    name,
		ContentType: f.ContentType,
		Size:        f.Size,
	}, nil
}

func (s *Service) Release(payload *FilePayload) {
	if payload != nil && payload.Path != "" {
		_ = os.Remove(payload.Path)
	}
}

// Claim fetches content without consuming a read count (phase 1 of 2-phase burn-on-close).
func (s *Service) Claim(shareID string, opts OpenOpts) (*ClaimResult, error) {
	// Settle any expired claim in a separate transaction so a subsequent 410/403 doesn't roll it back.
	_ = s.DB.Transaction(func(q db.Queryer) error {
		row, err := s.getRow(q, shareID)
		if err != nil {
			return err
		}
		s.expireClaimIfNeeded(q, row, opts.IP)
		return nil
	})

	var res ClaimResult
	err := s.DB.Transaction(func(q db.Queryer) error {
		row, err := s.getRow(q, shareID)
		if err != nil {
			return err
		}
		st := stateOf(row)
		if st != "active" {
			code, msg := stateError(st)
			return NewError(code, msg, 410)
		}
		if !opts.Verified && row.ExtractHash.Valid && row.ExtractHash.String != "" {
			if !security.VerifyExtractCode(opts.Code, row.ExtractHash.String, row.ExtractSalt.String) {
				s.audit(q, "unlock_failed", shareID, opts.IP, "")
				return NewError("bad_code", "提取码不正确", 403)
			}
		}

		token := row.ClaimToken.String
		if token == "" {
			token = security.TokenURLSafe(16)
			_, err := q.Exec(
				`UPDATE shares SET claim_token = ?, claim_expires_at = ? WHERE id = ?`,
				token, nowUnix()+ClaimTTLSeconds, shareID,
			)
			if err != nil {
				return err
			}
		}
		s.audit(q, "claim", shareID, opts.IP, "")

		row, err = s.getRow(q, shareID)
		if err != nil {
			return err
		}
		var filesView []map[string]any
		if row.FileCount > 0 {
			filesView, err = s.filesOf(q, shareID)
			if err != nil {
				return err
			}
		}

		if row.Kind == "file" {
			frows, err := s.FileRows(q, shareID)
			if err != nil {
				return err
			}
			if len(frows) == 0 {
				return NewError("gone", "内容已被焚毁", 410)
			}
			if len(frows) == 1 && (!row.TextContent.Valid || row.TextContent.String == "") {
				fp, err := s.filePayloadFromRow(frows[0])
				if err != nil {
					return err
				}
				res.File = fp
			}
		} else {
			t := row.TextContent.String
			res.Text = &t
		}

		view := s.viewOf(row, opts.BaseURL, filesView)
		view["claimed"] = true
		view["claim_token"] = token
		res.View = view
		res.ClaimToken = token
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// Commit finalizes consumption (phase 2): decrements reads and burns when exhausted.
func (s *Service) Commit(shareID, claimToken, ip string) (map[string]any, error) {
	var view map[string]any
	err := s.DB.Transaction(func(q db.Queryer) error {
		row, err := s.getRow(q, shareID)
		if err != nil {
			return err
		}
		if row.BurnedAt.Valid {
			view = s.viewOf(row, "", nil)
			return nil
		}
		if !row.ClaimToken.Valid || !security.HMACEq(row.ClaimToken.String, claimToken) {
			return NewError("claim_expired", "这次打开的凭证已失效", 409)
		}
		readCount := row.ReadCount + 1
		exhausted := row.MaxReads >= 0 && readCount >= row.MaxReads
		_, err = q.Exec(
			`UPDATE shares SET read_count = ?, last_read_at = ?, claim_token = NULL, claim_expires_at = NULL WHERE id = ?`,
			readCount, nowUnix(), shareID,
		)
		if err != nil {
			return err
		}
		evKind := "download"
		if row.Kind == "text" {
			evKind = "read"
		}
		s.audit(q, evKind, shareID, ip, "")

		row, err = s.getRow(q, shareID)
		if err != nil {
			return err
		}
		if exhausted {
			s.burnRow(q, row, "exhausted", ip)
			row, err = s.getRow(q, shareID)
			if err != nil {
				return err
			}
		}
		var filesView []map[string]any
		if row.FileCount > 0 {
			filesView, _ = s.filesOf(q, shareID)
		}
		view = s.viewOf(row, "", filesView)
		return nil
	})
	return view, err
}

// OpenShare opens a share directly (with optional consumption).
func (s *Service) OpenShare(shareID string, opts OpenOpts) (*OpenResult, error) {
	row, err := s.getRow(s.DB.SQL(), shareID)
	if err != nil {
		return nil, err
	}
	st := stateOf(row)
	if st == "expired" {
		_ = s.DB.Transaction(func(q db.Queryer) error {
			if r, err := s.getRow(q, shareID); err == nil {
				s.burnRow(q, r, "expired", opts.IP)
			}
			return nil
		})
		return nil, NewError("expired", "链接已过期", 410)
	}
	if st != "active" {
		code, msg := stateError(st)
		return nil, NewError(code, msg, 410)
	}

	var res OpenResult
	err = s.DB.Transaction(func(q db.Queryer) error {
		row, err := s.getRow(q, shareID)
		if err != nil {
			return err
		}
		if row.BurnedAt.Valid || stateOf(row) != "active" {
			code, msg := stateError(stateOf(row))
			return NewError(code, msg, 410)
		}
		if !opts.Verified && row.ExtractHash.Valid && row.ExtractHash.String != "" {
			if !security.VerifyExtractCode(opts.Code, row.ExtractHash.String, row.ExtractSalt.String) {
				s.audit(q, "unlock_failed", shareID, opts.IP, "")
				return NewError("bad_code", "提取码不正确", 403)
			}
		}

		if row.Kind == "file" {
			frows, err := s.FileRows(q, shareID)
			if err != nil {
				return err
			}
			if len(frows) == 0 {
				return NewError("gone", "内容已被焚毁", 410)
			}
			if len(frows) == 1 && (!row.TextContent.Valid || row.TextContent.String == "") {
				fp, err := s.filePayloadFromRow(frows[0])
				if err != nil {
					return err
				}
				res.File = fp
			} else {
				for _, fr := range frows {
					fp, err := s.filePayloadFromRow(fr)
					if err != nil {
						return err
					}
					res.Files = append(res.Files, fp)
				}
				if row.TextContent.Valid && row.TextContent.String != "" {
					t := row.TextContent.String
					res.Text = &t
				}
			}
		} else {
			t := row.TextContent.String
			res.Text = &t
		}

		if opts.Consume {
			readCount := row.ReadCount + 1
			exhausted := row.MaxReads >= 0 && readCount >= row.MaxReads
			_, err = q.Exec(
				`UPDATE shares SET read_count = ?, last_read_at = ? WHERE id = ?`,
				readCount, nowUnix(), shareID,
			)
			if err != nil {
				return err
			}
			evKind := "download"
			if row.Kind == "text" {
				evKind = "read"
			}
			s.audit(q, evKind, shareID, opts.IP, "")
			row, err = s.getRow(q, shareID)
			if err != nil {
				return err
			}
			if exhausted {
				s.burnRow(q, row, "exhausted", opts.IP)
				row, err = s.getRow(q, shareID)
				if err != nil {
					return err
				}
			}
		}
		res.View = s.viewOf(row, opts.BaseURL, nil)
		return nil
	})
	if err != nil {
		if res.File != nil {
			s.Release(res.File)
		}
		for _, fp := range res.Files {
			s.Release(fp)
		}
		return nil, err
	}
	return &res, nil
}

func (s *Service) StageFile(shareID string, idx int) (*FilePayload, error) {
	rows, err := s.FileRows(nil, shareID)
	if err != nil {
		return nil, err
	}
	for _, f := range rows {
		if f.Idx == idx {
			return s.filePayloadFromRow(f)
		}
	}
	return nil, NewError("not_found", "文件不存在", 404)
}

func (s *Service) IsLive(shareID string) (bool, error) {
	row, err := s.getRow(s.DB.SQL(), shareID)
	if err != nil {
		return false, err
	}
	return !row.BurnedAt.Valid && stateOf(row) == "active", nil
}

func (s *Service) TextOf(shareID string) (*string, error) {
	row, err := s.getRow(s.DB.SQL(), shareID)
	if err != nil {
		return nil, err
	}
	if row.BurnedAt.Valid || !row.TextContent.Valid {
		return nil, nil
	}
	t := row.TextContent.String
	return &t, nil
}

func (s *Service) VerifyClaim(shareID, token string) bool {
	if token == "" {
		return false
	}
	row, err := s.getRow(s.DB.SQL(), shareID)
	if err != nil {
		return false
	}
	if !row.ClaimToken.Valid || !row.ClaimExpiresAt.Valid || row.ClaimExpiresAt.Int64 < nowUnix() {
		return false
	}
	return security.HMACEq(row.ClaimToken.String, token)
}

func (s *Service) ReadBlob(relative string) (string, error) {
	p, err := s.blobPath(relative)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(p); err != nil {
		return "", NewError("gone", "内容已被焚毁", 410)
	}
	return p, nil
}

// Burn manually burns a share using its manage_token.
func (s *Service) Burn(shareID, manageToken, ip string) (map[string]any, error) {
	var view map[string]any
	err := s.DB.Transaction(func(q db.Queryer) error {
		row, err := s.getRow(q, shareID)
		if err != nil {
			return err
		}
		if !security.HMACEq(row.ManageToken, manageToken) {
			return NewError("forbidden", "管理凭证无效", 403)
		}
		s.burnRow(q, row, "manual", ip)
		row, err = s.getRow(q, shareID)
		if err != nil {
			return err
		}
		view = s.viewOf(row, "", nil)
		return nil
	})
	return view, err
}

func (s *Service) Stats(shareID, manageToken string) (map[string]any, error) {
	row, err := s.getRow(s.DB.SQL(), shareID)
	if err != nil {
		return nil, err
	}
	if !security.HMACEq(row.ManageToken, manageToken) {
		return nil, NewError("forbidden", "管理凭证无效", 403)
	}
	rows, err := s.DB.SQL().Query(
		`SELECT token, label, max_uses, uses, created_at, expires_at, last_used_at
		 FROM ota_tokens WHERE share_id = ? ORDER BY created_at`, shareID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	otas := []map[string]any{}
	for rows.Next() {
		var token string
		var label sql.NullString
		var maxUses, uses int
		var createdAt int64
		var expiresAt, lastUsedAt sql.NullInt64
		if err := rows.Scan(&token, &label, &maxUses, &uses, &createdAt, &expiresAt, &lastUsedAt); err != nil {
			return nil, err
		}
		var lbl, exp, last any
		if label.Valid {
			lbl = label.String
		}
		if expiresAt.Valid {
			exp = expiresAt.Int64
		}
		if lastUsedAt.Valid {
			last = lastUsedAt.Int64
		}
		otas = append(otas, map[string]any{
			"token":        token,
			"label":        lbl,
			"max_uses":     maxUses,
			"uses":         uses,
			"created_at":   createdAt,
			"expires_at":   exp,
			"last_used_at": last,
		})
	}
	return map[string]any{
		"share":      s.viewOf(row, "", nil),
		"ota_tokens": otas,
	}, nil
}

// CreateOTA creates a device direct-download OTA token.
func (s *Service) CreateOTA(shareID, manageToken, label string, maxUses, ttlHours *int, ip, baseURL string) (map[string]any, error) {
	token := security.NewOTAToken()
	uses := s.Settings.OTADefaultUses
	if maxUses != nil {
		uses = *maxUses
	}
	uses = clampInt(uses, 1, s.Settings.MaxReadsLimit)

	hours := s.Settings.OTATTLHours
	if ttlHours != nil {
		hours = *ttlHours
	}
	hours = clampInt(hours, 0, s.Settings.MaxTTLHours)
	expires := expiresAtPtr(hours)
	var expVal any
	if expires != nil {
		expVal = *expires
	}

	err := s.DB.Transaction(func(q db.Queryer) error {
		row, err := s.getRow(q, shareID)
		if err != nil {
			return err
		}
		if !security.HMACEq(row.ManageToken, manageToken) {
			return NewError("forbidden", "管理凭证无效", 403)
		}
		if stateOf(row) != "active" {
			return NewError("gone", "分享已不可用，无法创建直链", 410)
		}
		_, err = q.Exec(
			`INSERT INTO ota_tokens (token, share_id, label, max_uses, uses, created_at, expires_at)
			 VALUES (?,?,?,?,0,?,?)`,
			token, shareID, nullStr(label), uses, nowUnix(), expVal,
		)
		if err != nil {
			return err
		}
		s.audit(q, "create_ota", shareID, ip, label)
		return nil
	})
	if err != nil {
		return nil, err
	}
	var lbl any
	if label != "" {
		lbl = label
	}
	return map[string]any{
		"token":      token,
		"label":      lbl,
		"max_uses":   uses,
		"uses":       0,
		"expires_at": expVal,
		"url":        s.Settings.ExternalURL(baseURL, s.Settings.Prefix()+"/ota/"+token),
	}, nil
}

func scanOTA(q db.Queryer, token string) (*otaRow, error) {
	var o otaRow
	err := q.QueryRow(
		`SELECT token, share_id, label, max_uses, uses, created_at, expires_at, last_used_at
		 FROM ota_tokens WHERE token = ?`, token,
	).Scan(&o.Token, &o.ShareID, &o.Label, &o.MaxUses, &o.Uses, &o.CreatedAt, &o.ExpiresAt, &o.LastUsedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, NewError("not_found", "直链不存在", 404)
	}
	return &o, err
}

func (s *Service) PeekOTA(token string) (map[string]any, error) {
	o, err := scanOTA(s.DB.SQL(), token)
	if err != nil {
		return nil, err
	}
	if o.ExpiresAt.Valid && o.ExpiresAt.Int64 <= nowUnix() {
		return nil, NewError("ota_expired", "直链已过期", 410)
	}
	if o.Uses >= o.MaxUses {
		return nil, NewError("ota_exhausted", "直链使用次数已用尽", 410)
	}
	row, err := s.getRow(s.DB.SQL(), o.ShareID)
	if err != nil {
		return nil, err
	}
	if stateOf(row) != "active" {
		return nil, NewError("gone", "对应的分享已焚毁", 410)
	}
	view := s.viewOf(row, "", nil)
	view["ota_uses"] = o.Uses
	view["ota_max_uses"] = o.MaxUses
	return view, nil
}

func (s *Service) ConsumeOTA(token, ip string) (map[string]any, *FilePayload, error) {
	var view map[string]any
	var payload *FilePayload
	err := s.DB.Transaction(func(q db.Queryer) error {
		o, err := scanOTA(q, token)
		if err != nil {
			return err
		}
		if o.ExpiresAt.Valid && o.ExpiresAt.Int64 <= nowUnix() {
			return NewError("ota_expired", "直链已过期", 410)
		}
		if o.Uses >= o.MaxUses {
			return NewError("ota_exhausted", "直链使用次数已用尽", 410)
		}
		row, err := s.getRow(q, o.ShareID)
		if err != nil {
			return err
		}
		if stateOf(row) != "active" {
			return NewError("gone", "对应的分享已焚毁", 410)
		}

		_, err = q.Exec(`UPDATE ota_tokens SET uses = uses + 1, last_used_at = ? WHERE token = ?`, nowUnix(), token)
		if err != nil {
			return err
		}
		s.audit(q, "ota_pull", o.ShareID, ip, o.Label.String)

		frows, err := s.FileRows(q, o.ShareID)
		if err != nil {
			return err
		}
		if len(frows) > 0 {
			if len(frows) > 1 {
				return NewError("ota_needs_single_file", "这份分享含多个文件，请用分享页下载", 400)
			}
			fp, err := s.filePayloadFromRow(frows[0])
			if err != nil {
				return err
			}
			payload = fp
		} else {
			if err := os.MkdirAll(s.Settings.TmpDir(), 0o755); err != nil {
				return err
			}
			staged := filepath.Join(s.Settings.TmpDir(), "send-"+security.TokenHex(8)+".txt")
			if err := os.WriteFile(staged, []byte(row.TextContent.String), 0o644); err != nil {
				return err
			}
			fname := row.FileName.String
			if fname == "" {
				fname = row.ID + ".txt"
			}
			payload = &FilePayload{
				Path:        staged,
				FileName:    fname,
				ContentType: row.ContentType,
				Size:        row.Size,
			}
		}
		view = s.viewOf(row, "", nil)
		return nil
	})
	if err != nil {
		if payload != nil {
			s.Release(payload)
		}
		return nil, nil, err
	}
	return view, payload, nil
}

// Purge cleans up expired shares, exhausted shares, old tombstones, expired OTA tokens, and orphan files.
func (s *Service) Purge(moment int64) (map[string]int, error) {
	if moment <= 0 {
		moment = nowUnix()
	}
	burned, removed, otaRemoved := 0, 0, 0
	tombstoneCutoff := moment - int64(s.Settings.TombstoneHours)*3600

	err := s.DB.Transaction(func(q db.Queryer) error {
		rows, err := q.Query(
			`SELECT `+selectShareCols+` FROM shares WHERE burned_at IS NULL AND expires_at IS NOT NULL AND expires_at <= ?`,
			moment,
		)
		if err != nil {
			return err
		}
		expired, err := scanShareRows(rows)
		_ = rows.Close()
		if err != nil {
			return err
		}
		for _, r := range expired {
			s.burnRow(q, r, "expired", "")
			burned++
		}

		rows2, err := q.Query(
			`SELECT ` + selectShareCols + ` FROM shares WHERE burned_at IS NULL AND max_reads >= 0 AND read_count >= max_reads`,
		)
		if err != nil {
			return err
		}
		exhausted, err := scanShareRows(rows2)
		_ = rows2.Close()
		if err != nil {
			return err
		}
		for _, r := range exhausted {
			s.burnRow(q, r, "exhausted", "")
			burned++
		}

		res, err := q.Exec(`DELETE FROM shares WHERE burned_at IS NOT NULL AND burned_at <= ?`, tombstoneCutoff)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err == nil {
			removed = int(n)
		}

		res2, err := q.Exec(`DELETE FROM ota_tokens WHERE expires_at IS NOT NULL AND expires_at <= ?`, moment)
		if err != nil {
			return err
		}
		if n, err := res2.RowsAffected(); err == nil {
			otaRemoved = int(n)
		}

		_, _ = q.Exec(`DELETE FROM events WHERE at <= ?`, tombstoneCutoff)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.PruneOrphans()
	return map[string]int{
		"burned":      burned,
		"removed":     removed,
		"ota_removed": otaRemoved,
	}, nil
}

func (s *Service) PruneOrphans() int {
	known := make(map[string]struct{})
	if rows, err := s.DB.SQL().Query(`SELECT blob FROM shares WHERE blob IS NOT NULL`); err == nil {
		for rows.Next() {
			var b string
			if rows.Scan(&b) == nil {
				known[b] = struct{}{}
			}
		}
		_ = rows.Close()
	}
	if rows, err := s.DB.SQL().Query(`SELECT blob FROM share_files WHERE blob IS NOT NULL`); err == nil {
		for rows.Next() {
			var b string
			if rows.Scan(&b) == nil {
				known[b] = struct{}{}
			}
		}
		_ = rows.Close()
	}

	count := 0
	blobRoot := s.Settings.BlobDir()
	_ = filepath.Walk(blobRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(blobRoot, path)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if _, ok := known[relSlash]; !ok {
			if os.Remove(path) == nil {
				count++
			}
		}
		return nil
	})

	cutoff := time.Now().Add(-time.Hour)
	if entries, err := os.ReadDir(s.Settings.TmpDir()); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(filepath.Join(s.Settings.TmpDir(), e.Name()))
			}
		}
	}
	return count
}
