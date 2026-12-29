package issues

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

const adminIssueColumns = issueColumns + `, COALESCE(mi.poster_path, ''),
	COALESCE((SELECT r.description FROM media_issue_reports r WHERE r.issue_id = i.id AND BTRIM(r.description) <> '' ORDER BY r.created_at DESC, r.id DESC LIMIT 1), '')`

const adminIssueJoins = ` LEFT JOIN media_items mi ON mi.content_id = COALESCE(NULLIF(i.series_content_id, ''), i.target_content_id)`

func scanAdminIssue(row pgx.Row) (Issue, error) {
	var it Issue
	dest, finish := issueDest(&it)
	dest = append(dest, &it.PosterPath, &it.LatestDescription)
	if err := row.Scan(dest...); err != nil {
		return Issue{}, err
	}
	finish()
	return it, nil
}

// adminIssue returns one issue with admin-only presentation fields (poster path
// and newest report preview).
func (s *Store) adminIssue(ctx context.Context, id string) (Issue, error) {
	it, err := scanAdminIssue(s.pool.QueryRow(ctx, `SELECT `+adminIssueColumns+` FROM media_issues i`+adminIssueJoins+` WHERE i.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Issue{}, ErrNotFound
	}
	if err != nil {
		return Issue{}, fmt.Errorf("issues: read issue: %w", err)
	}
	return it, nil
}
