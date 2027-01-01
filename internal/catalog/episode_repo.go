package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Sentinel errors for episode repository operations.
var (
	ErrEpisodeNotFound = errors.New("episode not found")
)

// EpisodeRepository provides CRUD operations for the episodes table.
type EpisodeRepository struct {
	pool *pgxpool.Pool
	// bookmarks, when set, resume pages past the first; see PageBookmarks.
	bookmarks *PageBookmarks
}

// NewEpisodeRepository creates a new EpisodeRepository backed by the given pool.
func NewEpisodeRepository(pool *pgxpool.Pool) *EpisodeRepository {
	return &EpisodeRepository{pool: pool}
}

// WithPageBookmarks makes later pages of BrowseEpisodes resume from bookmarks.
func (r *EpisodeRepository) WithPageBookmarks(bookmarks *PageBookmarks) *EpisodeRepository {
	r.bookmarks = bookmarks
	return r
}

// MaxEpisodePageSize is the most episodes one BrowseEpisodes or
// ListUpcoming page returns.
const MaxEpisodePageSize = 1000

// episodeColumns is the list of columns returned by all SELECT queries on episodes.
const episodeColumns = `content_id, series_id, season_id, season_number, episode_number,
	title, default_metadata_language, overview, air_date, runtime,
	rating_imdb, rating_tmdb,
	imdb_id, tmdb_id, tvdb_id,
	still_path, still_source_path, still_thumbhash,
	metadata_s3_path, metadata_etag, metadata_source,
	created_at, updated_at, locked_fields,
	sort_title, original_title, tagline,
	provider_season_number, provider_episode_number, unlisted, overview_language`

// refreshSeriesAirDatesSQL maintains the denormalized media_items columns
// last_air_date_at (newest regular episode aired on or before today) and
// next_air_date_at (earliest episode airing after today) for the series IDs
// in $1. Audit 2026-05-01 §2.1 hot path #1: the last-air-date sort reads a
// column instead of a per-row correlated subquery.
//
// It also maintains latest_available_episode_air_date_at, the newest aired
// episode with a file in a library (episode_libraries). The "Latest Episode
// Air Date" sort and rule read it, so a series ranks by the newest episode a
// viewer can play, not by one the provider lists but no library has
// (issue #2741). last_air_date_at keeps naming the show's newest aired
// regular episode for the series' last_air_date field. Specials (season 0) do not
// count toward last_air_date_at: a special that aired after the finale does
// not extend the series' run, matching the provider's last_air_date that the
// item endpoint returns (issue #5393). A series with no aired regular
// episode falls back to its newest aired special. Specials still count toward
// next_air_date_at and the available date. Because the available value
// depends on files, membership changes recompute it through
// RecomputeSeriesEpisodeMembershipDenorms.
//
// All three values depend on the current date, so an episode write is not the
// only thing that can make them stale: a known future episode airing does too.
// Upsert, BulkUpsert, and air-date edits through UpdateMetadata run this for
// the written series, and RefreshDueSeriesAirDates runs it for series whose
// next_air_date_at has passed. next_air_date_at counts every known episode, so
// the sweep also revisits a series whose file arrived before its air date.
//
// Drive the subquery from UNNEST($1) with a LEFT JOIN so every input
// series_id produces exactly one row in `sub` — including series without a
// dated episode, where every aggregate is NULL. Without this, GROUP BY over
// a filtered `episodes` scan would drop those series and leave stale values
// from an earlier sync (e.g., a series whose air dates were corrected to NULL
// would never reset). The IS DISTINCT FROM guards handle NULL vs non-NULL
// comparison correctly.
//
// MAINTENANCE INVARIANT: The repo has no episode-delete path. If you add
// one, also run this for the parent series (or add a DB trigger).
var refreshSeriesAirDatesSQL = `
	UPDATE media_items mi
	SET last_air_date_at = sub.last_aired,
		latest_available_episode_air_date_at = sub.last_available,
		next_air_date_at = sub.next_airing
	FROM (
		SELECT s.series_id,
			COALESCE(
				MAX(e.air_date) FILTER (
					WHERE e.air_date <= CURRENT_DATE AND e.season_number <> 0 AND ` + episodeShownSQL("e") + `
				),
				MAX(e.air_date) FILTER (WHERE e.air_date <= CURRENT_DATE AND ` + episodeShownSQL("e") + `)
			) AS last_aired,
			MAX(e.air_date) FILTER (
				WHERE e.air_date <= CURRENT_DATE
				  AND EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = e.content_id)
			) AS last_available,
			MIN(e.air_date) FILTER (WHERE e.air_date > CURRENT_DATE AND ` + episodeShownSQL("e") + `) AS next_airing
		FROM unnest($1::text[]) AS s(series_id)
		LEFT JOIN episodes e
			ON e.series_id = s.series_id
		   AND e.air_date IS NOT NULL
		GROUP BY s.series_id
	) sub
	WHERE mi.content_id = sub.series_id
	  AND mi.type = 'series'
	  AND (mi.last_air_date_at IS DISTINCT FROM sub.last_aired
		   OR mi.latest_available_episode_air_date_at IS DISTINCT FROM sub.last_available
		   OR mi.next_air_date_at IS DISTINCT FROM sub.next_airing)`

// lockSeriesAirDatesSQL locks the series rows in $1 before
// refreshSeriesAirDatesSQL runs as its own statement, so the recompute's
// snapshot includes every episode and membership write that committed for
// them. A recompute that instead waited on a row a concurrent write held would
// apply its older aggregate over that write's result, so writers that add
// episode library memberships recompute through this lock too rather than
// bumping the column in their insert statement. NO KEY UPDATE is the
// lock the UPDATE itself takes: FOR UPDATE would conflict with the KEY SHARE
// lock a transaction's own episode or file inserts hold on the series row,
// and two imports into one series would deadlock.
const lockSeriesAirDatesSQL = `
	SELECT 1 FROM media_items
	WHERE content_id = ANY($1::text[])
	  AND type = 'series'
	ORDER BY content_id
	FOR NO KEY UPDATE`

// refreshSeriesAirDates locks the series in seriesIDs, then recomputes their
// air-date columns. Call it inside the transaction that wrote their episodes
// or episode library memberships.
func refreshSeriesAirDates(ctx context.Context, tx itemExecer, seriesIDs []string) error {
	if _, err := tx.Exec(ctx, lockSeriesAirDatesSQL, seriesIDs); err != nil {
		return fmt.Errorf("lock series for air date refresh: %w", err)
	}
	if _, err := tx.Exec(ctx, refreshSeriesAirDatesSQL, seriesIDs); err != nil {
		return fmt.Errorf("refresh series air dates: %w", err)
	}
	return nil
}

// RefreshSeriesAirDates is refreshSeriesAirDates for writers outside this
// package, such as an episode order change that deletes duplicate rows.
func RefreshSeriesAirDates(ctx context.Context, tx itemExecer, seriesIDs []string) error {
	return refreshSeriesAirDates(ctx, tx, seriesIDs)
}

// dueSeriesAirDatesSQL claims up to $1 series whose next known episode has
// aired since their air-date columns were last computed. It reads the partial
// index idx_media_items_next_air_date_at. SKIP LOCKED passes over series an
// episode write is recomputing, and lets sweeps on several nodes split the
// due set instead of waiting on each other.
const dueSeriesAirDatesSQL = `
	SELECT COALESCE(array_agg(content_id), '{}')
	FROM (
		SELECT content_id
		FROM media_items
		WHERE type = 'series'
		  AND next_air_date_at IS NOT NULL
		  AND next_air_date_at <= CURRENT_DATE
		ORDER BY next_air_date_at, content_id
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	) due`

// RefreshDueSeriesAirDates recomputes the air-date columns for up to limit
// series whose next_air_date_at has passed. It returns how many series were
// due in this batch and how many rows changed. Each refreshed series moves
// its next_air_date_at past today (or to NULL), so repeated calls drain the
// due set.
//
// The series rows are locked before the recompute runs as its own statement,
// so its snapshot includes every episode write that committed for them. A
// recompute that instead waited on a row an episode write held would apply
// its older aggregate over the write's result.
func (r *EpisodeRepository) RefreshDueSeriesAirDates(ctx context.Context, limit int) (due, updated int, err error) {
	if limit <= 0 {
		return 0, 0, nil
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("begin series air date refresh: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()
	var seriesIDs []string
	if err := tx.QueryRow(ctx, dueSeriesAirDatesSQL, limit).Scan(&seriesIDs); err != nil {
		return 0, 0, fmt.Errorf("select series with aired next episode: %w", err)
	}
	if len(seriesIDs) == 0 {
		return 0, 0, nil
	}
	tag, err := tx.Exec(ctx, refreshSeriesAirDatesSQL, seriesIDs)
	if err != nil {
		return len(seriesIDs), 0, fmt.Errorf("refresh series air dates: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return len(seriesIDs), 0, fmt.Errorf("commit series air date refresh: %w", err)
	}
	return len(seriesIDs), int(tag.RowsAffected()), nil
}

// episodeShownSQL is the predicate that episode row e shows on the calendar,
// in upcoming lists and in its series' air dates: its series' numbering lists
// it, or a library holds its file. A row only another provider numbers is
// unlisted and has no file (metadata reconcileDefaultOrderListing), while a
// file keeps its episode on show however the episode is numbered.
func episodeShownSQL(e string) string {
	// PostgreSQL may answer an unfenced EXISTS under an OR by hashing every row
	// of episode_libraries, although only unlisted rows need it. OFFSET 0 keeps
	// it a per-episode probe.
	return `(NOT ` + e + `.unlisted OR EXISTS (SELECT 1 FROM episode_libraries shown_el WHERE shown_el.episode_id = ` + e + `.content_id OFFSET 0))`
}

const episodeAvailabilityPredicate = `EXISTS (
		SELECT 1
		FROM episode_libraries el
		WHERE el.episode_id = episodes.content_id
	)`

// scanEpisode scans a single row into a *models.Episode.
func scanEpisode(row pgx.Row) (*models.Episode, error) {
	var ep models.Episode
	var seasonID *string
	var runtime *int
	var overview *string
	var imdbID *string
	var tmdbID *string
	var tvdbID *string
	var stillPath *string
	var stillSourcePath *string
	var stillThumbhash *string
	var metadataS3Path *string
	var metadataEtag *string
	err := row.Scan(
		&ep.ContentID,
		&ep.SeriesID,
		&seasonID,
		&ep.SeasonNumber,
		&ep.EpisodeNumber,
		&ep.Title,
		&ep.DefaultMetadataLanguage,
		&overview,
		&ep.AirDate,
		&runtime,
		&ep.RatingIMDB,
		&ep.RatingTMDB,
		&imdbID,
		&tmdbID,
		&tvdbID,
		&stillPath,
		&stillSourcePath,
		&stillThumbhash,
		&metadataS3Path,
		&metadataEtag,
		&ep.MetadataSource,
		&ep.CreatedAt,
		&ep.UpdatedAt,
		&ep.LockedFields,
		&ep.SortTitle,
		&ep.OriginalTitle,
		&ep.Tagline,
		&ep.ProviderSeasonNumber,
		&ep.ProviderEpisodeNumber,
		&ep.Unlisted,
		&ep.OverviewLanguage,
	)
	if seasonID != nil {
		ep.SeasonID = *seasonID
	}
	if runtime != nil {
		ep.Runtime = *runtime
	}
	if overview != nil {
		ep.Overview = *overview
	}
	if imdbID != nil {
		ep.ImdbID = *imdbID
	}
	if tmdbID != nil {
		ep.TmdbID = *tmdbID
	}
	if tvdbID != nil {
		ep.TvdbID = *tvdbID
	}
	if stillPath != nil {
		ep.StillPath = *stillPath
	}
	if stillSourcePath != nil {
		ep.StillSourcePath = *stillSourcePath
	}
	if stillThumbhash != nil {
		ep.StillThumbhash = *stillThumbhash
	}
	if metadataS3Path != nil {
		ep.MetadataS3Path = *metadataS3Path
	}
	if metadataEtag != nil {
		ep.MetadataEtag = *metadataEtag
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrEpisodeNotFound
		}
		return nil, fmt.Errorf("scanning episode: %w", err)
	}
	return &ep, nil
}

// scanEpisodes scans multiple rows into a []*models.Episode slice.
func scanEpisodes(rows pgx.Rows) ([]*models.Episode, error) {
	var episodes []*models.Episode
	for rows.Next() {
		var ep models.Episode
		var seasonID *string
		var runtime *int
		var overview *string
		var imdbID *string
		var tmdbID *string
		var tvdbID *string
		var stillPath *string
		var stillSourcePath *string
		var stillThumbhash *string
		var metadataS3Path *string
		var metadataEtag *string
		err := rows.Scan(
			&ep.ContentID,
			&ep.SeriesID,
			&seasonID,
			&ep.SeasonNumber,
			&ep.EpisodeNumber,
			&ep.Title,
			&ep.DefaultMetadataLanguage,
			&overview,
			&ep.AirDate,
			&runtime,
			&ep.RatingIMDB,
			&ep.RatingTMDB,
			&imdbID,
			&tmdbID,
			&tvdbID,
			&stillPath,
			&stillSourcePath,
			&stillThumbhash,
			&metadataS3Path,
			&metadataEtag,
			&ep.MetadataSource,
			&ep.CreatedAt,
			&ep.UpdatedAt,
			&ep.LockedFields,
			&ep.SortTitle,
			&ep.OriginalTitle,
			&ep.Tagline,
			&ep.ProviderSeasonNumber,
			&ep.ProviderEpisodeNumber,
			&ep.Unlisted,
			&ep.OverviewLanguage,
		)
		if seasonID != nil {
			ep.SeasonID = *seasonID
		}
		if runtime != nil {
			ep.Runtime = *runtime
		}
		if overview != nil {
			ep.Overview = *overview
		}
		if imdbID != nil {
			ep.ImdbID = *imdbID
		}
		if tmdbID != nil {
			ep.TmdbID = *tmdbID
		}
		if tvdbID != nil {
			ep.TvdbID = *tvdbID
		}
		if stillPath != nil {
			ep.StillPath = *stillPath
		}
		if stillSourcePath != nil {
			ep.StillSourcePath = *stillSourcePath
		}
		if stillThumbhash != nil {
			ep.StillThumbhash = *stillThumbhash
		}
		if metadataS3Path != nil {
			ep.MetadataS3Path = *metadataS3Path
		}
		if metadataEtag != nil {
			ep.MetadataEtag = *metadataEtag
		}
		if err != nil {
			return nil, fmt.Errorf("scanning episode row: %w", err)
		}
		episodes = append(episodes, &ep)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating episode rows: %w", err)
	}
	return episodes, nil
}

// episodeConflictAssignments lists every column the conflict update of both
// episode upserts writes, except updated_at, in write order. A field the row
// locks and a still an admin picked (see lockedArtworkExpression) keep the stored
// value; an empty incoming provider ID or language keeps it too.
var episodeConflictAssignments = func() []childConflictAssignment {
	list := []childConflictAssignment{{"season_id", "COALESCE(EXCLUDED.season_id, episodes.season_id)"}}
	for _, c := range episodeLockedColumns {
		list = append(list, childConflictAssignment{c.column, lockedExpression(episodesTable, c)})
	}
	keepStoredWhenEmpty := func(column string) childConflictAssignment {
		return childConflictAssignment{column, fmt.Sprintf("COALESCE(NULLIF(EXCLUDED.%[1]s, ''), episodes.%[1]s)", column)}
	}
	takeIncoming := func(column string) childConflictAssignment {
		return childConflictAssignment{column, "EXCLUDED." + column}
	}
	list = append(list,
		keepStoredWhenEmpty("default_metadata_language"),
		takeIncoming("rating_imdb"),
		takeIncoming("rating_tmdb"),
		keepStoredWhenEmpty("imdb_id"),
		keepStoredWhenEmpty("tmdb_id"),
		keepStoredWhenEmpty("tvdb_id"),
	)
	artwork := childSlotLockedSQL(episodesTable, fieldStillLocked)
	for _, column := range []string{"still_path", "still_source_path", "still_thumbhash"} {
		list = append(list, childConflictAssignment{column, lockedArtworkExpression(episodesTable, artwork, column, "still_path")})
	}
	return append(list,
		takeIncoming("metadata_s3_path"),
		takeIncoming("metadata_etag"),
		takeIncoming("metadata_source"),
	)
}()

var episodeConflictUpdate = renderChildConflictUpdate(episodesTable, episodeConflictAssignments)

type episodeDateScopeKey struct{}

type episodeDateScope struct {
	folderID int
	current  func([]EpisodeProvider) bool
}

// WithEpisodeDateScope marks a write that moves a stored date. The write keeps
// stored dates if a scoped refresh missed another library's local metadata or
// the numbering installation changed mid-refresh.
func WithEpisodeDateScope(ctx context.Context, folderID int, current func([]EpisodeProvider) bool) context.Context {
	return context.WithValue(ctx, episodeDateScopeKey{}, episodeDateScope{folderID, current})
}

// Read membership after taking the same series lock as membership writers,
// in the transaction that will store the dates. Match the upsert's conflict
// key because a proposed content ID need not be the stored ID.
func sharedEpisodeDates(ctx context.Context, tx pgx.Tx, seriesID string, locked map[string]struct{}) (map[episodeKey]time.Time, error) {
	scope, ok := ctx.Value(episodeDateScopeKey{}).(episodeDateScope)
	if !ok || len(locked) == 0 {
		return nil, nil
	}
	// Storing a new date locks the episode's catalog entries. A split locks
	// the series before those, so take the series first here too.
	if _, err := tx.Exec(ctx, lockSeriesAirDatesSQL, []string{seriesID}); err != nil {
		return nil, fmt.Errorf("lock series for scoped episode dates: %w", err)
	}
	stale := false
	if scope.current != nil {
		providers, err := currentEpisodeProviders(ctx, tx, seriesID)
		if err != nil {
			return nil, fmt.Errorf("check episode date provider: %w", err)
		}
		stale = !scope.current(providers)
	}
	if !stale && scope.folderID == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT e.season_number, e.episode_number, e.air_date
		FROM episodes e
		WHERE e.content_id = ANY($1::text[]) AND e.air_date IS NOT NULL AND ($3 OR EXISTS (
			SELECT 1 FROM episode_libraries el
			WHERE el.episode_id = e.content_id AND el.media_folder_id <> $2
		))`, slices.Collect(maps.Keys(locked)), scope.folderID, stale)
	if err != nil {
		return nil, fmt.Errorf("read shared episode dates: %w", err)
	}
	defer rows.Close()
	dates := make(map[episodeKey]time.Time)
	for rows.Next() {
		var key episodeKey
		var date time.Time
		if err := rows.Scan(&key.sn, &key.en, &date); err != nil {
			return nil, err
		}
		dates[key] = date
	}
	return dates, rows.Err()
}

// Upsert inserts a new episode or updates all mutable fields if the
// (series_id, season_number, episode_number) natural key already exists. The
// stored content ID is preserved on update and written back to ep.ContentID.
func (r *EpisodeRepository) Upsert(ctx context.Context, ep *models.Episode) error {
	return upsertEpisode(ctx, ep, func(attempt func(pgx.Tx) error) error {
		// Two ID transfers can touch the same episodes in opposite order.
		// Only the pool-backed writer owns the entire transaction to retry.
		return retryOnDeadlock(ctx, func() error {
			return pgx.BeginTxFunc(ctx, r.pool, artworkUpsertTxOptions, attempt)
		})
	})
}

// UpsertTx is Upsert within the caller's transaction, which must run at READ
// COMMITTED, as pool transactions do by default, so the upsert statement takes
// its snapshot after the artwork row lock. Each attempt runs in a savepoint, so
// a retried attempt leaves nothing behind.
func (r *EpisodeRepository) UpsertTx(ctx context.Context, tx pgx.Tx, ep *models.Episode) error {
	return upsertEpisode(ctx, ep, func(attempt func(pgx.Tx) error) error {
		return pgx.BeginFunc(ctx, tx, attempt)
	})
}

// inAttempt runs each artwork-locked upsert in its own transaction or a
// savepoint of the caller's transaction.
//
//nolint:funlen // Upsert and UpsertTx share the same sequence of writes.
func upsertEpisode(ctx context.Context, ep *models.Episode, inAttempt func(func(pgx.Tx) error) error) error {
	var seasonID *string
	if ep.SeasonID != "" {
		seasonID = &ep.SeasonID
	}

	// Clear stale external IDs from other episodes in the same series as a
	// separate statement. This MUST run before the INSERT because PostgreSQL
	// data-modifying CTEs share the same snapshot as the main query, so an
	// inline CTE's UPDATE is invisible to the INSERT's unique-constraint check.
	clearQuery := `
		UPDATE episodes SET
			imdb_id = CASE WHEN $2 <> '' AND imdb_id = $2 THEN '' ELSE imdb_id END,
			tmdb_id = CASE WHEN $3 <> '' AND tmdb_id = $3 THEN '' ELSE tmdb_id END,
			tvdb_id = CASE WHEN $4 <> '' AND tvdb_id = $4 THEN '' ELSE tvdb_id END,
			updated_at = NOW()
		WHERE series_id = $1
		  AND (season_number, episode_number) <> ($5, $6)
		  AND (($2 <> '' AND imdb_id = $2) OR ($3 <> '' AND tmdb_id = $3) OR ($4 <> '' AND tvdb_id = $4))`

	query := `
		INSERT INTO episodes (
			content_id, series_id, season_id, season_number, episode_number,
			title, default_metadata_language, overview, air_date, runtime,
			rating_imdb, rating_tmdb,
			imdb_id, tmdb_id, tvdb_id,
			still_path, still_source_path, still_thumbhash,
			metadata_s3_path, metadata_etag, metadata_source, overview_language
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11, $12,
			$13, $14, $15,
			$16, $17, $18,
			$19, $20, $21, $22
		)
		ON CONFLICT (series_id, season_number, episode_number) ` + episodeConflictUpdate + `
		RETURNING content_id, xmax = 0`

	var storedContentID string
	err := retryArtworkUpsert(func() error {
		return inAttempt(func(tx pgx.Tx) error {
			// A failed upsert must leave each ID on its previous episode.
			if _, err := tx.Exec(ctx, clearQuery, ep.SeriesID, ep.ImdbID, ep.TmdbID, ep.TvdbID,
				ep.SeasonNumber, ep.EpisodeNumber); err != nil {
				return fmt.Errorf("clearing stale episode external IDs: %w", err)
			}
			locked, err := lockArtworkRowsForUpsert(ctx, tx, `
			SELECT content_id FROM episodes
			WHERE series_id = $1 AND season_number = $2 AND episode_number = $3
			FOR NO KEY UPDATE`, ep.SeriesID, ep.SeasonNumber, ep.EpisodeNumber)
			if err != nil {
				return err
			}
			shared, err := sharedEpisodeDates(ctx, tx, ep.SeriesID, locked)
			if err != nil {
				return err
			}
			airDate := ep.AirDate
			if date, ok := shared[episodeKey{ep.SeasonNumber, ep.EpisodeNumber}]; ok {
				airDate = &date
			}
			var inserted bool
			err = tx.QueryRow(ctx, query,
				ep.ContentID,
				ep.SeriesID,
				seasonID,
				ep.SeasonNumber,
				ep.EpisodeNumber,
				ep.Title,
				ep.DefaultMetadataLanguage,
				ep.Overview,
				airDate,
				ep.Runtime,
				ep.RatingIMDB,
				ep.RatingTMDB,
				ep.ImdbID,
				ep.TmdbID,
				ep.TvdbID,
				ep.StillPath,
				ep.StillSourcePath,
				ep.StillThumbhash,
				ep.MetadataS3Path,
				ep.MetadataEtag,
				ep.MetadataSource,
				ep.OverviewLanguage,
			).Scan(&storedContentID, &inserted)
			if errors.Is(err, pgx.ErrNoRows) {
				// The conflict update skipped a row that already holds these
				// values, so RETURNING gave nothing back.
				storedContentID, err = storedEpisodeContentID(ctx, tx, ep)
				inserted = false
			}
			if err != nil {
				return err
			}
			if err := checkArtworkRowLocked(locked, storedContentID, inserted); err != nil {
				return err
			}
			// Commit the episode and its series dates together, as BulkUpsert does.
			return refreshSeriesAirDates(ctx, tx, []string{ep.SeriesID})
		})
	})
	if err != nil {
		return fmt.Errorf("upserting episode: %w", err)
	}
	ep.ContentID = storedContentID
	return nil
}

// storedEpisodeContentID reads the content ID of the episode at ep's natural key.
func storedEpisodeContentID(ctx context.Context, tx pgx.Tx, ep *models.Episode) (string, error) {
	var contentID string
	err := tx.QueryRow(ctx, `
		SELECT content_id FROM episodes
		WHERE series_id = $1 AND season_number = $2 AND episode_number = $3`,
		ep.SeriesID, ep.SeasonNumber, ep.EpisodeNumber).Scan(&contentID)
	return contentID, err
}

// bulkClearEpisodeIDsSQL clears, in one statement, the provider IDs a batch
// moves to another episode. Parameters: $1 series, $2 to $4 the batch's IMDb,
// TMDB and TVDB IDs, $5 and $6 the season and episode numbers that own them. A
// provider's ID is cleared on a row that holds an incoming ID of that provider
// and is not its owner. The WHERE is the OR of those clear tests, so a row that
// owns every incoming ID it holds is not written. A row that loses an ID gets a
// new updated_at: its identity changed, and its own conflict update may write
// nothing.
var bulkClearEpisodeIDsSQL = func() string {
	providers := []struct {
		column string
		ids    int // the parameter holding the batch's IDs of this provider
	}{{imdbIDColumn, 2}, {tmdbIDColumn, 3}, {tvdbIDColumn, 4}}
	sets := make([]string, len(providers))
	tests := make([]string, len(providers))
	for i, p := range providers {
		tests[i] = fmt.Sprintf(`(%[1]s <> '' AND %[1]s = ANY($%[2]d::text[])
				AND NOT EXISTS (
					SELECT 1 FROM UNNEST($5::int[], $6::int[], $%[2]d::text[]) AS t(sn, en, eid)
					WHERE t.sn = episodes.season_number AND t.en = episodes.episode_number AND t.eid = episodes.%[1]s
				))`, p.column, p.ids)
		sets[i] = fmt.Sprintf("%[1]s = CASE WHEN %[2]s THEN '' ELSE %[1]s END", p.column, tests[i])
	}
	return "\n\t\tUPDATE episodes SET\n\t\t\t" + strings.Join(sets, ",\n\t\t\t") + ",\n\t\t\tupdated_at = NOW()" +
		"\n\t\tWHERE series_id = $1\n\t\t  AND (\n\t\t\t" + strings.Join(tests, "\n\t\t\tOR ") + "\n\t\t  )"
}()

// episodeKey is an episode's natural key within its series.
type episodeKey struct{ sn, en int }

// fillSkippedEpisodeIDs adds to returnedIDs the stored content ID of each input
// episode a bulk upsert's RETURNING left out: the conflict update skipped it
// because it already holds the incoming values. One select reads them all, and
// each goes through checkArtworkRowLocked like a returned row, so a row another
// writer created after the lock still triggers the upsert's retry.
func fillSkippedEpisodeIDs(ctx context.Context, tx pgx.Tx, seriesID string, episodes []*models.Episode, returnedIDs map[episodeKey]string, locked map[string]struct{}) error {
	var seasons, numbers []int
	for _, ep := range episodes {
		key := episodeKey{ep.SeasonNumber, ep.EpisodeNumber}
		if _, ok := returnedIDs[key]; !ok {
			seasons = append(seasons, key.sn)
			numbers = append(numbers, key.en)
		}
	}
	if len(seasons) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT content_id, season_number, episode_number FROM episodes
		WHERE series_id = $1
		  AND (season_number, episode_number) IN (SELECT * FROM UNNEST($2::int[], $3::int[]))`,
		seriesID, seasons, numbers)
	if err != nil {
		return fmt.Errorf("reading unchanged bulk upsert episodes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid string
		var sn, en int32
		if err := rows.Scan(&cid, &sn, &en); err != nil {
			return fmt.Errorf("scanning unchanged bulk upsert episode: %w", err)
		}
		key := episodeKey{int(sn), int(en)}
		if err := checkArtworkRowLocked(locked, cid, false); err != nil {
			return err
		}
		returnedIDs[key] = cid
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating unchanged bulk upsert episodes: %w", err)
	}
	return nil
}

// BulkUpsert inserts or updates multiple episodes for a single series. The
// stale-ID clear, multi-row upsert, and denormalized air-date update share one
// transaction so callers can safely fall back to single-row writes if any step
// fails. Stored content IDs are written back to each Episode struct.
func (r *EpisodeRepository) BulkUpsert(ctx context.Context, seriesID string, episodes []*models.Episode) error {
	if len(episodes) == 0 {
		return nil
	}
	for i, ep := range episodes {
		if ep == nil {
			return fmt.Errorf("bulk upserting episodes: episode %d is nil", i)
		}
		if ep.SeriesID != seriesID {
			return fmt.Errorf("bulk upserting episodes: episode %d belongs to series %q, want %q", i, ep.SeriesID, seriesID)
		}
		if !FitsPostgresInteger(ep.SeasonNumber) || !FitsPostgresInteger(ep.EpisodeNumber) {
			return fmt.Errorf("bulk upserting episodes: episode %d number %d/%d is outside PostgreSQL integer range",
				i, ep.SeasonNumber, ep.EpisodeNumber)
		}
		if !FitsPostgresInteger(ep.Runtime) {
			return fmt.Errorf("bulk upserting episodes: episode %d runtime %d is outside PostgreSQL integer range", i, ep.Runtime)
		}
	}

	return retryArtworkUpsert(func() error { return r.bulkUpsertOnce(ctx, seriesID, episodes) })
}

// bulkUpsertOnce runs one BulkUpsert transaction.
//
//nolint:funlen // BulkUpsert's transaction body, moved as is so retryArtworkUpsert can rerun it
func (r *EpisodeRepository) bulkUpsertOnce(ctx context.Context, seriesID string, episodes []*models.Episode) error {
	tx, err := r.pool.BeginTx(ctx, artworkUpsertTxOptions)
	if err != nil {
		return fmt.Errorf("begin bulk episode upsert: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	// Collect external IDs and their owning (season_number, episode_number)
	// pairs for the batch stale-ID clear.
	imdbIDs := make([]string, 0, len(episodes))
	tmdbIDs := make([]string, 0, len(episodes))
	tvdbIDs := make([]string, 0, len(episodes))
	ownerSNs := make([]int32, 0, len(episodes))
	ownerENs := make([]int32, 0, len(episodes))
	for _, ep := range episodes {
		if ep.ImdbID != "" || ep.TmdbID != "" || ep.TvdbID != "" {
			imdbIDs = append(imdbIDs, ep.ImdbID)
			tmdbIDs = append(tmdbIDs, ep.TmdbID)
			tvdbIDs = append(tvdbIDs, ep.TvdbID)
			ownerSNs = append(ownerSNs, int32(ep.SeasonNumber))
			ownerENs = append(ownerENs, int32(ep.EpisodeNumber))
		}
	}

	// Step 1: Clear stale external IDs. This MUST run as a separate statement
	// before the INSERT (PostgreSQL data-modifying CTEs share the same snapshot).
	if len(imdbIDs) > 0 {
		clearQuery := bulkClearEpisodeIDsSQL
		if _, err := tx.Exec(ctx, clearQuery,
			seriesID, imdbIDs, tmdbIDs, tvdbIDs, ownerSNs, ownerENs,
		); err != nil {
			return fmt.Errorf("bulk clearing stale episode external IDs: %w", err)
		}
	}

	// Step 2: Multi-row upsert.
	contentIDs := make([]string, len(episodes))
	epSeriesIDs := make([]string, len(episodes))
	seasonIDs := make([]*string, len(episodes))
	seasonNums := make([]int32, len(episodes))
	episodeNums := make([]int32, len(episodes))
	titles := make([]string, len(episodes))
	defaultMetadataLanguages := make([]string, len(episodes))
	overviews := make([]string, len(episodes))
	airDates := make([]*time.Time, len(episodes))
	runtimes := make([]int32, len(episodes))
	ratingsIMDB := make([]*float64, len(episodes))
	ratingsTMDB := make([]*float64, len(episodes))
	epImdbIDs := make([]string, len(episodes))
	epTmdbIDs := make([]string, len(episodes))
	epTvdbIDs := make([]string, len(episodes))
	stillPaths := make([]string, len(episodes))
	stillSourcePaths := make([]string, len(episodes))
	stillThumbs := make([]string, len(episodes))
	metaS3Paths := make([]string, len(episodes))
	metaEtags := make([]string, len(episodes))
	metaSources := make([]string, len(episodes))
	overviewLanguages := make([]string, len(episodes))

	for i, ep := range episodes {
		contentIDs[i] = ep.ContentID
		epSeriesIDs[i] = ep.SeriesID
		if ep.SeasonID != "" {
			seasonIDs[i] = &ep.SeasonID
		}
		seasonNums[i] = int32(ep.SeasonNumber)
		episodeNums[i] = int32(ep.EpisodeNumber)
		titles[i] = ep.Title
		defaultMetadataLanguages[i] = ep.DefaultMetadataLanguage
		overviews[i] = ep.Overview
		airDates[i] = ep.AirDate
		runtimes[i] = int32(ep.Runtime)
		ratingsIMDB[i] = ep.RatingIMDB
		ratingsTMDB[i] = ep.RatingTMDB
		epImdbIDs[i] = ep.ImdbID
		epTmdbIDs[i] = ep.TmdbID
		epTvdbIDs[i] = ep.TvdbID
		stillPaths[i] = ep.StillPath
		stillSourcePaths[i] = ep.StillSourcePath
		stillThumbs[i] = ep.StillThumbhash
		metaS3Paths[i] = ep.MetadataS3Path
		metaEtags[i] = ep.MetadataEtag
		metaSources[i] = ep.MetadataSource
		overviewLanguages[i] = ep.OverviewLanguage
	}

	query := `
	INSERT INTO episodes (
		content_id, series_id, season_id, season_number, episode_number,
		title, default_metadata_language, overview, air_date, runtime,
		rating_imdb, rating_tmdb,
		imdb_id, tmdb_id, tvdb_id,
		still_path, still_source_path, still_thumbhash,
		metadata_s3_path, metadata_etag, metadata_source, overview_language
	)
	SELECT * FROM UNNEST(
		$1::text[], $2::text[], $3::text[], $4::int[], $5::int[],
		$6::text[], $7::text[], $8::text[], $9::date[], $10::int[],
		$11::float8[], $12::float8[],
		$13::text[], $14::text[], $15::text[],
		$16::text[], $17::text[], $18::text[],
		$19::text[], $20::text[], $21::text[], $22::text[]
	)
	ON CONFLICT (series_id, season_number, episode_number) ` + episodeConflictUpdate + `
	RETURNING content_id, season_number, episode_number, xmax = 0`

	locked, err := lockArtworkRowsForUpsert(ctx, tx, `
	SELECT episodes.content_id FROM episodes
	JOIN UNNEST($2::int[], $3::int[]) AS target(season_number, episode_number) USING (season_number, episode_number)
	WHERE episodes.series_id = $1
	ORDER BY episodes.content_id
	FOR NO KEY UPDATE OF episodes`, seriesID, seasonNums, episodeNums)
	if err != nil {
		return err
	}
	shared, err := sharedEpisodeDates(ctx, tx, seriesID, locked)
	if err != nil {
		return err
	}
	if len(shared) != 0 {
		for i, ep := range episodes {
			if date, ok := shared[episodeKey{ep.SeasonNumber, ep.EpisodeNumber}]; ok {
				airDates[i] = &date
			}
		}
	}
	rows, err := tx.Query(ctx, query,
		contentIDs, epSeriesIDs, seasonIDs, seasonNums, episodeNums,
		titles, defaultMetadataLanguages, overviews, airDates, runtimes,
		ratingsIMDB, ratingsTMDB,
		epImdbIDs, epTmdbIDs, epTvdbIDs,
		stillPaths, stillSourcePaths, stillThumbs,
		metaS3Paths, metaEtags, metaSources, overviewLanguages,
	)
	if err != nil {
		return fmt.Errorf("bulk upserting episodes: %w", err)
	}

	// Build a map to write back content IDs by (season_number, episode_number).
	returnedIDs := make(map[episodeKey]string, len(episodes))
	for rows.Next() {
		var cid string
		var sn, en int32
		var inserted bool
		if err := rows.Scan(&cid, &sn, &en, &inserted); err != nil {
			rows.Close()
			return fmt.Errorf("scanning bulk upsert episode result: %w", err)
		}
		if err := checkArtworkRowLocked(locked, cid, inserted); err != nil {
			rows.Close()
			return err
		}
		returnedIDs[episodeKey{int(sn), int(en)}] = cid
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating bulk upsert episode results: %w", err)
	}
	if err := fillSkippedEpisodeIDs(ctx, tx, seriesID, episodes, returnedIDs, locked); err != nil {
		return err
	}

	for _, ep := range episodes {
		if cid, ok := returnedIDs[episodeKey{ep.SeasonNumber, ep.EpisodeNumber}]; ok {
			ep.ContentID = cid
		}
	}

	// Maintain the denormalized media_items air-date columns for the parent
	// series (audit 2026-05-01 §2.1 hot path #1).
	if err := refreshSeriesAirDates(ctx, tx, []string{seriesID}); err != nil {
		return fmt.Errorf("batch update series air dates: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit bulk episode upsert: %w", err)
	}

	return nil
}

// GetBySeriesAndNumber retrieves a specific episode by series ID, season, and
// episode number.
func (r *EpisodeRepository) GetBySeriesAndNumber(ctx context.Context, seriesID string, season, episode int) (*models.Episode, error) {
	query := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE series_id = $1 AND season_number = $2 AND episode_number = $3`
	return scanEpisode(r.pool.QueryRow(ctx, query, seriesID, season, episode))
}

// GetBySeriesAndFileNumber returns the episode a file named season, episode
// belongs to: the row whose file numbers are those (episodes in another order
// than the files record them), else the row with those numbers and no file
// numbers of its own. As in EpisodeNamedByFileSQL, an unlisted row other than
// a scanner placeholder names no file.
func (r *EpisodeRepository) GetBySeriesAndFileNumber(ctx context.Context, seriesID string, season, episode int) (*models.Episode, error) {
	// Two exact probes, each on its own index, in one round trip, instead
	// of one OR that would read every episode of the series per file.
	return scanEpisode(r.pool.QueryRow(ctx, `SELECT `+episodeColumns+` FROM (
		(SELECT 0 AS probe, `+episodeColumns+` FROM episodes
		 WHERE series_id = $1 AND file_season_number = $2 AND file_episode_number = $3
		   AND (NOT unlisted OR metadata_source = 'scanner_fallback')
		 LIMIT 1)
		UNION ALL
		(SELECT 1 AS probe, `+episodeColumns+` FROM episodes
		 WHERE series_id = $1 AND season_number = $2 AND episode_number = $3
		   AND file_season_number IS NULL
		   AND (NOT unlisted OR metadata_source = 'scanner_fallback'))
	) e ORDER BY probe LIMIT 1`, seriesID, season, episode))
}

// GetBySeriesAndProviderNumber returns the listed episode a provider numbers
// season, episode in its default order (models.Episode.ProviderNumbers): the
// row whose provider numbers are those (a series shown in another order),
// else the row with those numbers and no provider numbers of its own. Watch
// services address episodes by those numbers.
func (r *EpisodeRepository) GetBySeriesAndProviderNumber(ctx context.Context, seriesID string, season, episode int) (*models.Episode, error) {
	// Two exact probes, as GetBySeriesAndFileNumber.
	return scanEpisode(r.pool.QueryRow(ctx, `SELECT `+episodeColumns+` FROM (
		(SELECT 0 AS probe, `+episodeColumns+` FROM episodes
		 WHERE series_id = $1 AND provider_season_number = $2 AND provider_episode_number = $3 AND NOT unlisted
		 LIMIT 1)
		UNION ALL
		(SELECT 1 AS probe, `+episodeColumns+` FROM episodes
		 WHERE series_id = $1 AND season_number = $2 AND episode_number = $3
		   AND provider_season_number IS NULL AND NOT unlisted)
	) e ORDER BY probe LIMIT 1`, seriesID, season, episode))
}

// ListBySeriesAndAirDates retrieves provider episode rows for a series keyed by
// air date. It intentionally does not use episodeAvailabilityPredicate because
// callers use it to link files before episode_libraries rows exist. It
// returns unlisted rows too: the caller prefers a listed row only after the
// file's title and season had their say.
func (r *EpisodeRepository) ListBySeriesAndAirDates(ctx context.Context, seriesID string, airDates []string) (map[string][]*models.Episode, error) {
	result := make(map[string][]*models.Episode, len(airDates))
	if len(airDates) == 0 {
		return result, nil
	}

	seen := make(map[string]struct{}, len(airDates))
	args := []any{seriesID}
	placeholders := make([]string, 0, len(airDates))
	for _, airDate := range airDates {
		airDate = strings.TrimSpace(airDate)
		if airDate == "" {
			continue
		}
		if _, ok := seen[airDate]; ok {
			continue
		}
		seen[airDate] = struct{}{}
		args = append(args, airDate)
		placeholders = append(placeholders, fmt.Sprintf("$%d::date", len(args)))
	}
	if len(placeholders) == 0 {
		return result, nil
	}

	query := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE series_id = $1
		  AND air_date IN (` + strings.Join(placeholders, ", ") + `)
		ORDER BY air_date ASC, season_number ASC, episode_number ASC`

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing episodes by series and air dates: %w", err)
	}
	defer rows.Close()

	episodes, err := scanEpisodes(rows)
	if err != nil {
		return nil, err
	}
	for _, ep := range episodes {
		if ep.AirDate == nil {
			continue
		}
		key := ep.AirDate.Format("2006-01-02")
		result[key] = append(result[key], ep)
	}
	return result, nil
}

// GetByID retrieves a specific episode by its content ID.
func (r *EpisodeRepository) GetByID(ctx context.Context, contentID string) (*models.Episode, error) {
	query := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE content_id = $1`
	return scanEpisode(r.pool.QueryRow(ctx, query, contentID))
}

// GetByIDs retrieves multiple episodes by their content IDs.
func (r *EpisodeRepository) GetByIDs(ctx context.Context, contentIDs []string) ([]*models.Episode, error) {
	if len(contentIDs) == 0 {
		return nil, nil
	}
	query := `SELECT ` + episodeColumns + ` FROM episodes WHERE content_id = ANY($1)`
	rows, err := r.pool.Query(ctx, query, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("fetching episodes by IDs: %w", err)
	}
	defer rows.Close()
	return scanEpisodes(rows)
}

// EpisodeCardContext is what a listing card needs about an episode beyond its
// catalog row: its numbers, its own still, its series' title, and its season's
// and series' artwork.
type EpisodeCardContext struct {
	SeriesID      string
	SeriesTitle   string
	SeasonNumber  int
	EpisodeNumber int
	StillPath     string
	ParentArtwork models.EpisodeParentArtwork
	// EpisodeLabels is the series' models.EpisodeLabelsAirDate choice and
	// AirDate the episode's air date (YYYY-MM-DD, empty when undated).
	EpisodeLabels string
	AirDate       string
}

// ListCardContexts loads the card context of each episode in one query,
// keyed by episode content ID. Unknown IDs are absent.
func (r *EpisodeRepository) ListCardContexts(ctx context.Context, contentIDs []string) (map[string]EpisodeCardContext, error) {
	out := make(map[string]EpisodeCardContext, len(contentIDs))
	if len(contentIDs) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT e.content_id, e.series_id, COALESCE(si.title, ''), e.season_number, e.episode_number, COALESCE(e.still_path, ''),
			COALESCE(si.poster_path, ''), COALESCE(si.poster_thumbhash, ''),
			COALESCE(si.backdrop_path, ''), COALESCE(si.backdrop_thumbhash, ''),
			COALESCE(s.poster_path, ''), COALESCE(s.poster_thumbhash, ''),
			COALESCE(si.episode_labels, ''), COALESCE(e.air_date::text, '')
		FROM episodes e
		LEFT JOIN media_items si ON si.content_id = e.series_id
		LEFT JOIN seasons s ON s.content_id = e.season_id
		WHERE e.content_id = ANY($1::text[])`, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("listing episode card contexts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id string
			c  EpisodeCardContext
			p  = &c.ParentArtwork
		)
		if err := rows.Scan(&id, &c.SeriesID, &c.SeriesTitle, &c.SeasonNumber, &c.EpisodeNumber, &c.StillPath,
			&p.SeriesPosterPath, &p.SeriesPosterThumbhash, &p.SeriesBackdropPath, &p.SeriesBackdropThumbhash,
			&p.SeasonPosterPath, &p.SeasonPosterThumbhash, &c.EpisodeLabels, &c.AirDate); err != nil {
			return nil, fmt.Errorf("scanning episode card context: %w", err)
		}
		out[id] = c
	}
	return out, rows.Err()
}

// ListBySeriesAndNumbers returns the requested episode rows for one series in a
// single query. It intentionally does not apply episodeAvailabilityPredicate:
// metadata persistence must see provider-only episodes before library links
// exist so it can preserve their identity and merge state.
func (r *EpisodeRepository) ListBySeriesAndNumbers(
	ctx context.Context,
	seriesID string,
	seasonNumbers []int32,
	episodeNumbers []int32,
) ([]*models.Episode, error) {
	if len(seasonNumbers) != len(episodeNumbers) {
		return nil, fmt.Errorf("listing episodes by series and numbers: season and episode number counts differ")
	}
	if len(seasonNumbers) == 0 {
		return nil, nil
	}
	query := `SELECT ` + episodeColumns + `
		FROM episodes
		JOIN unnest($2::int[], $3::int[]) AS requested(requested_season_number, requested_episode_number)
		  ON episodes.season_number = requested.requested_season_number
		 AND episodes.episode_number = requested.requested_episode_number
		WHERE series_id = $1
		ORDER BY season_number ASC, episode_number ASC`

	rows, err := r.pool.Query(ctx, query, seriesID, seasonNumbers, episodeNumbers)
	if err != nil {
		return nil, fmt.Errorf("listing episodes by series and numbers: %w", err)
	}
	defer rows.Close()

	return scanEpisodes(rows)
}

// HasFilesByIDs reports which of the given episodes are backed by at least one
// live (non-missing) media file, including a multi-episode file spanning them.
// Episodes absent from the result map have no file — e.g.
// provider-metadata-only entries for unaired episodes.
func (r *EpisodeRepository) HasFilesByIDs(ctx context.Context, contentIDs []string) (map[string]bool, error) {
	result := make(map[string]bool, len(contentIDs))
	if len(contentIDs) == 0 {
		return result, nil
	}
	query := `SELECT DISTINCT served.episode_id
		FROM (` + ServedEpisodeFilesSQL + `) served(episode_id, file_id)`
	rows, err := r.pool.Query(ctx, query, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("checking episode file presence: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var episodeID string
		if err := rows.Scan(&episodeID); err != nil {
			return nil, fmt.Errorf("scanning episode file presence: %w", err)
		}
		result[episodeID] = true
	}
	return result, rows.Err()
}

// ListBySeries returns all episodes for a given series, ordered by season and
// episode number.
func (r *EpisodeRepository) ListBySeries(ctx context.Context, seriesID string) ([]*models.Episode, error) {
	query := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE series_id = $1
		  AND ` + episodeAvailabilityPredicate + `
		ORDER BY season_number ASC, episode_number ASC`

	rows, err := r.pool.Query(ctx, query, seriesID)
	if err != nil {
		return nil, fmt.Errorf("listing episodes by series: %w", err)
	}
	defer rows.Close()

	return scanEpisodes(rows)
}

func (r *EpisodeRepository) ListBySeriesIDs(ctx context.Context, seriesIDs []string) (map[string][]*models.Episode, error) {
	result := make(map[string][]*models.Episode, len(seriesIDs))
	if len(seriesIDs) == 0 {
		return result, nil
	}

	query := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE series_id = ANY($1)
		  AND ` + episodeAvailabilityPredicate + `
		ORDER BY series_id ASC, season_number ASC, episode_number ASC`

	rows, err := r.pool.Query(ctx, query, seriesIDs)
	if err != nil {
		return nil, fmt.Errorf("listing episodes by series ids: %w", err)
	}
	defer rows.Close()

	episodes, err := scanEpisodes(rows)
	if err != nil {
		return nil, err
	}
	for _, episode := range episodes {
		result[episode.SeriesID] = append(result[episode.SeriesID], episode)
	}
	return result, nil
}

// ListIDsBySeriesIDs returns the available episode IDs used to determine
// whether a series is completed, without loading episode metadata.
func (r *EpisodeRepository) ListIDsBySeriesIDs(ctx context.Context, seriesIDs []string) (map[string][]string, error) {
	return r.listIDsByParent(ctx, "series_id", seriesIDs)
}

// LastIDsBySeriesIDs returns each series' last available episode by season and
// episode number, in the shape of ListIDsBySeriesIDs.
func (r *EpisodeRepository) LastIDsBySeriesIDs(ctx context.Context, seriesIDs []string) (map[string][]string, error) {
	return r.queryIDsByParent(ctx, "series_id", `SELECT last.content_id, s.series_id
		FROM unnest($1::text[]) AS s(series_id)
		CROSS JOIN LATERAL (
			SELECT episodes.content_id FROM episodes
			WHERE episodes.series_id = s.series_id AND `+episodeAvailabilityPredicate+`
			ORDER BY episodes.season_number DESC, episodes.episode_number DESC
			LIMIT 1
		) AS last`, seriesIDs)
}

// ListIDsBySeasonIDs is the season counterpart of ListIDsBySeriesIDs.
func (r *EpisodeRepository) ListIDsBySeasonIDs(ctx context.Context, seasonIDs []string) (map[string][]string, error) {
	return r.listIDsByParent(ctx, "season_id", seasonIDs)
}

func (r *EpisodeRepository) listIDsByParent(ctx context.Context, parentColumn string, parentIDs []string) (map[string][]string, error) {
	// parentColumn comes only from the two fixed-column wrappers above.
	// Completion is order-independent; preserve the same availability rule
	// as ListBySeriesIDs and ListBySeasonIDs, including missing-file rows.
	query := fmt.Sprintf(`SELECT content_id, %s FROM episodes
		WHERE %s = ANY($1) AND %s`, parentColumn, parentColumn, episodeAvailabilityPredicate)
	return r.queryIDsByParent(ctx, parentColumn, query, parentIDs)
}

// queryIDsByParent groups the (episode ID, parent ID) rows of a query over
// parentIDs by parent.
func (r *EpisodeRepository) queryIDsByParent(ctx context.Context, parentColumn, query string, parentIDs []string) (map[string][]string, error) {
	result := make(map[string][]string, len(parentIDs))
	if len(parentIDs) == 0 {
		return result, nil
	}
	rows, err := r.pool.Query(ctx, query, parentIDs)
	if err != nil {
		return nil, fmt.Errorf("listing episode ids by %s: %w", parentColumn, err)
	}
	defer rows.Close()
	for rows.Next() {
		var contentID, parentID string
		if err := rows.Scan(&contentID, &parentID); err != nil {
			return nil, fmt.Errorf("scanning episode ids by %s: %w", parentColumn, err)
		}
		result[parentID] = append(result[parentID], contentID)
	}
	return result, rows.Err()
}

// PartitionIDsBySeries splits a series' episode IDs into those a library
// holds a file for (the rows episodeAvailabilityPredicate keeps) and those it
// doesn't. Metadata creates file-less rows, and a history import or a deleted
// file can leave watches on them that history removal still has to reach.
// One statement reads both sets, so a file linked mid-read can't drop an
// episode from both.
func (r *EpisodeRepository) PartitionIDsBySeries(ctx context.Context, seriesID string) (withFile, fileless []string, err error) {
	return r.partitionIDs(ctx, "series_id", seriesID)
}

// PartitionIDsBySeason is the season counterpart of PartitionIDsBySeries.
func (r *EpisodeRepository) PartitionIDsBySeason(ctx context.Context, seasonID string) (withFile, fileless []string, err error) {
	return r.partitionIDs(ctx, "season_id", seasonID)
}

// ListAvailableByParentsLimited returns available episodes belonging to any of
// seriesIDs or seasonIDs, bounded inside SQL to at most limit rows. When more
// than limit episodes exist, truncated is true and no full materialization occurs.
func (r *EpisodeRepository) ListAvailableByParentsLimited(ctx context.Context, seriesIDs, seasonIDs []string, limit int) ([]*models.Episode, bool, error) {
	if (len(seriesIDs) == 0 && len(seasonIDs) == 0) || limit < 0 {
		return nil, false, nil
	}
	query := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE (series_id = ANY($1::text[]) OR season_id = ANY($2::text[]))
		  AND ` + episodeAvailabilityPredicate + `
		ORDER BY series_id ASC, season_number ASC, episode_number ASC
		LIMIT $3`
	rows, err := r.pool.Query(ctx, query, seriesIDs, seasonIDs, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("listing available episodes by parents: %w", err)
	}
	defer rows.Close()
	episodes, err := scanEpisodes(rows)
	if err != nil {
		return nil, false, err
	}
	if len(episodes) > limit {
		return nil, true, nil
	}
	return episodes, false, nil
}

// PartitionIDsByParentsLimited classifies the union of the requested
// parents in a single snapshot. The extra row detects overflow even if
// none of the episodes have files or watch history.
func (r *EpisodeRepository) PartitionIDsByParentsLimited(ctx context.Context, seriesIDs, seasonIDs []string, limit int) (withFile, fileless []string, truncated bool, err error) {
	rows, err := r.pool.Query(ctx, `SELECT content_id, `+episodeAvailabilityPredicate+`
		FROM episodes
		WHERE series_id = ANY($1::text[]) OR season_id = ANY($2::text[])
		LIMIT $3`, seriesIDs, seasonIDs, limit+1)
	if err != nil {
		return nil, nil, false, fmt.Errorf("listing episode candidates: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		if len(withFile)+len(fileless) >= limit {
			return nil, nil, true, nil
		}
		var id string
		var available bool
		if err := rows.Scan(&id, &available); err != nil {
			return nil, nil, false, fmt.Errorf("scanning episode availability: %w", err)
		}
		if available {
			withFile = append(withFile, id)
		} else {
			fileless = append(fileless, id)
		}
	}
	return withFile, fileless, false, rows.Err()
}

func (r *EpisodeRepository) partitionIDs(ctx context.Context, parentColumn, parentID string) (withFile, fileless []string, err error) {
	// parentColumn comes only from the two fixed-column wrappers above.
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`SELECT content_id, %s FROM episodes
		WHERE %s = $1
		ORDER BY season_number ASC, episode_number ASC`, episodeAvailabilityPredicate, parentColumn), parentID)
	if err != nil {
		return nil, nil, fmt.Errorf("partitioning episode ids by %s: %w", parentColumn, err)
	}
	defer rows.Close()
	for rows.Next() {
		var contentID string
		var available bool
		if err := rows.Scan(&contentID, &available); err != nil {
			return nil, nil, fmt.Errorf("scanning episode ids by %s: %w", parentColumn, err)
		}
		if available {
			withFile = append(withFile, contentID)
		} else {
			fileless = append(fileless, contentID)
		}
	}
	return withFile, fileless, rows.Err()
}

// buildListBySeriesGroupedBySeasonQuery returns the SQL and bound args used by
// ListBySeriesGroupedBySeason. Extracted so tests can assert SQL shape without
// a live Postgres pool.
func (r *EpisodeRepository) buildListBySeriesGroupedBySeasonQuery(seriesID string) (string, []any) {
	sql := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE series_id = $1
		  AND ` + episodeAvailabilityPredicate + `
		ORDER BY season_number ASC, episode_number ASC`
	return sql, []any{seriesID}
}

// ListBySeriesGroupedBySeason returns all available episodes for a series
// grouped by season number. Replaces N+1 per-season ListBySeason calls
// (audit 2026-05-01 §2.2).
func (r *EpisodeRepository) ListBySeriesGroupedBySeason(ctx context.Context, seriesID string) (map[int][]*models.Episode, error) {
	query, args := r.buildListBySeriesGroupedBySeasonQuery(seriesID)
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing episodes grouped by season: %w", err)
	}
	defer rows.Close()

	episodes, err := scanEpisodes(rows)
	if err != nil {
		return nil, err
	}
	grouped := make(map[int][]*models.Episode)
	for _, ep := range episodes {
		grouped[ep.SeasonNumber] = append(grouped[ep.SeasonNumber], ep)
	}
	return grouped, nil
}

// SeasonSummary contains summary info about a season.
type SeasonSummary struct {
	SeasonNumber int `json:"season_number"`
	EpisodeCount int `json:"episode_count"`
}

// ListSeasons returns a summary of all seasons for a given series.
func (r *EpisodeRepository) ListSeasons(ctx context.Context, seriesID string) ([]SeasonSummary, error) {
	query := `SELECT season_number, COUNT(*) AS episode_count
		FROM episodes
		WHERE series_id = $1
		  AND ` + episodeAvailabilityPredicate + `
		GROUP BY season_number
		ORDER BY season_number ASC`

	rows, err := r.pool.Query(ctx, query, seriesID)
	if err != nil {
		return nil, fmt.Errorf("listing seasons: %w", err)
	}
	defer rows.Close()

	var seasons []SeasonSummary
	for rows.Next() {
		var s SeasonSummary
		if err := rows.Scan(&s.SeasonNumber, &s.EpisodeCount); err != nil {
			return nil, fmt.Errorf("scanning season summary: %w", err)
		}
		seasons = append(seasons, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating season rows: %w", err)
	}
	return seasons, nil
}

// CountBySeries returns the number of episodes for a given series.
func (r *EpisodeRepository) CountBySeries(ctx context.Context, seriesID string) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx,
		`SELECT COUNT(*)
		FROM episodes
		WHERE series_id = $1
		  AND `+episodeAvailabilityPredicate, seriesID,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting episodes by series: %w", err)
	}
	return count, nil
}

// ListBySeason returns all episodes for a specific season of a series, ordered
// by episode number.
func (r *EpisodeRepository) ListBySeason(ctx context.Context, seriesID string, seasonNum int) ([]*models.Episode, error) {
	query := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE series_id = $1 AND season_number = $2
		  AND ` + episodeAvailabilityPredicate + `
		ORDER BY episode_number ASC`

	rows, err := r.pool.Query(ctx, query, seriesID, seasonNum)
	if err != nil {
		return nil, fmt.Errorf("listing episodes by season: %w", err)
	}
	defer rows.Close()

	return scanEpisodes(rows)
}

// ListAdjacentInSeries returns the episode at (seasonNumber, episodeNumber)
// together with its immediate previous and next available neighbors within the
// series, in natural (season, episode) order. It is the bounded backing query
// for Jellyfin's AdjacentTo request (Wholphin autoplay/skip): instead of
// materializing every episode of the series, each neighbor is found with a
// bounded index range scan backed by the episodes_series_season_episode_key
// UNIQUE index (series_id, season_number, episode_number). Neighbors are
// resolved across season boundaries, so the result is at most three rows.
func (r *EpisodeRepository) ListAdjacentInSeries(ctx context.Context, seriesID string, seasonNumber, episodeNumber int) ([]*models.Episode, error) {
	return r.ListAdjacentInSeriesFor(ctx, seriesID, seasonNumber, episodeNumber, AccessFilter{})
}

// ListAdjacentInSeriesFor is ListAdjacentInSeries for a viewer. Under a
// playback-quality ceiling it drops a selected episode with no version the
// viewer may play, without reaching past it to a later neighbor, as Next Up
// waits rather than skipping ahead.
func (r *EpisodeRepository) ListAdjacentInSeriesFor(ctx context.Context, seriesID string, seasonNumber, episodeNumber int, access AccessFilter) ([]*models.Episode, error) {
	args := []any{seriesID, seasonNumber, episodeNumber}
	where := ""
	if playable := EpisodePlayableUnderCeilingSQL("adjacent.content_id", access, func(value any) int {
		args = append(args, value)
		return len(args)
	}); playable != "" {
		where = "\n\tWHERE " + playable
	}
	query := `SELECT ` + episodeColumns + ` FROM (
		(SELECT ` + episodeColumns + `
			FROM episodes
			WHERE series_id = $1
			  AND (season_number, episode_number) < ($2, $3)
			  AND ` + episodeAvailabilityPredicate + `
			ORDER BY season_number DESC, episode_number DESC
			LIMIT 1)
		UNION ALL
		(SELECT ` + episodeColumns + `
			FROM episodes
			WHERE series_id = $1
			  AND season_number = $2
			  AND episode_number = $3
			  AND ` + episodeAvailabilityPredicate + `)
		UNION ALL
		(SELECT ` + episodeColumns + `
			FROM episodes
			WHERE series_id = $1
			  AND (season_number, episode_number) > ($2, $3)
			  AND ` + episodeAvailabilityPredicate + `
			ORDER BY season_number ASC, episode_number ASC
			LIMIT 1)
	) AS adjacent` + where + `
	ORDER BY season_number ASC, episode_number ASC`

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing adjacent episodes in series: %w", err)
	}
	defer rows.Close()

	return scanEpisodes(rows)
}

// ListBySeasonID returns all episodes for a specific season row, ordered by
// episode number.
func (r *EpisodeRepository) ListBySeasonID(ctx context.Context, seasonID string) ([]*models.Episode, error) {
	query := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE season_id = $1
		  AND ` + episodeAvailabilityPredicate + `
		ORDER BY episode_number ASC`

	rows, err := r.pool.Query(ctx, query, seasonID)
	if err != nil {
		return nil, fmt.Errorf("listing episodes by season_id: %w", err)
	}
	defer rows.Close()

	return scanEpisodes(rows)
}

// ListFilelessBySeasonID returns the season's listed episodes that have an
// air date and that no library holds a file for, aired or not, in episode
// order: the episodes still to come and the aired ones still missing.
func (r *EpisodeRepository) ListFilelessBySeasonID(ctx context.Context, seasonID string) ([]*models.Episode, error) {
	query := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE season_id = $1
		  AND NOT unlisted
		  AND air_date IS NOT NULL
		  AND NOT ` + episodeAvailabilityPredicate + `
		ORDER BY episode_number ASC`

	rows, err := r.pool.Query(ctx, query, seasonID)
	if err != nil {
		return nil, fmt.Errorf("listing fileless episodes by season_id: %w", err)
	}
	defer rows.Close()

	return scanEpisodes(rows)
}

func (r *EpisodeRepository) ListBySeasonIDs(ctx context.Context, seasonIDs []string) (map[string][]*models.Episode, error) {
	result := make(map[string][]*models.Episode, len(seasonIDs))
	if len(seasonIDs) == 0 {
		return result, nil
	}

	query := `SELECT ` + episodeColumns + `
		FROM episodes
		WHERE season_id = ANY($1)
		  AND ` + episodeAvailabilityPredicate + `
		ORDER BY season_id ASC, season_number ASC, episode_number ASC`

	rows, err := r.pool.Query(ctx, query, seasonIDs)
	if err != nil {
		return nil, fmt.Errorf("listing episodes by season ids: %w", err)
	}
	defer rows.Close()

	episodes, err := scanEpisodes(rows)
	if err != nil {
		return nil, err
	}
	for _, episode := range episodes {
		result[episode.SeasonID] = append(result[episode.SeasonID], episode)
	}
	return result, nil
}

// UpdateMetadata builds a dynamic UPDATE query for the episodes table,
// setting only the non-nil fields in upd and NULLing the ones it clears.
// Always bumps updated_at.
// Returns ErrEpisodeNotFound if no row matches contentID.
func (r *EpisodeRepository) UpdateMetadata(ctx context.Context, contentID string, upd *MetadataUpdate) error {
	var setClauses []string
	var args []any
	argIdx := 1

	addString := func(col string, val *string) {
		if val != nil {
			setClauses = append(setClauses, fmt.Sprintf("%s = $%d", col, argIdx))
			args = append(args, *val)
			argIdx++
		}
	}
	addInt := func(col string, val *int) {
		if val != nil {
			setClauses = append(setClauses, fmt.Sprintf("%s = $%d", col, argIdx))
			args = append(args, *val)
			argIdx++
		}
	}
	addFloat := func(col string, val *float64) {
		if val != nil {
			setClauses = append(setClauses, fmt.Sprintf("%s = $%d", col, argIdx))
			args = append(args, *val)
			argIdx++
		}
	}

	addString("title", upd.Title)
	addString(childColumnSortTitle, upd.SortTitle)
	addString(childColumnOriginalTitle, upd.OriginalTitle)
	addString("overview", upd.Overview)
	if upd.Overview != nil {
		setClauses = append(setClauses, keepTextLanguageSQL(childColumnOverviewLanguage, childColumnOverview, argIdx-1))
	}
	addString(childColumnTagline, upd.Tagline)
	if upd.changesLocks() {
		var clause string
		clause, args = upd.lockedFieldsClause(args, func(fields []int) []int {
			return lockableFields(fields, episodeLockedColumns, episodeArtworkLocks)
		})
		setClauses = append(setClauses, clause)
		argIdx = len(args) + 1
	}
	addInt("episode_number", upd.EpisodeNumber)
	addInt("season_number", upd.SeasonNumber)
	addString("air_date", upd.AirDate)
	addInt("runtime", upd.Runtime)
	addFloat("rating_imdb", upd.RatingIMDB)
	addFloat("rating_tmdb", upd.RatingTMDB)
	addString("imdb_id", upd.ImdbID)
	addString("tmdb_id", upd.TmdbID)
	addString("tvdb_id", upd.TvdbID)
	addString("still_path", upd.StillPath)
	if upd.StillPath != nil && upd.StillSourcePath == nil {
		setClauses = append(setClauses, "still_source_path = ''")
	}
	addString("still_source_path", upd.StillSourcePath)
	addString("still_thumbhash", upd.StillThumbhash)
	setClauses = append(setClauses, upd.nullClauses(episodeClearableColumns...)...)

	setClauses = append(setClauses, "updated_at = NOW()")

	query := fmt.Sprintf("UPDATE episodes SET %s WHERE content_id = $%d RETURNING series_id",
		strings.Join(setClauses, ", "), argIdx)
	args = append(args, contentID)

	// An air-date edit and its series recompute commit together, so a failed
	// recompute cannot leave the edit persisted with stale series dates.
	airDate := upd.AirDate != nil || upd.clears(columnAirDate)
	placement := upd.SeasonNumber != nil || upd.EpisodeNumber != nil
	var opts pgx.TxOptions
	if placement {
		// A file can start covering the destination while we wait for the
		// series or episode. A preview can already have cleared its marker
		// for the empty position. Refresh from a new snapshot after the wait.
		opts.IsoLevel = pgx.ReadCommitted
	}
	for {
		err := pgx.BeginTxFunc(ctx, r.pool, opts, func(tx pgx.Tx) error {
			if airDate {
				if err := lockEpisodeAirDateEdit(ctx, tx, contentID, upd); err != nil {
					return err
				}
			} else if placement {
				if err := lockEpisodePlacementEdit(ctx, tx, contentID, upd); err != nil {
					return err
				}
			}
			var seriesID string
			if err := tx.QueryRow(ctx, query, args...).Scan(&seriesID); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrEpisodeNotFound
				}
				return fmt.Errorf("updating episode metadata: %w", err)
			}
			if airDate {
				if _, err := tx.Exec(ctx, refreshSeriesAirDatesSQL, []string{seriesID}); err != nil {
					return fmt.Errorf("update series air dates: %w", err)
				}
			}
			return nil
		})
		busy, ok := errors.AsType[busyEpisodeEditRow](err)
		if !ok {
			return err
		}
		// A restore can hold a sibling or its catalog entry and still
		// need the anchor or series. Wait for that row alone after rollback.
		if busy.folder != nil {
			_, err = r.pool.Exec(ctx, `SELECT 1 FROM episode_catalog_entries
				WHERE episode_id = $1 AND media_folder_id = $2 FOR NO KEY UPDATE`, busy.episode, *busy.folder)
		} else {
			_, err = r.pool.Exec(ctx, `SELECT 1 FROM episodes WHERE content_id = $1 FOR UPDATE`, busy.episode)
		}
		if err != nil {
			return fmt.Errorf("waiting for episode edit: %w", err)
		}
	}
}

type busyEpisodeEditRow struct {
	episode string
	folder  *int
}

func (row busyEpisodeEditRow) Error() string {
	return "episode busy during metadata edit: " + row.episode
}

// ReserveSeriesEpisodes stabilizes the series' file positions before a move.
// The caller holds the parent FOR UPDATE to exclude new episodes. If a row
// was skipped, return its ID so the caller can roll back before waiting.
func ReserveSeriesEpisodes(ctx context.Context, tx pgx.Tx, seriesID string) (*string, error) {
	var busy string
	err := tx.QueryRow(ctx, `
		WITH locked AS (
			SELECT content_id FROM episodes WHERE series_id = $1 FOR UPDATE SKIP LOCKED
		)
		SELECT content_id FROM episodes WHERE series_id = $1
		EXCEPT SELECT content_id FROM locked
		LIMIT 1`, seriesID).Scan(&busy)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &busy, nil
}

// File numbering locks the series before the episode. Use the same order
// and recheck the parent in case the episode moved while we waited.
func lockEpisodeAirDateEdit(ctx context.Context, tx pgx.Tx, contentID string, upd *MetadataUpdate) error {
	lock := " FOR NO KEY UPDATE"
	if upd.SeasonNumber != nil || upd.EpisodeNumber != nil {
		lock = " FOR UPDATE"
	}
	var parent string
	err := tx.QueryRow(ctx, `SELECT content_id FROM media_items
		WHERE content_id = (SELECT series_id FROM episodes WHERE content_id = $1)`+lock, contentID).Scan(&parent)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEpisodeNotFound
	}
	if err != nil {
		return fmt.Errorf("locking series for air-date edit: %w", err)
	}
	var moving bool
	err = tx.QueryRow(ctx, `SELECT season_number <> COALESCE($3, season_number)
			OR episode_number <> COALESCE($4, episode_number)
		FROM episodes WHERE content_id = $1 AND series_id = $2
		FOR NO KEY UPDATE SKIP LOCKED`, contentID, parent, upd.SeasonNumber, upd.EpisodeNumber).Scan(&moving)
	if errors.Is(err, pgx.ErrNoRows) {
		return busyEpisodeEditRow{episode: contentID}
	}
	if err != nil {
		return fmt.Errorf("locking episode for air-date edit: %w", err)
	}
	if moving {
		busy, err := ReserveSeriesEpisodes(ctx, tx, parent)
		if err != nil {
			return fmt.Errorf("locking siblings for episode move: %w", err)
		}
		if busy != nil {
			return busyEpisodeEditRow{episode: *busy}
		}
	}
	return reserveEpisodeEditRows(ctx, tx, contentID, upd, moving)
}

// A placement-only edit does not recompute series dates. Take the anchor
// first, without a parent lock. FOR UPDATE also excludes new file links.
func lockEpisodePlacementEdit(ctx context.Context, tx pgx.Tx, contentID string, upd *MetadataUpdate) error {
	var moving bool
	err := tx.QueryRow(ctx, `SELECT (file_season_number IS NULL AND season_number <> COALESCE($2, season_number))
			OR (file_episode_number IS NULL AND episode_number <> COALESCE($3, episode_number))
		FROM episodes WHERE content_id = $1 FOR UPDATE`, contentID, upd.SeasonNumber, upd.EpisodeNumber).Scan(&moving)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEpisodeNotFound
	}
	if err != nil {
		return fmt.Errorf("locking episode for placement edit: %w", err)
	}
	if !moving {
		return nil
	}
	return reserveEpisodeEditRows(ctx, tx, contentID, upd, true)
}

func reserveEpisodeEditRows(ctx context.Context, tx pgx.Tx, contentID string, upd *MetadataUpdate, moving bool) error {
	// Match the placement trigger at both file positions. The anchor and
	// parked siblings need their visible entries in every folder (NULL).
	// A span, even a missing one, refreshes only its own folder. Where
	// that entry is missing, the trigger updates the covered episode itself.
	var episode string
	var folder *int
	err := tx.QueryRow(ctx, `
		WITH affected AS (
			SELECT $1::text AS id, NULL::int AS folder
			UNION
			SELECT sibling.content_id, mf.media_folder_id
			FROM episodes e
			CROSS JOIN LATERAL (VALUES
				(COALESCE(e.file_season_number, e.season_number), COALESCE(e.file_episode_number, e.episode_number)),
				(COALESCE(e.file_season_number, $3, e.season_number), COALESCE(e.file_episode_number, $4, e.episode_number))
			) AS p(season, number)
			JOIN episodes sibling ON sibling.series_id = e.series_id
				AND COALESCE(sibling.file_season_number, sibling.season_number) = p.season
				AND COALESCE(sibling.file_episode_number, sibling.episode_number) BETWEEN p.number AND p.number::bigint + 10
			LEFT JOIN media_files mf ON mf.episode_id = e.content_id
				AND mf.multi_episode_end > mf.multi_episode_start
				AND COALESCE(sibling.file_episode_number, sibling.episode_number) > p.number
				AND COALESCE(sibling.file_episode_number, sibling.episode_number) BETWEEN mf.multi_episode_start AND mf.multi_episode_end
			WHERE $2 AND e.content_id = $1
			  AND (mf.media_folder_id IS NOT NULL OR
			       (sibling.unlisted AND COALESCE(sibling.file_episode_number, sibling.episode_number) = p.number))
		), entries AS (
			SELECT c.episode_id, c.media_folder_id FROM affected a
			JOIN episode_catalog_entries c ON c.episode_id = a.id AND (a.folder IS NULL OR c.media_folder_id = a.folder)
		), missing AS (
			SELECT id FROM affected a WHERE folder IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM entries WHERE episode_id = a.id AND media_folder_id = a.folder)
		), locked_episodes AS (
			SELECT content_id FROM episodes
			WHERE content_id IN (SELECT id FROM missing) FOR NO KEY UPDATE SKIP LOCKED
		), locked AS (
			SELECT episode_id, media_folder_id FROM episode_catalog_entries
			WHERE (episode_id, media_folder_id) IN (SELECT episode_id, media_folder_id FROM entries)
			FOR NO KEY UPDATE SKIP LOCKED
		)
		(SELECT id, NULL::int FROM missing
		 EXCEPT SELECT content_id, NULL::int FROM locked_episodes)
		UNION ALL
		(SELECT episode_id, media_folder_id FROM entries
		 EXCEPT SELECT episode_id, media_folder_id FROM locked)
		LIMIT 1`, contentID, moving, upd.SeasonNumber, upd.EpisodeNumber).Scan(&episode, &folder)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reserving rows for episode edit: %w", err)
	}
	return busyEpisodeEditRow{episode: episode, folder: folder}
}

func (r *EpisodeRepository) UpdateStillIfSourceMatches(ctx context.Context, contentID, sourcePath, cachedPath, thumbhash string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE episodes
		SET still_path = $3,
			still_source_path = $2,
			still_thumbhash = $4,
			updated_at = NOW()
		WHERE content_id = $1
		  AND still_source_path = $2
	`, contentID, sourcePath, cachedPath, thumbhash)
	if err != nil {
		return false, fmt.Errorf("updating episode cached still: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListUpcoming returns episodes premiered since the supplied UTC boundary,
// including future metadata without a local file, within the viewer's scope.
func (r *EpisodeRepository) ListUpcoming(ctx context.Context, since time.Time, seriesID, seasonID string, libraryID, limit, offset int, filter AccessFilter, includeTotal bool) ([]*models.Episode, int, error) {
	conditions := []string{"mi.content_id = episodes.series_id", "mi.type = 'series'"}
	args := []any{since}
	index := 2
	ApplyListedLibraryAccessFilter("mi.content_id", filter, &conditions, &args, &index)
	applyAccessFilter("mi", filter, &conditions, &args, &index)
	if libraryID > 0 {
		conditions = append(conditions, fmt.Sprintf("EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mi.content_id AND mil.media_folder_id = $%d)", index))
		args = append(args, libraryID)
		index++
	}
	where := episodeShownSQL("episodes") + " AND air_date >= $1 AND EXISTS (SELECT 1 FROM media_items mi WHERE " + strings.Join(conditions, " AND ") + ")"
	if seriesID != "" {
		where += fmt.Sprintf(" AND series_id = $%d", index)
		args = append(args, seriesID)
		index++
	}
	if seasonID != "" {
		where += fmt.Sprintf(" AND season_id = $%d", index)
		args = append(args, seasonID)
		index++
	}
	var total int
	if includeTotal {
		if err := r.pool.QueryRow(ctx, "SELECT COUNT(*) FROM episodes WHERE "+where, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	args = append(args, min(max(limit, 0), MaxEpisodePageSize), max(offset, 0))
	rows, err := r.pool.Query(ctx, "SELECT "+episodeColumns+" FROM episodes WHERE "+where+fmt.Sprintf(" ORDER BY air_date, LOWER(title), content_id LIMIT $%d OFFSET $%d", index, index+1), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	episodes, err := scanEpisodes(rows)
	return episodes, total, err
}

// BrowseEpisodes applies catalog and profile predicates before counting and
// paging, so a long series only hydrates the selected page. An empty seriesID
// browses the episodes of every series, by default in series sort-title order,
// and filters.LibraryID narrows it to one library. A zero filters.Limit only
// counts. A non-nil filters.ContentIDs keeps only those episodes.
func (r *EpisodeRepository) BrowseEpisodes(ctx context.Context, seriesID, seasonID string, seasonNumber *int, startItemID string, filters BrowseFilters, access AccessFilter, includeTotal bool) ([]*models.Episode, int, error) {
	conditions := []string{}
	args := []any{}
	index := 1
	if seriesID != "" {
		conditions = append(conditions, "e.series_id = $1")
		args = append(args, seriesID)
		index++
	}
	inLibrary := "EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id=e.content_id)"
	if filters.LibraryID > 0 {
		inLibrary = fmt.Sprintf("EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id=e.content_id AND el.media_folder_id=$%d)", index)
		args = append(args, filters.LibraryID)
		index++
	}
	conditions = append(conditions, inLibrary)
	if playable := EpisodePlayableUnderCeilingSQL("e.content_id", access, func(value any) int {
		args = append(args, value)
		index = len(args) + 1
		return len(args)
	}); playable != "" {
		conditions = append(conditions, playable)
	}
	appendLibraryAccessConditions("s.content_id", access, &conditions, &args, &index)
	applyAccessFilter("s", access, &conditions, &args, &index)
	if filters.ContentIDs != nil {
		conditions = append(conditions, fmt.Sprintf("e.content_id = ANY($%d::text[])", index))
		args = append(args, filters.ContentIDs)
		index++
	}
	if seasonID != "" {
		conditions = append(conditions, fmt.Sprintf("e.season_id = $%d", index))
		args = append(args, seasonID)
		index++
	} else if seasonNumber != nil {
		conditions = append(conditions, fmt.Sprintf("e.season_number = $%d", index))
		args = append(args, *seasonNumber)
		index++
	}
	extra := []string{}
	filters.Type = browseTypeEpisode
	// Language predicates count only the episode files this viewer may play.
	filters.LibraryIDs, filters.DisabledLibraryIDs, filters.MaxPlaybackQuality = access.AllowedLibraryIDs, access.DisabledLibraryIDs, access.MaxPlaybackQuality
	appendCompatBrowsePredicates(filters, &extra, &args, &index)
	// Episode fields stand in for an item's own; studios, genres and ratings
	// come from the series. Episodes have no critic score, so a minimum one
	// matches none, as in Jellyfin.
	rewrite := strings.NewReplacer(premiereDateKeyExpr, "e.air_date::text", sortTitleKeyExpr, "LOWER(e.title)",
		"mi.content_id", "e.content_id", "mi.genres", "s.genres", "mi.studios", "s.studios", "mi.content_rating", "s.content_rating",
		"mi.rating_imdb", "e.rating_imdb", "mi.rating_rt_critic", "NULL::integer", "mi.year", "EXTRACT(YEAR FROM e.air_date)::int", "mi.title", "e.title")
	for _, condition := range extra {
		conditions = append(conditions, rewrite.Replace(condition))
	}
	if filters.Genre != "" {
		conditions = append(conditions, fmt.Sprintf("s.genres @> ARRAY[$%d]::text[]", index))
		args = append(args, filters.Genre)
		index++
	}
	if filters.PersonID > 0 {
		conditions = append(conditions, fmt.Sprintf("EXISTS (SELECT 1 FROM item_people ip WHERE ip.content_id=s.content_id AND ip.person_id=$%d)", index))
		args = append(args, filters.PersonID)
		index++
	}
	if filters.NamePrefix != "" {
		condition, arg := namePrefixCondition(episodeTitleKey("e.title"), filters.NamePrefix, index)
		conditions = append(conditions, condition)
		args = append(args, arg)
		index++
	}
	if filters.RequireBackdrop {
		conditions = append(conditions, "COALESCE(s.backdrop_path,'') <> ''")
	}
	order := "e.season_number, e.episode_number, e.content_id"
	if seriesID == "" {
		order = "series_sort, e.series_id, " + order
	}
	switch filters.Sort {
	case BrowseSortTitle:
		order = "LOWER(e.title), e.content_id"
	case BrowseSortReleaseDate:
		// Same-day episodes keep their season/episode order, like the catalog.
		order = "e.air_date, e.season_number, e.episode_number, e.content_id"
	case BrowseSortCreatedAt:
		order = "e.created_at, e.content_id"
	case BrowseSortRatingIMDB:
		order = "e.rating_imdb, e.season_number, e.episode_number, e.content_id"
	case BrowseSortYear:
		order = "EXTRACT(YEAR FROM e.air_date), e.air_date, e.season_number, e.episode_number, e.content_id"
	}
	if filters.Order == BrowseOrderDescending {
		// Unrated and undated episodes stay last, as they do ascending.
		order = strings.ReplaceAll(order, ",", " DESC NULLS LAST,") + " DESC NULLS LAST"
	} else if filters.Sort == BrowseSortCreatedAt {
		// The column holds no NULL, so NULLS FIRST moves no row. It keeps this
		// sort of every match off the date index, which PostgreSQL would walk
		// with no limit.
		order = "e.created_at NULLS FIRST, e.content_id"
	}
	if startItemID != "" {
		// StartItemId uses the natural episode queue. Other sorting still orders the
		// surviving queue normally; absent IDs produce an empty page.
		conditions = append(conditions, fmt.Sprintf("(e.season_number,e.episode_number) >= (SELECT start.season_number,start.episode_number FROM episodes start WHERE start.content_id=$%d AND start.series_id=e.series_id)", index))
		args = append(args, startItemID)
		index++
	}
	from := " FROM episodes e JOIN media_items s ON s.content_id=e.series_id WHERE " + strings.Join(conditions, " AND ")
	limit, offset := min(filters.Limit, MaxEpisodePageSize), max(filters.Offset, 0)
	list := r.bookmarks.open(filters, from, strings.NewReplacer("series_sort", episodeSeriesSortExpr, " NULLS FIRST", "").Replace(order), args, offset, limit)
	countMatches := sync.OnceValues(func() (count int, err error) {
		err = r.pool.QueryRow(ctx, "SELECT COUNT(*)"+from, args...).Scan(&count)
		return count, err
	})
	total := func(more bool) (int, error) {
		if !includeTotal {
			return 0, nil
		}
		return list.total(more, countMatches)
	}
	if limit <= 0 {
		count, err := total(false)
		return []*models.Episode{}, count, err
	}
	// The walk suits many series and many matches. Favorites and started episodes
	// are few, and their own indexes find them.
	walks := seriesID == "" && seasonID == "" && filters.ContentIDs == nil && !filters.IsFavorite && !filters.IsResumable &&
		(filters.Sort == BrowseSortCreatedAt || filters.Sort == BrowseSortReleaseDate)
	if walks && includeTotal {
		// Without a remembered total this request counts anyway, so it can count first.
		matches := list.knownTotal()
		if matches == 0 {
			var err error
			if matches, err = countMatches(); err != nil {
				return nil, 0, err
			}
		}
		walks = matches > episodeDateWalkMinMatches
	}
	pageOrder := strings.ReplaceAll(order, "e.", "episode_page.")
	pageOrder = strings.ReplaceAll(pageOrder, "series_sort", "episode_page.series_sort")
	keyColumns := list.keyColumns(func(expression string) string {
		if expression == episodeSeriesSortExpr {
			return "episode_page.series_sort"
		}
		return strings.ReplaceAll(expression, "e.", "episode_page.")
	})
	walkColumns := episodeColumns + list.keyColumns(func(expression string) string { return expression })
	var episodes []*models.Episode
	query := func(sql string, args []any) (int, error) {
		rows, err := r.pool.Query(ctx, sql, args...)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		episodes, err = scanEpisodes(list.keyedRows(rows))
		return len(episodes), err
	}
	read := func(seek string, seekArgs []any, skip int) (int, error) {
		pageArgs := append(slices.Clone(args), seekArgs...)
		if walks && skip+limit < episodeDateWalkListed {
			walk, walkArgs := episodeDateWalkSQL(filters, walkColumns, inLibrary, conditions, order, seek, pageArgs, limit+1, skip)
			if got, err := query(walk, database.PlanPerRunArgs(r.pool, walkArgs)); err != nil || got > limit {
				return got, err
			}
		}
		where, pageArgs := from, append(pageArgs, limit+1, skip)
		if seek != "" {
			where += " AND " + seek
		}
		page := "SELECT " + episodeColumns + keyColumns + " FROM (SELECT e.*, " + episodeSeriesSortExpr + " AS series_sort" + where + fmt.Sprintf(" ORDER BY %s LIMIT $%d OFFSET $%d", order, len(pageArgs)-1, len(pageArgs)) + ") episode_page" + " ORDER BY " + pageOrder
		if seek != "" {
			pageArgs = database.PlanPerRunArgs(r.pool, pageArgs)
		}
		return query(page, pageArgs)
	}
	resumed, err := list.resume(index, read)
	if err == nil && !resumed {
		_, err = read("", nil, offset)
	}
	if err != nil {
		return nil, 0, err
	}
	more := len(episodes) > limit
	if more {
		episodes = episodes[:limit]
	}
	list.remember(more)
	count, err := total(more)
	if err != nil {
		return nil, 0, err
	}
	return episodes, count, nil
}

// A date-sorted page reads this many episodes in date order, and checks this
// many of those in a library against its filters, before it falls back to
// sorting every match. Announced episodes without a file are often the newest,
// so passing them has the larger allowance.
//
// Sorting episodeDateWalkMinMatches costs about what a walk that misses the page
// does. A profile known to match fewer, like a child's, skips the walk, since a
// miss would double its wait.
const (
	episodeDateWalkRows       = 10000
	episodeDateWalkListed     = 2000
	episodeDateWalkMinMatches = 50000
)

// episodeDateWalkSQL returns the statement that fills a page sorted by date
// added or air date by walking a date index, and args with its own added.
// PostgreSQL otherwise reads and sorts every episode on the server for one page.
//
// The rows are the page only when they fill it: matches may sit past the walk's
// end, and undated episodes, which sort last, are never in it.
//
// A walk by air date keeps to the requested dates, and seek, when set, starts
// either walk at a bookmark. Its order names no NULLS, so one index serves both
// directions; its columns hold no NULL in the walk. OFFSET 0 keeps the tests a
// check of each walked episode, so no estimate can turn the walk back into a
// sort of every match.
func episodeDateWalkSQL(filters BrowseFilters, columns, inLibrary string, conditions []string, order, seek string, args []any, limit, skip int) (string, []any) {
	args = slices.Clone(args)
	dated := []string{"TRUE"}
	if filters.Sort == BrowseSortReleaseDate {
		dated[0] = "e.air_date IS NOT NULL"
		for _, bound := range [][2]string{{">=", filters.MinPremiereDate}, {"<=", filters.MaxPremiereDate}} {
			// PostgreSQL has no year 0, which a zero date in a zone ahead of UTC becomes.
			if bound[1] > "0001" {
				args = append(args, bound[1])
				dated = append(dated, fmt.Sprintf("e.air_date %s $%d::date", bound[0], len(args)))
			}
		}
	}
	if seek != "" {
		dated = append(dated, seek)
	}
	args = append(args, limit, skip)
	order = "ORDER BY " + strings.NewReplacer(" NULLS FIRST", "", " NULLS LAST", "").Replace(order)
	walked := fmt.Sprintf("SELECT * FROM episodes e WHERE %s %s LIMIT %d", strings.Join(dated, " AND "), order, episodeDateWalkRows)
	listed := fmt.Sprintf("SELECT e.* FROM (%s) e CROSS JOIN LATERAL (SELECT WHERE %s OFFSET 0) el %s LIMIT %d", walked, inLibrary, order, episodeDateWalkListed)
	return fmt.Sprintf(`SELECT %s FROM (%s) e
		CROSS JOIN LATERAL (SELECT FROM media_items s WHERE s.content_id = e.series_id AND %s OFFSET 0) s
		%s LIMIT $%d OFFSET $%d`,
		columns, listed, strings.Join(conditions, " AND "), order, len(args)-1, len(args)), args
}

// episodeSeriesSortExpr is the natural order's first key: the sort-title key of
// the episode's series, s.
var episodeSeriesSortExpr = strings.ReplaceAll(sortTitleKeyExpr, "mi.", "s.")

// ListAvailableIDsBySeriesPage pages the same episode set used by completion
// rollups without loading metadata or all episodes into memory.
func (r *EpisodeRepository) ListAvailableIDsBySeriesPage(ctx context.Context, seriesID string, limit, offset int) ([]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT content_id FROM episodes WHERE series_id=$1 AND `+episodeAvailabilityPredicate+` ORDER BY content_id LIMIT $2 OFFSET $3`, seriesID, min(max(limit, 1), 1000), max(offset, 0))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
