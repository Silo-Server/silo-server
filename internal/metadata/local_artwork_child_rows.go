package metadata

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// childArtworkRow is the artwork slot a write computed for one stored season
// (its poster) or episode (its still).
type childArtworkRow struct {
	ContentID string
	Path      string
	Source    string
	Thumbhash string
}

// childArtworkTable is the table and the columns of one child level's slot.
type childArtworkTable struct {
	table, pathColumn, sourceColumn, thumbhashColumn string
	slotLock                                         MetadataField
}

// The tables and columns of the two slots.
const (
	childSeasonsTable     = "seasons"
	childPosterPath       = "poster_path"
	childPosterSourcePath = "poster_source_path"
	childPosterThumbhash  = "poster_thumbhash"
	childEpisodesTable    = "episodes"
	childStillPath        = "still_path"
	childStillSourcePath  = "still_source_path"
	childStillThumbhash   = "still_thumbhash"
)

var (
	seasonPosterTable = childArtworkTable{childSeasonsTable, childPosterPath, childPosterSourcePath, childPosterThumbhash, FieldPoster}
	episodeStillTable = childArtworkTable{childEpisodesTable, childStillPath, childStillSourcePath, childStillThumbhash, FieldStill}
)

// WriteSeasonArtwork sets the poster of stored seasons and changes no other
// column but updated_at. See writeChildArtwork.
func (r *LocalSidecarRepository) WriteSeasonArtwork(ctx context.Context, rows []childArtworkRow) error {
	return r.writeChildArtwork(ctx, seasonPosterTable, rows)
}

// WriteEpisodeArtwork sets the still of stored episodes and changes no other
// column but updated_at. See writeChildArtwork.
func (r *LocalSidecarRepository) WriteEpisodeArtwork(ctx context.Context, rows []childArtworkRow) error {
	return r.writeChildArtwork(ctx, episodeStillTable, rows)
}

// writeChildArtwork is the write of a reconcile: it sets one artwork slot of
// the stored rows named in rows, creates no row and leaves every other column
// as stored but updated_at, which moves with a changed slot, so a row a scan
// left as a placeholder keeps its source and stored-metadata fields. The rows
// are locked in content-ID order and the slots written in a later statement of
// the same READ COMMITTED transaction, which takes its snapshot after the locks
// were granted: an admin's pick that committed while the locks were awaited is
// seen, and a slot it locked (its own lock, or its series' Images lock) keeps a
// stored image, as the upserts keep one (catalog lockedArtworkAssignments). A
// slot that already holds the values is not written.
func (r *LocalSidecarRepository) writeChildArtwork(ctx context.Context, level childArtworkTable, rows []childArtworkRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, len(rows))
	paths := make([]string, len(rows))
	sources := make([]string, len(rows))
	thumbhashes := make([]string, len(rows))
	for i, row := range rows {
		ids[i], paths[i], sources[i], thumbhashes[i] = row.ContentID, row.Path, row.Source, row.Thumbhash
	}
	err := pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf(
			`SELECT content_id FROM %s WHERE content_id = ANY($1::text[]) ORDER BY content_id FOR NO KEY UPDATE`, level.table), ids); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, fmt.Sprintf(`
			UPDATE %[1]s SET %[2]s = w.path, %[3]s = w.source, %[4]s = w.thumbhash, updated_at = NOW()
			FROM UNNEST($1::text[], $2::text[], $3::text[], $4::text[]) AS w(content_id, path, source, thumbhash)
			WHERE %[1]s.content_id = w.content_id
			  AND (%[1]s.%[2]s, %[1]s.%[3]s, %[1]s.%[4]s) IS DISTINCT FROM (w.path, w.source, w.thumbhash)
			  AND NOT (COALESCE(%[5]d = ANY(%[1]s.locked_fields) OR EXISTS (
			        SELECT 1 FROM media_items WHERE content_id = %[1]s.series_id AND %[6]d = ANY(media_items.locked_fields)), false)
			      AND COALESCE(%[1]s.%[2]s, '') <> '')`,
			level.table, level.pathColumn, level.sourceColumn, level.thumbhashColumn, int(level.slotLock), int(FieldImages)),
			ids, paths, sources, thumbhashes)
		return err
	})
	if err != nil {
		return fmt.Errorf("writing %s artwork: %w", level.table, err)
	}
	return nil
}
