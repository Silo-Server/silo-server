package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type compatEpisodeTarget struct {
	Item         upstreamListItem
	SeriesImages seriesImageSet
	// SeasonImages carries only the season poster (ContentID, PosterURL,
	// PosterPath); it is empty when the loader has no season row.
	SeasonImages seriesImageSet
	SeasonID     string
	SeasonName   string
}

type libraryMembershipChecker interface {
	GetItemsInLibrary(ctx context.Context, contentIDs []string, libraryID int) (map[string]bool, error)
}

// itemRepoForBatchLoader is the subset of *catalog.ItemRepository used by
// ItemsHandler. Defined as an interface so tests can substitute a counting
// fake without standing up a Postgres pool. The compatPool() == nil fallback
// uses GetListedByIDsWithAccess to push library/rating gating into a single SQL
// statement instead of a per-item EnsureAccessible loop (audit 2026-05-01 §3.3).
type itemRepoForBatchLoader interface {
	GetByIDs(ctx context.Context, contentIDs []string) ([]*models.MediaItem, error)
	GetListedByIDsWithAccess(ctx context.Context, contentIDs []string, access catalog.AccessFilter) ([]*models.MediaItem, error)
	GetItemsInLibrary(ctx context.Context, contentIDs []string, libraryID int) (map[string]bool, error)
}

// episodeRepoForBatchLoader is the subset of *catalog.EpisodeRepository used
// by ItemsHandler. Episode access in the compatPool() == nil fallback is
// gated through the parent series item via GetListedByIDsWithAccess on media_items.
type episodeRepoForBatchLoader interface {
	GetByIDs(ctx context.Context, contentIDs []string) ([]*models.Episode, error)
	HasFilesByIDs(ctx context.Context, contentIDs []string) (map[string]bool, error)
	ListBySeason(ctx context.Context, seriesID string, seasonNum int) ([]*models.Episode, error)
	ListBySeries(ctx context.Context, seriesID string) ([]*models.Episode, error)
	ListBySeriesIDs(ctx context.Context, seriesIDs []string) (map[string][]*models.Episode, error)
	ListIDsBySeriesIDs(ctx context.Context, seriesIDs []string) (map[string][]string, error)
	ListIDsBySeasonIDs(ctx context.Context, seasonIDs []string) (map[string][]string, error)
	ListAdjacentInSeriesFor(ctx context.Context, seriesID string, seasonNumber, episodeNumber int, access catalog.AccessFilter) ([]*models.Episode, error)
}

func (h *ItemsHandler) fetchCompatItemsByContentIDs(ctx context.Context, session *Session, contentIDs []string, libraryID *int) (map[string]upstreamListItem, error) {
	listItems, err := h.loadCompatItemsByContentIDs(ctx, session, contentIDs, libraryID)
	if err != nil {
		return nil, err
	}
	presignCompatListItems(ctx, h.detailSvc, listItems)
	fillListItemDurations(ctx, h.durationSrc, listItems)
	result := make(map[string]upstreamListItem, len(listItems))
	for _, listItem := range listItems {
		result[listItem.ContentID] = listItem
	}
	return result, nil
}

// loadCompatItemsByContentIDs returns the access-filtered media_items rows for
// contentIDs as list items, without presigned images or durations, for callers
// that only need to know which members exist and what type they are.
func (h *ItemsHandler) loadCompatItemsByContentIDs(ctx context.Context, session *Session, contentIDs []string, libraryID *int) ([]upstreamListItem, error) {
	normalized := normalizeContentIDs(contentIDs)
	if len(normalized) == 0 {
		return nil, nil
	}

	pool := h.compatPool()
	if pool == nil {
		return h.loadCompatItemsByContentIDsFallback(ctx, session, normalized, libraryID)
	}

	access := h.resolveAccessFilter(ctx, session)
	fromClause := "media_items mi"
	conditions := []string{"mi.content_id = ANY($1)"}
	args := []any{normalized}
	argIdx := 2
	if !applyCompatItemAccess(access, libraryID, "mi", &conditions, &args, &argIdx) {
		return nil, nil
	}

	query := fmt.Sprintf(
		`SELECT %s FROM %s WHERE %s`,
		compatItemColumns("mi"), fromClause, strings.Join(conditions, " AND "),
	)

	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items, err := scanCompatMediaItems(rows)
	if err != nil {
		return nil, err
	}

	listItems := make([]upstreamListItem, 0, len(items))
	for _, item := range items {
		listItems = append(listItems, mediaItemToListItem(item))
	}
	return listItems, nil
}

func (h *ItemsHandler) loadCompatItemsByContentIDsFallback(ctx context.Context, session *Session, contentIDs []string, libraryID *int) ([]upstreamListItem, error) {
	if h.itemRepo == nil {
		return nil, nil
	}

	access := h.resolveAccessFilter(ctx, session)
	if libraryID != nil && *libraryID > 0 {
		if !narrowAccessToLibrary(&access, *libraryID) {
			return nil, nil
		}
	}

	items, err := h.itemRepo.GetListedByIDsWithAccess(ctx, contentIDs, access)
	if err != nil {
		return nil, err
	}
	listItems := make([]upstreamListItem, 0, len(items))
	for _, item := range items {
		listItems = append(listItems, mediaItemToListItem(item))
	}
	return listItems, nil
}

// narrowAccessToLibrary limits the viewer's effective access policy to a
// caller-supplied libraryID. Returns false when the viewer's library scope
// excludes the library (caller should short-circuit with an empty result).
// Mutates access.AllowedLibraryIDs in place to the single ID.
func narrowAccessToLibrary(access *catalog.AccessFilter, libraryID int) bool {
	scoped, none := access.LibraryScope([]int{libraryID})
	if none {
		return false
	}
	access.AllowedLibraryIDs = scoped
	return true
}

func applyCompatLibraryAccess(
	access *catalog.AccessFilter,
	libraryID *int,
	keyColumn string,
	conditions *[]string,
	args *[]any,
	argIdx *int,
) bool {
	if libraryID != nil && !narrowAccessToLibrary(access, *libraryID) {
		return false
	}
	if access.AllowedLibraryIDs != nil && len(access.AllowedLibraryIDs) == 0 {
		return false
	}
	catalog.ApplyListedLibraryAccessFilter(keyColumn, *access, conditions, args, argIdx)
	return true
}

// applyCompatItemAccess appends the conditions under which the viewer sees the
// media_items row alias, narrowed to libraryID when it is set: library access,
// then the maturity and media type limits. An episode is seen through its
// series' row. It returns false when the viewer can see nothing, and the caller
// returns an empty result. The batch loaders and visiblePlayedIDs share it, so
// the watched list pages over exactly the rows hydration keeps.
func applyCompatItemAccess(access catalog.AccessFilter, libraryID *int, alias string, conditions *[]string, args *[]any, argIdx *int) bool {
	if !applyCompatLibraryAccess(&access, libraryID, alias+".content_id", conditions, args, argIdx) {
		return false
	}
	catalog.ApplySectionAccessFilter(alias, access, conditions, args, argIdx)
	return true
}

func (h *ItemsHandler) fetchCompatEpisodeTargetsByContentIDs(ctx context.Context, session *Session, contentIDs []string, libraryID *int) (map[string]compatEpisodeTarget, error) {
	normalized := normalizeContentIDs(contentIDs)
	if len(normalized) == 0 {
		return map[string]compatEpisodeTarget{}, nil
	}

	pool := h.compatPool()
	if pool == nil {
		return h.fetchCompatEpisodeTargetsByContentIDsFallback(ctx, session, normalized, libraryID)
	}

	access := h.resolveAccessFilter(ctx, session)
	fromClause := strings.Join([]string{
		"episodes e",
		"JOIN media_items si ON e.series_id = si.content_id",
		"LEFT JOIN seasons se ON se.content_id = e.season_id",
	}, " ")
	conditions := []string{"e.content_id = ANY($1)"}
	args := []any{normalized}
	argIdx := 2
	if !applyCompatItemAccess(access, libraryID, "si", &conditions, &args, &argIdx) {
		return map[string]compatEpisodeTarget{}, nil
	}

	query := fmt.Sprintf(`
		SELECT
			e.content_id,
			e.title,
			e.overview,
			e.runtime,
			e.rating_imdb,
			e.rating_tmdb,
			e.air_date,
			e.still_path,
			e.updated_at,
			e.season_number,
			e.episode_number,
			e.imdb_id,
			e.tmdb_id,
			e.tvdb_id,
			COALESCE(e.season_id, ''),
			COALESCE(se.title, ''),
			COALESCE(se.poster_path, ''),
			si.content_id,
			si.title,
			si.genres,
			si.content_rating,
			si.poster_path,
			si.backdrop_path,
			si.logo_path,
			si.thumb_path,
			si.status,
			`+catalog.EpisodeHasServingFileSQL+`
		FROM %s
		WHERE %s
	`, fromClause, strings.Join(conditions, " AND "))

	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	scanned := make([]compatEpisodeTarget, 0, len(normalized))
	for rows.Next() {
		var (
			contentID        string
			title            string
			overview         string
			runtime          int
			ratingIMDB       *float64
			ratingTMDB       *float64
			airDate          *time.Time
			stillPath        string
			updatedAt        time.Time
			seasonNumber     int
			episodeNumber    int
			episodeImdbID    string
			episodeTmdbID    string
			episodeTvdbID    string
			seasonID         string
			seasonName       string
			seasonPoster     string
			seriesID         string
			seriesTitle      string
			genres           []string
			contentRating    string
			seriesPosterPath string
			seriesBackdrop   string
			seriesLogoPath   string
			seriesThumbPath  string
			status           string
			hasMediaFiles    bool
		)
		if err := rows.Scan(
			&contentID,
			&title,
			&overview,
			&runtime,
			&ratingIMDB,
			&ratingTMDB,
			&airDate,
			&stillPath,
			&updatedAt,
			&seasonNumber,
			&episodeNumber,
			&episodeImdbID,
			&episodeTmdbID,
			&episodeTvdbID,
			&seasonID,
			&seasonName,
			&seasonPoster,
			&seriesID,
			&seriesTitle,
			&genres,
			&contentRating,
			&seriesPosterPath,
			&seriesBackdrop,
			&seriesLogoPath,
			&seriesThumbPath,
			&status,
			&hasMediaFiles,
		); err != nil {
			return nil, fmt.Errorf("scanning compat episode target: %w", err)
		}

		listItem := upstreamListItem{
			ContentID:     contentID,
			Type:          compatEpisodeType,
			Title:         title,
			Genres:        genres,
			ContentRating: contentRating,
			Status:        status,
			RatingIMDB:    ratingIMDB,
			RatingTMDB:    ratingTMDB,
			Overview:      overview,
			PosterPath:    stillPath,
			BackdropPath:  seriesBackdrop,
			LogoPath:      seriesLogoPath,
			StillPath:     stillPath,
			UpdatedAt:     updatedAt,
			SeriesID:      seriesID,
			SeriesTitle:   seriesTitle,
			SeasonNumber:  intPtr(seasonNumber),
			EpisodeNumber: intPtr(episodeNumber),
			ImdbID:        episodeImdbID,
			TmdbID:        episodeTmdbID,
			TvdbID:        episodeTvdbID,
			Runtime:       runtime,
			HasMediaFiles: &hasMediaFiles,
		}
		if airDate != nil {
			listItem.AirDate = airDate.Format(time.DateOnly)
		}

		target := compatEpisodeTarget{
			Item: listItem,
			SeriesImages: seriesImageSet{
				ContentID:    seriesID,
				PosterPath:   seriesPosterPath,
				BackdropPath: seriesBackdrop,
				LogoPath:     seriesLogoPath,
				ThumbPath:    seriesThumbPath,
			},
			SeasonID:   seasonID,
			SeasonName: seasonName,
		}
		if seasonID != "" && seasonPoster != "" {
			target.SeasonImages = seriesImageSet{
				ContentID:  seasonID,
				PosterPath: seasonPoster,
			}
		}
		scanned = append(scanned, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating compat episode targets: %w", err)
	}
	// Release the pool connection before resolving images: plugin-prefixed
	// paths cost a plugin RPC, and Postgres would otherwise sit in ClientWrite
	// waiting for this process to read the next row.
	rows.Close()

	return presignCompatEpisodeTargets(ctx, h.detailSvc, scanned), nil
}

// presignCompatEpisodeTargets fills the image URLs of scanned episode targets
// from their *Path fields and returns them keyed by episode content ID. Like
// presignCompatListItems it makes one batched PresignImageURLsWithExpiry call
// per image type (still, backdrop, logo, poster) for the whole page, however
// many targets there are; do not reintroduce a per-target presign body.
//
// Every target carries its series' paths and, when set, its season poster. An
// episode's Primary and Thumb both show its still, and its backdrop and logo
// are the series'. With a nil detailSvc each URL is its path, as
// compatPresignImage does.
func presignCompatEpisodeTargets(ctx context.Context, detailSvc *catalog.DetailService, targets []compatEpisodeTarget) map[string]compatEpisodeTarget {
	result := make(map[string]compatEpisodeTarget, len(targets))
	if len(targets) == 0 {
		return result
	}

	var stillURLs, backdropURLs, logoURLs, posterURLs map[string]catalog.ResolvedImageURL
	if detailSvc != nil {
		// The paths are deduplicated here and again inside the presign call,
		// so a series repeated across the page resolves once per type.
		stillURLs = detailSvc.PresignImageURLsWithExpiry(ctx,
			collectImagePaths(targets, func(t compatEpisodeTarget) string { return t.Item.StillPath }),
			"still", compatCardImageSize)
		backdropURLs = detailSvc.PresignImageURLsWithExpiry(ctx,
			collectImagePaths(targets, func(t compatEpisodeTarget) string { return t.Item.BackdropPath }),
			"backdrop", compatCardImageSize)
		logoURLs = detailSvc.PresignImageURLsWithExpiry(ctx,
			collectImagePaths(targets, func(t compatEpisodeTarget) string { return t.Item.LogoPath }),
			"logo", compatCardImageSize)
		posterURLs = detailSvc.PresignImageURLsWithExpiry(ctx, append(
			collectImagePaths(targets, func(t compatEpisodeTarget) string { return t.SeriesImages.PosterPath }),
			collectImagePaths(targets, func(t compatEpisodeTarget) string { return t.SeasonImages.PosterPath })...),
			"poster", compatCardImageSize)
	}
	resolve := func(resolved map[string]catalog.ResolvedImageURL, path string) string {
		if detailSvc == nil {
			return path
		}
		return resolvedListImageURL(resolved, path)
	}

	for _, target := range targets {
		target.Item.StillURL = resolve(stillURLs, target.Item.StillPath)
		target.Item.PosterURL = target.Item.StillURL
		target.Item.BackdropURL = resolve(backdropURLs, target.Item.BackdropPath)
		target.Item.LogoURL = resolve(logoURLs, target.Item.LogoPath)
		target.SeriesImages.PosterURL = resolve(posterURLs, target.SeriesImages.PosterPath)
		target.SeriesImages.BackdropURL = target.Item.BackdropURL
		target.SeriesImages.LogoURL = target.Item.LogoURL
		if target.SeasonImages.PosterPath != "" {
			target.SeasonImages.PosterURL = resolve(posterURLs, target.SeasonImages.PosterPath)
		}
		result[target.Item.ContentID] = target
	}
	return result
}

// fetchCompatEpisodeTargetsByContentIDsWithDurations is for paths that build
// their DTO directly from target.Item. List-page overlay paths must use the
// metadata-only loader above because their list items are already enriched.
func (h *ItemsHandler) fetchCompatEpisodeTargetsByContentIDsWithDurations(ctx context.Context, session *Session, contentIDs []string, libraryID *int) (map[string]compatEpisodeTarget, error) {
	targets, err := h.fetchCompatEpisodeTargetsByContentIDs(ctx, session, contentIDs, libraryID)
	if err != nil {
		return nil, err
	}
	fillEpisodeTargetDurations(ctx, h.durationSrc, targets)
	return targets, nil
}

func (h *ItemsHandler) fetchCompatEpisodeTargetsByContentIDsFallback(ctx context.Context, session *Session, contentIDs []string, libraryID *int) (map[string]compatEpisodeTarget, error) {
	if h.episodeRepo == nil || h.itemRepo == nil {
		return map[string]compatEpisodeTarget{}, nil
	}

	// Library filter for the episode IDs themselves (uses episode_libraries
	// for the membership check). Series-level access (allowed/disabled
	// libraries, rating ladder) is enforced below in a single batched query.
	filteredContentIDs, err := filterContentIDsForLibrary(ctx, h.itemRepo, contentIDs, libraryID)
	if err != nil {
		return nil, err
	}
	if len(filteredContentIDs) == 0 {
		return map[string]compatEpisodeTarget{}, nil
	}

	episodes, err := h.episodeRepo.GetByIDs(ctx, filteredContentIDs)
	if err != nil {
		return nil, err
	}
	hasFiles, err := h.episodeRepo.HasFilesByIDs(ctx, filteredContentIDs)
	if err != nil {
		return nil, err
	}

	seriesIDs := make([]string, 0, len(episodes))
	seenSeries := make(map[string]struct{}, len(episodes))
	for _, episode := range episodes {
		if _, ok := seenSeries[episode.SeriesID]; ok {
			continue
		}
		seenSeries[episode.SeriesID] = struct{}{}
		seriesIDs = append(seriesIDs, episode.SeriesID)
	}

	access := h.resolveAccessFilter(ctx, session)
	if libraryID != nil && *libraryID > 0 {
		if !narrowAccessToLibrary(&access, *libraryID) {
			return map[string]compatEpisodeTarget{}, nil
		}
	}

	// Single query that gates series-level access (libraries + rating) instead
	// of a per-series EnsureAccessible loop (audit 2026-05-01 §3.3).
	seriesItems, err := h.itemRepo.GetListedByIDsWithAccess(ctx, seriesIDs, access)
	if err != nil {
		return nil, err
	}
	seriesByID := make(map[string]*models.MediaItem, len(seriesItems))
	for _, item := range seriesItems {
		seriesByID[item.ContentID] = item
	}

	targets := make([]compatEpisodeTarget, 0, len(episodes))
	for _, episode := range episodes {
		series, ok := seriesByID[episode.SeriesID]
		if !ok {
			continue
		}
		listItem := upstreamListItem{
			ContentID:     episode.ContentID,
			Type:          compatEpisodeType,
			Title:         episode.Title,
			Genres:        series.Genres,
			ContentRating: series.ContentRating,
			Status:        series.Status,
			RatingIMDB:    episode.RatingIMDB,
			RatingTMDB:    episode.RatingTMDB,
			Overview:      episode.Overview,
			PosterPath:    episode.StillPath,
			BackdropPath:  series.BackdropPath,
			LogoPath:      series.LogoPath,
			StillPath:     episode.StillPath,
			UpdatedAt:     episode.UpdatedAt,
			SeriesID:      episode.SeriesID,
			SeriesTitle:   series.Title,
			SeasonNumber:  intPtr(episode.SeasonNumber),
			EpisodeNumber: intPtr(episode.EpisodeNumber),
			ImdbID:        episode.ImdbID,
			TmdbID:        episode.TmdbID,
			TvdbID:        episode.TvdbID,
			Runtime:       episode.Runtime,
			HasMediaFiles: boolPtr(hasFiles[episode.ContentID]),
		}
		if episode.AirDate != nil {
			listItem.AirDate = episode.AirDate.Format(time.DateOnly)
		}
		targets = append(targets, compatEpisodeTarget{
			Item: listItem,
			SeriesImages: seriesImageSet{
				ContentID:    series.ContentID,
				PosterPath:   series.PosterPath,
				BackdropPath: series.BackdropPath,
				LogoPath:     series.LogoPath,
				ThumbPath:    series.ThumbPath,
			},
			SeasonID: episode.SeasonID,
		})
	}

	return presignCompatEpisodeTargets(ctx, h.detailSvc, targets), nil
}

// fetchCompatSeasonListItems loads the seasons among contentIDs that the
// session can see, as season list items keyed by content ID: a season of a
// series the viewer can see, with an episode on disk, as the native
// collection page lists them. A season advertises only its own poster, the
// one the image endpoint serves. Without a database pool it finds none.
func (h *ItemsHandler) fetchCompatSeasonListItems(ctx context.Context, session *Session, contentIDs []string) (map[string]upstreamListItem, error) {
	normalized := normalizeContentIDs(contentIDs)
	pool := h.compatPool()
	if len(normalized) == 0 || pool == nil {
		return map[string]upstreamListItem{}, nil
	}
	access := h.resolveAccessFilter(ctx, session)
	conditions := []string{"se.content_id = ANY($1)", "si.type = 'series'"}
	args := []any{normalized}
	argIdx := 2
	if !applyCompatLibraryAccess(&access, nil, "si.content_id", &conditions, &args, &argIdx) {
		return map[string]upstreamListItem{}, nil
	}
	// A series can span libraries, so the season needs an episode file in
	// one the viewer may open, and counts only those episodes.
	onDisk := "EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = e.content_id"
	if file := catalog.EpisodeFileLibraryAccessSQL("el", access, &args, &argIdx); file != "" {
		onDisk += " AND " + file
	}
	onDisk += ")"
	conditions = append(conditions, "EXISTS (SELECT 1 FROM episodes e WHERE e.season_id = se.content_id AND "+onDisk+")")
	conditions = append(conditions, catalog.InSomeLibraryWhere("si.content_id"))
	catalog.ApplySectionAccessFilter("si", access, &conditions, &args, &argIdx)
	rows, err := pool.Query(ctx, `
		SELECT
			se.content_id,
			`+catalog.SeasonTitleSQL("se")+`,
			se.season_number,
			COALESCE(se.poster_path, ''),
			(SELECT COUNT(*) FROM episodes e WHERE e.season_id = se.content_id AND `+onDisk+`)::int,
			si.content_id,
			si.title
		FROM seasons se
		JOIN media_items si ON si.content_id = se.series_id
		WHERE `+strings.Join(conditions, " AND "), args...)
	if err != nil {
		return nil, fmt.Errorf("loading collection seasons: %w", err)
	}
	defer rows.Close()
	var scanned []upstreamListItem
	for rows.Next() {
		item := upstreamListItem{Type: compatCatalogTypeSeason}
		var seasonNumber, episodeCount int
		if err := rows.Scan(&item.ContentID, &item.Title, &seasonNumber, &item.PosterURL,
			&episodeCount, &item.SeriesID, &item.SeriesTitle); err != nil {
			return nil, fmt.Errorf("scanning collection season: %w", err)
		}
		item.SeasonNumber, item.EpisodeCount = &seasonNumber, &episodeCount
		scanned = append(scanned, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating collection seasons: %w", err)
	}
	rows.Close()

	presignCompatListItems(ctx, h.detailSvc, scanned)
	result := make(map[string]upstreamListItem, len(scanned))
	for _, item := range scanned {
		result[item.ContentID] = item
	}
	return result, nil
}

func (h *ItemsHandler) compatPool() *pgxpool.Pool {
	if h.browseRepo == nil {
		return nil
	}
	return h.browseRepo.Pool()
}

func compatItemColumns(alias string) string {
	cols := []string{
		"content_id", "type", "title", "sort_title", "original_title", "year", "genres",
		"content_rating", "runtime", "overview", "tagline",
		"rating_imdb", "rating_tmdb", "rating_rt_critic", "rating_rt_audience",
		"imdb_id", "tmdb_id", "tvdb_id",
		"poster_path", "poster_thumbhash", "backdrop_path", "backdrop_thumbhash", "logo_path",
		"banner_path", "thumb_path", "clearart_path", "disc_path",
		"metadata_s3_path", "metadata_etag", "season_count",
		"studios", "networks", "countries", "first_air_date", "last_air_date",
		"matched_at", "status", "created_at", "updated_at",
		"original_language",
	}
	prefixed := make([]string, len(cols))
	for i, col := range cols {
		prefixed[i] = alias + "." + col
	}
	return strings.Join(prefixed, ", ")
}

func scanCompatMediaItems(rows pgx.Rows) ([]*models.MediaItem, error) {
	var items []*models.MediaItem
	for rows.Next() {
		var item models.MediaItem
		if err := rows.Scan(
			&item.ContentID, &item.Type, &item.Title, &item.SortTitle, &item.OriginalTitle,
			&item.Year, &item.Genres, &item.ContentRating, &item.Runtime, &item.Overview, &item.Tagline,
			&item.RatingIMDB, &item.RatingTMDB, &item.RatingRTCritic, &item.RatingRTAudience,
			&item.ImdbID, &item.TmdbID, &item.TvdbID,
			&item.PosterPath, &item.PosterThumbhash, &item.BackdropPath, &item.BackdropThumbhash, &item.LogoPath,
			&item.BannerPath, &item.ThumbPath, &item.ClearArtPath, &item.DiscPath,
			&item.MetadataS3Path, &item.MetadataEtag, &item.SeasonCount,
			&item.Studios, &item.Networks, &item.Countries, &item.FirstAirDate, &item.LastAirDate,
			&item.MatchedAt, &item.Status, &item.CreatedAt, &item.UpdatedAt,
			&item.OriginalLanguage,
		); err != nil {
			return nil, fmt.Errorf("scanning compat media item: %w", err)
		}
		items = append(items, &item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating compat media items: %w", err)
	}
	return items, nil
}

func filterContentIDsForLibrary(ctx context.Context, checker libraryMembershipChecker, contentIDs []string, libraryID *int) ([]string, error) {
	normalized := normalizeContentIDs(contentIDs)
	if libraryID == nil || *libraryID <= 0 || len(normalized) == 0 || checker == nil {
		return normalized, nil
	}

	membership, err := checker.GetItemsInLibrary(ctx, normalized, *libraryID)
	if err != nil {
		return nil, err
	}

	filtered := make([]string, 0, len(normalized))
	for _, contentID := range normalized {
		if membership[contentID] {
			filtered = append(filtered, contentID)
		}
	}
	return filtered, nil
}

// Jellyfin BaseItemDto.Type values whose versions are counted.
const (
	compatDTOTypeMovie   = "Movie"
	compatDTOTypeEpisode = "Episode"
)

// listPrimaryVideoWidthSQL is a file's first video track width, or 0 like
// compatPrimaryVideoTrack when the file has no probed track.
const listPrimaryVideoWidthSQL = "CASE WHEN jsonb_typeof(mf.video_tracks->0->'width') = 'number' THEN (mf.video_tracks->0->>'width')::numeric ELSE 0 END"

// applyListFileFields fills the list-path Fields that depend on an item's
// files. MediaSourceCount (Jellyfin Web's multi-version badge on library
// grids) replaces the list path's assumed single source with the real number
// of accessible, present versions. Width, Height, and IsHD (quality badges and
// sorting in clients that sync a whole library) come from the first video
// track of the version the detail path lists first, so list and detail agree.
// A multi-episode file serves each episode it spans. One query per kind
// covers the whole page. A failed query leaves the list defaults in place.
func (h *ItemsHandler) applyListFileFields(ctx context.Context, session *Session, items []baseItemDTO, query itemsQuery) {
	fields := query.requestedFields
	wantCount := fields["mediasourcecount"]
	wantVideo := fields[fieldWidth] || fields[fieldHeight] || fields[fieldIsHD]
	if len(items) == 0 || (!wantCount && !wantVideo) || h.codec == nil {
		return
	}
	pool := h.compatPool()
	if pool == nil {
		return
	}
	byKind := map[string][]string{}
	indexes := map[string][]int{}
	for i, dto := range items {
		if dto.Type != compatDTOTypeMovie && dto.Type != compatDTOTypeEpisode {
			continue
		}
		contentID, err := decodeItemID(h.codec, dto.ID)
		if err != nil || contentID == "" {
			continue
		}
		byKind[dto.Type] = append(byKind[dto.Type], contentID)
		indexes[dto.Type+"\x00"+contentID] = append(indexes[dto.Type+"\x00"+contentID], i)
	}
	access := h.resolveAccessFilter(ctx, session)
	for kind, ids := range byKind {
		args := []any{ids}
		conditions, args := catalog.MediaFileAccessSQL("mf", access, args)
		itemID := "mf.content_id"
		from := " FROM media_files mf"
		if kind == compatDTOTypeEpisode {
			itemID = "served.episode_id"
			from = " FROM (" + catalog.ServedEpisodeFilesSQL + ") served(episode_id, file_id) JOIN media_files mf ON mf.id = served.file_id"
		} else {
			conditions = append(conditions, "mf.content_id = ANY($1)", "mf.missing_since IS NULL")
		}
		if len(conditions) > 0 {
			from += " WHERE " + strings.Join(conditions, " AND ")
		}
		sql := "SELECT " + itemID + ", COUNT(*), NULL::jsonb" + from + " GROUP BY " + itemID
		if wantVideo {
			// DISTINCT ON keeps the version itemDetailToUpstream puts first:
			// widest first track, ties in file id order. The window count is
			// taken over every matching file before that.
			sql = "SELECT DISTINCT ON (" + itemID + ") " + itemID + ", COUNT(*) OVER (PARTITION BY " + itemID + "), mf.video_tracks->0" +
				from + " ORDER BY " + itemID + ", " + listPrimaryVideoWidthSQL + " DESC, mf.id"
		}
		rows, err := pool.Query(ctx, sql, args...)
		if err != nil {
			slog.DebugContext(ctx, "jellycompat list file fields failed", "component", "jellycompat", "error", err)
			continue
		}
		found := make(map[string]listFileRow, len(ids))
		for rows.Next() {
			var contentID string
			var row listFileRow
			var trackJSON []byte
			if err := rows.Scan(&contentID, &row.count, &trackJSON); err != nil {
				break
			}
			// A malformed track only costs the quality fields.
			row.hasTrack = len(trackJSON) > 0 && json.Unmarshal(trackJSON, &row.track) == nil
			found[contentID] = row
		}
		rows.Close()
		if rows.Err() != nil {
			continue
		}
		// An item with no file the viewer may play leaves the count unset
		// rather than keeping the mapper's single-source assumption.
		for _, contentID := range ids {
			row := found[contentID]
			for _, i := range indexes[kind+"\x00"+contentID] {
				if wantCount {
					items[i].MediaSourceCount = row.count
				}
				// Items hydrated through the detail path already carry the
				// size of their first version.
				if !row.hasTrack || items[i].Width != 0 || items[i].Height != 0 {
					continue
				}
				if fields[fieldWidth] {
					items[i].Width = row.track.Width
				}
				if fields[fieldHeight] {
					items[i].Height = row.track.Height
				}
				if fields[fieldIsHD] {
					items[i].IsHD = isHDVideo(row.track)
				}
			}
		}
	}
}

type listFileRow struct {
	count    int
	track    models.VideoTrack
	hasTrack bool
}
