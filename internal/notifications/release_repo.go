package notifications

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oklog/ulid/v2"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// ReleaseRepository owns episode_availability, notification_library_seed_state,
// and release_events.
type ReleaseRepository struct {
	pool *pgxpool.Pool
}

// NewReleaseRepository creates a ReleaseRepository.
func NewReleaseRepository(pool *pgxpool.Pool) *ReleaseRepository {
	return &ReleaseRepository{pool: pool}
}

// MarkLibrarySeeded records that availability seeding completed for the
// library. Idempotent.
func (r *ReleaseRepository) MarkLibrarySeeded(ctx context.Context, libraryID int) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO notification_library_seed_state (library_id, seeded_at)
		VALUES ($1, now())
		ON CONFLICT (library_id) DO NOTHING`, libraryID)
	return err
}

// firstScanEndedSQL is when the first full scan of library $1 ended for a kind,
// or NULL for a library first scanned by an older build. The share lock keeps the
// end from being lowered until what is recorded against it has been committed.
func firstScanEndedSQL(kind string) string {
	return `(SELECT ended_at FROM notification_first_scans WHERE library_id = $1 AND kind = ` + kind + ` FOR SHARE)`
}

// MarkFirstScanEnded stores now, by the database's clock that also dates the
// files, as the end of the library's first full scan for the kinds that have no
// earlier end yet. Libraries an older build scanned first are left out: when
// that scan ended is not known. Unless every kind has an end, it sets ended once
// the clock is read. A call that gets a time in ended is a retry and keeps it.
//
// Two servers can finish full scans of one library at once: a run whose
// heartbeat stops is given to another server while the first may still be
// scanning. The lock makes the second wait from the first one's clock reading
// to its commit, so ends are stored in order. Only a retry can find a later end
// stored, which it lowers.
func (r *ReleaseRepository) MarkFirstScanEnded(ctx context.Context, libraryID int, kinds []string, ended *time.Time) error {
	retry := !ended.IsZero()
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// PostgreSQL ends the transaction itself when this server drops off the
		// network, or its lock would fail the other servers' scans.
		if _, err := tx.Exec(ctx, `SELECT set_config('idle_in_transaction_session_timeout', '5s', true), set_config('statement_timeout', '20s', true)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('notification_first_scan:' || $1::integer, 0))`, libraryID); err != nil {
			return err
		}
		if !retry {
			var now time.Time
			var stored int
			if err := tx.QueryRow(ctx, `SELECT clock_timestamp(), (SELECT count(*) FROM notification_first_scans WHERE library_id = $1 AND kind = ANY($2))`,
				libraryID, kinds).Scan(&now, &stored); err != nil || stored == len(kinds) {
				return err
			}
			*ended = now
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO notification_first_scans (library_id, kind, ended_at)
			SELECT $1, k.kind, $3
			FROM unnest($2::text[]) k(kind)
			WHERE (EXISTS (SELECT 1 FROM notification_first_scans WHERE library_id = $1)
				OR NOT EXISTS (SELECT 1 FROM media_folders WHERE id = $1 AND last_scanned_at IS NOT NULL))
			  AND NOT EXISTS (SELECT 1 FROM notification_library_seed_state WHERE library_id = $1 AND k.kind = '`+EventKindEpisode+`')
			  AND NOT EXISTS (SELECT 1 FROM notification_content_seed_state WHERE library_id = $1 AND kind = k.kind)
			ON CONFLICT (library_id, kind) DO NOTHING`, libraryID, kinds, *ended)
		if err != nil || !retry {
			return err
		}
		return lowerFirstScanEnd(ctx, tx, libraryID, kinds, *ended)
	})
}

// lowerFirstScanEnd replaces later ends with ended, and forgets the titles added
// since that were recorded silently against them, unless a file that has gone
// missing was there before. The scan's own detection, or
// the next full scan, records them again as releases. The UPDATE waits for
// detections that have read the later end (firstScanEndedSQL).
func lowerFirstScanEnd(ctx context.Context, tx pgx.Tx, libraryID int, kinds []string, ended time.Time) error {
	for _, kind := range kinds {
		tag, err := tx.Exec(ctx, `
			UPDATE notification_first_scans SET ended_at = $3
			WHERE library_id = $1 AND kind = $2 AND ended_at > $3`, libraryID, kind, ended)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		if k, ok := flatKindByString(kind); ok {
			_, err = tx.Exec(ctx, `
				DELETE FROM `+k.AvailabilityTable+` a USING media_items mi
				WHERE a.library_id = $1 AND mi.content_id = a.item_id AND mi.type = $2
				  AND NOT EXISTS (SELECT 1 FROM release_events e WHERE e.library_id = $1 AND e.kind = $3 AND e.item_id = a.item_id)
				  AND a.item_id IN (SELECT mf.content_id FROM media_files mf
					WHERE `+catalog.FileInLibrariesSQL("mf", "ARRAY[$1]::int[]")+` AND mf.content_id IS NOT NULL AND mf.episode_id IS NULL
					GROUP BY mf.content_id HAVING min(mf.created_at) >= $4)`, libraryID, k.ItemType, kind, ended)
		} else {
			_, err = tx.Exec(ctx, `
				DELETE FROM episode_availability a USING episode_libraries el
				WHERE a.library_id = $1 AND a.released_at IS NULL
				  AND el.media_folder_id = $1 AND el.episode_id = a.episode_id AND el.first_seen_at >= $2`, libraryID, ended)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// availabilityInsertColumns is shared by the library-wide and path-scoped
// availability inserts.
const availabilityReturning = ` RETURNING episode_id, series_id, season_number, episode_number, episode_key, available_at`

// newReleaseWindow bounds how long after content was added to a library it
// can still become a release. Availability is recorded when a file links to
// an episode or item, which can happen long after the file arrived: a file
// that sat in the library unmatched until a parser fix or metadata correction
// is not news when it finally matches, so such content is recorded silently.
// The window leaves room for new episodes whose metadata lands a few days
// after the file.
//
// The window never reaches back past the end of the library's first full scan
// (notification_first_scans). That scan can end while titles it found still
// wait for a match, because another server holds them or a provider is down,
// and those are back catalog however late they match.
const newReleaseWindow = 14 * 24 * time.Hour

// availabilityOrdinalGuard excludes episode rows whose ordinals cannot fold
// into an int4 episode_key; without the season upper bound the key expression
// overflows in Postgres and aborts the whole insert. Must stay in sync with
// ValidEpisodeOrdinals (episode_key.go).
var availabilityOrdinalGuard = fmt.Sprintf(
	`e.season_number BETWEEN 0 AND %d AND e.episode_number BETWEEN 0 AND %d`,
	episodeKeyMaxSeason, episodeKeySeasonMultiplier-1)

// availabilityKeyExpr computes episode_key in SQL with the same fold as
// EpisodeKey (episode_key.go).
var availabilityKeyExpr = fmt.Sprintf(
	`e.season_number * %d + e.episode_number`, episodeKeySeasonMultiplier)

// presentEpisodeFileSQL is true when episode e has a file that is not
// missing: the availability test Home's Next Up lookup uses
// (catalog.buildListNextUpQuery's next_ep lateral), shared by nextUpEpisode
// and the fanout rule so both agree on which episodes are available.
const presentEpisodeFileSQL = `EXISTS (
			SELECT 1 FROM media_files mf
			WHERE mf.episode_id = e.content_id AND mf.missing_since IS NULL)`

// RecordAvailabilityForLibrary inserts episode_availability rows for every
// episode currently present in the library (one-way, idempotent) and, when
// emitEvents is true, creates release events for the newly inserted rows.
// Known episodes are left out before the insert, so an unchanged library writes
// and locks nothing. All four availability inserts go in ID order, so
// overlapping scans wait for each other instead of deadlocking.
// Returns (availability rows inserted, release events created).
func (r *ReleaseRepository) RecordAvailabilityForLibrary(ctx context.Context, libraryID int, emitEvents bool) (int, int, error) {
	query := `
		INSERT INTO episode_availability
			(library_id, episode_id, series_id, season_number, episode_number, episode_key)
		SELECT el.media_folder_id, e.content_id, e.series_id, e.season_number, e.episode_number,
		       ` + availabilityKeyExpr + `
		FROM episode_libraries el
		JOIN episodes e ON e.content_id = el.episode_id
		WHERE el.media_folder_id = $1
		  AND ` + availabilityOrdinalGuard + `
		  AND NOT EXISTS (
			SELECT 1 FROM episode_availability known
			WHERE known.library_id = el.media_folder_id AND known.episode_id = el.episode_id
		  )
		ORDER BY e.content_id
		ON CONFLICT DO NOTHING` + availabilityReturning
	return r.recordAvailability(ctx, libraryID, emitEvents, query, []any{libraryID})
}

// RecordAvailabilityForPaths inserts availability rows for episodes whose
// playable files live under the given scope paths (subtree/file ingest), and
// optionally creates release events for newly inserted rows.
func (r *ReleaseRepository) RecordAvailabilityForPaths(ctx context.Context, libraryID int, scopePaths []string, emitEvents bool) (int, int, error) {
	if len(scopePaths) == 0 {
		return 0, 0, nil
	}
	args := []any{libraryID}
	scopeConds := make([]string, 0, len(scopePaths))
	for _, path := range scopePaths {
		args = append(args, path)
		idx := len(args)
		scopeConds = append(scopeConds,
			fmt.Sprintf("(mf.file_path = $%d OR starts_with(mf.file_path, $%d || '/'))", idx, idx))
	}
	// A multi-episode file links only to its first episode. Use the same
	// file-number mapping as the scanner for every later episode it serves.
	query := `
		WITH scoped AS MATERIALIZED (
			SELECT mf.id, mf.episode_id, mf.multi_episode_end > mf.multi_episode_start AS spans
			FROM media_files mf
			WHERE ` + catalog.FileInLibrariesSQL("mf", "ARRAY[$1]::int[]") + `
			  AND mf.missing_since IS NULL
			  AND mf.episode_id IS NOT NULL
			  AND (` + strings.Join(scopeConds, " OR ") + `)
		)
		INSERT INTO episode_availability
			(library_id, episode_id, series_id, season_number, episode_number, episode_key)
		SELECT $1, e.content_id, e.series_id, e.season_number, e.episode_number,
		       ` + availabilityKeyExpr + `
		FROM episodes e
		WHERE e.content_id IN (
			SELECT episode_id FROM scoped
			UNION ALL
			SELECT spanned.content_id FROM scoped src
			CROSS JOIN LATERAL (` + catalog.SpannedEpisodesSQL("mf.id = src.id") + `) spanned
			WHERE src.spans
		)
		  AND ` + availabilityOrdinalGuard + `
		ORDER BY e.content_id
		ON CONFLICT DO NOTHING` + availabilityReturning
	return r.recordAvailability(ctx, libraryID, emitEvents, query, args)
}

// RekeyEpisodeAvailability gives the availability rows of the series'
// episodes the numbers the episodes have now, inside tx, keeping when each
// became available: an episode order change moves episodes to new numbers,
// and a row left on the old key would stop the episode that takes those
// numbers from ever being recorded. released_at moves with the row, so Next
// Up still treats a moved episode as released. Where another row already
// holds an episode's new key, that row stays and keeps the earlier
// available_at, with the released_at that goes with it.
func RekeyEpisodeAvailability(ctx context.Context, tx pgx.Tx, seriesID string, episodeIDs []string) error {
	if len(episodeIDs) == 0 {
		return nil
	}
	// Delete first, then insert: the episodes can trade keys.
	rows, err := tx.Query(ctx, `
		DELETE FROM episode_availability
		WHERE series_id = $1 AND episode_id = ANY($2::text[])
		RETURNING library_id, episode_id, available_at, created_at, released_at`, seriesID, episodeIDs)
	if err != nil {
		return fmt.Errorf("rekey episode availability: %w", err)
	}
	var libraries []int32
	var episodes []string
	var availableAt, createdAt []time.Time
	var releasedAt []*time.Time
	for rows.Next() {
		var library int32
		var episode string
		var available, created time.Time
		var released *time.Time
		if err := rows.Scan(&library, &episode, &available, &created, &released); err != nil {
			rows.Close()
			return fmt.Errorf("rekey episode availability: %w", err)
		}
		libraries, episodes = append(libraries, library), append(episodes, episode)
		availableAt, createdAt = append(availableAt, available), append(createdAt, created)
		releasedAt = append(releasedAt, released)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("rekey episode availability: %w", err)
	}
	if len(episodes) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO episode_availability
			(library_id, episode_id, series_id, season_number, episode_number, episode_key, available_at, created_at, released_at)
		SELECT v.library_id, e.content_id, e.series_id, e.season_number, e.episode_number,
		       `+availabilityKeyExpr+`, v.available_at, v.created_at, v.released_at
		FROM unnest($1::int[], $2::text[], $3::timestamptz[], $4::timestamptz[], $5::timestamptz[])
		     AS v(library_id, episode_id, available_at, created_at, released_at)
		JOIN episodes e ON e.content_id = v.episode_id
		WHERE `+availabilityOrdinalGuard+`
		ON CONFLICT (library_id, series_id, episode_key) DO UPDATE
		SET available_at = LEAST(episode_availability.available_at, EXCLUDED.available_at),
		    released_at = CASE WHEN EXCLUDED.available_at < episode_availability.available_at
		                       THEN EXCLUDED.released_at ELSE episode_availability.released_at END`,
		libraries, episodes, availableAt, createdAt, releasedAt); err != nil {
		return fmt.Errorf("rekey episode availability: %w", err)
	}
	return nil
}

// contentSeededSQL reports whether availability seeding completed for library
// $1 and kind $2: its first full scan has ended, or an older build or the
// startup task marked it. Episodes use the original library-wide marker table;
// every later kind shares notification_content_seed_state. The split is
// load-bearing: the library-wide table was already marked for every scanned
// library before the kind-keyed one existed.
const contentSeededSQL = `SELECT EXISTS (SELECT 1 FROM notification_first_scans WHERE library_id = $1 AND kind = $2)
	OR EXISTS (SELECT 1 FROM notification_content_seed_state WHERE library_id = $1 AND kind = $2)
	OR ($2 = '` + EventKindEpisode + `' AND EXISTS (SELECT 1 FROM notification_library_seed_state WHERE library_id = $1))`

// IsContentSeeded reports whether availability seeding completed for the
// library and content kind (contentSeededSQL).
func (r *ReleaseRepository) IsContentSeeded(ctx context.Context, libraryID int, kind string) (bool, error) {
	var seeded bool
	err := r.pool.QueryRow(ctx, contentSeededSQL, libraryID, kind).Scan(&seeded)
	return seeded, err
}

// seededInTx is IsContentSeeded after an availability insert: a title that
// arrived after the first full scan ended can only be seen once that end is
// stored, so a statement after the insert can't miss it.
func seededInTx(ctx context.Context, tx pgx.Tx, libraryID int, kind string) (seeded bool, err error) {
	if err = tx.QueryRow(ctx, contentSeededSQL, libraryID, kind).Scan(&seeded); err != nil {
		err = fmt.Errorf("read %s seed state: %w", kind, err)
	}
	return seeded, err
}

// MarkContentSeeded records that availability seeding completed for the
// library and content kind. Idempotent.
func (r *ReleaseRepository) MarkContentSeeded(ctx context.Context, libraryID int, kind string) error {
	if kind == EventKindEpisode {
		return r.MarkLibrarySeeded(ctx, libraryID)
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO notification_content_seed_state (library_id, kind, seeded_at)
		VALUES ($1, $2, now())
		ON CONFLICT (library_id, kind) DO NOTHING`, libraryID, kind)
	return err
}

// RecordItemAvailabilityForLibrary inserts availability rows for every item
// of the kind currently present in the library (one-way, idempotent) and,
// when emitEvents is true, creates release events for the newly inserted
// rows. Shared by every flat item kind (item_kind.go). Returns (availability
// rows inserted, release events created).
func (r *ReleaseRepository) RecordItemAvailabilityForLibrary(ctx context.Context, k flatItemKind, libraryID int, emitEvents bool) (int, int, error) {
	args := []any{libraryID, k.ItemType}
	var query string
	if k.AvailabilityTable == movieAvailabilityTable {
		query = `
			INSERT INTO movie_availability (library_id, item_id)
			SELECT mil.media_folder_id, mi.content_id
			FROM media_item_libraries mil
			JOIN media_items mi ON mi.content_id = mil.content_id AND mi.type = $2
			WHERE mil.media_folder_id = $1
			  AND NOT EXISTS (
				SELECT 1 FROM movie_availability known
				WHERE known.library_id = mil.media_folder_id AND known.item_id = mil.content_id
			  )
			ORDER BY mi.content_id
			ON CONFLICT (library_id, item_id) DO NOTHING
			RETURNING item_id, available_at`
	} else {
		query = `
			INSERT INTO item_availability (library_id, item_id, kind)
			SELECT mil.media_folder_id, mi.content_id, $3
			FROM media_item_libraries mil
			JOIN media_items mi ON mi.content_id = mil.content_id AND mi.type = $2
			WHERE mil.media_folder_id = $1
			  AND NOT EXISTS (
				SELECT 1 FROM item_availability known
				WHERE known.library_id = mil.media_folder_id AND known.item_id = mil.content_id AND known.kind = $3
			  )
			ORDER BY mi.content_id
			ON CONFLICT (library_id, item_id, kind) DO NOTHING
			RETURNING item_id, available_at`
		args = append(args, k.Kind)
	}
	return r.recordItemAvailability(ctx, k, libraryID, emitEvents, query, args)
}

// RecordItemAvailabilityForPaths inserts availability rows for items of the
// kind whose files live under the given scope paths (subtree/file ingest),
// and optionally creates release events for newly inserted rows.
func (r *ReleaseRepository) RecordItemAvailabilityForPaths(ctx context.Context, k flatItemKind, libraryID int, scopePaths []string, emitEvents bool) (int, int, error) {
	if len(scopePaths) == 0 {
		return 0, 0, nil
	}
	args := []any{libraryID, k.ItemType}
	// The column list doubles as the ON CONFLICT target: both tables' primary
	// keys are exactly their insert columns.
	insertCols, selectExtra := "(library_id, item_id)", ""
	if k.AvailabilityTable != movieAvailabilityTable {
		args = append(args, k.Kind)
		insertCols, selectExtra = "(library_id, item_id, kind)", ", $3"
	}
	scopeConds := make([]string, 0, len(scopePaths))
	for _, path := range scopePaths {
		args = append(args, path)
		idx := len(args)
		scopeConds = append(scopeConds,
			fmt.Sprintf("(mf.file_path = $%d OR starts_with(mf.file_path, $%d || '/'))", idx, idx))
	}
	query := `
		INSERT INTO ` + k.AvailabilityTable + ` ` + insertCols + `
		SELECT DISTINCT $1::int, mi.content_id` + selectExtra + `
		FROM media_files mf
		JOIN media_items mi ON mi.content_id = mf.content_id AND mi.type = $2
		WHERE ` + catalog.FileInLibrariesSQL("mf", "ARRAY[$1]::int[]") + `
		  AND mf.missing_since IS NULL
		  AND mf.episode_id IS NULL
		  AND mf.content_id IS NOT NULL
		  AND (` + strings.Join(scopeConds, " OR ") + `)
		ORDER BY mi.content_id
		ON CONFLICT ` + insertCols + ` DO NOTHING
		RETURNING item_id, available_at`
	return r.recordItemAvailability(ctx, k, libraryID, emitEvents, query, args)
}

// recordItemAvailability is the flat-item counterpart of recordAvailability:
// insert availability facts and the optional release events in one
// transaction.
func (r *ReleaseRepository) recordItemAvailability(ctx context.Context, k flatItemKind, libraryID int, emitEvents bool, query string, args []any) (int, int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("begin item availability tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return 0, 0, fmt.Errorf("insert %s availability: %w", k.Kind, err)
	}
	type newItem struct {
		ItemID      string
		AvailableAt time.Time
	}
	inserted := make([]newItem, 0, 16)
	for rows.Next() {
		var row newItem
		if err := rows.Scan(&row.ItemID, &row.AvailableAt); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("scan inserted %s availability: %w", k.Kind, err)
		}
		inserted = append(inserted, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("read inserted %s availability: %w", k.Kind, err)
	}

	events := 0
	if len(inserted) > 0 && !emitEvents {
		// The library can have been seeded since the caller looked.
		if emitEvents, err = seededInTx(ctx, tx, libraryID, k.Kind); err != nil {
			return 0, 0, err
		}
	}
	if emitEvents && len(inserted) > 0 {
		ids := make([]string, len(inserted))
		for i, row := range inserted {
			ids[i] = row.ItemID
		}
		addedEarlier, err := itemsAddedBeforeWindow(ctx, tx, libraryID, k.Kind, ids)
		if err != nil {
			return 0, 0, err
		}
		releases := make([]newItem, 0, len(inserted))
		for _, row := range inserted {
			if _, ok := addedEarlier[row.ItemID]; !ok {
				releases = append(releases, row)
			}
		}

		const chunkSize = 500
		for start := 0; start < len(releases); start += chunkSize {
			end := min(start+chunkSize, len(releases))
			chunk := releases[start:end]

			var sb strings.Builder
			sb.WriteString(`
				INSERT INTO release_events
					(id, library_id, kind, item_id, available_at, dedupe_key)
				VALUES `)
			eventArgs := make([]any, 0, len(chunk)*6)
			for i, row := range chunk {
				if i > 0 {
					sb.WriteString(", ")
				}
				base := len(eventArgs)
				sb.WriteString(fmt.Sprintf("($%d,$%d,$%d,$%d,$%d,$%d)",
					base+1, base+2, base+3, base+4, base+5, base+6))
				eventArgs = append(eventArgs,
					ulid.Make().String(),
					libraryID,
					k.Kind,
					row.ItemID,
					row.AvailableAt,
					ItemDedupeKey(k.Kind, libraryID, row.ItemID),
				)
			}
			sb.WriteString(" ON CONFLICT (dedupe_key) DO NOTHING")
			tag, err := tx.Exec(ctx, sb.String(), eventArgs...)
			if err != nil {
				return 0, 0, fmt.Errorf("insert %s release events: %w", k.Kind, err)
			}
			events += int(tag.RowsAffected())
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("commit item availability tx: %w", err)
	}
	return len(inserted), events, nil
}

// EpisodeDedupeKey composes the release_events dedupe key for an episode.
// It keys the logical episode in a library, not the catalog row id, so a
// series re-ID or episode-row re-mint that remaps the episode id does not
// become a new release.
func EpisodeDedupeKey(libraryID int, seriesID string, episodeKey int) string {
	return fmt.Sprintf("episode:%d:%s:%d", libraryID, seriesID, episodeKey)
}

// ItemDedupeKey composes the release_events dedupe key for a flat item kind
// (movie, audiobook, ebook). The kind prefix keeps each kind's keyspace
// disjoint from the others and from episode keys.
func ItemDedupeKey(kind string, libraryID int, itemID string) string {
	return fmt.Sprintf("%s:%d:%s", kind, libraryID, itemID)
}

type newAvailability struct {
	EpisodeID     string
	SeriesID      string
	SeasonNumber  int
	EpisodeNumber int
	EpisodeKey    int
	AvailableAt   time.Time
}

// recordAvailability runs the availability insert, marks the inserted rows
// that are releases, and inserts the optional release events in one short
// transaction, so an event is never created without its availability fact.
// Rows are marked released whenever the library is seeded, whether or not
// release events are enabled: Next Up and Returning Shows read released_at too.
//
// Overlapping scans and an episode renumber can write the same episodes in
// another order and deadlock. The ingest does not run detection again, so the
// transaction is retried here rather than losing its releases.
func (r *ReleaseRepository) recordAvailability(ctx context.Context, libraryID int, emitEvents bool, query string, args []any) (inserted, events int, err error) {
	err = catalog.RetryOnDeadlock(ctx, func() error {
		inserted, events, err = r.recordAvailabilityOnce(ctx, libraryID, emitEvents, query, args)
		return err
	})
	return inserted, events, err
}

func (r *ReleaseRepository) recordAvailabilityOnce(ctx context.Context, libraryID int, emitEvents bool, query string, args []any) (int, int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("begin availability tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return 0, 0, fmt.Errorf("insert episode availability: %w", err)
	}
	inserted := make([]newAvailability, 0, 16)
	for rows.Next() {
		var row newAvailability
		if err := rows.Scan(&row.EpisodeID, &row.SeriesID, &row.SeasonNumber, &row.EpisodeNumber, &row.EpisodeKey, &row.AvailableAt); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("scan inserted availability: %w", err)
		}
		inserted = append(inserted, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("read inserted availability: %w", err)
	}

	events := 0
	if len(inserted) > 0 {
		if !emitEvents {
			// The library can have been seeded since the caller looked.
			if emitEvents, err = seededInTx(ctx, tx, libraryID, EventKindEpisode); err != nil {
				return 0, 0, err
			}
		}
		if emitEvents {
			releases, err := markReleasedAvailability(ctx, tx, libraryID, inserted)
			if err != nil {
				return 0, 0, err
			}
			events, err = insertReleaseEvents(ctx, tx, libraryID, releases)
			if err != nil {
				return 0, 0, err
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, 0, fmt.Errorf("commit availability tx: %w", err)
	}
	return len(inserted), events, nil
}

// markReleasedAvailability sets released_at on the newly inserted rows of a
// seeded library that are releases and returns them. An episode whose file was
// added before the library's first full scan ended or before newReleaseWindow
// is a late match, not news.
func markReleasedAvailability(ctx context.Context, tx pgx.Tx, libraryID int, inserted []newAvailability) ([]newAvailability, error) {
	ids := make([]string, len(inserted))
	for i, row := range inserted {
		ids[i] = row.EpisodeID
	}
	addedEarlier, err := episodesAddedBeforeWindow(ctx, tx, libraryID, ids)
	if err != nil {
		return nil, err
	}
	releases := make([]newAvailability, 0, len(inserted))
	releasedIDs := make([]string, 0, len(inserted))
	for _, row := range inserted {
		if _, ok := addedEarlier[row.EpisodeID]; !ok {
			releases = append(releases, row)
			releasedIDs = append(releasedIDs, row.EpisodeID)
		}
	}
	if len(releasedIDs) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE episode_availability SET released_at = available_at
		WHERE library_id = $1 AND episode_id = ANY($2)`,
		libraryID, releasedIDs); err != nil {
		return nil, fmt.Errorf("mark released availability: %w", err)
	}
	return releases, nil
}

// episodesAddedBeforeWindow returns the episodes whose library membership
// began before newReleaseWindow or before its first full scan ended.
// episode_libraries.first_seen_at is the catalog's added time: the scanner
// takes it from the earliest linked file, not from when the link was made. An
// episode without a membership row is treated as new.
func episodesAddedBeforeWindow(ctx context.Context, tx pgx.Tx, libraryID int, episodeIDs []string) (map[string]struct{}, error) {
	return collectIDSet(ctx, tx, `
		SELECT episode_id FROM episode_libraries
		WHERE media_folder_id = $1 AND episode_id = ANY($2)
		  AND first_seen_at < GREATEST(now() - ($3 * interval '1 second'), `+firstScanEndedSQL("'"+EventKindEpisode+"'")+`)`,
		libraryID, episodeIDs, newReleaseWindow.Seconds())
}

// itemsAddedBeforeWindow returns the flat items of a kind whose earliest file
// in the library appeared before newReleaseWindow or before the library's first
// full scan ended. Present files count first: a missing one only dates an item
// that has no other. Library membership is not used: a late match creates the
// media_item_libraries row with the match time. An item without any file is
// treated as new.
func itemsAddedBeforeWindow(ctx context.Context, tx pgx.Tx, libraryID int, kind string, itemIDs []string) (map[string]struct{}, error) {
	return collectIDSet(ctx, tx, `
		SELECT mf.content_id FROM media_files mf
		WHERE `+catalog.FileInLibrariesSQL("mf", "ARRAY[$1]::int[]")+` AND mf.content_id = ANY($2)
		  AND mf.episode_id IS NULL
		GROUP BY mf.content_id
		HAVING COALESCE(min(mf.created_at) FILTER (WHERE mf.missing_since IS NULL), min(mf.created_at))
			< GREATEST(now() - ($3 * interval '1 second'), `+firstScanEndedSQL("$4")+`)`,
		libraryID, itemIDs, newReleaseWindow.Seconds(), kind)
}

func collectIDSet(ctx context.Context, tx pgx.Tx, query string, args ...any) (map[string]struct{}, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("find content added before the release window: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("scan content added before the release window: %w", err)
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set, nil
}

func insertReleaseEvents(ctx context.Context, tx pgx.Tx, libraryID int, rows []newAvailability) (int, error) {
	const chunkSize = 500
	total := 0
	for start := 0; start < len(rows); start += chunkSize {
		end := min(start+chunkSize, len(rows))
		chunk := rows[start:end]

		var sb strings.Builder
		sb.WriteString(`
			INSERT INTO release_events
				(id, library_id, series_id, episode_id, season_number, episode_number, episode_key, available_at, dedupe_key)
			VALUES `)
		args := make([]any, 0, len(chunk)*9)
		for i, row := range chunk {
			if i > 0 {
				sb.WriteString(", ")
			}
			base := len(args)
			sb.WriteString(fmt.Sprintf("($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8, base+9))
			args = append(args,
				ulid.Make().String(),
				libraryID,
				row.SeriesID,
				row.EpisodeID,
				row.SeasonNumber,
				row.EpisodeNumber,
				row.EpisodeKey,
				row.AvailableAt,
				EpisodeDedupeKey(libraryID, row.SeriesID, row.EpisodeKey),
			)
		}
		sb.WriteString(" ON CONFLICT (dedupe_key) DO NOTHING")
		tag, err := tx.Exec(ctx, sb.String(), args...)
		if err != nil {
			return total, fmt.Errorf("insert release events: %w", err)
		}
		total += int(tag.RowsAffected())
	}
	return total, nil
}

// ClaimUnprocessed locks and returns up to limit unprocessed release events
// older than the settle delay. Must run inside the caller's transaction;
// FOR UPDATE SKIP LOCKED keeps multiple nodes from double-processing.
func (r *ReleaseRepository) ClaimUnprocessed(ctx context.Context, tx pgx.Tx, settle time.Duration, limit int) ([]ReleaseEvent, error) {
	rows, err := tx.Query(ctx, `
		SELECT `+releaseEventColumns+`
		FROM release_events
		WHERE processed_at IS NULL
		  AND created_at <= now() - ($1 * interval '1 second')
		ORDER BY created_at
		LIMIT $2
		FOR UPDATE SKIP LOCKED`,
		settle.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("claim release events: %w", err)
	}
	defer rows.Close()
	return scanReleaseEvents(rows, limit)
}

// releaseEventColumns is the shared event SELECT list. Episode columns are
// nullable since the movie kind landed; COALESCE keeps episode rows scanning
// into the flat struct and movie rows reading as zero values.
const releaseEventColumns = `id, library_id, kind, COALESCE(item_id, ''),
	COALESCE(series_id, ''), COALESCE(episode_id, ''),
	COALESCE(season_number, 0), COALESCE(episode_number, 0),
	COALESCE(episode_key, 0), available_at, dedupe_key, created_at`

func scanReleaseEvents(rows pgx.Rows, capacityHint int) ([]ReleaseEvent, error) {
	events := make([]ReleaseEvent, 0, capacityHint)
	for rows.Next() {
		var event ReleaseEvent
		if err := rows.Scan(
			&event.ID, &event.LibraryID, &event.Kind, &event.ItemID,
			&event.SeriesID, &event.EpisodeID,
			&event.SeasonNumber, &event.EpisodeNumber, &event.EpisodeKey,
			&event.AvailableAt, &event.DedupeKey, &event.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan release event: %w", err)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// HasEventsSince cheaply reports whether any release event matured past the
// batch window exists beyond the cursor, so idle server channels don't open a
// claim transaction every sweep pass. Shares ListEventsSince's predicate.
func (r *ReleaseRepository) HasEventsSince(ctx context.Context, since Cursor, batchAge time.Duration) (bool, error) {
	var exists bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM release_events
			WHERE (created_at, id) > ($1, $2)
			  AND created_at <= now() - ($3 * interval '1 second')
		)`,
		since.CreatedAt, since.ID, batchAge.Seconds()).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check pending release events: %w", err)
	}
	return exists, nil
}

// ListEventsSince returns release events past the (created_at, id) cursor in
// sweep order, regardless of processed/suppressed state: the server-channel
// broadcast feed wants burst-suppressed episodes too (grouping absorbs the
// volume). batchAge holds back rows younger than the batch window so an
// in-flight availability transaction can never commit behind the watermark.
// Must run inside the caller's transaction holding the channel claim.
func (r *ReleaseRepository) ListEventsSince(ctx context.Context, tx pgx.Tx, since Cursor, batchAge time.Duration, limit int) ([]ReleaseEvent, error) {
	rows, err := tx.Query(ctx, `
		SELECT `+releaseEventColumns+`
		FROM release_events
		WHERE (created_at, id) > ($1, $2)
		  AND created_at <= now() - ($3 * interval '1 second')
		ORDER BY created_at, id
		LIMIT $4`,
		since.CreatedAt, since.ID, batchAge.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("list release events since cursor: %w", err)
	}
	defer rows.Close()
	return scanReleaseEvents(rows, limit)
}

// RepeatedFromOtherLibraries returns the IDs of the events whose content a
// different library had already made available before the event was created:
// the same episode (by series and episode key) or the same flat item. Only
// libraries that still exist count; availability rows outlive a deleted
// library. Must run inside the caller's transaction.
//
// item_availability.item_id keeps the default collation while
// release_events.item_id is "C"; comparing in the default collation lets the
// lookup use item_availability's primary key.
func (r *ReleaseRepository) RepeatedFromOtherLibraries(ctx context.Context, tx pgx.Tx, eventIDs []string) (map[string]struct{}, error) {
	repeated := make(map[string]struct{})
	if len(eventIDs) == 0 {
		return repeated, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT re.id FROM release_events re
		WHERE re.id = ANY($1) AND CASE re.kind
			WHEN 'episode' THEN EXISTS (
				SELECT 1 FROM episode_availability ea
				WHERE ea.series_id = re.series_id AND ea.episode_key = re.episode_key
				  AND ea.library_id <> re.library_id AND ea.created_at < re.created_at
				  AND EXISTS (SELECT 1 FROM media_folders f WHERE f.id = ea.library_id))
			WHEN 'movie' THEN EXISTS (
				SELECT 1 FROM movie_availability ma
				WHERE ma.item_id = re.item_id
				  AND ma.library_id <> re.library_id AND ma.created_at < re.created_at
				  AND EXISTS (SELECT 1 FROM media_folders f WHERE f.id = ma.library_id))
			ELSE EXISTS (
				SELECT 1 FROM item_availability ia
				WHERE ia.item_id = re.item_id COLLATE "default" AND ia.kind = re.kind
				  AND ia.library_id <> re.library_id AND ia.created_at < re.created_at
				  AND EXISTS (SELECT 1 FROM media_folders f WHERE f.id = ia.library_id))
		END`, eventIDs)
	if err != nil {
		return nil, fmt.Errorf("find release events repeated from other libraries: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("scan repeated release events: %w", err)
	}
	for _, id := range ids {
		repeated[id] = struct{}{}
	}
	return repeated, nil
}

// HighestListedEpisodeKeyBelow returns the highest key below episodeKey among
// the episodes the catalog lists for the series, with or without a file, or
// nil when there is none. EvaluateRecipient takes it as highestBelow: an
// event's episode is the one a profile waits for only when the profile's
// cursor is above it. A listed episode whose file has not arrived therefore
// holds its place, and a later episode landing first does not notify. It
// reads every library, as Home's Next Up lookup does. Must run inside the
// caller's transaction.
func (r *ReleaseRepository) HighestListedEpisodeKeyBelow(ctx context.Context, tx pgx.Tx, seriesID string, episodeKey int) (*int, error) {
	var highest *int
	err := tx.QueryRow(ctx, `
		SELECT MAX(`+availabilityKeyExpr+`) FROM episodes e
		WHERE e.series_id = $1
		  AND `+availabilityOrdinalGuard+`
		  AND `+availabilityKeyExpr+` < $2`,
		seriesID, episodeKey).Scan(&highest)
	if err != nil {
		return nil, fmt.Errorf("find highest listed episode below %d: %w", episodeKey, err)
	}
	return highest, nil
}

// EarlierEpisodeCopies returns, for each episode event, the other libraries
// that hold the event's episode now and made the same logical episode (series
// and episode key) available before the event.
// Fanout skips a profile that can open the episode through one of them: the
// copy is not news to that profile. A library whose copy is gone no longer
// counts. Must run inside the caller's transaction.
func (r *ReleaseRepository) EarlierEpisodeCopies(ctx context.Context, tx pgx.Tx, eventIDs []string) (map[string][]int, error) {
	copies := make(map[string][]int)
	if len(eventIDs) == 0 {
		return copies, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT re.id, el.media_folder_id FROM release_events re
		JOIN episode_libraries el
		  ON el.episode_id = re.episode_id AND el.media_folder_id <> re.library_id
		WHERE re.id = ANY($1) AND re.kind = 'episode'
		  AND EXISTS (
			SELECT 1 FROM episode_availability ea
			WHERE ea.library_id = el.media_folder_id
			  AND ea.series_id = re.series_id AND ea.episode_key = re.episode_key
			  AND ea.created_at < re.created_at)`, eventIDs)
	if err != nil {
		return nil, fmt.Errorf("find earlier episode copies: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var eventID string
		var libraryID int
		if err := rows.Scan(&eventID, &libraryID); err != nil {
			return nil, fmt.Errorf("scan earlier episode copy: %w", err)
		}
		copies[eventID] = append(copies[eventID], libraryID)
	}
	return copies, rows.Err()
}

// MarkProcessed marks events processed, optionally tagging them with a
// suppression reason.
func (r *ReleaseRepository) MarkProcessed(ctx context.Context, tx pgx.Tx, ids []string, suppressedReason *string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		UPDATE release_events
		SET processed_at = now(), suppressed_reason = $2
		WHERE id = ANY($1)`,
		ids, suppressedReason)
	if err != nil {
		return fmt.Errorf("mark release events processed: %w", err)
	}
	return nil
}

// DeleteProcessedBefore prunes processed release events older than the cutoff
// (retention). Inbox rows survive via ON DELETE SET NULL.
func (r *ReleaseRepository) DeleteProcessedBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM release_events
		WHERE processed_at IS NOT NULL AND created_at < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// DeleteUnprocessedBefore prunes unprocessed release events older than the
// fanout staleness horizon. These accumulate without bound when fanout is
// disabled while availability detection keeps emitting events; the fanout
// worker suppresses them as stale rather than delivering them, so retention
// can reclaim them directly.
func (r *ReleaseRepository) DeleteUnprocessedBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM release_events
		WHERE processed_at IS NULL AND created_at < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
