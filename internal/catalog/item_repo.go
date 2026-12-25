package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// Sentinel errors for item repository operations.
var (
	ErrItemNotFound = errors.New("media item not found")
)

// ItemRepository provides CRUD operations for the media_items table.
type ItemRepository struct {
	pool              *pgxpool.Pool
	searchIndexEvents *SearchIndexEventRepository
}

type itemExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// NewItemRepository creates a new ItemRepository backed by the given pool.
func NewItemRepository(pool *pgxpool.Pool) *ItemRepository {
	return &ItemRepository{
		pool:              pool,
		searchIndexEvents: NewSearchIndexEventRepository(pool),
	}
}

func (r *ItemRepository) WithSearchIndexEvents(events *SearchIndexEventRepository) *ItemRepository {
	if r == nil {
		return nil
	}
	r.searchIndexEvents = events
	return r
}

func (r *ItemRepository) WithActiveSearchProvider(provider string) *ItemRepository {
	if r == nil {
		return nil
	}
	if r.searchIndexEvents == nil {
		r.searchIndexEvents = NewSearchIndexEventRepository(r.pool)
	}
	r.searchIndexEvents.WithActiveProvider(provider)
	return r
}

// GetPoster returns the current poster path and thumbhash for a media item.
// Missing or NULL values are returned as empty strings.
func (r *ItemRepository) GetPoster(ctx context.Context, contentID string) (posterPath string, posterThumbhash string, err error) {
	if r == nil || r.pool == nil {
		return "", "", ErrItemNotFound
	}
	if err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(poster_path, ''), COALESCE(poster_thumbhash, '')
		FROM media_items
		WHERE content_id = $1
	`, contentID).Scan(&posterPath, &posterThumbhash); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", ErrItemNotFound
		}
		return "", "", fmt.Errorf("getting media item poster: %w", err)
	}
	return posterPath, posterThumbhash, nil
}

// SetLocalPoster records a locally extracted poster without ever overwriting
// provider or manually applied artwork: the row is updated only when the item
// has no poster yet or its current poster lives under localPrefix. The
// condition is evaluated atomically in SQL so concurrent metadata writers
// (e.g. the ebook enrichment sweep) cannot be clobbered between a read and a
// write. Returns true when a row was updated.
func (r *ItemRepository) SetLocalPoster(ctx context.Context, contentID, posterPath, thumbhash, localPrefix string) (bool, error) {
	if r == nil || r.pool == nil {
		return false, ErrItemNotFound
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE media_items
		SET poster_path = $2,
		    poster_thumbhash = $3,
		    updated_at = NOW()
		WHERE content_id = $1
		  AND (poster_path IS NULL OR poster_path = '' OR poster_path LIKE $4 || '%')
	`, contentID, posterPath, thumbhash, localPrefix)
	if err != nil {
		return false, fmt.Errorf("setting local poster: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// GetPosterPath returns the current poster path for a media item. Missing or
// NULL poster values are returned as an empty string.
func (r *ItemRepository) GetPosterPath(ctx context.Context, contentID string) (string, error) {
	if r == nil || r.pool == nil {
		return "", ErrItemNotFound
	}
	var posterPath string
	if err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(poster_path, '')
		FROM media_items
		WHERE content_id = $1
	`, contentID).Scan(&posterPath); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrItemNotFound
		}
		return "", fmt.Errorf("getting media item poster path: %w", err)
	}
	return posterPath, nil
}

// overviewMatchFloor is the minimum ts_rank_cd score an overview-only match
// must achieve to be returned when no title FTS match exists in the candidate
// set. The overview tsvector is built without setweight(), so PostgreSQL's
// default D weight (0.1) applies: a single occurrence of a single-term query
// scores ~0.1. A floor of 0.15 effectively requires more than one occurrence
// (or a tightly clustered match for multi-term queries), which keeps niche
// description-only searches viable while suppressing the long tail of
// incidental one-mention hits that flooded results before.
const overviewMatchFloor = 0.15

// A catalog search is interactive work. Bound the complete PostgreSQL FTS +
// fuzzy path independently of client cancellation so a pathological query can
// never consume a connection and CPU for minutes after the user has moved on.
const postgresSearchTimeout = 3 * time.Second

// A timed-out fuzzy query leaves its transaction needing a rollback, but the
// request context is already unusable at that point. Give cleanup its own
// short bound so the pool can reuse the connection instead of discarding it;
// this is cleanup-only and cannot extend the search response deadline.
const postgresSearchRollbackTimeout = time.Second

// fuzzyFallbackThreshold is the FTS result count below which SearchPage reaches
// for the trigram fuzzy fallback (buildFuzzySearchSQL). At or above it the FTS
// result set is considered rich enough that a "did you mean" pass would only add
// noise, so common searches stay on the unchanged FTS path and the fuzzy query
// fires only in the sparse/misspelling case.
const fuzzyFallbackThreshold = 5

// fuzzyMaxResults caps how many trigram fuzzy matches the fallback contributes.
// The combined result the fuzzy path serves is therefore bounded at
// (fuzzyFallbackThreshold-1) FTS rows + fuzzyMaxResults fuzzy rows, small enough
// to materialize once and slice per page. A "did you mean" fallback has no need
// to paginate hundreds of low-similarity typo matches; when the true match count
// exceeds this, the overflow is logged and the total is reported as inexact.
const fuzzyMaxResults = 50

// fuzzyCandidatePool is how many trigram candidates, in trigram rank order, the
// fallback scores before admitFuzzyRanks keeps the titles matching every word.
// Whole-query trigram similarity favors short titles, so a long title matching
// every word ranks low: among 664 candidates for "brekng bad" in a
// 190,000-title catalog, "Snow Globe: A Breaking Bad Short" ranked 184th and
// two Breaking Bad documentaries 496th and 497th. The trigram scan dominates the
// query's cost; a larger LIMIT adds only row transfer and in-process scoring.
const fuzzyCandidatePool = 500

// fuzzyRerankAliasesPerOrder bounds the only extra metadata the in-process
// typo reranker may read: per item, this many aliases by similarity and this
// many by word coverage (see loadFuzzyRerankAliases). Candidate rows are
// already capped by fuzzyCandidatePool, so its worst case is 500 items / 4,000
// relevant aliases regardless of total library size.
const fuzzyRerankAliasesPerOrder = 4

const (
	fuzzyRerankMaxQueryTokens = 16
	fuzzyRerankMaxTitleTokens = 64
	fuzzyRerankMaxTokenRunes  = 64
	fuzzyRerankMaxTitleBytes  = 1024
)

// trgmWordSimilarityThreshold pins pg_trgm.strict_word_similarity_threshold
// for the fuzzy query via SET LOCAL. The <<% operator's selectivity is
// otherwise governed by a cluster-wide GUC a DBA (or another application) can
// change, silently altering both match quality and scan cost per deployment —
// and its server default (0.5) would reject ordinary one-edit typos
// ("avegners" vs "avengers" scores ~0.38), so pinning is load-bearing, not
// just hygiene.
const trgmWordSimilarityThreshold = 0.30

// fuzzyAugmentSimilarityFloor is the minimum WHOLE-TITLE similarity demanded of
// fuzzy rows when the sparse FTS block is non-empty. A correctly spelled query
// with a few genuine hits ("coraline") should only gain near-identical titles,
// not every title clearing the permissive base threshold — word similarity is
// deliberately not used here, since it scores embedded prefix words far too
// high ("coral" is 0.5 to "coraline"). A zero-hit query (a likely misspelling)
// skips the floor entirely so typo recall, including word-extent matches into
// long titles, stays high.
const fuzzyAugmentSimilarityFloor = 0.45

// itemColumnNames lists, in scan order, every column selected by media_items
// item queries. Shared by itemColumns, qualifiedItemColumns, and
// qualifiedListItemColumns so the select lists can never drift from each
// other or from scanItem.
// Advisory column names, shared by every select list and scan-order check in
// this package so a rename cannot drift between them.
const (
	advisoryAgeColumn    = "advisory_age"
	advisorySourceColumn = "advisory_source"
)

// episodeLabelsColumn is the series' episode-label choice, shared by the item
// and browse select lists.
const episodeLabelsColumn = "episode_labels"

// releaseDateTextColumn selects the release date as text, the form
// models.MediaItem.ReleaseDate scans from.
const releaseDateTextColumn = columnReleaseDate + "::text"

// Served-path columns of the banner, thumb, clear art and disc slots, shared
// by the item select lists in this package.
const (
	bannerPathColumn   = "banner_path"
	thumbPathColumn    = "thumb_path"
	clearArtPathColumn = "clearart_path"
	discPathColumn     = "disc_path"
)

var itemColumnNames = []string{
	"content_id", "type", "title", "sort_title", "default_metadata_language", "original_title", "year", "genres",
	"content_rating", "runtime", "overview", "tagline",
	"rating_imdb", "rating_tmdb", "rating_rt_critic", "rating_rt_audience",
	"imdb_id", "tmdb_id", "tvdb_id",
	"poster_path", "poster_source_path", "poster_thumbhash", "backdrop_path", "backdrop_source_path", "backdrop_thumbhash", "logo_path", "logo_source_path",
	bannerPathColumn, "banner_source_path", "banner_thumbhash", thumbPathColumn, "thumb_source_path", "thumb_thumbhash",
	clearArtPathColumn, "clearart_source_path", discPathColumn, "disc_source_path",
	"metadata_s3_path", "metadata_etag", "season_count",
	"studios", "networks", "countries", "keywords", "original_language", "release_date::text", "first_air_date", "last_air_date", "air_time", "air_timezone",
	"show_status",
	episodeLabelsColumn,
	"matched_at", "last_refreshed", "refresh_failures",
	"episode_metadata_incomplete", "episode_metadata_last_checked_at", "locked_fields", "status", "created_at", "updated_at",
	advisoryAgeColumn, advisorySourceColumn,
	"digital_release_date::text", "physical_release_date::text",
}

// nullableStringItemColumns are media_items columns that may hold NULL but
// scan into plain (non-pointer) string fields on models.MediaItem, so select
// lists coalesce them to ”.
var nullableStringItemColumns = map[string]bool{
	advisorySourceColumn:   true,
	"poster_path":          true,
	"poster_source_path":   true,
	"poster_thumbhash":     true,
	"backdrop_path":        true,
	"backdrop_source_path": true,
	"backdrop_thumbhash":   true,
	"logo_path":            true,
	"logo_source_path":     true,
	"metadata_s3_path":     true,
	"metadata_etag":        true,
}

// itemColumnExpr renders one select-list entry for col, qualified with alias
// when non-empty. Nullable string columns are coalesced to ” and aliased
// back to their own name so queries that wrap the select list in a CTE or
// subquery can still reference the column by name.
func itemColumnExpr(alias, col string) string {
	qualified := col
	if alias != "" {
		qualified = alias + "." + col
	}
	if nullableStringItemColumns[col] {
		return fmt.Sprintf("COALESCE(%s, '') AS %s", qualified, col)
	}
	return qualified
}

func joinItemColumns(alias string) string {
	exprs := make([]string, len(itemColumnNames))
	for i, col := range itemColumnNames {
		exprs[i] = itemColumnExpr(alias, col)
	}
	return strings.Join(exprs, ", ")
}

// itemColumns is the list of columns returned by all SELECT queries on media_items.
var itemColumns = joinItemColumns("")

func qualifiedItemColumns(alias string) string {
	return joinItemColumns(alias)
}

func qualifiedListItemColumns(alias string) string {
	exprs := make([]string, len(itemColumnNames))
	for i, col := range itemColumnNames {
		if col == "last_air_date" {
			exprs[i] = effectiveLastAirDateExpr(alias) + " AS last_air_date"
			continue
		}
		exprs[i] = itemColumnExpr(alias, col)
	}
	return strings.Join(exprs, ", ")
}

// scanItem scans a single row into a *models.MediaItem.
func scanItem(row pgx.Row) (*models.MediaItem, error) {
	var item models.MediaItem
	err := row.Scan(
		&item.ContentID,
		&item.Type,
		&item.Title,
		&item.SortTitle,
		&item.DefaultMetadataLanguage,
		&item.OriginalTitle,
		&item.Year,
		&item.Genres,
		&item.ContentRating,
		&item.Runtime,
		&item.Overview,
		&item.Tagline,
		&item.RatingIMDB,
		&item.RatingTMDB,
		&item.RatingRTCritic,
		&item.RatingRTAudience,
		&item.ImdbID,
		&item.TmdbID,
		&item.TvdbID,
		&item.PosterPath,
		&item.PosterSourcePath,
		&item.PosterThumbhash,
		&item.BackdropPath,
		&item.BackdropSourcePath,
		&item.BackdropThumbhash,
		&item.LogoPath,
		&item.LogoSourcePath,
		&item.BannerPath,
		&item.BannerSourcePath,
		&item.BannerThumbhash,
		&item.ThumbPath,
		&item.ThumbSourcePath,
		&item.ThumbThumbhash,
		&item.ClearArtPath,
		&item.ClearArtSourcePath,
		&item.DiscPath,
		&item.DiscSourcePath,
		&item.MetadataS3Path,
		&item.MetadataEtag,
		&item.SeasonCount,
		&item.Studios,
		&item.Networks,
		&item.Countries,
		&item.Keywords,
		&item.OriginalLanguage,
		&item.ReleaseDate,
		&item.FirstAirDate,
		&item.LastAirDate,
		&item.AirTime,
		&item.AirTimezone,
		&item.ShowStatus,
		&item.EpisodeLabels,
		&item.MatchedAt,
		&item.LastRefreshed,
		&item.RefreshFailures,
		&item.EpisodeMetadataIncomplete,
		&item.EpisodeMetadataLastCheckedAt,
		&item.LockedFields,
		&item.Status,
		&item.CreatedAt,
		&item.UpdatedAt,
		&item.AdvisoryAge,
		&item.AdvisorySource,
		&item.DigitalReleaseDate,
		&item.PhysicalReleaseDate,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrItemNotFound
		}
		return nil, fmt.Errorf("scanning media item: %w", err)
	}
	return &item, nil
}

// scanItems scans multiple rows into a []*models.MediaItem slice.
// listItemScanDests returns the scan destinations matching
// qualifiedListItemColumns, in column order. Every scan over that select list
// must use this so the column list and destinations cannot drift apart.
func listItemScanDests(item *models.MediaItem) []any {
	return []any{
		&item.ContentID,
		&item.Type,
		&item.Title,
		&item.SortTitle,
		&item.DefaultMetadataLanguage,
		&item.OriginalTitle,
		&item.Year,
		&item.Genres,
		&item.ContentRating,
		&item.Runtime,
		&item.Overview,
		&item.Tagline,
		&item.RatingIMDB,
		&item.RatingTMDB,
		&item.RatingRTCritic,
		&item.RatingRTAudience,
		&item.ImdbID,
		&item.TmdbID,
		&item.TvdbID,
		&item.PosterPath,
		&item.PosterSourcePath,
		&item.PosterThumbhash,
		&item.BackdropPath,
		&item.BackdropSourcePath,
		&item.BackdropThumbhash,
		&item.LogoPath,
		&item.LogoSourcePath,
		&item.BannerPath,
		&item.BannerSourcePath,
		&item.BannerThumbhash,
		&item.ThumbPath,
		&item.ThumbSourcePath,
		&item.ThumbThumbhash,
		&item.ClearArtPath,
		&item.ClearArtSourcePath,
		&item.DiscPath,
		&item.DiscSourcePath,
		&item.MetadataS3Path,
		&item.MetadataEtag,
		&item.SeasonCount,
		&item.Studios,
		&item.Networks,
		&item.Countries,
		&item.Keywords,
		&item.OriginalLanguage,
		&item.ReleaseDate,
		&item.FirstAirDate,
		&item.LastAirDate,
		&item.AirTime,
		&item.AirTimezone,
		&item.ShowStatus,
		&item.EpisodeLabels,
		&item.MatchedAt,
		&item.LastRefreshed,
		&item.RefreshFailures,
		&item.EpisodeMetadataIncomplete,
		&item.EpisodeMetadataLastCheckedAt,
		&item.LockedFields,
		&item.Status,
		&item.CreatedAt,
		&item.UpdatedAt,
		&item.AdvisoryAge,
		&item.AdvisorySource,
		&item.DigitalReleaseDate,
		&item.PhysicalReleaseDate,
	}
}

func scanItems(rows pgx.Rows) ([]*models.MediaItem, error) {
	var items []*models.MediaItem
	for rows.Next() {
		var item models.MediaItem
		if err := rows.Scan(listItemScanDests(&item)...); err != nil {
			return nil, fmt.Errorf("scanning media item row: %w", err)
		}
		items = append(items, &item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating media item rows: %w", err)
	}
	return items, nil
}

// scanItemsWithMangaCounts scans rows selected with qualifiedListItemColumns
// followed by mangaCountColumns. The count subqueries return 0 for non-manga
// rows; they are nilled out so only manga cards carry the counts (mirrors
// scanBrowseItems).
func scanItemsWithMangaCounts(rows pgx.Rows) ([]*models.MediaItem, error) {
	var items []*models.MediaItem
	for rows.Next() {
		var item models.MediaItem
		dests := append(listItemScanDests(&item), &item.MangaChapterCount, &item.MangaVolumeCount)
		if err := rows.Scan(dests...); err != nil {
			return nil, fmt.Errorf("scanning media item row with manga counts: %w", err)
		}
		if item.Type != "manga" {
			item.MangaChapterCount = nil
			item.MangaVolumeCount = nil
		}
		items = append(items, &item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating media item rows: %w", err)
	}
	return items, nil
}

// scanItemsWithTotal scans rows that include a trailing total_count column
// emitted by COUNT(*) OVER (). The total is identical for every row in the
// result set; we read it from the first row (or leave it zero when the result
// is empty). Used by paginated paths that previously fired a separate
// SELECT COUNT(*) before the data query.
func scanItemsWithTotal(rows pgx.Rows) ([]*models.MediaItem, int, error) {
	var (
		items []*models.MediaItem
		total int
	)
	for rows.Next() {
		var item models.MediaItem
		var rowTotal int
		dests := append(listItemScanDests(&item), &rowTotal)
		if err := rows.Scan(dests...); err != nil {
			return nil, 0, fmt.Errorf("scanning media item row with total: %w", err)
		}
		items = append(items, &item)
		total = rowTotal
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating media item rows: %w", err)
	}
	return items, total, nil
}

// Upsert inserts a new media item or updates all mutable fields if the
// content_id already exists, except the ones the stored row locks. The
// created_at timestamp is preserved on update.
func (r *ItemRepository) Upsert(ctx context.Context, item *models.MediaItem) error {
	if r.searchIndexEvents.enqueueKnownDisabled(ctx) {
		return r.upsert(ctx, r.pool, item)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin media item upsert tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := r.upsert(ctx, tx, item); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit media item upsert tx: %w", err)
	}
	return nil
}

// UpsertTx inserts or updates a media item using the caller's transaction.
func (r *ItemRepository) UpsertTx(ctx context.Context, tx pgx.Tx, item *models.MediaItem) error {
	return r.upsert(ctx, tx, item)
}

// UpsertPreservingArtworkTx is UpsertTx for a write that chose no artwork: an
// existing row keeps every artwork column it holds by then, so artwork another
// writer stored since this one read the item survives.
func (r *ItemRepository) UpsertPreservingArtworkTx(ctx context.Context, tx pgx.Tx, item *models.MediaItem) error {
	_, err := r.writeItem(ctx, tx, item, true, true)
	return err
}

// InsertIfAbsent inserts a new media item and leaves an existing row with the
// same content_id untouched. It reports whether this call inserted the row, so
// concurrent creators of a deterministic content_id can tell the winner apart
// without overwriting metadata another writer already stored.
func (r *ItemRepository) InsertIfAbsent(ctx context.Context, item *models.MediaItem) (bool, error) {
	if r.searchIndexEvents.enqueueKnownDisabled(ctx) {
		return r.writeItem(ctx, r.pool, item, false, false)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin media item insert tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	inserted, err := r.writeItem(ctx, tx, item, false, false)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit media item insert tx: %w", err)
	}
	return inserted, nil
}

// SetEpisodeMetadataState stores a series' episode-completeness flag and the
// time it was checked, leaving every other column as stored. Neither column is
// searchable, so no search event is queued. It returns ErrItemNotFound when no
// item has contentID.
func (r *ItemRepository) SetEpisodeMetadataState(ctx context.Context, contentID string, incomplete bool, checkedAt *time.Time) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE media_items
		SET episode_metadata_incomplete = $2, episode_metadata_last_checked_at = $3, updated_at = NOW()
		WHERE content_id = $1`, contentID, incomplete, checkedAt)
	if err != nil {
		return fmt.Errorf("setting episode metadata state: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrItemNotFound
	}
	return nil
}

// SetStatusUnlessMatched sets an item's status and leaves a matched item
// untouched. It reports whether a row changed, and returns ErrItemNotFound when
// no item has contentID. The condition is part of the UPDATE, so a match
// another writer stores at the same time is kept; reading the item and then
// calling Upsert would write the stale copy over it. No search event is queued:
// the search document never reads the status. The outer SELECT reads the
// snapshot taken before the UPDATE, so it finds an item the UPDATE changed as
// well as one it skipped.
func (r *ItemRepository) SetStatusUnlessMatched(ctx context.Context, contentID, status string) (bool, error) {
	var exists, changed bool
	err := r.pool.QueryRow(ctx, `
		WITH updated AS (
			UPDATE media_items
			SET status = $2, updated_at = NOW()
			WHERE content_id = $1 AND lower(trim(status)) <> 'matched'
			RETURNING content_id
		)
		SELECT EXISTS (SELECT 1 FROM media_items WHERE content_id = $1), EXISTS (SELECT 1 FROM updated)`, contentID, status).Scan(&exists, &changed)
	if err != nil {
		return false, fmt.Errorf("setting media item status: %w", err)
	}
	if !exists {
		return false, ErrItemNotFound
	}
	return changed, nil
}

func (r *ItemRepository) upsert(ctx context.Context, execer itemExecer, item *models.MediaItem) error {
	_, err := r.writeItem(ctx, execer, item, true, false)
	return err
}

// itemArtworkAssignments keeps an item's artwork slots that an admin pick
// locked after the writer read the item; see lockedArtworkAssignments.
var itemArtworkAssignments = func() string {
	const lockedFields = "media_items.locked_fields"
	// Banner, thumb, clear art and disc art have no lock of their own.
	slots := []struct {
		locked  string
		columns []string
	}{
		{itemSlotLockedSQL(lockedFields, fieldPosterLocked), []string{"poster_path", "poster_source_path", "poster_thumbhash"}},
		{itemSlotLockedSQL(lockedFields, fieldBackdropLocked), []string{"backdrop_path", "backdrop_source_path", "backdrop_thumbhash"}},
		{itemSlotLockedSQL(lockedFields, fieldLogoLocked), []string{"logo_path", "logo_source_path"}},
		{imagesLockedSQL(lockedFields), []string{"banner_path", "banner_source_path", "banner_thumbhash"}},
		{imagesLockedSQL(lockedFields), []string{"thumb_path", "thumb_source_path", "thumb_thumbhash"}},
		{imagesLockedSQL(lockedFields), []string{"clearart_path", "clearart_source_path"}},
		{imagesLockedSQL(lockedFields), []string{"disc_path", "disc_source_path"}},
	}
	assignments := make([]string, len(slots))
	for i, slot := range slots {
		assignments[i] = lockedArtworkAssignments("media_items", slot.locked, slot.columns...)
	}
	return strings.Join(assignments, ",\n\t\t\t")
}()

// writeItem inserts item and, when update is set, overwrites every mutable
// field an existing row doesn't lock, except its artwork when preserveArtwork
// is set. It reports whether a row was written. An update that leaves the item
// matched also clears match_ignored_at, since an admin's ignore only means
// something while the item is unmatched.
func (r *ItemRepository) writeItem(ctx context.Context, execer itemExecer, item *models.MediaItem, update, preserveArtwork bool) (bool, error) {
	if item.ContentID == "" {
		return false, fmt.Errorf("refusing to write media item with empty content_id")
	}
	studios := nonNilStringSlice(item.Studios)
	networks := nonNilStringSlice(item.Networks)
	countries := nonNilStringSlice(item.Countries)
	keywords := nonNilStringSlice(item.Keywords)
	query := `
		INSERT INTO media_items (
			content_id, type, title, sort_title, default_metadata_language, original_title, year, genres,
			content_rating, runtime, overview, tagline,
			rating_imdb, rating_tmdb, rating_rt_critic, rating_rt_audience,
			imdb_id, tmdb_id, tvdb_id,
			poster_path, poster_source_path, poster_thumbhash, backdrop_path, backdrop_source_path, backdrop_thumbhash, logo_path, logo_source_path,
			metadata_s3_path, metadata_etag, season_count,
			studios, networks, countries, keywords, original_language, release_date, first_air_date, last_air_date, air_time, air_timezone,
			show_status,
			matched_at, last_refreshed, refresh_failures,
			episode_metadata_incomplete, episode_metadata_last_checked_at, status,
			content_rating_age,
			advisory_age, advisory_source,
			banner_path, banner_source_path, banner_thumbhash, thumb_path, thumb_source_path, thumb_thumbhash,
			clearart_path, clearart_source_path, disc_path, disc_source_path,
			digital_release_date, physical_release_date,
			episode_labels
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8,
			$9, $10, $11, $12,
			$13, $14, $15, $16,
			$17, $18, $19,
			$20, $21, $22, $23, $24, $25, $26, $27,
			$28, $29, $30,
			$31, $32, $33, $34, $35, $36, $37, $38, $39, $40,
			$41,
			$42, $43, $44,
			$45, $46, $47,
			$48,
			$49, $50,
			$51, $52, $53, $54, $55, $56,
			$57, $58, $59, $60,
			$61, $62,
			$63
		)`
	conflict := `
		ON CONFLICT (content_id) DO NOTHING`
	if update {
		artwork := itemArtworkAssignments + ","
		if preserveArtwork {
			artwork = ""
		}
		conflict = `
		ON CONFLICT (content_id) DO UPDATE SET
			type = EXCLUDED.type,
			` + itemLockableAssignments + `,
			imdb_id = EXCLUDED.imdb_id,
			tmdb_id = EXCLUDED.tmdb_id,
			tvdb_id = EXCLUDED.tvdb_id,
			` + artwork + `
			metadata_s3_path = EXCLUDED.metadata_s3_path,
			metadata_etag = EXCLUDED.metadata_etag,
			season_count = EXCLUDED.season_count,
			original_language = EXCLUDED.original_language,
			show_status = EXCLUDED.show_status,
			episode_labels = EXCLUDED.episode_labels,
			matched_at = EXCLUDED.matched_at,
			last_refreshed = EXCLUDED.last_refreshed,
			refresh_failures = EXCLUDED.refresh_failures,
			episode_metadata_incomplete = EXCLUDED.episode_metadata_incomplete,
			episode_metadata_last_checked_at = EXCLUDED.episode_metadata_last_checked_at,
			status = EXCLUDED.status,
			match_ignored_at = CASE WHEN lower(trim(EXCLUDED.status)) = 'matched' THEN NULL ELSE media_items.match_ignored_at END,
			advisory_age = EXCLUDED.advisory_age,
			advisory_source = EXCLUDED.advisory_source,
			updated_at = NOW()`
	}

	// The stored age is derived here, never in SQL: access.Normalize is the one
	// ladder, and content_rating stays the verbatim provider string.
	contentRatingAge := access.StoredRating(item.ContentRating)
	advisoryAge, advisorySource := models.AdvisoryColumns(item.Type, item.AdvisoryAge, item.AdvisorySource)

	tag, err := execer.Exec(ctx, query+conflict,
		item.ContentID,
		item.Type,
		item.Title,
		item.SortTitle,
		item.DefaultMetadataLanguage,
		item.OriginalTitle,
		item.Year,
		item.Genres,
		item.ContentRating,
		item.Runtime,
		item.Overview,
		item.Tagline,
		item.RatingIMDB,
		item.RatingTMDB,
		item.RatingRTCritic,
		item.RatingRTAudience,
		item.ImdbID,
		item.TmdbID,
		item.TvdbID,
		item.PosterPath,
		item.PosterSourcePath,
		item.PosterThumbhash,
		item.BackdropPath,
		item.BackdropSourcePath,
		item.BackdropThumbhash,
		item.LogoPath,
		item.LogoSourcePath,
		item.MetadataS3Path,
		item.MetadataEtag,
		item.SeasonCount,
		studios,
		networks,
		countries,
		keywords,
		item.OriginalLanguage,
		item.ReleaseDate,
		item.FirstAirDate,
		item.LastAirDate,
		item.AirTime,
		item.AirTimezone,
		item.ShowStatus,
		item.MatchedAt,
		item.LastRefreshed,
		item.RefreshFailures,
		item.EpisodeMetadataIncomplete,
		item.EpisodeMetadataLastCheckedAt,
		item.Status,
		contentRatingAge,
		advisoryAge,
		advisorySource,
		item.BannerPath,
		item.BannerSourcePath,
		item.BannerThumbhash,
		item.ThumbPath,
		item.ThumbSourcePath,
		item.ThumbThumbhash,
		item.ClearArtPath,
		item.ClearArtSourcePath,
		item.DiscPath,
		item.DiscSourcePath,
		item.DigitalReleaseDate,
		item.PhysicalReleaseDate,
		item.EpisodeLabels,
	)
	if err != nil {
		return false, fmt.Errorf("writing media item: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}

	if err := r.searchIndexEvents.EnqueueUpsert(ctx, execer, item.ContentID); err != nil {
		return false, fmt.Errorf("enqueueing catalog search upsert: %w", err)
	}

	return true, nil
}

func nonNilStringSlice(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// CustomTags returns the item's custom tags; none for an item that has none
// or does not exist.
func (r *ItemRepository) CustomTags(ctx context.Context, contentID string) ([]string, error) {
	var tags []string
	err := r.pool.QueryRow(ctx, `SELECT custom_tags FROM media_items WHERE content_id = $1`, contentID).Scan(&tags)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading custom tags of %s: %w", contentID, err)
	}
	return tags, nil
}

// GetByID retrieves a media item by its content ID.
func (r *ItemRepository) GetByID(ctx context.Context, contentID string) (*models.MediaItem, error) {
	query := `SELECT ` + itemColumns + ` FROM media_items WHERE content_id = $1`
	return scanItem(r.pool.QueryRow(ctx, query, contentID))
}

// GetByIDTx retrieves a media item within the caller's transaction.
func (r *ItemRepository) GetByIDTx(ctx context.Context, tx pgx.Tx, contentID string) (*models.MediaItem, error) {
	query := `SELECT ` + itemColumns + ` FROM media_items WHERE content_id = $1`
	return scanItem(tx.QueryRow(ctx, query, contentID))
}

// GetByIDs retrieves multiple media items by their content IDs.
// Items not found are silently omitted from the result.
func (r *ItemRepository) GetByIDs(ctx context.Context, contentIDs []string) ([]*models.MediaItem, error) {
	if len(contentIDs) == 0 {
		return []*models.MediaItem{}, nil
	}

	query := `SELECT ` + itemColumns + ` FROM media_items WHERE content_id = ANY($1) ORDER BY content_id ASC`
	rows, err := r.pool.Query(ctx, query, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("fetching media items by IDs: %w", err)
	}
	defer rows.Close()

	return scanItems(rows)
}

// GetStatusByIDs returns a map of content_id → status for the requested IDs.
// Missing IDs are absent from the result rather than returned with empty values.
func (r *ItemRepository) GetStatusByIDs(ctx context.Context, ids []string) (map[string]string, error) {
	if len(ids) == 0 {
		return map[string]string{}, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT content_id, status FROM media_items WHERE content_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("querying media_items statuses: %w", err)
	}
	defer rows.Close()
	out := make(map[string]string, len(ids))
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return nil, fmt.Errorf("scanning status row: %w", err)
		}
		out[id] = status
	}
	return out, rows.Err()
}

// ListSeriesIDs returns which of the given content IDs are series, without
// loading the items. Unknown IDs and items of any other type are left out.
func (r *ItemRepository) ListSeriesIDs(ctx context.Context, contentIDs []string) ([]string, error) {
	if len(contentIDs) == 0 {
		return []string{}, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT content_id FROM media_items WHERE content_id = ANY($1) AND type = 'series'`, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("listing series ids: %w", err)
	}
	seriesIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("scanning series ids: %w", err)
	}
	return seriesIDs, nil
}

// GetByIDsWithAccess fetches multiple media items by content_id, filtered by
// the access policy in a single query. Returns only items the viewer is
// allowed to see — replaces a per-item EnsureAccessible loop alongside the
// existing batch GetByIDs (audit 2026-05-01 §3.3).
//
// Library access uses the shared per-item EXISTS / NOT EXISTS predicates
// (libraryAccessConditions), the same semantics EnsureAccessible and
// EnsureAccessibleIDs enforce.
func (r *ItemRepository) GetByIDsWithAccess(ctx context.Context, contentIDs []string, access AccessFilter) ([]*models.MediaItem, error) {
	return r.getByIDsWithAccess(ctx, contentIDs, access, itemAccessConditions)
}

// GetListedByIDsWithAccess is GetByIDsWithAccess for a listing built from
// stored IDs, such as a collection's member page: it also leaves out items in
// no library, as listedItemAccessConditions does.
func (r *ItemRepository) GetListedByIDsWithAccess(ctx context.Context, contentIDs []string, access AccessFilter) ([]*models.MediaItem, error) {
	return r.getByIDsWithAccess(ctx, contentIDs, access, listedItemAccessConditions)
}

func (r *ItemRepository) getByIDsWithAccess(ctx context.Context, contentIDs []string, access AccessFilter, conditions itemConditions) ([]*models.MediaItem, error) {
	if len(contentIDs) == 0 {
		return []*models.MediaItem{}, nil
	}
	if access.AllowedLibraryIDs != nil && len(access.AllowedLibraryIDs) == 0 {
		return []*models.MediaItem{}, nil
	}
	sql, args := r.buildGetByIDsWithAccessSQL(contentIDs, access, conditions)
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("fetching media items by IDs with access: %w", err)
	}
	defer rows.Close()
	return scanItems(rows)
}

// itemConditions renders access predicates over media_items mi.
type itemConditions func(access AccessFilter, args *[]any, argIdx *int) []string

func (r *ItemRepository) buildGetByIDsWithAccessSQL(contentIDs []string, access AccessFilter, conditions itemConditions) (string, []any) {
	sql := `SELECT ` + itemColumns + `
            FROM media_items mi
            WHERE mi.content_id = ANY($1)`
	args := []any{contentIDs}
	argIdx := 2

	for _, c := range conditions(access, &args, &argIdx) {
		sql += "\n            AND " + c
	}

	sql += " ORDER BY mi.content_id ASC"
	return sql, args
}

// itemAccessConditions are the predicates over media_items mi that decide
// whether the viewer may see an item addressed by ID (ApplyItemAccess).
func itemAccessConditions(access AccessFilter, args *[]any, argIdx *int) []string {
	var conditions []string
	ApplyItemAccess("mi", ItemRead{ByKey: true}, access, &conditions, args, argIdx)
	return conditions
}

// listedItemAccessConditions is itemAccessConditions for listings and their
// counts: with no library restriction it still requires the item to be in a
// library, so an item held only by the scanner's file removal grace is left
// out (see InSomeLibraryWhere).
func listedItemAccessConditions(access AccessFilter, args *[]any, argIdx *int) []string {
	var conditions []string
	ApplyItemAccess("mi", ItemRead{Listed: true, ByKey: true, OnePerBook: true}, access, &conditions, args, argIdx)
	return conditions
}

// CountVisiblePersonalCollectionMembers counts, per collection, the members of
// the account's hand-picked or imported personal collections that the viewer
// can see, as their catalog view counts them. It ignores smart definitions and
// display filters; CountPersonalCollections handles those collections.
// Collections with no visible members are absent from the result. It reads the
// Postgres user store's membership table, so callers must not use it for
// collections kept elsewhere.
func (r *ItemRepository) CountVisiblePersonalCollectionMembers(ctx context.Context, userID int, collectionIDs []string, access AccessFilter) (map[string]int, error) {
	counts := make(map[string]int, len(collectionIDs))
	if len(collectionIDs) == 0 || (access.AllowedLibraryIDs != nil && len(access.AllowedLibraryIDs) == 0) {
		return counts, nil
	}
	sql, args := buildCountVisiblePersonalCollectionMembersSQL(userID, collectionIDs, access)
	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("counting visible personal collection members: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("scanning personal collection member count: %w", err)
		}
		counts[id] = n
	}
	return counts, rows.Err()
}

func buildCountVisiblePersonalCollectionMembersSQL(userID int, collectionIDs []string, access AccessFilter) (string, []any) {
	sql := `SELECT upci.collection_id, COUNT(*)
            FROM user_personal_collection_items upci
            JOIN media_items mi ON mi.content_id = upci.media_item_id
            WHERE upci.user_id = $1 AND upci.collection_id = ANY($2) AND upci.sub_item_id = ''`
	args := []any{userID, collectionIDs}
	argIdx := 3
	for _, c := range listedItemAccessConditions(access, &args, &argIdx) {
		sql += "\n            AND " + c
	}
	// The catalog view never lists manga chapters as items.
	sql += "\n            AND " + MangaChapterExclusionWhere("mi")
	return sql + "\n            GROUP BY upci.collection_id", args
}

// GetOriginalLanguage returns the original_language for a media item by content ID.
// Returns empty string if the item is not found or has no original language.
func (r *ItemRepository) GetOriginalLanguage(ctx context.Context, contentID string) (string, error) {
	var lang string
	err := r.pool.QueryRow(ctx,
		`SELECT original_language FROM media_items WHERE content_id = $1`,
		contentID,
	).Scan(&lang)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("fetching original language for %s: %w", contentID, err)
	}
	return lang, nil
}

// GetByExternalID finds a media item matching any of the given external IDs
// and the specified item type. Checks TMDB ID first, then IMDB, then TVDB.
// Returns ErrItemNotFound if no match is found.
func (r *ItemRepository) GetByExternalID(ctx context.Context, tmdbID, imdbID, tvdbID, itemType string) (*models.MediaItem, error) {
	for _, check := range []struct{ col, val string }{
		{"tmdb_id", tmdbID},
		{"imdb_id", imdbID},
		{"tvdb_id", tvdbID},
	} {
		if check.val == "" {
			continue
		}
		query := fmt.Sprintf("SELECT %s FROM media_items WHERE %s = $1", itemColumns, check.col)
		args := []any{check.val}
		if itemType != "" {
			query += " AND type = $2"
			args = append(args, itemType)
		}
		query += `
			ORDER BY
				CASE lower(trim(status))
					WHEN 'matched' THEN 0
					WHEN 'pending' THEN 1
					WHEN 'unmatched' THEN 2
					ELSE 3
				END,
				updated_at DESC,
				content_id ASC
			LIMIT 1`
		item, err := scanItem(r.pool.QueryRow(ctx, query, args...))
		if err == nil {
			return item, nil
		}
		if !errors.Is(err, ErrItemNotFound) {
			return nil, err
		}
	}
	return nil, ErrItemNotFound
}

// ExternalIDBatch holds the external IDs to look up in a single batched
// query. Each slice may be nil/empty independently; the caller does not need
// to pre-pad with placeholders.
type ExternalIDBatch struct {
	TMDBIDs []string
	IMDbIDs []string
	TVDBIDs []string
}

// ExternalIDLookup maps from each external ID to its content_id, allowing the
// caller to dedup and choose a priority order (e.g. TMDB > IMDb > TVDB).
type ExternalIDLookup struct {
	ByTMDB map[string]string
	ByIMDb map[string]string
	ByTVDB map[string]string
}

// Resolve picks the content_id a source entry names, trying its IDs in the
// itemType's anchor precedence (contentid.AnchorPrecedence): TVDB → TMDB →
// IMDb for a series, TMDB → IMDb → TVDB otherwise. It returns "" when no ID
// matches or the lookup is nil.
func (l *ExternalIDLookup) Resolve(itemType, tvdbID, tmdbID, imdbID string) string {
	if l == nil {
		return ""
	}
	for _, provider := range contentid.AnchorPrecedence(itemType) {
		var id string
		switch provider {
		case contentid.ProviderTVDB:
			id = lookupExternalID(l.ByTVDB, tvdbID)
		case contentid.ProviderTMDB:
			id = lookupExternalID(l.ByTMDB, tmdbID)
		case contentid.ProviderIMDB:
			id = lookupExternalID(l.ByIMDb, imdbID)
		}
		if id != "" {
			return id
		}
	}
	return ""
}

func lookupExternalID(byID map[string]string, id string) string {
	if id == "" {
		return ""
	}
	return byID[id]
}

// externalIDLookupChunk caps how many IDs of each provider one
// GetByExternalIDs statement carries.
const externalIDLookupChunk = 1000

// GetByExternalIDs fetches media items matching any of the given external IDs
// of the specified type. Repeated IDs are looked up once, and each statement
// carries at most externalIDLookupChunk IDs per provider, so a long list costs
// a bounded number of bounded statements. Replaces N×3 GetByExternalID calls
// in MDBList collection sync (audit 2026-05-01 §3.7).
func (r *ItemRepository) GetByExternalIDs(ctx context.Context, batch ExternalIDBatch, itemType string) (*ExternalIDLookup, error) {
	out := &ExternalIDLookup{
		ByTMDB: map[string]string{},
		ByIMDb: map[string]string{},
		ByTVDB: map[string]string{},
	}
	tmdbIDs, imdbIDs, tvdbIDs := uniqueExternalIDs(batch.TMDBIDs), uniqueExternalIDs(batch.IMDbIDs), uniqueExternalIDs(batch.TVDBIDs)
	for start := 0; start < max(len(tmdbIDs), len(imdbIDs), len(tvdbIDs)); start += externalIDLookupChunk {
		chunk := ExternalIDBatch{
			TMDBIDs: externalIDChunk(tmdbIDs, start),
			IMDbIDs: externalIDChunk(imdbIDs, start),
			TVDBIDs: externalIDChunk(tvdbIDs, start),
		}
		if err := r.getByExternalIDsChunk(ctx, chunk, itemType, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// getByExternalIDsChunk adds to out the best title for each ID in batch.
// Rows arrive best first, so a shared ID keeps the title GetByExternalID
// would pick. A row can carry another chunk's ID in a column it did not match
// on; only IDs this chunk asked for are kept, so that ID is decided by its own
// chunk's ordering.
//
// The statement is planned for its own IDs on every run. A cached statement
// switches to a generic plan after five runs on a connection, and for up to
// three thousand IDs that plan scans every title of the type and tests each
// against all three arrays: seconds on a large catalog where the ID indexes
// answer in milliseconds.
func (r *ItemRepository) getByExternalIDsChunk(ctx context.Context, batch ExternalIDBatch, itemType string, out *ExternalIDLookup) error {
	sql, args := r.buildGetByExternalIDsSQL(batch, itemType)
	rows, err := r.pool.Query(ctx, sql, append([]any{pgx.QueryExecModeCacheDescribe}, args...)...)
	if err != nil {
		return fmt.Errorf("fetching media items by external IDs: %w", err)
	}
	defer rows.Close()

	tmdbAsked, imdbAsked, tvdbAsked := externalIDSet(batch.TMDBIDs), externalIDSet(batch.IMDbIDs), externalIDSet(batch.TVDBIDs)
	keep := func(by map[string]string, asked map[string]struct{}, id, contentID string) {
		if _, ok := asked[id]; !ok {
			return
		}
		if _, taken := by[id]; !taken {
			by[id] = contentID
		}
	}
	for rows.Next() {
		var contentID, tmdb, imdb, tvdb string
		if err := rows.Scan(&contentID, &tmdb, &imdb, &tvdb); err != nil {
			return fmt.Errorf("scanning external-ID row: %w", err)
		}
		keep(out.ByTMDB, tmdbAsked, tmdb, contentID)
		keep(out.ByIMDb, imdbAsked, imdb, contentID)
		keep(out.ByTVDB, tvdbAsked, tvdb, contentID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating external-ID rows: %w", err)
	}
	return nil
}

// uniqueExternalIDs drops empty and repeated IDs, keeping first-seen order.
func uniqueExternalIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; id == "" || dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// externalIDChunk returns the externalIDLookupChunk IDs starting at start, or
// nil past the end.
func externalIDChunk(ids []string, start int) []string {
	if start >= len(ids) {
		return nil
	}
	return ids[start:min(start+externalIDLookupChunk, len(ids))]
}

func externalIDSet(ids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// buildGetByExternalIDsSQL pins the exact SQL shape used by GetByExternalIDs:
// a single statement that ORs across all three external-ID arrays plus a
// type filter. The COALESCE wraps make scanning into string safe even when
// the column is NULL (imdb_id/tmdb_id/tvdb_id are nullable text on
// media_items per migration 001).
func (r *ItemRepository) buildGetByExternalIDsSQL(batch ExternalIDBatch, itemType string) (string, []any) {
	// Titles match on their own ID columns and on their provider ID rows; a
	// title can be known to a provider only through the latter. Rows arrive
	// best first: direct columns before provider rows, then the order
	// GetByExternalID prefers.
	sql := `SELECT content_id, tmdb, imdb, tvdb FROM (
                SELECT mi.content_id, COALESCE(mi.tmdb_id, '') AS tmdb, COALESCE(mi.imdb_id, '') AS imdb,
                       COALESCE(mi.tvdb_id, '') AS tvdb, 0 AS source_rank, mi.status, mi.updated_at
                FROM media_items mi
                WHERE (mi.tmdb_id = ANY($1) OR mi.imdb_id = ANY($2) OR mi.tvdb_id = ANY($3))
                  AND mi.type = $4
                UNION ALL
                SELECT mi.content_id,
                       CASE WHEN mip.provider = 'tmdb' THEN mip.provider_id ELSE '' END,
                       CASE WHEN mip.provider = 'imdb' THEN mip.provider_id ELSE '' END,
                       CASE WHEN mip.provider = 'tvdb' THEN mip.provider_id ELSE '' END,
                       1, mi.status, mi.updated_at
                FROM media_item_provider_ids mip
                JOIN media_items mi ON mi.content_id = mip.content_id AND mi.type = $4
                WHERE mip.item_type = $4
                  AND ((mip.provider = 'tmdb' AND mip.provider_id = ANY($1))
                    OR (mip.provider = 'imdb' AND mip.provider_id = ANY($2))
                    OR (mip.provider = 'tvdb' AND mip.provider_id = ANY($3)))
            ) matches
            ORDER BY
                source_rank,
                CASE lower(trim(status))
                    WHEN 'matched' THEN 0
                    WHEN 'pending' THEN 1
                    WHEN 'unmatched' THEN 2
                    ELSE 3
                END,
                updated_at DESC,
                content_id ASC`
	return sql, []any{batch.TMDBIDs, batch.IMDbIDs, batch.TVDBIDs, itemType}
}

// TitleWithoutTMDBID is a catalog title known by IMDb or TVDB ID but not by
// TMDB ID.
type TitleWithoutTMDBID struct {
	ContentID string
	IMDbID    string
	TVDBID    string
}

// TitlesWithoutTMDBID returns up to limit titles of itemType that have no bare
// numeric TMDB ID in their own columns or provider ID rows but do have an IMDb
// or TVDB ID. Only these titles can match a TMDB entry through another
// provider's ID. A TMDB ID stored in TMDB's "id-slug" URL form (see
// sameTMDBID) never equals an entry's ID, so such a title is listed too.
// Titles arrive in GetByExternalID's preference order, so when two of them
// resolve to one TMDB ID the caller can keep the first.
func (r *ItemRepository) TitlesWithoutTMDBID(ctx context.Context, itemType string, limit int) ([]TitleWithoutTMDBID, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT mi.content_id,
		       COALESCE(NULLIF(mi.imdb_id, ''), imdb.provider_id, ''),
		       COALESCE(NULLIF(mi.tvdb_id, ''), tvdb.provider_id, '')
		FROM media_items mi
		LEFT JOIN media_item_provider_ids imdb ON imdb.content_id = mi.content_id AND imdb.provider = 'imdb'
		LEFT JOIN media_item_provider_ids tvdb ON tvdb.content_id = mi.content_id AND tvdb.provider = 'tvdb'
		WHERE mi.type = $1
		  AND COALESCE(mi.tmdb_id, '') !~ '^[0-9]+$'
		  AND NOT EXISTS (
		      SELECT 1 FROM media_item_provider_ids tmdb
		      WHERE tmdb.content_id = mi.content_id AND tmdb.provider = 'tmdb'
		        AND tmdb.provider_id ~ '^[0-9]+$'
		  )
		  AND (COALESCE(NULLIF(mi.imdb_id, ''), imdb.provider_id, '') <> ''
		       OR COALESCE(NULLIF(mi.tvdb_id, ''), tvdb.provider_id, '') <> '')
		ORDER BY
		    CASE lower(trim(mi.status))
		        WHEN 'matched' THEN 0
		        WHEN 'pending' THEN 1
		        WHEN 'unmatched' THEN 2
		        ELSE 3
		    END,
		    mi.updated_at DESC,
		    mi.content_id ASC
		LIMIT $2`, itemType, limit)
	if err != nil {
		return nil, fmt.Errorf("listing titles without a TMDB ID: %w", err)
	}
	defer rows.Close()
	var out []TitleWithoutTMDBID
	for rows.Next() {
		var title TitleWithoutTMDBID
		if err := rows.Scan(&title.ContentID, &title.IMDbID, &title.TVDBID); err != nil {
			return nil, fmt.Errorf("scanning title without a TMDB ID: %w", err)
		}
		out = append(out, title)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating titles without a TMDB ID: %w", err)
	}
	return out, nil
}

// Delete removes a media item by its content ID and returns S3 image
// directory paths that should be cleaned up by the caller.
func (r *ItemRepository) Delete(ctx context.Context, contentID string) ([]string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin delete tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Collect image paths before deletion.
	imgRows, err := tx.Query(ctx, `
		SELECT poster_path, backdrop_path, logo_path FROM media_items WHERE content_id = $1
		UNION ALL
		SELECT banner_path, thumb_path, clearart_path FROM media_items WHERE content_id = $1
		UNION ALL
		SELECT disc_path, '', '' FROM media_items WHERE content_id = $1
		UNION ALL
		SELECT path, '', '' FROM media_item_backdrops WHERE content_id = $1
		UNION ALL
		SELECT poster_path, '', '' FROM seasons WHERE series_id = $1
		UNION ALL
		SELECT still_path, '', '' FROM episodes WHERE series_id = $1
	`, contentID)
	if err != nil {
		return nil, fmt.Errorf("collecting image paths before delete: %w", err)
	}
	var imageDirs []string
	for imgRows.Next() {
		var p1, p2, p3 string
		if err := imgRows.Scan(&p1, &p2, &p3); err != nil {
			imgRows.Close()
			return nil, fmt.Errorf("scanning image path: %w", err)
		}
		for _, p := range []string{p1, p2, p3} {
			if p != "" && !strings.Contains(p, "://") {
				if dir := imageDeletePrefix(p); dir != "" {
					imageDirs = append(imageDirs, dir)
				}
			}
		}
	}
	imgRows.Close()
	if err := imgRows.Err(); err != nil {
		return nil, fmt.Errorf("collecting image paths before delete: %w", err)
	}

	tag, err := tx.Exec(ctx, "DELETE FROM media_items WHERE content_id = $1", contentID)
	if err != nil {
		return nil, fmt.Errorf("deleting media item: %w", err)
	}

	if tag.RowsAffected() == 0 {
		return nil, ErrItemNotFound
	}

	if err := r.searchIndexEvents.EnqueueDelete(ctx, tx, contentID); err != nil {
		return nil, fmt.Errorf("enqueueing catalog search delete: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit delete tx: %w", err)
	}

	return imageDirs, nil
}

// Search performs a full-text search on media items using the GIN tsvector
// index. It returns the matching items, total count of results, and any error.
//
// The data and total count are computed in a single round-trip via a
// COUNT(*) OVER () window function in the final SELECT off the scored CTE
// (audit 2026-05-01 §3.11). This replaces a prior two-query path that
// re-evaluated the tsvector predicates for the count.
func (r *ItemRepository) Search(ctx context.Context, query string, itemTypes []string, limit, offset int, filter AccessFilter) ([]*models.MediaItem, int, error) {
	items, total, _, _, err := r.SearchPage(ctx, query, itemTypes, limit, offset, filter, true)
	return items, total, err
}

func (r *ItemRepository) SearchPage(
	ctx context.Context,
	query string,
	itemTypes []string,
	limit, offset int,
	filter AccessFilter,
	includeTotal bool,
) ([]*models.MediaItem, int, bool, bool, error) {
	if filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0 {
		return []*models.MediaItem{}, 0, false, includeTotal, nil
	}
	ctx, cancel := context.WithTimeout(ctx, postgresSearchTimeout)
	defer cancel()

	parsed := parseSearchQuery(query)

	// FTS block (the common path). queryLimit fetches one extra row in cursor
	// mode so execSearchBlock can derive hasMore without a separate count. When
	// the fuzzy fallback below could fire (first page of a fuzzy-eligible
	// query) the probe is additionally floored at fuzzyFallbackThreshold rows:
	// a tiny caller limit (e.g. an autocomplete asking for 2) with a few
	// incidental exact hits would otherwise report hasMore and hide the FTS
	// block's true size, so the sparse test below could never fire. Fetching up
	// to the threshold reveals a genuinely sparse block regardless of limit;
	// the returned page is still trimmed to limit. Where the fallback cannot
	// fire, fetching past limit+1 would be pure waste, so the floor is skipped.
	queryLimit := limit
	if !includeTotal {
		queryLimit = limit + 1
		if offset == 0 && eligibleForFuzzy(parsed) && queryLimit < fuzzyFallbackThreshold {
			queryLimit = fuzzyFallbackThreshold
		}
	}
	sql, countSQL, args := r.buildSearchSQLFromParsed(parsed, itemTypes, queryLimit, offset, filter, includeTotal)
	if sql == "" {
		return []*models.MediaItem{}, 0, false, includeTotal, nil
	}
	ftsItems, ftsTotal, ftsHasMore, ftsUntrimmed, err := r.execSearchBlock(ctx, r.pool, sql, countSQL, args, limit, offset, includeTotal)
	if err != nil {
		return nil, 0, false, includeTotal, err
	}

	// Fuzzy fallback trigger. The trigram (typo-tolerant) arm is deliberately NOT
	// part of the FTS query: OR-ing the pg_trgm % operator into that WHERE forces
	// a lossy bitmap heap recheck that rebuilds the three title tsvectors for
	// every one of the thousands of near-miss rows the % operator surfaces,
	// making *every* search take seconds. Instead we reach for the trigram index
	// only when the FTS result set is fully known and sparse (a likely
	// misspelling or word-boundary miss).
	//
	// Exact mode judges sparsity by the window count (page-independent), so every
	// page of a sparse query agrees and the combined result paginates fully.
	//
	// Cursor mode has no window count, so it uses the pre-trim size of a probe
	// floored at fuzzyFallbackThreshold rows: fewer than the threshold came
	// back ⇒ the whole FTS block is smaller than the threshold ⇒ sparse,
	// independent of the caller's page size. It only trusts this on the first
	// page (offset 0), where searchWithFuzzyFallback serves fuzzy as a terminal
	// augmentation (no phantom next page a bare offset cursor couldn't locate),
	// and only when the whole FTS block fits inside the caller's page: a
	// terminal page must never hide exact matches the plain cursor path would
	// have surfaced via hasMore. Past offset 0 an empty FTS page can't be told
	// from a rich one, so sparse stays false.
	var sparse bool
	if includeTotal {
		sparse = ftsTotal < fuzzyFallbackThreshold
	} else if offset == 0 {
		sparse = len(ftsUntrimmed) < fuzzyFallbackThreshold && len(ftsUntrimmed) <= limit
	}
	if !sparse || !eligibleForFuzzy(parsed) {
		return ftsItems, ftsTotal, ftsHasMore, includeTotal, nil
	}

	// Hand the fallback the FTS block when the rows just fetched provably form
	// the complete block, sparing it an identical second FTS query. Cursor mode
	// always qualifies here (the floored probe returned fewer rows than it
	// asked for); exact mode qualifies on the first page when the window count
	// fit within the page.
	ftsBlock, haveFTSBlock := []*models.MediaItem(nil), false
	if !includeTotal {
		ftsBlock, haveFTSBlock = ftsUntrimmed, true
	} else if offset == 0 && ftsTotal <= len(ftsItems) {
		ftsBlock, haveFTSBlock = ftsItems, true
	}
	return r.searchWithFuzzyFallback(ctx, parsed, itemTypes, limit, offset, filter, includeTotal, ftsBlock, haveFTSBlock)
}

// searchWithFuzzyFallback serves the combined [FTS block][fuzzy block] result
// for a sparse, fuzzy-eligible query. Because fuzzy only fires when the FTS
// block is sparse (< fuzzyFallbackThreshold rows) and the fuzzy contribution is
// capped at fuzzyMaxResults, the ENTIRE combined result is small
// (< fuzzyFallbackThreshold + fuzzyMaxResults rows). We materialize it once and
// slice the requested page in memory. That keeps two-block pagination correct on
// every page — stable total, no cross-page duplicates, no offset arithmetic
// straddling the block boundary — for both exact and cursor callers. The
// FTS-only path in SearchPage is untouched and still streams strictly per page.
//
// When haveFTSBlock is true, ftsBlock is the complete sparse FTS block the
// caller already fetched and no second FTS query is issued; otherwise (exact
// mode past the first page, or a first page smaller than the block) the block
// is re-fetched here at offset 0 — its ids drive fuzzy dedup below.
func (r *ItemRepository) searchWithFuzzyFallback(
	ctx context.Context,
	parsed parsedSearchQuery,
	itemTypes []string,
	limit, offset int,
	filter AccessFilter,
	includeTotal bool,
	ftsBlock []*models.MediaItem,
	haveFTSBlock bool,
) ([]*models.MediaItem, int, bool, bool, error) {
	if !haveFTSBlock {
		ftsSQL, ftsCountSQL, ftsArgs := r.buildSearchSQLFromParsed(parsed, itemTypes, fuzzyFallbackThreshold, 0, filter, true)
		var err error
		ftsBlock, _, _, _, err = r.execSearchBlock(ctx, r.pool, ftsSQL, ftsCountSQL, ftsArgs, fuzzyFallbackThreshold, 0, true)
		if err != nil {
			return nil, 0, false, includeTotal, err
		}
	}

	// Fuzzy block, excluding every FTS-block id so no title appears in both
	// blocks and the combined total is stable per page. Cursor mode serves the
	// combined result as a single terminal page, so it never needs more fuzzy
	// rows than the page has room for; exact mode materializes up to the cap.
	// Either way one extra row is fetched so truncation is detectable without
	// paying a COUNT(*) OVER () window count over the whole trigram match set.
	// When the FTS block found real hits the fuzzy arm demands near-certain
	// corrections (fuzzyAugmentSimilarityFloor) instead of base-threshold noise.
	fuzzyLimit := fuzzyMaxResults
	if !includeTotal && limit-len(ftsBlock) < fuzzyLimit {
		fuzzyLimit = limit - len(ftsBlock)
	}
	// An exact normalized title is already the strongest possible correction.
	// The sparse FTS block is complete here, and it already includes related
	// prefix/title matches, so a second trigram scan can only add latency and
	// noisy near-matches. Misspellings and alias-only hits still take the fuzzy
	// path because their hydrated title does not equal the query.
	if searchBlockHasExactTitle(r.ShowBooksTo(ctx, ftsBlock, filter), parsed.ExactTitleHint) {
		fuzzyLimit = 0
	}
	minSimilarity := 0.0
	if len(ftsBlock) > 0 {
		minSimilarity = fuzzyAugmentSimilarityFloor
	}
	var fuzzyBlock []*models.MediaItem
	fuzzyTruncated := false
	if fuzzyLimit > 0 {
		fuzzySQL, _, fuzzyArgs := r.buildFuzzySearchFromParsed(parsed, itemTypes, fuzzyCandidatePool+1, 0, filter, false, contentIDsFromMediaItems(ftsBlock), minSimilarity)
		if fuzzySQL != "" {
			var err error
			fuzzyBlock, fuzzyTruncated, err = r.execFuzzyBlock(ctx, searchTextFromParsed(parsed), filter, fuzzySQL, fuzzyArgs, fuzzyLimit, len(ftsBlock) > 0)
			if err != nil {
				return nil, 0, false, includeTotal, err
			}
			if fuzzyTruncated {
				slog.DebugContext(ctx, "fuzzy search fallback truncated to cap",
					"query", parsed.Text, "cap", fuzzyLimit)
			}
		}
	}

	combined := make([]*models.MediaItem, 0, len(ftsBlock)+len(fuzzyBlock))
	combined = append(combined, ftsBlock...)
	combined = append(combined, fuzzyBlock...)
	total := len(combined)

	// Slice the requested page out of the materialized list, clamped so a
	// caller passing a negative offset or an overflowing limit (the exported
	// SearchPage is reachable outside the HTTP parser, which otherwise
	// guarantees offset>=0 and limit>0) gets a sane page instead of a
	// reversed-slice panic.
	lo := min(max(offset, 0), total)
	hi := lo + max(limit, 0)
	if hi < lo || hi > total { // hi < lo: lo+limit overflowed; serve the rest
		hi = total
	}
	page := combined[lo:hi]

	if !includeTotal {
		// Cursor mode reaches here only at offset 0 with the whole FTS block
		// inside the page (see SearchPage gate), so no exact match is hidden;
		// only fuzzy augmentation past the page is cut. Serve as a terminal
		// page: report only what we return and no next page, since a bare
		// offset cursor can't locate the FTS/fuzzy boundary on a follow-up
		// request.
		return page, len(page), false, false, nil
	}
	// When the fuzzy arm hit its cap the true match count is larger than the
	// materialized list, so surface the total as inexact rather than presenting
	// the cap as an exact count.
	return page, total, hi < total, !fuzzyTruncated, nil
}

// searchBlockHasExactTitle mirrors exact_title_match for a block's titles,
// including yearSuffixedTitleSQL for non-episode items. The titles must be those that the
// viewer reads (ShowBooksTo): whether one is exact decides if typo matches follow.
func searchBlockHasExactTitle(items []*models.MediaItem, normalizedTitle string) bool {
	if normalizedTitle == "" {
		return false
	}
	for _, item := range items {
		if item == nil {
			continue
		}
		title := normalizeTitleForComparison(item.Title)
		if title == normalizedTitle ||
			(item.Type != recentTVTypeEpisode && item.Year > 0 && title == normalizedTitle+" "+strconv.Itoa(item.Year)) {
			return true
		}
	}
	return false
}

// execFuzzyBlock runs the fuzzy data query inside a transaction that pins
// pg_trgm.strict_word_similarity_threshold, so the <<% operator's selectivity
// cannot drift with cluster configuration (its 0.5 server default would reject
// ordinary typos outright). The query was built with LIMIT fuzzyCandidatePool+1;
// the extra row only signals truncation. The admitted candidates are trimmed to
// fuzzyLimit. exactHits reports whether the FTS block found any results.
func (r *ItemRepository) execFuzzyBlock(ctx context.Context, searchText string, filter AccessFilter, dataSQL string, args []any, fuzzyLimit int, exactHits bool) ([]*models.MediaItem, bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("beginning fuzzy search tx: %w", err)
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), postgresSearchRollbackTimeout)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL pg_trgm.strict_word_similarity_threshold = %g", trgmWordSimilarityThreshold)); err != nil {
		return nil, false, fmt.Errorf("pinning trigram word-similarity threshold: %w", err)
	}
	block, _, truncated, _, err := r.execSearchBlock(ctx, tx, dataSQL, "", args, fuzzyCandidatePool, 0, false)
	if err != nil {
		return nil, false, err
	}
	aliases, err := loadFuzzyRerankAliases(ctx, tx, searchText, block, filter)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("committing fuzzy search tx: %w", err)
	}
	block = r.ShowBooksTo(ctx, block, filter) // The titles that rank them are those the viewer reads.
	block, err = rerankFuzzyItems(ctx, searchText, block, aliases, exactHits)
	if err != nil {
		return nil, false, err
	}
	if len(block) > fuzzyLimit {
		block, truncated = block[:fuzzyLimit], true
	}
	return block, truncated, nil
}

// loadFuzzyRerankAliases reads only aliases that passed the same indexed
// strict-word predicate as the fuzzy candidate query. ROW_NUMBER applies the
// cap per content ID; an item with pathological alias history cannot inflate
// the in-process relevance workload. Each item gets its most similar aliases,
// which usually score best, and the aliases covering the most query words,
// because admitFuzzyRanks drops an item whose loaded aliases miss a word.
// Coverage sums each word's best strict word similarity, which neither word
// order nor extra words lower. Similarity alone ranked "Harbor" and three
// other short aliases above "Tales from the Lantern Keeper's Distant Northern
// Harbor" for "lantrn harbor".
func loadFuzzyRerankAliases(ctx context.Context, q searchQuerier, searchText string, items []*models.MediaItem, filter AccessFilter) (map[string][]string, error) {
	contentIDs := contentIDsFromMediaItems(items)
	if len(contentIDs) == 0 {
		return nil, nil
	}
	args := []any{contentIDs, fuzzyCandidateText(searchText), fuzzyRerankAliasesPerOrder}
	argIdx := len(args) + 1
	books := newBookSearch(nil, filter, &args, &argIdx)
	ofItems := "mia.content_id = ANY($1)"
	if books.limited {
		ofItems = "mia.content_id IN (SELECT unnest($1::text[]) UNION ALL SELECT edition_content_id FROM book_editions WHERE work_content_id = ANY($1))"
	}
	names := books.names("be.work_content_id = ANY($1)", ofItems)
	rows, err := q.Query(ctx, `
		WITH matched AS (
			SELECT
				mia.content_id,
				mia.normalized_title,
				ROW_NUMBER() OVER (
					PARTITION BY mia.content_id
					ORDER BY
						0.65 * similarity($2, mia.normalized_title)
							+ 0.35 * strict_word_similarity($2, mia.normalized_title) DESC,
						mia.normalized_title ASC
				) AS similarity_rank,
				ROW_NUMBER() OVER (
					PARTITION BY mia.content_id
					ORDER BY coverage.score DESC, mia.normalized_title ASC
				) AS coverage_rank
			FROM (
				`+names+`
			) mia
			CROSS JOIN LATERAL (
				SELECT sum(strict_word_similarity(word, mia.normalized_title)) AS score
				FROM unnest(string_to_array($2, ' ')) AS word
			) coverage
			WHERE $2 <<% mia.normalized_title
		)
		SELECT content_id, normalized_title
		FROM matched
		WHERE similarity_rank <= $3 OR coverage_rank <= $3`, args...)
	if err != nil {
		return nil, fmt.Errorf("loading bounded fuzzy aliases: %w", err)
	}
	defer rows.Close()

	aliases := make(map[string][]string, len(contentIDs))
	for rows.Next() {
		var contentID, normalizedTitle string
		if err := rows.Scan(&contentID, &normalizedTitle); err != nil {
			return nil, fmt.Errorf("scanning fuzzy alias: %w", err)
		}
		aliases[contentID] = append(aliases[contentID], normalizedTitle)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating fuzzy aliases: %w", err)
	}
	return aliases, nil
}

type fuzzyTitleScore struct {
	exact         bool
	contiguous    bool
	matchedTokens int
	// missingWords counts required query words (see fuzzyRequiredWords) the
	// title does not match within their typo allowance.
	missingWords int
	editDistance int
	extraTokens  int
}

// unmatchedFuzzyTitleScore ranks below every scored title variant.
func unmatchedFuzzyTitleScore() fuzzyTitleScore {
	return fuzzyTitleScore{missingWords: math.MaxInt, editDistance: math.MaxInt, extraTokens: math.MaxInt}
}

type fuzzyRankedItem struct {
	item  *models.MediaItem
	score fuzzyTitleScore
	order int
}

// rerankFuzzyItems orders typo candidates best first and returns only the ones
// admitFuzzyRanks keeps. exactHits reports whether the exact FTS search
// already found results for the query.
func rerankFuzzyItems(ctx context.Context, searchText string, items []*models.MediaItem, aliases map[string][]string, exactHits bool) ([]*models.MediaItem, error) {
	ranks, required, err := rankFuzzyItems(ctx, searchText, items, aliases)
	if err != nil || required == 0 {
		return items, err
	}
	ranks = admitFuzzyRanks(ranks, required, exactHits)
	admitted := make([]*models.MediaItem, len(ranks))
	for i, rank := range ranks {
		admitted[i] = rank.item
	}
	return admitted, nil
}

// rankFuzzyItems is a deliberately tiny relevance layer over PostgreSQL's
// indexed candidate set, not another search index. Its edit limits mirror the
// auto-fuzziness policy used by Bleve (Apache-2.0) and Elasticsearch's
// fuzziness AUTO: 0 edits for <=2 characters, 1 for 3-5, and at most 2 for
// longer tokens. PostgreSQL still decides which rows are candidates; this ranks
// a phrase whose every token is a plausible typo correction above titles that
// share one strongly matching word. required counts the query's required
// words; it is 0 when the query has no words or too many to score, and ranks
// then keep PostgreSQL's order.
func rankFuzzyItems(ctx context.Context, searchText string, items []*models.MediaItem, aliases map[string][]string) (ranks []fuzzyRankedItem, required int, err error) {
	query := normalizeTitleForComparison(searchText)
	queryTokens, ok := boundedFuzzyTokens(query, fuzzyRerankMaxQueryTokens)
	scored := ok && len(queryTokens) > 0
	if scored {
		for _, word := range fuzzyRequiredWords(queryTokens) {
			if word {
				required++
			}
		}
	}

	ranks = make([]fuzzyRankedItem, 0, len(items))
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		score := fuzzyTitleScore{}
		if scored {
			var variants []string
			if item != nil {
				variants = append(variants, aliases[item.ContentID]...)
			}
			if item != nil && len(item.Title) <= fuzzyRerankMaxTitleBytes {
				variants = append(variants, item.Title)
			}
			score = unmatchedFuzzyTitleScore()
			for _, variant := range variants {
				candidate := scoreFuzzyTitleVariant(query, queryTokens, variant)
				if fuzzyTitleScoreBetter(candidate, score) {
					score = candidate
				}
			}
		}
		ranks = append(ranks, fuzzyRankedItem{item: item, score: score, order: i})
	}

	slices.SortStableFunc(ranks, func(a, b fuzzyRankedItem) int {
		if fuzzyTitleScoreBetter(a.score, b.score) {
			return -1
		}
		if fuzzyTitleScoreBetter(b.score, a.score) {
			return 1
		}
		return 0
	})
	return ranks, required, nil
}

// admitFuzzyRanks keeps the typo candidates a search engine would return:
// titles that match every required query word within its typo allowance, as
// Elasticsearch's AND operator and Meilisearch's "all" strategy require. Only
// when no candidate matches every word and the exact search found nothing does
// it relax to the candidates missing the fewest words, as Typesense's
// drop_tokens_threshold does. Ranking alone left every partial match in the
// results: "the god place" listed The Good Place and then each "The ... Place".
// ranks and required come from rankFuzzyItems.
func admitFuzzyRanks(ranks []fuzzyRankedItem, required int, exactHits bool) []fuzzyRankedItem {
	if len(ranks) == 0 {
		return ranks
	}
	fewest := ranks[0].score.missingWords
	if fewest > 0 && (exactHits || fewest >= required) {
		return ranks[:0]
	}
	end := 0
	for end < len(ranks) && ranks[end].score.missingWords == fewest {
		end++
	}
	return ranks[:end]
}

// fuzzyStopwords take no typo and need not appear in a typo match. "the" is
// one edit from "she" and "tho", and a title may drop a leading article
// ("Quiet Place" for "a quiet place"). They still count as matched words, so a
// title containing them ranks higher. The list is English and short on purpose:
// every entry is a word a title can omit without changing which work it names.
var fuzzyStopwords = func() map[string]bool {
	words := map[string]bool{}
	for _, word := range strings.Fields("a an the of in on at to for by with from") {
		words[word] = true
	}
	return words
}()

// fuzzyCandidateText is the text the trigram candidate search matches: the
// normalized query without stopwords. Stopwords need not appear in a typo
// match, and their trigrams occur in much of a catalog: in 191,307 titles,
// "the godfathr" admitted 51,530 candidates and "godfathr" 456, which kept the
// query near its deadline. When no other word has fuzzyMinTokenLen characters
// ("from up"), the remaining words form too few trigrams to be selective, so
// the whole query is matched as before.
func fuzzyCandidateText(searchText string) string {
	words := strings.Fields(normalizeTitleForComparison(searchText))
	content := make([]string, 0, len(words))
	selective := false
	for _, word := range words {
		if !fuzzyStopwords[word] {
			content = append(content, word)
			selective = selective || utf8.RuneCountInString(word) >= fuzzyMinTokenLen
		}
	}
	if !selective {
		return strings.Join(words, " ")
	}
	return strings.Join(content, " ")
}

func fuzzyTokenMaxEdits(token []rune) int {
	if fuzzyStopwords[string(token)] {
		return 0
	}
	return fuzzyAutoMaxEdits(len(token))
}

// fuzzyRequiredWords marks the query words a typo match must contain: every
// word except stopwords, or every word when the query has only stopwords.
func fuzzyRequiredWords(queryTokens [][]rune) []bool {
	required := make([]bool, len(queryTokens))
	content := false
	for i, token := range queryTokens {
		required[i] = !fuzzyStopwords[string(token)]
		content = content || required[i]
	}
	if !content {
		for i := range required {
			required[i] = true
		}
	}
	return required
}

func scoreFuzzyTitleVariant(query string, queryTokens [][]rune, rawTitle string) fuzzyTitleScore {
	title := normalizeTitleForComparison(rawTitle)
	titleTokens, ok := boundedFuzzyTokens(title, fuzzyRerankMaxTitleTokens)
	if !ok || len(titleTokens) == 0 {
		return unmatchedFuzzyTitleScore()
	}
	// Compare without spaces so "Live Stream From Hell" is an exact match for
	// "Livestream from Hell" and "spiderman" for "Spider-Man".
	compactTitle, compactQuery := compactFuzzyTokens(titleTokens), compactFuzzyTokens(queryTokens)
	score := fuzzyTitleScore{
		exact:       compactTitle == compactQuery,
		contiguous:  strings.Contains(compactTitle, compactQuery),
		extraTokens: absInt(len(titleTokens) - len(queryTokens)),
	}
	// A query word may also match two adjacent title words joined, and two
	// adjacent query words joined may match one title word.
	joinedTitleTokens := joinAdjacentFuzzyTokens(titleTokens)
	titleTerms := slices.Concat(titleTokens, joinedTitleTokens)
	matches := make([]fuzzyTokenMatch, len(queryTokens))
	for i, token := range queryTokens {
		matches[i] = bestFuzzyTokenMatch(token, titleTokens, joinedTitleTokens)
	}
	// The last word may still be being typed, so it also matches the start of
	// a title word, as in the exact search: "g" for "Gate". That costs one
	// edit, so "ravens gate" ranks "Raven's Gate" above "Raven's Gateway".
	// Both rank above "Raven's Old Gate", because a title containing the query
	// unbroken comes first, as it does in the exact search.
	last := len(queryTokens) - 1
	if (!matches[last].ok || matches[last].distance > 1) && beginsFuzzyToken(queryTokens[last], titleTokens) {
		matches[last] = fuzzyTokenMatch{distance: 1, ok: true}
	}
	matched := make([]bool, len(queryTokens))
	for i := 0; i < len(queryTokens); i++ {
		if i+1 < len(queryTokens) && (!matches[i].ok || !matches[i+1].ok) && fuzzyTokensJoinable(queryTokens[i], queryTokens[i+1]) {
			if pair := bestFuzzyPairMatch(queryTokens[i], queryTokens[i+1], titleTerms); pair.ok {
				matched[i], matched[i+1] = true, true
				score.matchedTokens += 2
				score.editDistance += pair.distance
				i++
				continue
			}
		}
		if matches[i].ok {
			matched[i] = true
			score.matchedTokens++
		}
		score.editDistance += matches[i].distance
	}
	if !score.exact && !spellsConsecutiveFuzzyTokens(titleTokens, compactQuery) {
		for i, required := range fuzzyRequiredWords(queryTokens) {
			if required && !matched[i] {
				score.missingWords++
			}
		}
	}
	return score
}

// spellsConsecutiveFuzzyTokens reports whether compactQuery spells a run of
// whole title words typed without spaces: "lordoftherings" for "The Lord of
// the Rings". Word matching joins at most two words, so such a query would
// otherwise miss every word of the title it names. The run must start and end
// on word boundaries, so "heat" does not match inside "Theater".
func spellsConsecutiveFuzzyTokens(titleTokens [][]rune, compactQuery string) bool {
	for start := range titleTokens {
		for end := start + 1; end <= len(titleTokens); end++ {
			run := compactFuzzyTokens(titleTokens[start:end])
			if run == compactQuery {
				return true
			}
			if len(run) >= len(compactQuery) {
				break
			}
		}
	}
	return false
}

type fuzzyTokenMatch struct {
	distance int  // ranking cost; maxEdits+1 when the word does not match
	ok       bool // the word matches within its typo allowance
}

// bestFuzzyTokenMatch matches a query word against single title words and
// adjacent title words joined. A joined match costs one extra edit, so a title
// spelling the word as one ranks first: for "the ofice", "The Office" before
// "The Clink of Ice".
func bestFuzzyTokenMatch(token []rune, words, joined [][]rune) fuzzyTokenMatch {
	maxEdits := fuzzyTokenMaxEdits(token)
	best := fuzzyTokenMatch{distance: maxEdits + 1}
	for penalty, terms := range [][][]rune{words, joined} {
		for _, term := range terms {
			distance := boundedLevenshteinRunes(token, term, maxEdits)
			if distance <= maxEdits && (!best.ok || distance+penalty < best.distance) {
				best = fuzzyTokenMatch{distance: distance + penalty, ok: true}
			}
		}
	}
	return best
}

// beginsFuzzyToken reports whether a title word starts with token.
func beginsFuzzyToken(token []rune, titleTokens [][]rune) bool {
	return slices.ContainsFunc(titleTokens, func(word []rune) bool {
		return len(word) >= len(token) && slices.Equal(word[:len(token)], token)
	})
}

// bestFuzzyPairMatch matches two adjacent query words against one term split
// into two parts, each part within its own word's typo allowance. Splitting
// keeps a short word from being dropped: "ed wood" does not match "Wood", nor
// "a spider" match "Spider". A word too short for a typo limits the pair to
// one, or the other word's typos would hide that the short word is missing:
// "ravens g" matched "Ravens' Big" as "ravensbi" and "g".
func bestFuzzyPairMatch(first, second []rune, terms [][]rune) fuzzyTokenMatch {
	firstEdits, secondEdits := fuzzyTokenMaxEdits(first), fuzzyTokenMaxEdits(second)
	maxEdits := firstEdits + secondEdits
	if firstEdits == 0 || secondEdits == 0 {
		maxEdits = min(maxEdits, 1)
	}
	best := maxEdits + 1
	for _, term := range terms {
		if absInt(len(term)-len(first)-len(second)) > maxEdits {
			continue
		}
		for split := max(0, len(first)-firstEdits); split <= min(len(term), len(first)+firstEdits); split++ {
			head := boundedLevenshteinRunes(first, term[:split], firstEdits)
			if head > firstEdits {
				continue
			}
			if tail := boundedLevenshteinRunes(second, term[split:], secondEdits); tail <= secondEdits {
				best = min(best, head+tail)
			}
		}
	}
	return fuzzyTokenMatch{distance: best, ok: best <= maxEdits}
}

func joinAdjacentFuzzyTokens(tokens [][]rune) [][]rune {
	if len(tokens) < 2 {
		return nil
	}
	joined := make([][]rune, 0, len(tokens)-1)
	for i := 0; i+1 < len(tokens); i++ {
		if fuzzyTokensJoinable(tokens[i], tokens[i+1]) {
			joined = append(joined, slices.Concat(tokens[i], tokens[i+1]))
		}
	}
	return joined
}

// compactFuzzyTokens joins tokens without spaces, except between two numbers.
func compactFuzzyTokens(tokens [][]rune) string {
	var b strings.Builder
	for i, token := range tokens {
		if i > 0 && !fuzzyTokensJoinable(tokens[i-1], token) {
			b.WriteByte(' ')
		}
		b.WriteString(string(token))
	}
	return b.String()
}

// fuzzyTokensJoinable reports whether two adjacent words may be read as one.
// Normalization turns number words into digits, so joining "1 2" into "12"
// would make "One Two" an exact match for "Twelve".
func fuzzyTokensJoinable(left, right []rune) bool {
	return !unicode.IsDigit(left[len(left)-1]) || !unicode.IsDigit(right[0])
}

func fuzzyTitleScoreBetter(a, b fuzzyTitleScore) bool {
	if a.exact != b.exact {
		return a.exact
	}
	if a.missingWords != b.missingWords {
		return a.missingWords < b.missingWords
	}
	if a.matchedTokens != b.matchedTokens {
		return a.matchedTokens > b.matchedTokens
	}
	if a.contiguous != b.contiguous {
		return a.contiguous
	}
	if a.editDistance != b.editDistance {
		return a.editDistance < b.editDistance
	}
	return a.extraTokens < b.extraTokens
}

func boundedFuzzyTokens(normalized string, maxTokens int) ([][]rune, bool) {
	fields := strings.Fields(normalized)
	if len(fields) > maxTokens {
		return nil, false
	}
	tokens := make([][]rune, 0, len(fields))
	for _, field := range fields {
		runes := []rune(field)
		if len(runes) > fuzzyRerankMaxTokenRunes {
			return nil, false
		}
		tokens = append(tokens, runes)
	}
	return tokens, true
}

func fuzzyAutoMaxEdits(tokenRunes int) int {
	switch {
	case tokenRunes <= 2:
		return 0
	case tokenRunes <= 5:
		return 1
	default:
		return 2
	}
}

// boundedLevenshteinRunes computes only the small edit bands used by typo
// search. Rows that cannot finish within maxEdits return maxEdits+1 early, so
// CPU and scratch memory are bounded by short title-token lengths.
func boundedLevenshteinRunes(a, b []rune, maxEdits int) int {
	if absInt(len(a)-len(b)) > maxEdits {
		return maxEdits + 1
	}
	if len(a) == 0 {
		if len(b) <= maxEdits {
			return len(b)
		}
		return maxEdits + 1
	}
	if len(b) == 0 {
		if len(a) <= maxEdits {
			return len(a)
		}
		return maxEdits + 1
	}
	if len(a) > len(b) {
		a, b = b, a
	}

	previous := make([]int, len(a)+1)
	current := make([]int, len(a)+1)
	for i := range previous {
		previous[i] = i
	}
	for row, right := range b {
		current[0] = row + 1
		rowMin := current[0]
		for col, left := range a {
			cost := 0
			if left != right {
				cost = 1
			}
			current[col+1] = minInt(
				previous[col+1]+1,
				current[col]+1,
				previous[col]+cost,
			)
			if current[col+1] < rowMin {
				rowMin = current[col+1]
			}
		}
		if rowMin > maxEdits {
			return maxEdits + 1
		}
		previous, current = current, previous
	}
	if previous[len(a)] > maxEdits {
		return maxEdits + 1
	}
	return previous[len(a)]
}

func minInt(values ...int) int {
	minimum := values[0]
	for _, value := range values[1:] {
		if value < minimum {
			minimum = value
		}
	}
	return minimum
}

func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

// searchQuerier is the subset of pgxpool.Pool / pgx.Tx that execSearchBlock
// needs, so a block can run either directly on the pool or inside a
// transaction (the fuzzy block pins a GUC with SET LOCAL).
type searchQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// execSearchBlock runs one search data query (FTS or fuzzy fallback) and its
// count-fallback sibling, returning that block's page. It is the shared engine
// behind SearchPage's two blocks so both derive hasMore/total identically.
//
// In cursor mode (includeTotal == false) the caller fetches limit+1 rows so
// hasMore is len(items) > limit; the extra row is trimmed here. In exact mode
// the data query carries COUNT(*) OVER () for the total, which emits no rows on
// an empty page (e.g. OFFSET past the last row); only then, and only past
// offset 0, is the count sibling re-run to recover the real total. Both queries
// must end with the trailing limit/offset args so the count sibling can drop
// them.
//
// The fourth return value is the untrimmed row set the data query actually
// returned (before the cursor-mode +1 row is trimmed; in exact mode it equals
// the page). SearchPage uses it in cursor mode to judge FTS-block sparsity
// independently of the caller's page size and to hand the fuzzy fallback the
// complete block without a second FTS query.
func (r *ItemRepository) execSearchBlock(ctx context.Context, q searchQuerier, dataSQL, countSQL string, args []any, limit, offset int, includeTotal bool) ([]*models.MediaItem, int, bool, []*models.MediaItem, error) {
	rows, err := q.Query(ctx, dataSQL, searchPlanArgs(args)...)
	if err != nil {
		return nil, 0, false, nil, fmt.Errorf("searching media items: %w", err)
	}
	defer rows.Close()

	if !includeTotal {
		items, err := scanItems(rows)
		if err != nil {
			return nil, 0, false, nil, err
		}
		untrimmed := items
		hasMore := len(items) > limit
		if hasMore {
			items = items[:limit]
		}
		total := offset + len(items)
		if hasMore {
			total++
		}
		return items, total, hasMore, untrimmed, nil
	}

	items, total, err := scanItemsWithTotal(rows)
	if err != nil {
		return nil, 0, false, nil, err
	}
	hasMore := total > offset+len(items)
	if len(items) == 0 && offset > 0 {
		// Drop the trailing limit/offset args from the data query.
		countArgs := args[:len(args)-2]
		if err := q.QueryRow(ctx, countSQL, searchPlanArgs(countArgs)...).Scan(&total); err != nil {
			return nil, 0, false, nil, fmt.Errorf("count fallback for empty search page: %w", err)
		}
		hasMore = total > offset+len(items)
	}
	return items, total, hasMore, items, nil
}

// buildSearchSQL assembles the unified search query, returning the SQL string
// and bound args (or empty string when the input parses to no searchable text).
//
// The query uses two CTEs: `scored` aggregates per-content_id ranking signals
// (title_rank, overview_rank, phrase_rank, plus exact/contiguous/year match
// flags), and `stats` derives a single has_title_match boolean over the
// scored set. The final SELECT CROSS JOINs stats and applies a WHERE that
// keeps every row whose title FTS rank is positive, plus overview-only rows
// when no title match exists in the candidate set AND the overview rank
// clears overviewMatchFloor. This suppresses single-word body-only matches
// for queries like "obsession" without harming queries where the term truly
// only appears in descriptions (those still surface as the fallback bucket).
// COUNT(*) OVER () in the final SELECT means the returned total reflects
// the post-filter row count automatically.
//
// Argument order is intentionally fixed:
//
//	$1               searchText (always)
//	$2               titlePrefixTsQuery (always)
//	itemType placeholders, allowed/disabled libraries, MaxContentRating
//	parsed.ExactTitleHint
//	parsed.NormalizedText (leading-short title lookups only)
//	parsed.Year (or NULL)
//	parsed.Phrase
//	limit, offset
//
// searchTextFromParsed derives the effective search text shared by the FTS and
// fuzzy builders: the parsed Text, or (when the query was only quotes/whitespace
// that parsed to empty Text) a whitespace-collapsed, quote-stripped fallback off
// the raw query. Centralized so the two builders can never search different text.
func searchTextFromParsed(parsed parsedSearchQuery) string {
	if parsed.Text != "" {
		return parsed.Text
	}
	return collapseSearchWhitespace(strings.ReplaceAll(strings.TrimSpace(parsed.Raw), "\"", " "))
}

func (r *ItemRepository) buildSearchSQL(query string, itemTypes []string, limit, offset int, filter AccessFilter) (dataSQL, countSQL string, args []any) {
	return r.buildSearchSQLWithTotal(query, itemTypes, limit, offset, filter, true)
}

func (r *ItemRepository) buildSearchSQLWithTotal(query string, itemTypes []string, limit, offset int, filter AccessFilter, includeTotal bool) (dataSQL, countSQL string, args []any) {
	return r.buildSearchSQLFromParsed(parseSearchQuery(query), itemTypes, limit, offset, filter, includeTotal)
}

// buildSearchSQLFromParsed is the FTS query builder proper; the string-taking
// wrappers above parse first. SearchPage parses once and calls this directly so
// the same parsedSearchQuery feeds the FTS builder, the fuzzy builder, and the
// eligibility gate without re-parsing. The mixed builder unions media_items and
// episode candidates into one ranked page.
func (r *ItemRepository) buildSearchSQLFromParsed(parsed parsedSearchQuery, itemTypes []string, limit, offset int, filter AccessFilter, includeTotal bool) (dataSQL, countSQL string, args []any) {
	return r.buildMixedSearchSQLFromParsed(parsed, itemTypes, limit, offset, filter, includeTotal)
}

// appendSearchScopeFilters appends the scope predicates shared by the FTS search
// (buildSearchSQLWithTotal) and the trigram fuzzy fallback (buildFuzzySearchSQL):
// item type, allowed/disabled libraries, the access filter, and the
// manga-chapter exclusion. It mutates conditions/args/argIdx in place and
// returns the FROM clause (always "media_items mi"; library scoping is enforced
// with independent EXISTS/NOT EXISTS subqueries rather than a JOIN). Both callers
// append these in the same order so a single helper keeps the two queries'
// filtering provably identical.
func appendSearchScopeFilters(itemTypes []string, filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) (fromClause string) {
	fromClause = "media_items mi"

	var typed []string // the types the condition below keeps to
	if len(itemTypes) > 0 {
		placeholders := make([]string, 0, len(itemTypes))
		for _, itemType := range itemTypes {
			if strings.TrimSpace(itemType) == "" {
				continue
			}
			typed = append(typed, strings.ToLower(strings.TrimSpace(itemType)))
			placeholders = append(placeholders, fmt.Sprintf("$%d", *argIdx))
			*args = append(*args, typed[len(typed)-1])
			*argIdx++
		}
		if len(placeholders) > 0 {
			*conditions = append(*conditions, fmt.Sprintf("mi.type IN (%s)", strings.Join(placeholders, ", ")))
		}
	}

	ApplyItemAccess("mi", ItemRead{Listed: true, ByKey: true, OnePerBook: true, Types: typed}, filter, conditions, args, argIdx)

	// Manga chapters (type='ebook' rows linked into a manga series) are internal
	// sub-units and must never surface as standalone search results.
	*conditions = append(*conditions, MangaChapterExclusionWhere("mi"))
	return fromClause
}

// buildFuzzySearchSQL assembles the trigram fuzzy-fallback query invoked by
// SearchPage only when the FTS query is sparse. Unlike buildSearchSQLWithTotal,
// the sole match predicate is the pg_trgm strict-word-similarity operator
// (<<%) against the indexed title_normalized generated column (migration 105's
// gin_trgm_ops index serves it), and the ranking signal blends
// strict_word_similarity()/similarity() on that same column. Crucially it
// never references the title tsvectors, so the low-similarity rows the
// operator can surface never pay a per-row tsvector rebuild — that rebuild
// over the fuzzy candidate set was the entire cause of the multi-second search
// regression. The operator's base selectivity is pinned by the caller
// (execFuzzyBlock sets pg_trgm.strict_word_similarity_threshold via SET LOCAL)
// so it cannot drift with cluster configuration.
//
// Scope note: only title_normalized — a generated column over `title` — is
// fuzzy-matched, because it is the only column with a gin_trgm_ops index
// (migration 105). Typos of original_title or sort_title, which the FTS arm
// covers exactly, are deliberately out of the fuzzy arm's scope; extending it
// would need matching normalized columns + trigram indexes (follow-up).
//
// includeTotal toggles the COUNT(*) OVER () window total the same way
// buildSearchSQLWithTotal does, so the fuzzy block honors the caller's cursor
// vs. exact-count mode. excludeContentIDs drops rows already returned by the FTS
// block so a title matching both is not shown twice. minSimilarity > 0 adds an
// explicit similarity floor above the base threshold — used when the FTS block
// had real hits so augmentation only admits near-certain corrections. Argument
// order: $1 searchText, $2 its fuzzyCandidateText, then the similarity floor
// (if any), then the shared scope placeholders, then the exclusion array, then
// limit/offset.
func (r *ItemRepository) buildFuzzySearchSQL(query string, itemTypes []string, limit, offset int, filter AccessFilter, includeTotal bool, excludeContentIDs []string, minSimilarity float64) (dataSQL, countSQL string, args []any) {
	return r.buildFuzzySearchFromParsed(parseSearchQuery(query), itemTypes, limit, offset, filter, includeTotal, excludeContentIDs, minSimilarity)
}

// buildFuzzySearchFromParsed is the fuzzy query builder proper; the string-taking
// wrapper above parses first. SearchPage parses once and calls this directly.
func (r *ItemRepository) buildFuzzySearchFromParsed(parsed parsedSearchQuery, itemTypes []string, limit, offset int, filter AccessFilter, includeTotal bool, excludeContentIDs []string, minSimilarity float64) (dataSQL, countSQL string, args []any) {
	return r.buildFuzzySearchCursorSQL(parsed, itemTypes, limit, offset, filter, includeTotal, excludeContentIDs, minSimilarity, nil)
}
func (r *ItemRepository) buildFuzzySearchCursorSQL(parsed parsedSearchQuery, itemTypes []string, limit, offset int, filter AccessFilter, includeTotal bool, excludeContentIDs []string, minSimilarity float64, cursor *searchCursorSQL) (dataSQL, countSQL string, args []any) {
	searchText := searchTextFromParsed(parsed)
	if searchText == "" {
		return "", "", nil
	}

	// Candidates and their trigram rank come from the query's content words
	// ($2); the whole-title floor and tie-break compare the full query ($1).
	args = []any{searchText, fuzzyCandidateText(searchText)}
	argIdx := 3
	// Strict word similarity (<<%) rather than full-string similarity (%): a
	// typo of one word must still reach long titles ("avegners" → "Avengers:
	// Endgame"), where full-string similarity is diluted by every extra trigram
	// the rest of the title contributes. <<% scores the query against the best
	// word-boundary extent of the title instead, and at equal thresholds it is
	// a strict superset of % (the whole string is itself a valid extent). The
	// same gin_trgm_ops index serves both operators.
	// Title and alias candidates are independent indexed arms. They are unioned
	// by content_id before media_items is hydrated. Do not correlate alias
	// scoring back to each media row: PostgreSQL can turn that shape into a full
	// alias-index filter for every candidate (observed cost >112k and a real
	// 3-second timeout for "Gane of Throns"). This shape scans each trigram GIN
	// index once and scores only the rows it returned.
	var conditions []string
	if minSimilarity > 0 {
		// The floor is whole-title similarity, NOT word similarity: augmenting
		// a query that already has hits must only admit near-identical titles,
		// and word similarity rates embedded prefix words far too high (see
		// fuzzyAugmentSimilarityFloor).
		conditions = append(conditions, fmt.Sprintf("cs.fuzzy_full_rank >= $%d", argIdx))
		args = append(args, minSimilarity)
		argIdx++
	}

	fromClause := appendSearchScopeFilters(itemTypes, filter, &conditions, &args, &argIdx)
	r.appendSearchCursorDefinition(cursor, false, filter, &conditions, &args, &argIdx)
	if cursor != nil && cursor.err != nil {
		return "", "", nil
	}

	if len(excludeContentIDs) > 0 {
		conditions = append(conditions, fmt.Sprintf("NOT (mi.content_id = ANY($%d))", argIdx))
		args = append(args, excludeContentIDs)
		argIdx++
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	// candidate_scores has exactly one row per content_id, so hydration needs no
	// wide GROUP BY over all media columns. COUNT(*) OVER () therefore counts
	// distinct visible items directly.
	qualifiedCols := qualifiedItemColumns("mi")
	// Candidate recall uses strict word similarity so a typo can still reach a
	// long title. Ranking cannot use that score alone: a single matching word
	// can otherwise outrank the intended phrase (for example "Gane of Throns"
	// used to rank "Justice League: Throne of Atlantis" above "Game of
	// Thrones"). Blend mostly whole-title closeness with enough word similarity
	// to keep long-title typo recovery useful (for example "Hary Poter" still
	// prefers a Harry Potter title over "Miss Potter"). The whole-title score
	// remains the deterministic first tie-break. Both signals are computed only
	// over the indexed candidate set, never the full catalog.
	//
	// The names of the editions of a book are more candidates for it.
	books := newBookSearch(compactNonEmptyStrings(itemTypes), filter, &args, &argIdx)
	names := books.names("$2 <<% edition.title_normalized", "$2 <<% mia.normalized_title")
	ownTitle := strings.Join(append([]string{"$2 <<% mi.title_normalized"}, books.ownText("mi", fieldNameLocked)...), " AND ")
	// Matches that rank alike follow each other by title, for a viewer with limits by the
	// one that they are shown.
	titleOrder, shownTitle := searchLowerTitleExpression, ""
	if shown := newShownBooks(filter, compactNonEmptyStrings(itemTypes), true, &args, &argIdx); shown != nil {
		shownTitle = ", " + shown.text("mi.title") + " AS shown_title"
		fromClause += shown.join()
		titleOrder = "LOWER(shown_title)"
	}
	scoredCTE := fmt.Sprintf(`
		WITH alias_candidates AS MATERIALIZED (
			SELECT
				mia.content_id,
				MAX(
					0.65 * similarity($2, mia.normalized_title)
						+ 0.35 * strict_word_similarity($2, mia.normalized_title)
				) AS fuzzy_rank,
				MAX(similarity(public.normalize_search_text($1), mia.normalized_title)) AS fuzzy_full_rank
			FROM (%s) mia
			GROUP BY mia.content_id
		), candidates AS (
			SELECT
				mi.content_id,
				0.65 * similarity($2, mi.title_normalized)
					+ 0.35 * strict_word_similarity($2, mi.title_normalized) AS fuzzy_rank,
				similarity(public.normalize_search_text($1), mi.title_normalized) AS fuzzy_full_rank
			FROM media_items mi
			WHERE %s
			UNION ALL
			SELECT content_id, fuzzy_rank, fuzzy_full_rank
			FROM alias_candidates
		), candidate_scores AS (
			SELECT content_id, MAX(fuzzy_rank) AS fuzzy_rank, MAX(fuzzy_full_rank) AS fuzzy_full_rank
			FROM candidates
			GROUP BY content_id
		), scored AS (
			SELECT
				%s,
				cs.fuzzy_rank,
				cs.fuzzy_full_rank%s
			FROM %s
			JOIN candidate_scores cs ON cs.content_id = mi.content_id
			%s
		)
	`, names, ownTitle, qualifiedCols, shownTitle, fromClause, whereClause)

	totalColumn := ""
	if includeTotal {
		totalColumn = ", COUNT(*) OVER () AS total_count"
	}
	if cursor != nil {
		totalColumn += ", fuzzy_rank::text, fuzzy_full_rank::text, " + titleOrder + "::text, content_id::text"
	}
	dataSQL = scoredCTE + fmt.Sprintf(`
		SELECT %s%s
		FROM scored
		ORDER BY fuzzy_rank DESC, fuzzy_full_rank DESC, %s ASC, content_id ASC
		LIMIT $%d OFFSET $%d`, itemColumns, totalColumn, titleOrder, argIdx, argIdx+1)
	countSQL = scoredCTE + `SELECT COUNT(*) FROM scored`
	args = append(args, limit, offset)
	return dataSQL, countSQL, args
}

// ListUnmatchedByFolderAndPathPrefix returns content IDs for unmatched-style
// items that are linked to at least one present file within the given folder
// subtree. This intentionally includes ambiguous items so a library scan can
// revisit legacy scanner ambiguities after inference heuristics improve. It
// leaves out items an admin ignored: the matcher would skip them anyway, and
// the scan would report each one as still unmatched.
func (r *ItemRepository) buildListUnmatchedByFolderAndPathPrefixSQL(folderID int, pathPrefix string, limit int) (string, []any) {
	query := `
		SELECT mi.content_id
		FROM media_items mi
		JOIN media_item_libraries mil
			ON mil.content_id = mi.content_id
		JOIN media_folders folders
			ON folders.id = mil.media_folder_id
		JOIN media_files mf
			ON mf.content_id = mi.content_id
		   AND mf.media_folder_id = mil.media_folder_id
		WHERE mil.media_folder_id = $1
		  AND folders.enabled = true
		  AND mi.status IN ('unmatched', 'pending', 'ambiguous')
		  AND mi.match_ignored_at IS NULL
		  -- Manga chapters stay status='pending' by design: provider metadata
		  -- lives on the type='manga' series item, so chapters are never
		  -- matchable and must not feed the matcher's retry loop (mirrors the
		  -- exclusion in the ebook enricher's claim query).
		  AND ` + MangaChapterExclusionWhere("mi") + `
		  AND mf.missing_since IS NULL
		  AND (mf.file_path = $2 OR mf.file_path LIKE $3 ESCAPE '\')
		GROUP BY mi.content_id
		ORDER BY MIN(mf.id) ASC, mi.content_id ASC`

	args := []any{folderID, pathPrefix, pathPrefixLike(pathPrefix)}
	if limit > 0 {
		query += ` LIMIT $4`
		args = append(args, limit)
	}
	return query, args
}

func (r *ItemRepository) ListUnmatchedByFolderAndPathPrefix(ctx context.Context, folderID int, pathPrefix string, limit int) ([]string, error) {
	query, args := r.buildListUnmatchedByFolderAndPathPrefixSQL(folderID, pathPrefix, limit)

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing unmatched items by folder and path prefix: %w", err)
	}
	defer rows.Close()

	var contentIDs []string
	for rows.Next() {
		var contentID string
		if err := rows.Scan(&contentID); err != nil {
			return nil, fmt.Errorf("scanning unmatched item content_id: %w", err)
		}
		contentIDs = append(contentIDs, contentID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating unmatched item rows: %w", err)
	}

	return contentIDs, nil
}

// EnsureAccessible returns ErrItemNotFound when the item falls outside the effective scope.
//
// ApplyItemAccess is the rule, as it is for GetByIDsWithAccess.
func (r *ItemRepository) EnsureAccessible(ctx context.Context, contentID string, filter AccessFilter) error {
	// An empty (non-nil) allowlist means "no libraries allowed".
	if filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0 {
		return ErrItemNotFound
	}

	query, args := buildEnsureAccessibleSQL(contentID, filter)
	var found int
	if err := r.pool.QueryRow(ctx, query, args...).Scan(&found); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrItemNotFound
		}
		return fmt.Errorf("checking item access: %w", err)
	}
	return nil
}

// EnsureLoadedAccessible is EnsureAccessible for an item the caller has just
// read, whose existence needs no second read: a viewer who may see every item
// costs no query. A book and an edition cost one even then, since a library can
// hide their format.
func (r *ItemRepository) EnsureLoadedAccessible(ctx context.Context, item *models.MediaItem, filter AccessFilter) error {
	hideable := item.Type == bookItemType || slices.Contains(editionItemTypes, item.Type)
	limited := filter.Active() || len(filter.ExcludedMediaTypes) > 0 || !filter.seesEveryLibrary()
	if !hideable && !limited {
		return nil
	}
	return r.EnsureAccessible(ctx, item.ContentID, filter)
}

func buildEnsureAccessibleSQL(contentID string, filter AccessFilter) (string, []any) {
	var conditions []string
	var args []any
	argIdx := 1

	conditions = append(conditions, fmt.Sprintf("mi.content_id = $%d", argIdx))
	args = append(args, contentID)
	argIdx++

	ApplyItemAccess("mi", ItemRead{ByKey: true}, filter, &conditions, &args, &argIdx)

	return fmt.Sprintf("SELECT 1 FROM media_items mi WHERE %s LIMIT 1", strings.Join(conditions, " AND ")), args
}

// EnsureAccessibleIDs is the batch form of EnsureAccessible: it returns the set
// of content IDs from the input that the viewer may access, applying the exact
// same predicates (ApplyItemAccess). IDs absent from the returned map are
// not accessible (mirrors EnsureAccessible returning ErrItemNotFound). Used by
// GetItemDetailsByIDs to avoid a per-item EnsureAccessible fan-out.
func (r *ItemRepository) EnsureAccessibleIDs(ctx context.Context, contentIDs []string, filter AccessFilter) (map[string]bool, error) {
	return ensureAccessibleIDs(ctx, r.pool, contentIDs, filter, false)
}

// EnsureListedIDs is EnsureAccessibleIDs for a listing: with no library
// restriction it also requires a library membership (InSomeLibraryWhere), so
// an item the file removal grace holds is left out, as library pages leave it
// out. A personal list page read from a SQLite user store checks its entries
// with it.
func (r *ItemRepository) EnsureListedIDs(ctx context.Context, contentIDs []string, filter AccessFilter) (map[string]bool, error) {
	return ensureAccessibleIDs(ctx, r.pool, contentIDs, filter, true)
}

func ensureAccessibleIDs(ctx context.Context, db rowQuerier, contentIDs []string, filter AccessFilter, listed bool) (map[string]bool, error) {
	result := make(map[string]bool, len(contentIDs))
	if len(contentIDs) == 0 {
		return result, nil
	}
	// An empty (non-nil) allowlist means "no libraries allowed" — nothing is
	// accessible, exactly as EnsureAccessible returns ErrItemNotFound.
	if filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0 {
		return result, nil
	}

	query, args := buildEnsureAccessibleIDsSQL(contentIDs, filter, listed)
	rows, err := db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("checking items access: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning item access row: %w", err)
		}
		result[id] = true
	}
	return result, rows.Err()
}

func buildEnsureAccessibleIDsSQL(contentIDs []string, filter AccessFilter, listed bool) (string, []any) {
	var conditions []string
	var args []any
	argIdx := 1

	conditions = append(conditions, fmt.Sprintf("mi.content_id = ANY($%d)", argIdx))
	args = append(args, contentIDs)
	argIdx++

	ApplyItemAccess("mi", ItemRead{Listed: listed, ByKey: true, OnePerBook: listed}, filter, &conditions, &args, &argIdx)

	return fmt.Sprintf("SELECT mi.content_id FROM media_items mi WHERE %s", strings.Join(conditions, " AND ")), args
}

// GetItemsInLibrary returns a membership map for the provided content IDs within
// a single library. Episode content IDs are matched directly against
// episode_libraries so compat callers can filter mixed item/episode batches.
func (r *ItemRepository) GetItemsInLibrary(ctx context.Context, contentIDs []string, libraryID int) (map[string]bool, error) {
	result := make(map[string]bool, len(contentIDs))
	if len(contentIDs) == 0 {
		return result, nil
	}

	rows, err := r.pool.Query(ctx,
		`SELECT req.content_id
		FROM unnest($2::text[]) AS req(content_id)
		WHERE EXISTS (
			SELECT 1
			FROM media_item_libraries mil
			WHERE mil.media_folder_id = $1
			  AND mil.content_id = req.content_id
		)
		OR EXISTS (
			SELECT 1
			FROM episode_libraries el
			WHERE el.media_folder_id = $1
			  AND el.episode_id = req.content_id
		)`,
		libraryID, contentIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("getting library membership for items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var contentID string
		if err := rows.Scan(&contentID); err != nil {
			return nil, fmt.Errorf("scanning library membership row: %w", err)
		}
		result[contentID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating library membership rows: %w", err)
	}

	return result, nil
}

// booksShownInLibrary returns which of the books the viewer sees in the library:
// those with an edition there that they may see.
func (r *ItemRepository) booksShownInLibrary(ctx context.Context, bookIDs []string, libraryID int, filter AccessFilter) (map[string]bool, error) {
	if len(bookIDs) == 0 {
		return nil, nil
	}
	conditions := []string{
		"mi.content_id = ANY($1)", "mi.type = '" + bookItemType + "'",
		"EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mi.content_id AND mil.media_folder_id = $2)",
	}
	args := []any{bookIDs, libraryID}
	argIdx := 3
	read, viewer := ItemRead{ByKey: true, Types: []string{bookItemType}}.inLibrary(libraryID, filter)
	ApplyItemAccess("mi", read, viewer, &conditions, &args, &argIdx)
	rows, err := r.pool.Query(ctx, "SELECT mi.content_id FROM media_items mi WHERE "+strings.Join(conditions, " AND "), args...)
	if err != nil {
		return nil, fmt.Errorf("reading the books a library shows: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading the books a library shows: %w", err)
	}
	shown := make(map[string]bool, len(ids))
	for _, id := range ids {
		shown[id] = true
	}
	return shown, nil
}

// ReplacePeople replaces all item_people rows for the given content_id with
// people.
func (r *ItemRepository) ReplacePeople(ctx context.Context, contentID string, people []models.ItemPerson) error {
	// The replacement is one statement, so with no search event to queue it
	// needs no transaction of its own.
	if r.searchIndexEvents.enqueueKnownDisabled(ctx) {
		return r.writePeople(ctx, r.pool, contentID, nil, people)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := r.ReplacePeopleTx(ctx, tx, contentID, people); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ReplacePeopleTx is ReplacePeople in the caller's transaction.
func (r *ItemRepository) ReplacePeopleTx(ctx context.Context, tx pgx.Tx, contentID string, people []models.ItemPerson) error {
	return r.writePeople(ctx, tx, contentID, nil, people)
}

// PersonKindsOf returns the distinct credit kinds in people, in first-seen
// order.
func PersonKindsOf(people []models.ItemPerson) []models.PersonKind {
	var kinds []models.PersonKind
	for _, p := range people {
		if !slices.Contains(kinds, p.Kind) {
			kinds = append(kinds, p.Kind)
		}
	}
	return kinds
}

// ReplacePeopleKindsTx replaces only the credits of the given kinds in the
// caller's transaction and leaves every other kind on the item as it is.
func (r *ItemRepository) ReplacePeopleKindsTx(ctx context.Context, tx pgx.Tx, contentID string, kinds []models.PersonKind, people []models.ItemPerson) error {
	if len(kinds) == 0 {
		return nil
	}
	return r.writePeople(ctx, tx, contentID, kindValues(kinds), people)
}

func kindValues(kinds []models.PersonKind) []int {
	values := make([]int, len(kinds))
	for i, k := range kinds {
		values[i] = int(k)
	}
	return values
}

// ReplacePeopleKindsOfItemsTx does what ReplacePeopleKindsTx does for each item in
// people, in one round trip. It leaves the search-index updates to the caller.
func (r *ItemRepository) ReplacePeopleKindsOfItemsTx(ctx context.Context, tx pgx.Tx, kinds []models.PersonKind, people map[string][]models.ItemPerson) error {
	if len(kinds) == 0 || len(people) == 0 {
		return nil
	}
	var batch pgx.Batch
	for _, contentID := range slices.Sorted(maps.Keys(people)) {
		args, err := replacePeopleArgs(contentID, kindValues(kinds), people[contentID])
		if err != nil {
			return err
		}
		batch.Queue(replaceItemPeopleSQL, args...)
	}
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return fmt.Errorf("replace people: %w", err)
	}
	return nil
}

// replaceItemPeopleSQL replaces an item's credits in one statement.
// Arguments: $1 content_id; $2-$6 the new rows' ids, person ids, kinds,
// characters and sort orders; $7 the kinds replaced, NULL for all.
//
// removed deletes the replaced kinds' credits the new set does not name; a
// credit it still names keeps its row and is rewritten only when its order
// moved. The deleted and upserted keys are disjoint, so the two never touch
// the same row. The text is constant, so it is prepared once however many
// credits an item has.
const replaceItemPeopleSQL = `
	WITH incoming AS (
		SELECT * FROM unnest($2::bigint[], $3::bigint[], $4::smallint[], $5::text[], $6::int[])
			AS t(id, person_id, kind, character, sort_order)
	), removed AS (
		DELETE FROM item_people ip
		WHERE ip.content_id = $1
		  AND ($7::smallint[] IS NULL OR ip.kind = ANY($7::smallint[]))
		  AND NOT EXISTS (
				SELECT 1 FROM incoming i
				WHERE i.person_id = ip.person_id AND i.kind = ip.kind AND i.character = ip.character
		  )
	)
	INSERT INTO item_people (id, content_id, person_id, kind, character, sort_order)
	SELECT i.id, $1, i.person_id, i.kind, i.character, i.sort_order FROM incoming i
	ON CONFLICT (content_id, person_id, kind, character) DO UPDATE SET sort_order = EXCLUDED.sort_order
	WHERE item_people.sort_order IS DISTINCT FROM EXCLUDED.sort_order`

// writePeople replaces the credits of kinds (all kinds when nil) with people
// and queues the item's search-index update.
func (r *ItemRepository) writePeople(ctx context.Context, execer itemExecer, contentID string, kinds []int, people []models.ItemPerson) error {
	args, err := replacePeopleArgs(contentID, kinds, people)
	if err != nil {
		return err
	}
	if _, err := execer.Exec(ctx, replaceItemPeopleSQL, args...); err != nil {
		return fmt.Errorf("replace people: %w", err)
	}
	if err := r.searchIndexEvents.EnqueueUpsert(ctx, execer, contentID); err != nil {
		return fmt.Errorf("enqueueing catalog search people update: %w", err)
	}
	return nil
}

// replacePeopleArgs returns the arguments of replaceItemPeopleSQL.
func replacePeopleArgs(contentID string, kinds []int, people []models.ItemPerson) ([]any, error) {
	// Deduplicate by (person_id, kind, character) — PostgreSQL's ON CONFLICT
	// cannot handle the same row appearing twice in a single INSERT.
	type dedupKey struct {
		PersonID  int64
		Kind      models.PersonKind
		Character string
	}
	seen := make(map[dedupKey]struct{}, len(people))
	n := len(people)
	ids := make([]int64, 0, n)
	personIDs := make([]int64, 0, n)
	personKinds := make([]int, 0, n)
	characters := make([]string, 0, n)
	sortOrders := make([]int, 0, n)
	for _, p := range people {
		key := dedupKey{p.ID, p.Kind, p.Character}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		rowIDStr, err := idgen.NextID()
		if err != nil {
			return nil, fmt.Errorf("generate content-person id: %w", err)
		}
		rowID, _ := strconv.ParseInt(rowIDStr, 10, 64)
		ids = append(ids, rowID)
		personIDs = append(personIDs, p.ID)
		personKinds = append(personKinds, int(p.Kind))
		characters = append(characters, p.Character)
		sortOrders = append(sortOrders, p.SortOrder)
	}

	return []any{contentID, ids, personIDs, personKinds, characters, sortOrders, kinds}, nil
}

// ClearPeopleTx removes every credit on a media item in the caller's
// transaction, so the change commits or fails with the item write it belongs
// to.
func (r *ItemRepository) ClearPeopleTx(ctx context.Context, tx pgx.Tx, contentID string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM item_people WHERE content_id = $1", contentID); err != nil {
		return fmt.Errorf("delete existing people: %w", err)
	}
	if err := r.searchIndexEvents.EnqueueUpsert(ctx, tx, contentID); err != nil {
		return fmt.Errorf("enqueueing catalog search people update: %w", err)
	}
	return nil
}

// GetPeople returns all people credited on a media item via the item_people + people JOIN.
func (r *ItemRepository) GetPeople(ctx context.Context, contentID string) ([]models.ItemPerson, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT p.id, p.name, p.sort_name, p.bio, p.birth_date, p.death_date, p.birthplace, p.homepage,
			p.photo_path, p.photo_source_path, p.photo_thumbhash, p.tmdb_id, p.imdb_id, p.tvdb_id, p.plex_guid,
			p.created_at, p.updated_at,
			ip.kind, ip.character, ip.sort_order
		FROM item_people ip
		JOIN people p ON p.id = ip.person_id
		WHERE ip.content_id = $1
		ORDER BY ip.kind, ip.sort_order`, contentID,
	)
	if err != nil {
		return nil, fmt.Errorf("get people for item %s: %w", contentID, err)
	}
	defer rows.Close()

	return scanItemPeople(rows)
}

// UpdateMetadata builds a dynamic UPDATE query for the media_items table,
// setting only the non-nil fields in upd and NULLing the ones it clears. A
// cleared rating also loses its per-source row. Always bumps updated_at.
// Returns ErrItemNotFound if no row matches contentID.
func (r *ItemRepository) UpdateMetadata(ctx context.Context, contentID string, upd *MetadataUpdate) error {
	return r.updateMetadata(ctx, contentID, upd, nil)
}

// updateMetadata is UpdateMetadata with another write in the same transaction,
// unless also is nil.
func (r *ItemRepository) updateMetadata(ctx context.Context, contentID string, upd *MetadataUpdate, also func(tx pgx.Tx) error) error {
	tx, err := r.pool.BeginTx(ctx, MetadataCurationTxOptions(ctx))
	if err != nil {
		return fmt.Errorf("begin metadata update tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if err := lockCuratedProviderIDs(ctx, tx, contentID, upd); err != nil {
		return err
	}
	if err := r.UpdateMetadataTx(ctx, tx, contentID, upd); err != nil {
		return err
	}
	if also != nil {
		if err := also(tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit metadata update tx: %w", err)
	}
	return nil
}

// UpdateProvisionalArtwork applies upd, an artwork-only update, to the item
// read describes while that item is still pending, unmatched or ambiguous,
// and each poster, backdrop or logo slot upd writes still has read's source
// and is locked or unlocked as read had it. A match, an Identify, or an
// admin's artwork pick or lock that committed since the read wins: nothing is
// written and it returns false.
func (r *ItemRepository) UpdateProvisionalArtwork(ctx context.Context, read *models.MediaItem, upd *MetadataUpdate) (bool, error) {
	contentID := read.ContentID
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin provisional artwork update tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op once committed

	// A slot upd leaves alone is not compared (NULL expected source).
	expected := func(written *string, source string) *string {
		if written == nil {
			return nil
		}
		return &source
	}
	readLocked := func(slotField int) bool { return artworkSlotLocked(read.LockedFields, slotField) }
	// slotUnchanged holds while sourceColumn still has the source bound to
	// $sourceArg and the slot is locked as $lockedArg says.
	slotUnchanged := func(sourceColumn string, sourceArg, slotField, lockedArg int) string {
		return fmt.Sprintf("($%[2]d::text IS NULL OR (COALESCE(%[1]s, '') = $%[2]d AND COALESCE(%[3]s, false) = $%[4]d))",
			sourceColumn, sourceArg, itemSlotLockedSQL("locked_fields", slotField), lockedArg)
	}
	var one int
	err = tx.QueryRow(ctx, `
		SELECT 1 FROM media_items
		WHERE content_id = $1
		  AND lower(trim(status)) IN ('pending', 'unmatched', 'ambiguous')
		  AND `+slotUnchanged(artworkPosterSourceColumn, 2, fieldPosterLocked, 5)+`
		  AND `+slotUnchanged(artworkBackdropSourceColumn, 3, fieldBackdropLocked, 6)+`
		  AND `+slotUnchanged(artworkLogoSourceColumn, 4, fieldLogoLocked, 7)+`
		FOR UPDATE`, contentID,
		expected(upd.PosterSourcePath, read.PosterSourcePath),
		expected(upd.BackdropSourcePath, read.BackdropSourcePath),
		expected(upd.LogoSourcePath, read.LogoSourcePath),
		readLocked(fieldPosterLocked), readLocked(fieldBackdropLocked), readLocked(fieldLogoLocked),
	).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("locking provisional item artwork: %w", err)
	}
	if err := r.UpdateMetadataTx(ctx, tx, contentID, upd); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit provisional artwork update tx: %w", err)
	}
	return true, nil
}

// UpdateMetadataTx applies the same metadata update using the caller's
// transaction. It lets workflows that also replace durable identity keep the
// identity, scalar metadata, search-index event, and terminal timestamp in one
// atomic write.
//
// A curator's libraries are checked here, on the locked item: it can have come to
// another library, or a book to another edition, since the request was let in.
func (r *ItemRepository) UpdateMetadataTx(ctx context.Context, tx pgx.Tx, contentID string, upd *MetadataUpdate) error {
	if err := GuardMetadataCurationItems(ctx, tx, contentID); err != nil {
		return err
	}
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
	// addNullableString behaves like addString but stores an empty string as SQL
	// NULL (via NULLIF), so clearing a nullable column persists as NULL.
	addNullableString := func(col string, val *string) {
		if val != nil {
			setClauses = append(setClauses, fmt.Sprintf("%s = NULLIF($%d, '')", col, argIdx))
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
	addStringArray := func(col string, val *[]string) {
		if val != nil {
			setClauses = append(setClauses, fmt.Sprintf("%s = $%d", col, argIdx))
			args = append(args, *val)
			argIdx++
		}
	}
	addIntArray := func(col string, val *[]int) {
		if val != nil {
			setClauses = append(setClauses, fmt.Sprintf("%s = $%d", col, argIdx))
			args = append(args, *val)
			argIdx++
		}
	}

	addString("title", upd.Title)
	addString("sort_title", upd.SortTitle)
	addString("original_title", upd.OriginalTitle)
	addString("overview", upd.Overview)
	addString("tagline", upd.Tagline)
	addString("content_rating", upd.ContentRating)
	if upd.ContentRating != nil {
		// content_rating_age is derived, so an edit that changes the rating
		// string has to rewrite it in the same statement; leaving the old age
		// behind would keep filtering by the previous certification.
		setClauses = append(setClauses, fmt.Sprintf("content_rating_age = $%d", argIdx))
		args = append(args, access.StoredRating(*upd.ContentRating))
		argIdx++
	}
	addInt("year", upd.Year)
	addInt("runtime", upd.Runtime)
	addFloat("rating_imdb", upd.RatingIMDB)
	addFloat("rating_tmdb", upd.RatingTMDB)
	addInt("rating_rt_critic", upd.RatingRTCritic)
	addInt("rating_rt_audience", upd.RatingRTAudience)
	addStringArray("genres", upd.Genres)
	addStringArray("studios", upd.Studios)
	addStringArray("networks", upd.Networks)
	if upd.Countries != nil {
		// An edit locks the field, so no refresh canonicalizes it later.
		countries := lang.CanonicalCountries(*upd.Countries)
		addStringArray("countries", &countries)
	}
	addStringArray("custom_tags", upd.CustomTags)
	addString("release_date", upd.ReleaseDate)
	addString("first_air_date", upd.FirstAirDate)
	addString("last_air_date", upd.LastAirDate)
	addString("air_time", upd.AirTime)
	addNullableString("air_timezone", upd.AirTimezone)
	addString("status", upd.Status)
	if upd.Status != nil && strings.EqualFold(strings.TrimSpace(*upd.Status), "matched") {
		// An admin's ignore only means something while the item is unmatched.
		setClauses = append(setClauses, "match_ignored_at = NULL")
	}
	addString("show_status", upd.ShowStatus)
	addString("imdb_id", upd.ImdbID)
	addString("tmdb_id", upd.TmdbID)
	addString("tvdb_id", upd.TvdbID)
	addIntArray("locked_fields", upd.LockedFields)
	addString("poster_path", upd.PosterPath)
	if upd.PosterPath != nil && upd.PosterSourcePath == nil {
		// An explicit poster override invalidates the provider-origin source
		// path captured by image caching; outbound embeds must not keep
		// rendering the replaced provider artwork.
		setClauses = append(setClauses, "poster_source_path = ''")
	}
	addString("poster_source_path", upd.PosterSourcePath)
	addString("poster_thumbhash", upd.PosterThumbhash)
	addString("backdrop_path", upd.BackdropPath)
	if upd.BackdropPath != nil && upd.BackdropSourcePath == nil {
		setClauses = append(setClauses, "backdrop_source_path = ''")
	}
	addString("backdrop_source_path", upd.BackdropSourcePath)
	addString("backdrop_thumbhash", upd.BackdropThumbhash)
	addString("logo_path", upd.LogoPath)
	if upd.LogoPath != nil && upd.LogoSourcePath == nil {
		setClauses = append(setClauses, "logo_source_path = ''")
	}
	addString("logo_source_path", upd.LogoSourcePath)
	setClauses = append(setClauses, upd.nullClauses(itemClearableColumns...)...)

	setClauses = append(setClauses, "updated_at = NOW()")

	query := fmt.Sprintf("UPDATE media_items SET %s WHERE content_id = $%d",
		strings.Join(setClauses, ", "), argIdx)
	args = append(args, contentID)

	// The item's ID columns before the edit, read under the lock the UPDATE
	// takes anyway; the durable-ID sync below skips an ID this edit resends.
	var storedTMDB, storedIMDb, storedTVDB string
	if upd.TmdbID != nil || upd.ImdbID != nil || upd.TvdbID != nil {
		err := tx.QueryRow(ctx, `
			SELECT COALESCE(tmdb_id, ''), COALESCE(imdb_id, ''), COALESCE(tvdb_id, '')
			FROM media_items WHERE content_id = $1 FOR NO KEY UPDATE`, contentID).Scan(&storedTMDB, &storedIMDb, &storedTVDB)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("reading edited item provider ids: %w", err)
		}
	}
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("updating media item metadata: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrItemNotFound
	}
	if upd.Runtime != nil || upd.LockedFields != nil {
		// Removing the runtime lock restores the file-derived value even
		// when an unchanged audiobook will be skipped by the next scan.
		if _, err := tx.Exec(ctx, `SELECT refresh_audiobook_runtime(ARRAY[$1]::text[])`, contentID); err != nil {
			return fmt.Errorf("refreshing audiobook runtime: %w", err)
		}
	}
	// The UPDATE above locked the item row before its rating sources, the
	// order every rating source writer follows (see lockRatingSourceItem).
	if sources := upd.clearedRatingSources(); len(sources) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM media_item_rating_sources
			WHERE content_id = $1 AND source = ANY($2::text[])`,
			contentID, sources); err != nil {
			return fmt.Errorf("deleting cleared rating sources: %w", err)
		}
	}
	for _, edited := range []struct {
		provider string
		value    *string
		stored   string
	}{
		{contentid.ProviderTMDB, upd.TmdbID, storedTMDB},
		{contentid.ProviderTVDB, upd.TvdbID, storedTVDB},
		{contentid.ProviderIMDB, upd.ImdbID, storedIMDb},
	} {
		// Only a changed ID is a choice, as lockCuratedProviderIDs judges it: an
		// edit form resends unchanged IDs, and a curator's scope check skips
		// them, so their durable rows stay as they are.
		if edited.value == nil || strings.EqualFold(strings.TrimSpace(*edited.value), strings.TrimSpace(edited.stored)) {
			continue
		}
		if err := syncEditedProviderIDTx(ctx, tx, contentID, edited.provider, *edited.value); err != nil {
			return err
		}
	}
	if !upd.touchesSearchDocument() {
		return nil
	}
	if err := r.searchIndexEvents.EnqueueUpsert(ctx, tx, contentID); err != nil {
		return fmt.Errorf("enqueueing catalog search metadata update: %w", err)
	}
	return nil
}

// syncEditedProviderIDTx makes the item's durable provider ID for provider
// match an edited ID column. Lookups, AttachTMDBID and a refresh's ID seeding
// read the durable row, so leaving it would keep the replaced or cleared ID
// in use. Callers sync providers in preferredProviderIDOrder, the order
// ReplaceByContentIDTx writes them in, so the two can't wait on each other.
//
// An ID another item of the same type already holds stays on the column only,
// as before this sync existed; the next refresh's conflict recovery decides
// between the two items. The NOT EXISTS check settles that without waiting on
// the holder's row, so two edits that swap IDs don't deadlock. A holder that
// commits after the check fails the insert on the unique key instead; the
// savepoint confines that failure to the durable row, so the edit still saves.
// ReplaceByContentID and the provider-ID drift repair lock the item before its
// rows, so they wait for the edit; the upsert overwrites a row any other
// writer puts back between the delete and the insert.
func syncEditedProviderIDTx(ctx context.Context, tx pgx.Tx, contentID, provider, value string) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM media_item_provider_ids
		WHERE content_id = $1 AND lower(provider) = $2`, contentID, provider); err != nil {
		return fmt.Errorf("deleting edited %s provider id: %w", provider, err)
	}
	if value == "" {
		return nil
	}
	savepoint, err := tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storing edited %s provider id: %w", provider, err)
	}
	defer savepoint.Rollback(ctx) //nolint:errcheck // a no-op once the savepoint is released
	_, err = savepoint.Exec(ctx, `
		INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id, created_at, updated_at)
		SELECT mi.content_id, mi.type, $2, $3, NOW(), NOW()
		FROM media_items mi
		WHERE mi.content_id = $1
		  AND NOT EXISTS (
			SELECT 1 FROM media_item_provider_ids held
			WHERE held.provider = $2 AND held.provider_id = $3
			  AND held.item_type = mi.type AND held.content_id <> mi.content_id
		  )
		ON CONFLICT (content_id, provider) DO UPDATE
		SET item_type = EXCLUDED.item_type,
		    provider_id = EXCLUDED.provider_id,
		    updated_at = NOW()`, contentID, provider, value)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok &&
		pgErr.Code == "23505" && pgErr.ConstraintName == "media_item_provider_ids_provider_provider_id_item_type_key" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("storing edited %s provider id: %w", provider, err)
	}
	if err := savepoint.Commit(ctx); err != nil {
		return fmt.Errorf("storing edited %s provider id: %w", provider, err)
	}
	return nil
}

func (r *ItemRepository) UpdateArtworkIfSourceMatches(ctx context.Context, contentID, imageType, sourcePath, cachedPath, thumbhash string) (bool, error) {
	if r == nil || r.pool == nil {
		return false, ErrItemNotFound
	}

	var query string
	var args []any
	switch imageType {
	case "poster":
		query = `
			UPDATE media_items
			SET poster_path = $3,
				poster_source_path = $2,
				poster_thumbhash = $4,
				updated_at = NOW()
			WHERE content_id = $1
			  AND poster_source_path = $2`
		args = []any{contentID, sourcePath, cachedPath, thumbhash}
	case "backdrop":
		query = `
			UPDATE media_items
			SET backdrop_path = $3,
				backdrop_source_path = $2,
				backdrop_thumbhash = $4,
				updated_at = NOW()
			WHERE content_id = $1
			  AND backdrop_source_path = $2`
		args = []any{contentID, sourcePath, cachedPath, thumbhash}
	case "logo":
		query = `
			UPDATE media_items
			SET logo_path = $3,
				logo_source_path = $2,
				updated_at = NOW()
			WHERE content_id = $1
			  AND logo_source_path = $2`
		args = []any{contentID, sourcePath, cachedPath}
	case artworkkey.ImageBanner, artworkkey.ImageThumb:
		// imageType is one of the two literals matched above, so it is safe
		// to splice into the column names.
		query = fmt.Sprintf(`
			UPDATE media_items
			SET %[1]s_path = $3,
				%[1]s_source_path = $2,
				%[1]s_thumbhash = $4,
				updated_at = NOW()
			WHERE content_id = $1
			  AND %[1]s_source_path = $2`, imageType)
		args = []any{contentID, sourcePath, cachedPath, thumbhash}
	case artworkkey.ImageClearArt, artworkkey.ImageDisc:
		query = fmt.Sprintf(`
			UPDATE media_items
			SET %[1]s_path = $3,
				%[1]s_source_path = $2,
				updated_at = NOW()
			WHERE content_id = $1
			  AND %[1]s_source_path = $2`, imageType)
		args = []any{contentID, sourcePath, cachedPath}
	default:
		return false, fmt.Errorf("unsupported media item artwork type %q", imageType)
	}

	tag, err := r.pool.Exec(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("updating media item cached artwork: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// IncrementRefreshFailure records a failed metadata refresh attempt for an
// existing media item.
func (r *ItemRepository) IncrementRefreshFailure(ctx context.Context, contentID string) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE media_items
		SET refresh_failures = refresh_failures + 1
		WHERE content_id = $1`,
		contentID,
	)
	if err != nil {
		return fmt.Errorf("incrementing refresh failure: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrItemNotFound
	}
	return nil
}

// TryClaimTrailersRefresh atomically consumes an item's trailer-refresh
// cooldown slot. The UPDATE is the gate: it writes NOW() only when the stored
// timestamp is NULL or older than the cooldown window, so concurrent callers
// cannot both win.
//
// Either way the returned timestamp is the value now stored in the column. A
// winner needs it to release its own claim later (see
// ReleaseTrailersRefreshClaim); a loser needs it to compute the next-allowed
// time. Losing the gate means either the item is in cooldown or it no longer
// exists, which the follow-up read distinguishes — a missing row yields
// ErrItemNotFound.
//
// The classification spans two statements, so a concurrent release can land
// between them: the UPDATE loses to another request's claim, that request's
// refresh fails and NULLs the column, and the follow-up SELECT then reads a
// free slot. Reporting that as cooldown would be a cooldown with no
// next-allowed time and no refresh actually running, so a NULL read retries
// the claim once — the slot is demonstrably free, and this caller may take it.
//
// Contract for the three outcomes, which callers rely on to avoid emitting an
// undateable cooldown:
//   - (true, ts, nil): claimed; ts is the stored timestamp to release on.
//   - (false, ts, nil): in cooldown until ts plus the window.
//   - (false, nil, nil): lost the gate twice while the slot kept being freed,
//     so another request is claiming it right now. Not a cooldown — the caller
//     should treat it as "an equivalent refresh is already in flight", the same
//     answer it gives when it loses the in-process dedup claim.
func (r *ItemRepository) TryClaimTrailersRefresh(ctx context.Context, contentID string, cooldown time.Duration) (bool, *time.Time, error) {
	const maxAttempts = 2
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var claimedAt time.Time
		err := r.pool.QueryRow(ctx, `
			UPDATE media_items
			SET trailers_refresh_requested_at = NOW()
			WHERE content_id = $1
			  AND (trailers_refresh_requested_at IS NULL
			       OR trailers_refresh_requested_at < NOW() - $2::interval)
			RETURNING trailers_refresh_requested_at`,
			contentID, fmt.Sprintf("%d seconds", int64(cooldown.Seconds())),
		).Scan(&claimedAt)
		switch {
		case err == nil:
			return true, &claimedAt, nil
		case !errors.Is(err, pgx.ErrNoRows):
			return false, nil, fmt.Errorf("claiming trailers refresh: %w", err)
		}

		var requestedAt *time.Time
		err = r.pool.QueryRow(ctx, `
			SELECT trailers_refresh_requested_at
			FROM media_items
			WHERE content_id = $1`,
			contentID,
		).Scan(&requestedAt)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil, ErrItemNotFound
			}
			return false, nil, fmt.Errorf("reading trailers refresh timestamp: %w", err)
		}
		if requestedAt != nil {
			return false, requestedAt, nil
		}
		// The slot was released underneath us; go around and try to take it.
	}
	// Both attempts lost the gate and both read a freed slot. Rather than
	// report a cooldown we cannot date, treat it as contention lost to whoever
	// is claiming and releasing in a tight loop: no timestamp, no claim.
	return false, nil, nil
}

// ReleaseTrailersRefreshClaim hands an item's trailer-refresh cooldown slot
// back after the refresh it started failed, so the viewer can retry instead of
// waiting out the whole window for work that never happened.
//
// claimedAt is the timestamp TryClaimTrailersRefresh wrote, and the equality
// guard is what makes this safe to run from a detached goroutine: if the window
// has since lapsed and another request claimed the slot, this UPDATE matches no
// row and the newer claim survives untouched. Zero rows affected is therefore a
// normal outcome, not an error.
func (r *ItemRepository) ReleaseTrailersRefreshClaim(ctx context.Context, contentID string, claimedAt time.Time) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE media_items
		SET trailers_refresh_requested_at = NULL
		WHERE content_id = $1
		  AND trailers_refresh_requested_at = $2`,
		contentID, claimedAt,
	)
	if err != nil {
		return fmt.Errorf("releasing trailers refresh claim: %w", err)
	}
	return nil
}

// TrailersRefreshRequestedAt reads the timestamp of the trailer-refresh
// cooldown claim currently held for an item, or nil when the slot is free.
//
// The durable recovery path needs it: when the process that consumed a slot
// dies mid-refresh, the refresh-debt queue re-runs the work in a worker that
// never saw the claim and so has no timestamp to release it on. Reading the
// claim before the refresh starts gives that worker the same exact key the
// original request had, so ReleaseTrailersRefreshClaim's equality guard keeps
// working: a slot re-claimed in the meantime is left alone.
func (r *ItemRepository) TrailersRefreshRequestedAt(ctx context.Context, contentID string) (*time.Time, error) {
	var requestedAt *time.Time
	err := r.pool.QueryRow(ctx, `
		SELECT trailers_refresh_requested_at
		FROM media_items
		WHERE content_id = $1`,
		contentID,
	).Scan(&requestedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrItemNotFound
		}
		return nil, fmt.Errorf("reading trailers refresh timestamp: %w", err)
	}
	return requestedAt, nil
}

// MediaTMDBRow is a single result row from LookupTMDBIDs, containing the
// fields needed by the pluginhost CatalogPresence adapter.
type MediaTMDBRow struct {
	MediaID   string
	TMDBID    string
	LibraryID string
	Title     string
}

type ExternalIDLookupCandidate struct {
	TMDBID string
	TVDBID string
	IMDbID string
}

type ExternalIDMatchRow struct {
	QueryTMDBID     string
	MediaID         string
	MatchedProvider string
	LibraryID       string
	Title           string
}

// LookupTMDBIDs returns one row per matching media item that has its tmdb_id
// in the supplied list and is linked to at least one enabled library.
// mediaType is "movie" or "series" (silo's internal naming).
// When a media item is linked to multiple libraries the first matched row is
// returned (ordered by library id for determinism).
// The pluginhost.CatalogPresence adapter calls this to answer
// CheckMediaPresence requests from plugins.
func (r *ItemRepository) LookupTMDBIDs(ctx context.Context, mediaType string, tmdbIDs []string) ([]MediaTMDBRow, error) {
	if len(tmdbIDs) == 0 {
		return nil, nil
	}
	candidates := make([]ExternalIDLookupCandidate, 0, len(tmdbIDs))
	for _, id := range tmdbIDs {
		if strings.TrimSpace(id) != "" {
			candidates = append(candidates, ExternalIDLookupCandidate{TMDBID: id})
		}
	}
	rows, err := r.LookupExternalIDs(ctx, mediaType, candidates)
	if err != nil {
		return nil, err
	}
	out := make([]MediaTMDBRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, MediaTMDBRow{
			MediaID:   row.MediaID,
			TMDBID:    row.QueryTMDBID,
			LibraryID: row.LibraryID,
			Title:     row.Title,
		})
	}
	return out, nil
}

func lookupExternalIDsSQL() string {
	return `
		WITH requested(query_tmdb_id, provider, provider_id, ord) AS (
			SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::int[])
		),
		direct_matches AS (
			SELECT r.query_tmdb_id, mi.content_id, r.provider, mil.media_folder_id::text, mi.title, r.ord,
			       CASE r.provider WHEN 'tmdb' THEN 0 WHEN 'tvdb' THEN 1 WHEN 'imdb' THEN 2 ELSE 3 END AS provider_rank,
			       COALESCE(mi.tmdb_id, '') AS item_tmdb_id, COALESCE(mi.tvdb_id, '') AS item_tvdb_id,
			       COALESCE(mi.imdb_id, '') AS item_imdb_id
			FROM requested r
			JOIN media_items mi
			  ON mi.type = $5
			 AND (
				(r.provider = 'tmdb' AND mi.tmdb_id <> '' AND mi.tmdb_id = r.provider_id)
				OR (r.provider = 'tvdb' AND mi.tvdb_id <> '' AND mi.tvdb_id = r.provider_id)
				OR (r.provider = 'imdb' AND mi.imdb_id <> '' AND mi.imdb_id = r.provider_id)
			 )
			JOIN media_item_libraries mil ON mil.content_id = mi.content_id
			JOIN media_folders mf ON mf.id = mil.media_folder_id
			WHERE mf.enabled = true
		),
		provider_matches AS (
			SELECT r.query_tmdb_id, mi.content_id, r.provider, mil.media_folder_id::text, mi.title, r.ord,
			       CASE r.provider WHEN 'tmdb' THEN 0 WHEN 'tvdb' THEN 1 WHEN 'imdb' THEN 2 ELSE 3 END AS provider_rank,
			       COALESCE(mi.tmdb_id, '') AS item_tmdb_id, COALESCE(mi.tvdb_id, '') AS item_tvdb_id,
			       COALESCE(mi.imdb_id, '') AS item_imdb_id
			FROM requested r
			JOIN media_item_provider_ids mip
			  ON mip.provider = r.provider
			 AND mip.provider_id = r.provider_id
			 AND mip.item_type = $5
			JOIN media_items mi ON mi.content_id = mip.content_id AND mi.type = $5
			JOIN media_item_libraries mil ON mil.content_id = mi.content_id
			JOIN media_folders mf ON mf.id = mil.media_folder_id
			WHERE mf.enabled = true
		)
		-- Every match, best first per query_tmdb_id. LookupExternalIDs keeps
		-- the first one that names the requested title.
		SELECT query_tmdb_id, content_id, provider, media_folder_id, title, ord,
		       item_tmdb_id, item_tvdb_id, item_imdb_id
		FROM (
			SELECT * FROM direct_matches
			UNION ALL
			SELECT * FROM provider_matches
		) matches
		ORDER BY query_tmdb_id, provider_rank ASC, ord ASC, content_id ASC, media_folder_id ASC`
}

func (r *ItemRepository) LookupExternalIDs(
	ctx context.Context,
	mediaType string,
	candidates []ExternalIDLookupCandidate,
) ([]ExternalIDMatchRow, error) {
	if len(candidates) == 0 {
		return nil, nil
	}

	queryTMDBIDs := make([]string, 0, len(candidates)*3)
	providers := make([]string, 0, len(candidates)*3)
	providerIDs := make([]string, 0, len(candidates)*3)
	ordinals := make([]int32, 0, len(candidates)*3)

	appendID := func(candidate ExternalIDLookupCandidate, provider, providerID string, ordinal int) {
		providerID = strings.TrimSpace(providerID)
		if providerID == "" {
			return
		}
		queryTMDBIDs = append(queryTMDBIDs, strings.TrimSpace(candidate.TMDBID))
		providers = append(providers, provider)
		providerIDs = append(providerIDs, providerID)
		ordinals = append(ordinals, int32(ordinal))
	}

	for i, candidate := range candidates {
		appendID(candidate, "tmdb", candidate.TMDBID, i)
		appendID(candidate, "tvdb", candidate.TVDBID, i)
		appendID(candidate, "imdb", candidate.IMDbID, i)
	}
	if len(providerIDs) == 0 {
		return nil, nil
	}

	rows, err := r.pool.Query(ctx, lookupExternalIDsSQL(), queryTMDBIDs, providers, providerIDs, ordinals, mediaType)
	if err != nil {
		return nil, fmt.Errorf("lookup external ids: %w", err)
	}
	defer rows.Close()

	out := make([]ExternalIDMatchRow, 0)
	matched := make(map[string]bool)
	for rows.Next() {
		var row ExternalIDMatchRow
		var ord int32
		var itemTMDB, itemTVDB, itemIMDb string
		if err := rows.Scan(&row.QueryTMDBID, &row.MediaID, &row.MatchedProvider, &row.LibraryID, &row.Title,
			&ord, &itemTMDB, &itemTVDB, &itemIMDb); err != nil {
			return nil, fmt.Errorf("scanning external id lookup row: %w", err)
		}
		if matched[row.QueryTMDBID] {
			continue
		}
		// A TVDB or IMDb match stands in for the requested TMDB ID only when
		// the item is not another title by the type's anchor precedence: an
		// item holding a different TMDB ID is another movie, while a series
		// sharing the TVDB ID is the same show whatever its TMDB ID.
		if row.MatchedProvider != contentid.ProviderTMDB {
			candidate := candidates[ord]
			requested := map[string]string{
				contentid.ProviderTMDB: candidate.TMDBID,
				contentid.ProviderTVDB: candidate.TVDBID,
				contentid.ProviderIMDB: candidate.IMDbID,
			}
			item := map[string]string{
				contentid.ProviderTMDB: itemTMDB,
				contentid.ProviderTVDB: itemTVDB,
				contentid.ProviderIMDB: itemIMDb,
			}
			if IdentityProviderIDsContradict(mediaType, requested, item) {
				continue
			}
		}
		matched[row.QueryTMDBID] = true
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating external id lookup rows: %w", err)
	}
	return out, nil
}

func pathPrefixLike(pathPrefix string) string {
	return pathscope.PrefixLike(pathPrefix)
}

// LibraryIDsForItem returns the libraries a media item or episode belongs to,
// in ID order. It reads the same memberships as GetItemsInLibrary, so every
// library it lists is one where a library-scoped detail page of contentID
// resolves.
func (r *ItemRepository) LibraryIDsForItem(ctx context.Context, contentID string) ([]int, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1
		UNION
		SELECT media_folder_id FROM episode_libraries WHERE episode_id = $1
		ORDER BY media_folder_id`, contentID)
	if err != nil {
		return nil, fmt.Errorf("listing item libraries: %w", err)
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning item library: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
