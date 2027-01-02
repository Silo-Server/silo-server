package catalog

import (
	"context"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/mediaartifact"
)

// PendingFramePoster is a movie with no poster that the extras frame task
// gives one taken from its own video. Its poster_source_path is empty, or the
// StillSourceFramePrefix marker of a frame whose stored copy was lost.
type PendingFramePoster struct {
	ContentID    string
	PosterSource string // the source to compare against when saving
	FileID       int
	Duration     int    // seconds, 0 when unknown
	FrameKey     string // identifies the file's current content
}

// ListPendingFramePosters returns up to limit movies with no poster and no
// image on its way, each with one file: the lowest-id live main file with a
// known duration (the frame position depends on it) and no failure under key
// that blocks it. A sidecar or provider poster waiting for its copy keeps a
// source of its own, so the movie is not listed; a frame whose copy the
// artwork reconciler cleared keeps its frame source, so it is listed again. A
// movie waits while it is pending its first match, while its images are
// locked, and while none of its files in an enabled library qualifies. A
// movie whose live main files are not all in the same libraries is never
// listed, whatever state those files are in: its poster is shown in every
// library the movie is in, and a frame from one library's file would show a
// viewer of another library a file they may not see. A failure blocks a file while the file is unchanged: for good when it cannot
// be decoded, otherwise until its retry time, whichever server recorded it.
//
// The empty poster_path is an equality probe on idx_media_items_poster_path_gc,
// so the scan reads only the items with no poster. For each item, a single
// LATERAL pass over its live main files checks that all of them belong to the
// same libraries (MIN = MAX over fileLibrarySetSQL) and picks the
// lowest-id eligible, unblocked file, avoiding a self-join on media_files and
// letting ORDER BY mi.content_id LIMIT stop once the batch is filled.
func (r *ItemRepository) ListPendingFramePosters(ctx context.Context, failures mediaartifact.Key, limit int) ([]PendingFramePoster, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT mi.content_id, mi.poster_source_path, f.id, f.duration::int, `+frameKeySQL+`
		FROM media_items mi
		JOIN LATERAL (
			SELECT mf.id, mf.duration, mf.file_size, mf.file_modified_at
			FROM (
				SELECT mf.id, mf.duration, mf.file_hash, mf.file_size, mf.file_modified_at, mf.media_folder_id,
					MIN(`+fileLibrarySetSQL+`) OVER () AS min_libraries,
					MAX(`+fileLibrarySetSQL+`) OVER () AS max_libraries
				FROM media_files mf
				WHERE mf.content_id = mi.content_id
					AND mf.episode_id IS NULL AND mf.extra_id IS NULL AND mf.missing_since IS NULL
			) mf
			JOIN media_folders folder ON folder.id = mf.media_folder_id AND folder.enabled
			LEFT JOIN media_intro_fingerprints art
				ON art.media_file_id = mf.id
				AND art.algorithm_version = $2
				AND art.config_hash = $3
				AND art.kind = $4
			WHERE mf.min_libraries = mf.max_libraries
				AND mf.duration > 0 AND mf.file_size IS NOT NULL
				AND NOT COALESCE(
					art.file_hash = COALESCE(mf.file_hash, '')
					AND art.file_size = mf.file_size
					AND art.duration_seconds = mf.duration
					AND (art.status = $5 OR (art.status = $6 AND art.retry_after > NOW())),
					false)
			ORDER BY mf.id
			LIMIT 1
		) f ON true
		WHERE mi.poster_path = ''
			AND mi.type = 'movie'
			AND (mi.poster_source_path = '' OR starts_with(mi.poster_source_path, $1))
			AND mi.status IS DISTINCT FROM 'pending'
			AND NOT `+itemSlotLockedSQL("mi.locked_fields", fieldPosterLocked)+`
		ORDER BY mi.content_id
		LIMIT $7`,
		StillSourceFramePrefix, failures.AlgorithmVersion, failures.ConfigHash, failures.Kind,
		mediaartifact.StatusUnusable, mediaartifact.StatusFailed, limit)
	if err != nil {
		return nil, fmt.Errorf("query movies needing a frame poster: %w", err)
	}
	defer rows.Close()
	var pending []PendingFramePoster
	for rows.Next() {
		var p PendingFramePoster
		if err := rows.Scan(&p.ContentID, &p.PosterSource, &p.FileID, &p.Duration, &p.FrameKey); err != nil {
			return nil, fmt.Errorf("scan movie needing a frame poster: %w", err)
		}
		pending = append(pending, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate movies needing a frame poster: %w", err)
	}
	return pending, nil
}

// SetFramePosterIfSource records a poster taken from the item's video. It
// applies only while the poster slot is still empty with expectedSource as
// its source, the poster is unlocked, and the item's live main files are
// still in the same libraries, so a sidecar, provider image, upload or admin pick
// that landed meanwhile is never overwritten, and a movie that gained a file
// in another library meanwhile gets no frame; the frame is then left to the
// artwork revision GC. It reports whether it wrote.
func (r *ItemRepository) SetFramePosterIfSource(ctx context.Context, contentID, expectedSource, path, source, thumbhash string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE media_items
		SET poster_path = $3, poster_source_path = $4, poster_thumbhash = $5, updated_at = NOW()
		WHERE content_id = $1
			AND poster_path = ''
			AND poster_source_path = $2
			AND NOT `+itemSlotLockedSQL("locked_fields", fieldPosterLocked)+`
			AND NOT `+spansLibrariesSQL("media_items.content_id"),
		contentID, expectedSource, path, source, thumbhash)
	if err != nil {
		return false, fmt.Errorf("set frame poster: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ClearStaleFramePosters empties the poster slot of every item that shows a
// frame, or waits to take one again, when the frame may no longer be shown:
// the file it was taken from is no longer a live main file of the item
// (missing, deleted, moved to another item, or a source that names no file),
// or the item's live main files are no longer in the same libraries. The poster
// is shown in every library the item is in, and the frame came from one
// library's file. That access rule outranks the images lock: a frame was
// never anyone's choice. It returns how many it cleared. The cleared slot has
// no source, so the pending list takes the item again, with a file it has
// now, while they are all in the same libraries. The stored frame is left to the artwork
// revision GC.
//
// The prefix test is the predicate of the partial index
// idx_media_items_frame_poster, so only frame-sourced rows are read. Each
// probes its frame's file by the media_files primary key, and its other files
// through idx_media_files_active_content_folder.
func (r *ItemRepository) ClearStaleFramePosters(ctx context.Context) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE media_items
		SET poster_path = '', poster_source_path = '', poster_thumbhash = '', updated_at = NOW()
		WHERE poster_source_path LIKE `+frameSourcePatternSQL+`
			AND (`+frameFileGoneSQL+`
				OR `+spansLibrariesSQL("media_items.content_id")+`)`)
	if err != nil {
		return 0, fmt.Errorf("clear stale frame posters: %w", err)
	}
	return tag.RowsAffected(), nil
}

// frameFileGoneSQL holds when the media_items row's frame source does not
// name a live main file of the item. The source is StillSourceFramePrefix and
// a frame key (frameKeySQL), which starts with the file id. A source whose id
// does not parse matches no file, so it counts as gone; the regex admits only
// digits short enough for bigint, so the cast cannot fail.
const frameFileGoneSQL = `NOT EXISTS (
				SELECT 1 FROM media_files src
				WHERE src.id = substring(media_items.poster_source_path FROM '^frame:([0-9]{1,18})\?')::bigint
					AND src.content_id = media_items.content_id
					AND src.missing_since IS NULL AND src.episode_id IS NULL AND src.extra_id IS NULL
			)`

// frameSourcePatternSQL is the LIKE pattern of StillSourceFramePrefix, spelled
// out as a literal because it must equal the predicate of the partial index
// idx_media_items_frame_poster (migration
// 20261116235542_add_media_items_frame_poster_index.sql) for the planner to
// use the index. Change the three together.
const frameSourcePatternSQL = `'frame:%'`

// fileLibrarySetSQL is every library the media_files row mf belongs to, in ID
// order: who owns the file and how the others are listed depend on scan order.
const fileLibrarySetSQL = `ARRAY(SELECT lib FROM unnest(mf.media_folder_id || mf.shared_library_ids) lib ORDER BY lib)`

// spansLibrariesSQL holds when the item whose content_id is contentID has
// live main files that are not all in the same libraries, enabled or not,
// whatever state the files are in. It probes idx_media_files_active_content_folder once per
// item (avoiding a correlated self-join that can plan quadratically before
// ANALYZE).
func spansLibrariesSQL(contentID string) string {
	return `(SELECT COUNT(DISTINCT ` + fileLibrarySetSQL + `) > 1
				FROM media_files mf
				WHERE mf.content_id = ` + contentID + `
					AND mf.missing_since IS NULL AND mf.episode_id IS NULL AND mf.extra_id IS NULL)`
}
