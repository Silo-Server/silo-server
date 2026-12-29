package epg

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// ScopeChange is what an edit of a guide source's scope, or one that turned a
// limited one off, changed for others.
type ScopeChange struct {
	// Changed is an edit that gave the guide source another scope.
	Changed bool
	// Released are the channels set back to none, whose programs of the
	// guide source ended with the edit.
	Released []string
	// Freed are the live sources that lost channels, or that the guide source
	// no longer goes first for (livetv.GuideScopes.First), turned off
	// included: other guide sources may match their channels now.
	Freed []string
}

// lockScope locks the live sources a scope names and refuses one that is not
// there. Every write that takes them takes them before a guide source's row.
func lockScope(ctx context.Context, tx pgx.Tx, scope *livetv.GuideScope) error {
	if scope == nil || !scope.Limited {
		return nil
	}
	tag, err := tx.Exec(ctx, `SELECT 1 FROM tv_sources WHERE id = ANY($1) AND kind <> 'scheduled' ORDER BY id FOR KEY SHARE`, scope.SourceIDs)
	if err != nil {
		return err
	}
	if int(tag.RowsAffected()) != len(scope.SourceIDs) {
		return livetv.UnknownScopeSource()
	}
	return nil
}

// writeScope replaces a guide source's scope. The caller holds its row.
func writeScope(ctx context.Context, tx pgx.Tx, id string, scope livetv.GuideScope) error {
	if _, err := tx.Exec(ctx, `UPDATE tv_epg_sources SET scope = CASE WHEN $2 THEN 'sources' ELSE 'all' END WHERE id = $1`, id, scope.Limited); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM tv_epg_source_scope WHERE epg_source_id = $1`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO tv_epg_source_scope (epg_source_id, source_id) SELECT $1, unnest($2::text[])`, id, scope.SourceIDs)
	return err
}

// changeScope replaces a guide source's scope and lets go of the channels it
// leaves out: those the guide source holds automatically go back to none, with
// its programs from now on, and nothing says any more that it has a channel
// back (livetv.MappableChannel.TakenFrom). An override stays. The caller holds
// the guide source's row.
func (s *Store) changeScope(ctx context.Context, tx pgx.Tx, id string, before, after livetv.GuideScope) (ScopeChange, error) {
	if before.Limited == after.Limited && slices.Equal(before.SourceIDs, after.SourceIDs) {
		return ScopeChange{}, nil
	}
	change := ScopeChange{Changed: true}
	if err := writeScope(ctx, tx, id, after); err != nil {
		return change, err
	}
	for _, source := range before.SourceIDs {
		if !after.Limited || !after.Serves(source) {
			change.Freed = append(change.Freed, source)
		}
	}
	if !after.Limited {
		return change, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id, source_id FROM tv_channels
		WHERE guide_source_id = $1 AND guide_match NOT IN ('override', 'off') AND NOT source_id = ANY($2) ORDER BY id FOR UPDATE`,
		id, after.SourceIDs)
	if err != nil {
		return change, err
	}
	type released struct{ ID, Live string }
	left, err := pgx.CollectRows(rows, pgx.RowToStructByPos[released])
	if err != nil {
		return change, err
	}
	for _, channel := range left {
		change.Released = append(change.Released, channel.ID)
		if !slices.Contains(change.Freed, channel.Live) {
			change.Freed = append(change.Freed, channel.Live)
		}
	}
	now := s.now()
	for _, write := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE tv_channels SET guide_source_id = NULL, guide_channel_key = '', guide_match = 'none', revision = revision + 1, updated_at = now()
			WHERE id = ANY($1)`, []any{change.Released}},
		{`DELETE FROM tv_epg_programs WHERE channel_id = ANY($1) AND epg_source_id = $2 AND start_at >= $3`, []any{change.Released, id, now}},
		{`UPDATE tv_epg_programs SET end_at = $3 WHERE channel_id = ANY($1) AND epg_source_id = $2 AND start_at < $3 AND end_at > $3`,
			[]any{change.Released, id, now}},
		// In channel order, as every writer of several channels' misses
		// takes them. An override's are its own guide's still.
		{`DELETE FROM tv_channel_guide_misses WHERE channel_id IN (
			SELECT m.channel_id FROM tv_channel_guide_misses m JOIN tv_channels c ON c.id = m.channel_id
			WHERE m.epg_source_id = $1 AND NOT c.source_id = ANY($2)
			  AND (c.guide_match <> 'override' OR c.guide_source_id IS DISTINCT FROM $1)
			ORDER BY m.channel_id FOR UPDATE OF m)`, []any{id, after.SourceIDs}},
	} {
		if _, err := tx.Exec(ctx, write.sql, write.args...); err != nil {
			return change, err
		}
	}
	return change, nil
}

// readScopes reads the limited guide sources, nil for none.
func readScopes(ctx context.Context, db querier) (livetv.GuideScopes, error) {
	//nolint:rowserrcheck // pgx.ForEachRow answers the rows' error
	rows, err := db.Query(ctx, `SELECT id, enabled, `+scopeSourcesColumn+` FROM tv_epg_sources WHERE scope = 'sources'`)
	if err != nil {
		return nil, err
	}
	var (
		scopes  livetv.GuideScopes
		id      string
		enabled bool
		sources []string
	)
	_, err = pgx.ForEachRow(rows, []any{&id, &enabled, &sources}, func() error {
		if scopes == nil {
			scopes = livetv.GuideScopes{}
		}
		scopes[id] = livetv.LimitedGuide{Enabled: enabled, SourceIDs: slices.Clone(sources)}
		return nil
	})
	return scopes, err
}

// scopesMoved reports a guide source of ids whose scope is not the one read.
// A limited one turned on or off counts: it goes first only while it is on.
func scopesMoved(read, now livetv.GuideScopes, ids []string) bool {
	return slices.ContainsFunc(ids, func(id string) bool {
		was, wasLimited := read[id]
		is, isLimited := now[id]
		return wasLimited != isLimited || was.Enabled != is.Enabled || !slices.Equal(was.SourceIDs, is.SourceIDs)
	})
}

// Mappable answers every live channel as matching reads it.
func (s *Store) Mappable(ctx context.Context) ([]livetv.MappableChannel, error) {
	return s.mappable(ctx, "")
}

// mappable is Mappable for a refresh of one guide source, "" for any: a
// limited one reads the channels of its live sources and those mapped to it.
// The scopes and the channels are read in one snapshot.
func (s *Store) mappable(ctx context.Context, guideSourceID string) ([]livetv.MappableChannel, error) {
	var channels []livetv.MappableChannel
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		scopes, err := readScopes(ctx, tx)
		if err != nil {
			return err
		}
		where, args := liveChannels, []any{s.now().Add(-livetv.SharedIDAbsentFor)}
		if limited, ok := scopes[guideSourceID]; ok {
			where += ` AND (source_id = ANY($2) OR guide_source_id = $3)`
			args = append(args, limited.SourceIDs, guideSourceID)
		}
		rows, err := tx.Query(ctx, `SELECT `+mappingColumns+` FROM tv_channels`+missesJoin+` WHERE `+where+` ORDER BY id`, args...)
		if err != nil {
			return err
		}
		channels, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (livetv.MappableChannel, error) {
			c, err := s.scanMappable(row)
			c.Scopes = scopes
			return c, err
		})
		return err
	})
	return channels, storeError(err)
}

// SetMatched stores the mappings MatchGuide gave for the lineup a refresh
// read, as SetMappingsFrom does, unless the scope of a guide source it maps to
// or takes a channel from has changed since (livetv.ErrStale). It reports how
// many channels were left as another writer had made them meanwhile.
func (s *Store) SetMatched(ctx context.Context, lineup []livetv.MappableChannel, mappings map[string]livetv.GuideMapping) (lost int, err error) {
	from := make(map[string]livetv.GuideMapping, len(lineup))
	var scopes livetv.GuideScopes
	for _, c := range lineup {
		from[c.ID], scopes = c.Current, c.Scopes
	}
	return s.writeMappings(ctx, from, scopes, mappings)
}

// scopeServes reports whether a guide source may match channels of a live
// source, read in tx after the guide source's row was locked.
func scopeServes(ctx context.Context, tx pgx.Tx, guideSourceID, liveSourceID string) (serves bool, err error) {
	err = tx.QueryRow(ctx, `
		SELECT scope = 'all' OR EXISTS (SELECT 1 FROM tv_epg_source_scope l WHERE l.epg_source_id = s.id AND l.source_id = $2)
		FROM tv_epg_sources s WHERE id = $1`, guideSourceID, liveSourceID).Scan(&serves)
	return serves, err
}
