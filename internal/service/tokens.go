package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/huexpub/blob_file_share/internal/db"
	"github.com/huexpub/blob_file_share/internal/security"
)

const (
	TokenPrefix       = "bfs_"
	MaxTokensPerOwner = 10
)

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Service) CreateToken(owner, label string) (map[string]any, error) {
	if owner == "" || owner == "anonymous" {
		return nil, NewError("forbidden", "需要登录后才能创建 token", 403)
	}
	var token string
	err := s.DB.Transaction(func(q db.Queryer) error {
		var count int
		if err := q.QueryRow(`SELECT COUNT(*) FROM api_tokens WHERE owner_id = ?`, owner).Scan(&count); err != nil {
			return err
		}
		if count >= MaxTokensPerOwner {
			return NewError("too_many_tokens", fmt.Sprintf("每个人最多 %d 个 token，请先撤销不用的", MaxTokensPerOwner), 409)
		}
		token = TokenPrefix + security.TokenURLSafe(32)
		_, err := q.Exec(
			`INSERT INTO api_tokens (token_hash, owner_id, label, created_at) VALUES (?,?,?,?)`,
			tokenDigest(token), owner, nullStr(strings.TrimSpace(label)), nowUnix(),
		)
		if err != nil {
			return err
		}
		s.audit(q, "token_create", "", "", owner)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"token": token,
		"owner": owner,
		"label": label,
	}, nil
}

func (s *Service) ListTokens(owner string) ([]map[string]any, error) {
	rows, err := s.DB.SQL().Query(
		`SELECT label, created_at, last_used_at FROM api_tokens WHERE owner_id = ? ORDER BY created_at DESC`,
		owner,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := []map[string]any{}
	for rows.Next() {
		var label sql.NullString
		var createdAt int64
		var lastUsedAt sql.NullInt64
		if err := rows.Scan(&label, &createdAt, &lastUsedAt); err != nil {
			return nil, err
		}
		var lbl, last any
		if label.Valid {
			lbl = label.String
		}
		if lastUsedAt.Valid {
			last = lastUsedAt.Int64
		}
		items = append(items, map[string]any{
			"label":        lbl,
			"created_at":   createdAt,
			"last_used_at": last,
		})
	}
	return items, rows.Err()
}

func (s *Service) RevokeTokens(owner string, label *string) (int, error) {
	var count int
	err := s.DB.Transaction(func(q db.Queryer) error {
		var res sql.Result
		var err error
		if label == nil {
			res, err = q.Exec(`DELETE FROM api_tokens WHERE owner_id = ?`, owner)
		} else {
			res, err = q.Exec(`DELETE FROM api_tokens WHERE owner_id = ? AND label = ?`, owner, *label)
		}
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err == nil {
			count = int(n)
		}
		s.audit(q, "token_revoke", "", "", owner)
		return nil
	})
	return count, err
}

func (s *Service) ResolveTokenOwner(token string) string {
	if !strings.HasPrefix(token, TokenPrefix) {
		return ""
	}
	digest := tokenDigest(token)
	var owner string
	err := s.DB.Transaction(func(q db.Queryer) error {
		err := q.QueryRow(`SELECT owner_id FROM api_tokens WHERE token_hash = ?`, digest).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, _ = q.Exec(`UPDATE api_tokens SET last_used_at = ? WHERE token_hash = ?`, nowUnix(), digest)
		return nil
	})
	if err != nil {
		return ""
	}
	return owner
}
