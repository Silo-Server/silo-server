package sourcestore

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/channelrow"
	"github.com/Silo-Server/silo-server/internal/tv"
)

func (s *Store) ListSourceChannels(ctx context.Context, sourceID string) ([]livetv.SourceChannel, error) {
	if err := s.sourceExists(ctx, sourceID); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `SELECT `+channelrow.Columns+` FROM tv_channels WHERE source_id = $1 ORDER BY created_at, id`, sourceID)
	if err != nil {
		return nil, dbError(err)
	}
	out, err := pgx.CollectRows(rows, channelrow.Scan(s.now()))
	return out, dbError(err)
}

// likePattern is search as a pattern that matches it anywhere, its own
// wildcards taken as they are.
func likePattern(search string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(search) + "%"
}

// ListSourceChannelPage is livetv.SourceAdmin.ListSourceChannelPage: by id,
// which is the order channels were added in.
func (s *Store) ListSourceChannelPage(ctx context.Context, sourceID string, query livetv.SourceChannelQuery) (livetv.SourceChannelPage, error) {
	limit := query.Limit
	switch {
	case limit == 0:
		limit = livetv.DefaultSourceChannelPage
	case limit < 0 || limit > livetv.MaxSourceChannelPage:
		return livetv.SourceChannelPage{}, &livetv.FieldError{Field: "limit", Detail: fmt.Sprintf("from 1 to %d", livetv.MaxSourceChannelPage)}
	}
	if err := validateChannelFilter(query.SourceChannelFilter, ""); err != nil {
		return livetv.SourceChannelPage{}, err
	}
	if !usableText(query.ChannelID, livetv.MaxIDBytes) {
		return livetv.SourceChannelPage{}, &livetv.FieldError{Field: "channel_id", Detail: "invalid channel id"}
	}
	if !usableText(query.After, livetv.MaxIDBytes) {
		return livetv.SourceChannelPage{}, &livetv.FieldError{Field: "cursor", Detail: "not a position in the list"}
	}
	if err := s.sourceExists(ctx, sourceID); err != nil {
		return livetv.SourceChannelPage{}, err
	}
	now := s.now()
	args := channelFilterArgs(sourceID, query.SourceChannelFilter, now)
	rows, err := s.db.Query(ctx, `SELECT `+channelrow.Columns+` FROM tv_channels
		WHERE `+channelFilterSQL+` AND id > $11 AND ($12 = '' OR id = $12) ORDER BY id LIMIT $13`,
		append(args, query.After, query.ChannelID, limit+1)...)
	if err != nil {
		return livetv.SourceChannelPage{}, dbError(err)
	}
	channels, err := pgx.CollectRows(rows, channelrow.Scan(now))
	if err != nil {
		return livetv.SourceChannelPage{}, dbError(err)
	}
	page := livetv.SourceChannelPage{Channels: channels}
	if len(channels) > limit {
		page.Channels, page.More = channels[:limit], true
	}
	if query.After == "" {
		matching := len(channels)
		if page.More {
			if err := s.db.QueryRow(ctx, `SELECT count(*) FROM tv_channels WHERE `+channelFilterSQL+` AND ($11 = '' OR id = $11)`,
				append(args, query.ChannelID)...).Scan(&matching); err != nil {
				return livetv.SourceChannelPage{}, dbError(err)
			}
		}
		page.Matching = &matching
	}
	return page, nil
}

// channelFilterSQL keeps the channels of a source a filter keeps, by the
// arguments channelFilterArgs gives: one rule for the list, its count and a
// switch. A mark found at open lapses as the scanner reads it
// (channelrow.Lapsed).
const channelFilterSQL = `source_id = $1 AND ($2::text IS NULL OR source_group COLLATE "C" = $2) AND ($3::bool IS NULL OR enabled = $3)
	AND ($4::bool IS NULL OR present = $4)
	AND ($5 = '' OR name ILIKE $6 OR source_name ILIKE $6 OR number ILIKE $6 OR source_group ILIKE $6 OR guide_id ILIKE $6)
	AND ($7::bool IS NULL OR (guide_match IN ('override', 'guide_id', 'name')) = $7) AND ($8 = '' OR guide_match = $8)
	AND ($9::bool IS NULL OR (unsupported_reason = '' OR (unsupported_at IS NOT NULL AND unsupported_at < $10)) = $9)`

func channelFilterArgs(sourceID string, f livetv.SourceChannelFilter, now time.Time) []any {
	search := strings.TrimSpace(f.Search)
	return []any{sourceID, f.Group, f.Enabled, f.Present, search, likePattern(search), f.Matched, string(f.Match), f.Playable, now.Add(-livetv.UnplayableFor)}
}

// validateChannelFilter checks a filter's texts; at is what a refusal's
// field begins with.
func validateChannelFilter(f livetv.SourceChannelFilter, at string) error {
	if !usableText(strings.TrimSpace(f.Search), livetv.MaxChannelSearchBytes) {
		return &livetv.FieldError{Field: at + "q", Detail: fmt.Sprintf("at most %d bytes of text", livetv.MaxChannelSearchBytes)}
	}
	if f.Group != nil && !usableText(*f.Group, livetv.MaxGroupBytes) {
		return &livetv.FieldError{Field: at + "group", Detail: fmt.Sprintf("at most %d bytes of text", livetv.MaxGroupBytes)}
	}
	return nil
}

// ListSourceGroups is livetv.SourceAdmin.ListSourceGroups, by name in
// byte order.
func (s *Store) ListSourceGroups(ctx context.Context, sourceID string, query livetv.SourceGroupQuery) (livetv.SourceGroupPage, error) {
	limit := query.Limit
	switch {
	case limit == 0:
		limit = livetv.DefaultSourceGroupPage
	case limit < 0 || limit > livetv.MaxSourceGroupPage:
		return livetv.SourceGroupPage{}, &livetv.FieldError{Field: "limit", Detail: fmt.Sprintf("from 1 to %d", livetv.MaxSourceGroupPage)}
	}
	if err := validateGroups(query.Names); err != nil {
		return livetv.SourceGroupPage{}, err
	}
	if query.After != nil && !usableText(*query.After, livetv.MaxGroupBytes) {
		return livetv.SourceGroupPage{}, &livetv.FieldError{Field: "cursor", Detail: "not a position in the list"}
	}
	if !usableText(query.Search, livetv.MaxSourceGroupSearchBytes) {
		return livetv.SourceGroupPage{}, &livetv.FieldError{Field: "q", Detail: fmt.Sprintf("text of at most %d bytes", livetv.MaxSourceGroupSearchBytes)}
	}
	if err := s.sourceExists(ctx, sourceID); err != nil {
		return livetv.SourceGroupPage{}, err
	}
	rows, err := s.db.Query(ctx, `
		SELECT source_group, count(*), count(*) FILTER (WHERE present), count(*) FILTER (WHERE enabled)
		FROM tv_channels WHERE source_id = $1 AND ($2::text IS NULL OR source_group COLLATE "C" > $2)
		  AND ($4 = '' OR strpos(lower(source_group), lower($4)) > 0)
		  AND ($5::text[] IS NULL OR source_group COLLATE "C" = ANY($5))
		GROUP BY source_group ORDER BY source_group COLLATE "C" LIMIT $3`, sourceID, query.After, limit+1, query.Search, query.Names)
	if err != nil {
		return livetv.SourceGroupPage{}, dbError(err)
	}
	groups, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (livetv.SourceGroup, error) {
		var g livetv.SourceGroup
		err := row.Scan(&g.Name, &g.Channels, &g.Present, &g.Enabled)
		return g, err
	})
	if err != nil {
		return livetv.SourceGroupPage{}, dbError(err)
	}
	page := livetv.SourceGroupPage{Groups: groups}
	if len(groups) > limit {
		page.Groups, page.More = groups[:limit], true
	}
	return page, nil
}

// sourceExists answers ErrNotFound for an id that is no live source. The
// paged reads ask it alone: a source's counts read every channel it has.
func (s *Store) sourceExists(ctx context.Context, id string) error {
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tv_sources WHERE id = $1 AND kind <> 'scheduled')`, id).Scan(&exists); err != nil {
		return dbError(err)
	}
	if !exists {
		return livetv.ErrNotFound
	}
	return nil
}

// usableText reports text a column can hold, within limit bytes: UTF-8
// with no NUL byte, which PostgreSQL refuses in text.
func usableText(s string, limit int) bool {
	return len(s) <= limit && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func validateGroups(groups []string) error {
	if len(groups) > livetv.MaxSwitchGroups || (groups != nil && len(groups) == 0) {
		return &livetv.FieldError{Field: "groups", Detail: fmt.Sprintf("from 1 to %d groups", livetv.MaxSwitchGroups)}
	}
	for _, group := range groups {
		if !usableText(group, livetv.MaxGroupBytes) {
			return &livetv.FieldError{Field: "groups", Detail: fmt.Sprintf("each at most %d bytes of text", livetv.MaxGroupBytes)}
		}
	}
	return nil
}

// validateSwitch checks that a switch selects one way, within its bounds.
func validateSwitch(change livetv.ChannelSwitch) error {
	ways := 0
	for _, given := range []bool{change.All, change.Groups != nil, change.ChannelIDs != nil, change.Filter != nil} {
		if given {
			ways++
		}
	}
	switch {
	case ways != 1:
		return &livetv.FieldError{Field: "all", Detail: "exactly one of all, groups, channel_ids and filter"}
	case change.Filter != nil && !change.Filter.Narrows():
		return &livetv.FieldError{Field: "filter", Detail: "at least one filter; the whole source is asked for with all"}
	case change.Expected != nil && change.ChannelIDs != nil:
		return &livetv.FieldError{Field: "expected_matched", Detail: "not with channel_ids, which name each channel"}
	case len(change.ChannelIDs) > livetv.MaxSwitchChannelIDs || (change.ChannelIDs != nil && len(change.ChannelIDs) == 0):
		return &livetv.FieldError{Field: "channel_ids", Detail: fmt.Sprintf("from 1 to %d ids", livetv.MaxSwitchChannelIDs)}
	}
	if change.Filter != nil {
		if err := validateChannelFilter(*change.Filter, "filter."); err != nil {
			return err
		}
	}
	if err := validateGroups(change.Groups); err != nil {
		return err
	}
	for _, id := range change.ChannelIDs {
		if !usableText(id, livetv.MaxIDBytes) {
			return &livetv.FieldError{Field: "channel_ids", Detail: fmt.Sprintf("each at most %d bytes of text", livetv.MaxIDBytes)}
		}
	}
	return nil
}

// SwitchSourceChannels is livetv.SourceAdmin.SwitchSourceChannels. The
// source row is taken first, as a refresh takes it, then the selected
// channels in id order, as every other writer of several channels takes
// them, so that it waits for a refresh or an edit in progress and never
// deadlocks with one.
func (s *Store) SwitchSourceChannels(ctx context.Context, sourceID string, change livetv.ChannelSwitch) (livetv.SwitchResult, error) {
	if err := validateSwitch(change); err != nil {
		return livetv.SwitchResult{}, err
	}
	var result livetv.SwitchResult
	var changed []string
	err := s.inTx(ctx, func(tx pgx.Tx) (func(), error) {
		before, err := getSource(ctx, tx, sourceID, true)
		if err != nil {
			return nil, err
		}
		now := s.now()
		where, args := `source_id = $1 AND ($2 OR source_group COLLATE "C" = ANY($3) OR id = ANY($4))`,
			[]any{sourceID, change.All, change.Groups, change.ChannelIDs}
		if change.Filter != nil {
			where, args = channelFilterSQL, channelFilterArgs(sourceID, *change.Filter, now)
		}
		rows, err := tx.Query(ctx, `SELECT id, enabled FROM tv_channels WHERE `+where+` ORDER BY id FOR NO KEY UPDATE`, args...)
		if err != nil {
			return nil, dbError(err)
		}
		type selected struct {
			ID      string
			Enabled bool
		}
		matched, err := pgx.CollectRows(rows, pgx.RowToStructByPos[selected])
		if err != nil {
			return nil, dbError(err)
		}
		if change.Expected != nil && *change.Expected != len(matched) {
			return nil, tv.ErrSwitchCountChanged
		}
		result.Matched = len(matched)
		for _, c := range matched {
			if c.Enabled != change.Enabled {
				changed = append(changed, c.ID)
			}
		}
		result.Changed = len(changed)
		if len(changed) == 0 {
			return nil, nil
		}
		for from := 0; from < len(changed); from += lineupChunk {
			if _, err := tx.Exec(ctx, `UPDATE tv_channels SET enabled = $2, revision = revision + 1, updated_at = $3 WHERE id = ANY($1)`,
				changed[from:min(from+lineupChunk, len(changed))], change.Enabled, now); err != nil {
				return nil, dbError(err)
			}
		}
		// The switch is all that changed of the source: its enabled count
		// moved by the channels it changed, which need not be counted again.
		after := before
		if change.Enabled {
			after.EnabledCount += len(changed)
		} else {
			after.EnabledCount -= len(changed)
		}
		return s.audit(ctx, tx, Write{Action: auditActionUpdated, Before: &before, After: &after})
	})
	if err != nil {
		return livetv.SwitchResult{}, err
	}
	if change.Enabled {
		result.TurnedOn = changed
	}
	s.told(ctx, sourceID, changed)
	return result, nil
}
