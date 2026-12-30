package service

import (
	"strings"

	"github.com/huexpub/blob_file_share/internal/db"
)

func dedupStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func (s *Service) ListOwnedShares(owners []string, baseURL string) ([]map[string]any, error) {
	list := dedupStrings(owners)
	if len(list) == 0 {
		return []map[string]any{}, nil
	}
	args := make([]any, len(list))
	for i, o := range list {
		args[i] = o
	}
	rows, err := s.DB.SQL().Query(
		`SELECT `+selectShareCols+` FROM shares WHERE owner_id IN (`+placeholders(len(list))+`) ORDER BY created_at DESC LIMIT 500`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	shareRows, err := scanShareRows(rows)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(shareRows))
	for _, r := range shareRows {
		out = append(out, s.viewOf(r, baseURL, nil))
	}
	return out, nil
}

func (s *Service) ClearOwnedShares(owners []string, ip string) (int, error) {
	list := dedupStrings(owners)
	if len(list) == 0 {
		return 0, nil
	}
	args := make([]any, len(list))
	for i, o := range list {
		args[i] = o
	}
	count := 0
	err := s.DB.Transaction(func(q db.Queryer) error {
		rows, err := q.Query(
			`SELECT `+selectShareCols+` FROM shares WHERE owner_id IN (`+placeholders(len(list))+`)`,
			args...,
		)
		if err != nil {
			return err
		}
		shareRows, err := scanShareRows(rows)
		_ = rows.Close()
		if err != nil {
			return err
		}
		for _, r := range shareRows {
			if !r.BurnedAt.Valid {
				s.burnRow(q, r, "history_clear", ip)
			}
			s.deleteRow(q, r.ID)
		}
		count = len(shareRows)
		return nil
	})
	return count, err
}

func (s *Service) StatusItems(owners []string, ids []string) ([]map[string]any, error) {
	ids = dedupStrings(ids)
	if len(ids) == 0 {
		return []map[string]any{}, nil
	}
	args := make([]any, 0, len(ids)+len(owners))
	for _, id := range ids {
		args = append(args, id)
	}
	ownerFilter := ""
	if owners != nil {
		ol := dedupStrings(owners)
		if len(ol) == 0 {
			return []map[string]any{}, nil
		}
		ownerFilter = ` AND owner_id IN (` + placeholders(len(ol)) + `)`
		for _, o := range ol {
			args = append(args, o)
		}
	}
	rows, err := s.DB.SQL().Query(
		`SELECT `+selectShareCols+` FROM shares WHERE id IN (`+placeholders(len(ids))+`)`+ownerFilter,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	shareRows, err := scanShareRows(rows)
	if err != nil {
		return nil, err
	}
	found := make(map[string]*shareRow, len(shareRows))
	for _, r := range shareRows {
		found[r.ID] = r
	}
	items := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		r, ok := found[id]
		if !ok {
			items = append(items, map[string]any{
				"id":         id,
				"state":      "deleted",
				"read_count": 0,
				"remaining":  0,
			})
			continue
		}
		var exp any
		if r.ExpiresAt.Valid {
			exp = r.ExpiresAt.Int64
		}
		items = append(items, map[string]any{
			"id":         id,
			"state":      stateOf(r),
			"read_count": r.ReadCount,
			"remaining":  remainingOf(r),
			"expires_at": exp,
		})
	}
	return items, nil
}

func (s *Service) BurnOwnedShare(owners []string, shareID, ip string) (map[string]any, error) {
	list := dedupStrings(owners)
	if len(list) == 0 {
		return nil, NewError("not_found", "分享不存在或不属于当前账户", 404)
	}
	args := make([]any, 0, len(list)+1)
	args = append(args, shareID)
	for _, o := range list {
		args = append(args, o)
	}

	var snap map[string]any
	err := s.DB.Transaction(func(q db.Queryer) error {
		row, err := scanShareRow(q.QueryRow(
			`SELECT `+selectShareCols+` FROM shares WHERE id = ? AND owner_id IN (`+placeholders(len(list))+`)`,
			args...,
		))
		if err != nil {
			return NewError("not_found", "分享不存在或不属于当前账户", 404)
		}
		if !row.BurnedAt.Valid {
			s.burnRow(q, row, "manual", ip)
		}
		s.deleteRow(q, shareID)
		snap = s.viewOf(row, "", nil)
		return nil
	})
	if err != nil {
		return nil, err
	}
	snap["state"] = "deleted"
	return snap, nil
}
