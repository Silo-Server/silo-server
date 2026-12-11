package catalog

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
)

// Catalog facet snapshots.
//
// A filter list (genres, studios, resolutions, audio and subtitle languages,
// and the rest) over whole libraries reads every title or every present file
// in them: seconds for a very large library. The catalog_facet_snapshot*
// tables (migration 20261211163603_add_catalog_facet_snapshots.sql) hold each
// library's values, and a list whose scope is whole libraries and item types
// (facetSnapshotServe) is read from them with the live query's ORDER BY and
// LIMIT, so the database's collation picks the values a capped list keeps on
// either path. Every other list, and any library without a recent snapshot,
// runs the live query.
//
// Each library is rebuilt on its own: facetSnapshotDelay after a scan or an
// edit marks it changed, once its snapshot is facetSnapshotInterval old, and
// when it has none. A changed library's rebuild also rebuilds the libraries
// that share a title with it or hold a file stored in it. The marks are rows,
// so a restart keeps them and any API server can act on them. One server at a
// time builds, under facetSnapshotLock, one library per transaction. A
// library whose build fails keeps its last snapshot and waits its own
// facetSnapshotRetry; the others go on. A snapshot older than
// facetSnapshotMaxAge is not served. Deleting a library deletes its snapshot,
// and the file values other libraries hold from its files, through foreign
// keys.

const (
	// facetSnapshotInterval is the age at which a library is rebuilt, which
	// catches metadata enrichment and any change no event marks.
	facetSnapshotInterval = time.Hour
	// facetSnapshotPoll is how often a server checks for libraries to build.
	facetSnapshotPoll = time.Minute
	// facetSnapshotDelay folds a burst of scans, such as autoscan adding one
	// episode at a time, into one rebuild of each library.
	facetSnapshotDelay = 5 * time.Minute
	// facetSnapshotStatementTimeout bounds each query of one library's build.
	// PostgreSQL enforces it, so a slow build ends in an error and the
	// session holding facetSnapshotLock survives.
	facetSnapshotStatementTimeout = 5 * time.Minute
	// facetSnapshotRetry is how long a library whose build failed waits for
	// its next attempt.
	facetSnapshotRetry = 10 * time.Minute
	// facetSnapshotMaxAge is the oldest snapshot a list is read from, so a
	// library whose builds keep failing goes back to the live query.
	facetSnapshotMaxAge = 3 * facetSnapshotInterval

	// facetSnapshotLock serializes snapshot builds across API servers.
	facetSnapshotLock int64 = 0x53494C4F46435453 // "SILOFCTS"

	// facetSnapshotErrorLength caps the error kept in last_error.
	facetSnapshotErrorLength = 1000
)

// File facets of a snapshot.
const (
	facetSnapshotResolution = "resolution"
	facetSnapshotAudio      = "audio"
	facetSnapshotSubtitle   = "subtitle"
	// facetSnapshotYear names the years among the column facets.
	facetSnapshotYear = "year"
	// facetSnapshotValueColumn holds a value in both value tables.
	facetSnapshotValueColumn = "value"
)

// facetSnapshotColumns are the media_items columns whose values a snapshot
// keeps, as the facet queries name them.
var facetSnapshotColumns = []string{columnGenres, columnStudios, columnNetworks, columnCountries, columnOriginalLanguage, columnContentRating}

// FacetSnapshots builds the catalog facet snapshots and answers filter lists
// from them; see the comment at the top of this file. A nil *FacetSnapshots
// answers nothing, so every list runs the live query.
type FacetSnapshots struct {
	pool *pgxpool.Pool

	// poll and statementTimeout are facetSnapshotPoll and
	// facetSnapshotStatementTimeout outside tests.
	poll             time.Duration
	statementTimeout time.Duration

	// The libraries and titles changed since Run last recorded them.
	marksMu      sync.Mutex
	changedLibs  map[int]struct{}
	changedItems map[string]struct{}
	wake         chan struct{}
}

// NewFacetSnapshots returns the facet snapshots of pool's libraries. Start
// building them with Run.
func NewFacetSnapshots(pool *pgxpool.Pool) *FacetSnapshots {
	return &FacetSnapshots{
		pool:             pool,
		poll:             facetSnapshotPoll,
		statementTimeout: facetSnapshotStatementTimeout,
		changedLibs:      map[int]struct{}{},
		changedItems:     map[string]struct{}{},
		wake:             make(chan struct{}, 1),
	}
}

// LibraryChanged marks a library a scan changed, to rebuild after
// facetSnapshotDelay. It never blocks, so it is safe to call from an event bus
// observer.
func (s *FacetSnapshots) LibraryChanged(libraryID int) {
	if s == nil || libraryID <= 0 {
		return
	}
	s.marksMu.Lock()
	s.changedLibs[libraryID] = struct{}{}
	s.marksMu.Unlock()
	s.signal()
}

// ItemChanged marks the libraries holding a title that an edit or a metadata
// refresh changed, to rebuild after facetSnapshotDelay. It never blocks.
func (s *FacetSnapshots) ItemChanged(contentID string) {
	if s == nil || contentID == "" {
		return
	}
	s.marksMu.Lock()
	s.changedItems[contentID] = struct{}{}
	s.marksMu.Unlock()
	s.signal()
}

func (s *FacetSnapshots) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run records changes and builds the libraries that need it until ctx ends.
func (s *FacetSnapshots) Run(ctx context.Context) {
	if s == nil || s.pool == nil {
		return
	}
	ticker := time.NewTicker(s.poll)
	defer ticker.Stop()
	for {
		if err := s.recordChanges(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "facet snapshots: recording changed libraries failed", "component", "catalog", "err", err)
		}
		if _, err := s.buildDue(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "facet snapshots: build pass failed", "component", "catalog", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

// recordChanges writes the changes LibraryChanged and ItemChanged noted. A
// library's changed_at keeps its first change since its last build, so a
// burst of scans waits facetSnapshotDelay from the first; marked_at keeps the
// latest, so a change made while the library builds outlives that build.
// Changes that cannot be written are kept for the next attempt.
func (s *FacetSnapshots) recordChanges(ctx context.Context) error {
	s.marksMu.Lock()
	libraryIDs := slices.Sorted(maps.Keys(s.changedLibs))
	contentIDs := slices.Sorted(maps.Keys(s.changedItems))
	clear(s.changedLibs)
	clear(s.changedItems)
	s.marksMu.Unlock()
	if len(libraryIDs) == 0 && len(contentIDs) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO catalog_facet_snapshots (media_folder_id, changed_at, marked_at)
		SELECT f.id, now(), now()
		FROM media_folders f
		WHERE f.id = ANY($1::int[])
		   OR f.id IN (SELECT mil.media_folder_id FROM media_item_libraries mil WHERE mil.content_id = ANY($2::text[]))
		ON CONFLICT (media_folder_id) DO UPDATE
		SET changed_at = COALESCE(catalog_facet_snapshots.changed_at, EXCLUDED.changed_at),
		    marked_at = EXCLUDED.marked_at`, libraryIDs, contentIDs)
	if err != nil {
		s.marksMu.Lock()
		for _, id := range libraryIDs {
			s.changedLibs[id] = struct{}{}
		}
		for _, id := range contentIDs {
			s.changedItems[id] = struct{}{}
		}
		s.marksMu.Unlock()
		return err
	}
	return nil
}

// facetSnapshotDueSQL lists the libraries to build: those without a snapshot,
// those marked changed facetSnapshotDelay ago ($1), those built
// facetSnapshotInterval ago ($2), and those whose last build failed, each
// only once facetSnapshotRetry ($3) has passed since its own last failure.
// changed reports a library with a change its last build did not see, for
// whatever reason it is due: its rebuild takes up that change, so it also
// covers the libraries depending on it.
const facetSnapshotDueSQL = `
	SELECT f.id, s.changed_at IS NOT NULL AS changed
	FROM media_folders f
	LEFT JOIN catalog_facet_snapshots s ON s.media_folder_id = f.id
	WHERE s.media_folder_id IS NULL
	   OR ((s.last_status <> 'error' OR s.last_attempt_at IS NULL OR s.last_attempt_at <= now() - $3::interval)
	       AND (s.built_at IS NULL
	            OR s.built_at <= now() - $2::interval
	            OR s.changed_at <= now() - $1::interval
	            OR s.last_status = 'error'))
	ORDER BY f.id`

// facetSnapshotPass is what one build pass did.
type facetSnapshotPass struct {
	built  []int
	failed map[int]error
}

// buildDue builds every library that needs it, one transaction each, under
// facetSnapshotLock. It builds nothing when nothing is due or another server
// holds the lock. A library that fails is recorded and the pass goes on; only
// an error that leaves the lock's session unusable ends it.
func (s *FacetSnapshots) buildDue(ctx context.Context) (facetSnapshotPass, error) {
	pass := facetSnapshotPass{failed: map[int]error{}}
	if due, _, err := dueFacetSnapshotLibraries(ctx, s.pool); err != nil || len(due) == 0 {
		return pass, err
	}
	lock, acquired, err := pglock.TryAcquire(ctx, s.pool, facetSnapshotLock)
	if err != nil || !acquired {
		// Another server is building; the next poll sees what it left.
		return pass, err
	}
	defer func() { _ = lock.Release(context.WithoutCancel(ctx)) }()
	conn := lock.Conn()
	// That server may have built some of them before this one got the lock.
	targets, changed, err := dueFacetSnapshotLibraries(ctx, conn)
	if err != nil || len(targets) == 0 {
		return pass, err
	}
	if len(changed) > 0 {
		dependents, err := facetSnapshotDependentLibraryIDs(ctx, conn, changed)
		if err != nil {
			return pass, err
		}
		targets = slices.Concat(targets, dependents)
		slices.Sort(targets)
		targets = slices.Compact(targets)
	}
	began := time.Now()
	for _, libraryID := range targets {
		err := s.buildLibrary(ctx, conn, libraryID)
		if err == nil {
			pass.built = append(pass.built, libraryID)
			continue
		}
		if ctx.Err() != nil {
			return pass, ctx.Err()
		}
		pass.failed[libraryID] = err
		slog.WarnContext(ctx, "facet snapshots: library build failed", "component", "catalog", "library_id", libraryID, "err", err)
		if err := recordFacetSnapshotFailure(ctx, conn, libraryID, err); err != nil {
			// The session is gone, and the lock with it.
			return pass, fmt.Errorf("recording the failed build of library %d: %w", libraryID, err)
		}
	}
	slog.InfoContext(ctx, "facet snapshots built", "component", "catalog",
		"libraries", len(pass.built), "failed", len(pass.failed), "duration", time.Since(began).Round(time.Millisecond))
	return pass, nil
}

// dueFacetSnapshotLibraries lists the libraries facetSnapshotDueSQL selects,
// and among them those marked changed.
func dueFacetSnapshotLibraries(ctx context.Context, q rowQuerier) (due, changed []int, err error) {
	rows, err := q.Query(ctx, facetSnapshotDueSQL, facetSnapshotDelay, facetSnapshotInterval, facetSnapshotRetry)
	if err != nil {
		return nil, nil, fmt.Errorf("listing libraries to build: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var isChanged bool
		if err := rows.Scan(&id, &isChanged); err != nil {
			return nil, nil, fmt.Errorf("listing libraries to build: %w", err)
		}
		due = append(due, id)
		if isChanged {
			changed = append(changed, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("listing libraries to build: %w", err)
	}
	return due, changed, nil
}

// facetSnapshotDependentLibraryIDs lists the libraries outside libraryIDs
// whose snapshots a change to them can change: those sharing a title with
// one of them, and those whose snapshot holds a file stored in one of them,
// which covers a title whose last file there a scan removed along with the
// title's membership.
func facetSnapshotDependentLibraryIDs(ctx context.Context, q rowQuerier, libraryIDs []int) ([]int, error) {
	rows, err := q.Query(ctx, `
		SELECT other.media_folder_id
		FROM media_item_libraries mil
		JOIN media_item_libraries other ON other.content_id = mil.content_id
		WHERE mil.media_folder_id = ANY($1)
		  AND other.media_folder_id <> ALL($1)
		UNION
		SELECT media_folder_id
		FROM catalog_facet_snapshot_files
		WHERE storage_folder_id = ANY($1)
		  AND media_folder_id <> ALL($1)
		ORDER BY 1`, libraryIDs)
	if err != nil {
		return nil, fmt.Errorf("listing libraries depending on changed ones: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[int])
}

// buildLibrary replaces one library's snapshot in one transaction on conn.
// PostgreSQL bounds each statement by statementTimeout, so a timeout rolls the
// transaction back and leaves the session, and the lock it holds, in place.
// The build reads its values into Go and writes them back rather than running
// INSERT ... SELECT, which PostgreSQL never runs with parallel workers.
func (s *FacetSnapshots) buildLibrary(ctx context.Context, conn *pgxpool.Conn, libraryID int) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('statement_timeout', $1, true)`,
		strconv.FormatInt(s.statementTimeout.Milliseconds(), 10)); err != nil {
		return err
	}
	columns, files, err := readFacetSnapshotLibrary(ctx, tx, s.pool, libraryID)
	if err != nil {
		return err
	}
	// now() is the transaction's start, so a change marked after it is
	// newer than what this build read and stays marked.
	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_facet_snapshots (media_folder_id, built_at, last_attempt_at, last_status)
		VALUES ($1, now(), now(), 'ok')
		ON CONFLICT (media_folder_id) DO UPDATE
		SET built_at = now(),
		    changed_at = CASE WHEN catalog_facet_snapshots.marked_at >= now() THEN catalog_facet_snapshots.marked_at END,
		    last_attempt_at = now(),
		    last_status = 'ok',
		    last_error = ''`, libraryID); err != nil {
		return fmt.Errorf("library %d: recording the build: %w", libraryID, err)
	}
	for _, table := range []string{"catalog_facet_snapshot_columns", "catalog_facet_snapshot_files"} {
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE media_folder_id = $1`, libraryID); err != nil {
			return fmt.Errorf("library %d: clearing %s: %w", libraryID, table, err)
		}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"catalog_facet_snapshot_columns"},
		[]string{"media_folder_id", "facet", "item_type", facetSnapshotValueColumn}, pgx.CopyFromRows(columns)); err != nil {
		return fmt.Errorf("library %d: writing column facets: %w", libraryID, err)
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"catalog_facet_snapshot_files"},
		[]string{"media_folder_id", "facet", "item_type", "storage_folder_id", "quality_rank", facetSnapshotValueColumn, "resolution_order"},
		pgx.CopyFromRows(files)); err != nil {
		return fmt.Errorf("library %d: writing file facets: %w", libraryID, err)
	}
	return tx.Commit(ctx)
}

// recordFacetSnapshotFailure notes a failed build. The library keeps the
// snapshot it had, and facetSnapshotDueSQL holds it back for
// facetSnapshotRetry. A library deleted since has no row to note it on. It
// returns an error only when conn is closed.
func recordFacetSnapshotFailure(ctx context.Context, conn *pgxpool.Conn, libraryID int, buildErr error) error {
	message := buildErr.Error()
	if len(message) > facetSnapshotErrorLength {
		message = message[:facetSnapshotErrorLength]
	}
	_, err := conn.Exec(ctx, `
		INSERT INTO catalog_facet_snapshots (media_folder_id, last_attempt_at, last_status, last_error)
		SELECT id, now(), 'error', $2 FROM media_folders WHERE id = $1
		ON CONFLICT (media_folder_id) DO UPDATE
		SET last_attempt_at = now(), last_status = 'error', last_error = EXCLUDED.last_error`,
		libraryID, message)
	if err == nil {
		return nil
	}
	if conn.Conn().IsClosed() {
		return err
	}
	slog.WarnContext(ctx, "facet snapshots: recording a failed build failed", "component", "catalog", "library_id", libraryID, "err", err)
	return nil
}

// facetSnapshotFilesSQL reads the file facets of a library's titles: one row
// per item type, storage library, quality rank, facet and value. Its value
// conditions are those of listResolutionsWithSource,
// listDistinctJSONBLanguageWithSource and listSubtitleLanguagesWithSource.
//
// The inner query zips each file's track languages into rows (ROWS FROM pads
// the shorter lists with NULL; a file without tracks still gives one row for
// its resolution) and keeps each combination once, so parallel workers do
// the per-file work and only a few thousand rows reach the outer query,
// which splits them into facets and ranks the resolutions.
var facetSnapshotFilesSQL = `
	SELECT type, folder, quality_rank, facet, value, MAX(resolution_order)
	FROM (
		SELECT mf.type, mf.folder, ` + mediaFileQualityRankSQL("mf") + ` AS quality_rank, v.facet, v.value,
			CASE WHEN v.facet = '` + facetSnapshotResolution + `' THEN (` + overlaySummaryResolutionRankSQL + `)::bigint ELSE 0 END AS resolution_order
		FROM (
			SELECT mi.type, mf.media_folder_id AS folder, mf.resolution, u.audio, u.subtitle,
				LOWER(COALESCE(u.track->>'language', '')) AS external_subtitle
			FROM media_item_libraries mil
			JOIN media_items mi ON mi.content_id = mil.content_id
			JOIN media_files mf ON mf.content_id = mi.content_id
			LEFT JOIN LATERAL ROWS FROM (
				UNNEST(mf.audio_language_codes),
				UNNEST(mf.subtitle_language_codes),
				jsonb_array_elements(COALESCE(mf.external_subtitles, '[]'::jsonb))
			) AS u(audio, subtitle, track) ON true
			WHERE mil.media_folder_id = $1
			  AND mf.missing_since IS NULL
			GROUP BY 1, 2, 3, 4, 5, 6
		) mf
		CROSS JOIN LATERAL (VALUES
			('` + facetSnapshotResolution + `', CASE WHEN mf.resolution IS NOT NULL AND BTRIM(mf.resolution) <> '' THEN mf.resolution END),
			('` + facetSnapshotAudio + `', NULLIF(mf.audio, '')),
			('` + facetSnapshotSubtitle + `', NULLIF(mf.subtitle, '')),
			('` + facetSnapshotSubtitle + `', NULLIF(mf.external_subtitle, ''))
		) AS v(facet, value)
		WHERE v.value IS NOT NULL
	) facets
	GROUP BY 1, 2, 3, 4, 5`

// facetSnapshotColumnsSQL reads the column facets and years of a library's
// titles: one row per item type, facet and trimmed value. It keeps the first
// catalogFacetMaxValues of each column facet in the database's collation, and
// every year. Its value conditions are those of
// listDistinctArrayColumnWithSource, listDistinctScalarColumnWithSource and
// ListYears. A list over several libraries or item types reads its first
// catalogFacetMaxValues from the union of theirs: a value among the first of
// the union is among the first of every library and item type holding it.
var facetSnapshotColumnsSQL = `
	SELECT type, facet, value
	FROM (
		SELECT mi.type, v.facet, v.value,
			ROW_NUMBER() OVER (PARTITION BY mi.type, v.facet ORDER BY v.value) AS position
		FROM media_item_libraries mil
		JOIN media_items mi ON mi.content_id = mil.content_id
		CROSS JOIN LATERAL (
			SELECT 'genres' AS facet, BTRIM(x, ` + SQLTrimSpaceChars + `) AS value FROM UNNEST(mi.genres) AS x
			UNION ALL SELECT 'studios', BTRIM(x, ` + SQLTrimSpaceChars + `) FROM UNNEST(mi.studios) AS x
			UNION ALL SELECT 'networks', BTRIM(x, ` + SQLTrimSpaceChars + `) FROM UNNEST(mi.networks) AS x
			UNION ALL SELECT 'countries', BTRIM(x, ` + SQLTrimSpaceChars + `) FROM UNNEST(mi.countries) AS x
			UNION ALL SELECT 'original_language', BTRIM(mi.original_language, ` + SQLTrimSpaceChars + `)
			UNION ALL SELECT 'content_rating', BTRIM(mi.content_rating, ` + SQLTrimSpaceChars + `)
			UNION ALL SELECT '` + facetSnapshotYear + `', mi.year::text WHERE mi.year > 0
		) v
		WHERE mil.media_folder_id = $1
		  AND v.value <> ''
		GROUP BY 1, 2, 3
	) ranked
	WHERE position <= ` + strconv.Itoa(catalogFacetMaxValues) + ` OR facet = '` + facetSnapshotYear + `'`

// readFacetSnapshotLibrary reads one library's facet values as rows of
// catalog_facet_snapshot_columns and catalog_facet_snapshot_files. A pass
// runs its queries once per library on one session, so, like the live facet
// queries, they are planned for each library (database.PlanPerRunArgs on
// pool).
func readFacetSnapshotLibrary(ctx context.Context, q rowQuerier, pool *pgxpool.Pool, libraryID int) (columns, files [][]any, err error) {
	rows, err := q.Query(ctx, facetSnapshotFilesSQL, database.PlanPerRunArgs(pool, []any{libraryID})...)
	if err != nil {
		return nil, nil, fmt.Errorf("library %d: reading file facets: %w", libraryID, err)
	}
	for rows.Next() {
		var itemType, facet, value string
		var folder int
		var rank int16
		var order int64
		if err := rows.Scan(&itemType, &folder, &rank, &facet, &value, &order); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("library %d: reading file facets: %w", libraryID, err)
		}
		files = append(files, []any{libraryID, facet, itemType, folder, rank, value, order})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("library %d: reading file facets: %w", libraryID, err)
	}

	rows, err = q.Query(ctx, facetSnapshotColumnsSQL, database.PlanPerRunArgs(pool, []any{libraryID})...)
	if err != nil {
		return nil, nil, fmt.Errorf("library %d: reading column facets: %w", libraryID, err)
	}
	for rows.Next() {
		var itemType, facet, value string
		if err := rows.Scan(&itemType, &facet, &value); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("library %d: reading column facets: %w", libraryID, err)
		}
		columns = append(columns, []any{libraryID, facet, itemType, value})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("library %d: reading column facets: %w", libraryID, err)
	}
	return columns, files, nil
}
