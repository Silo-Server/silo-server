package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Catalog item seams: the profile-scoped catalog browse and item reads the
// v1 handlers and the v2 operations share. Each takes the caller as an
// ItemViewer (resolved access filter plus declared profile), returns the
// view the v1 handler writes verbatim, and reports failure as an *APIError
// carrying the v1 status and message. A canceled request context is
// returned as-is so the caller can stay silent, as v1 does.

// CatalogBrowseView is one page of the catalog browse.
type CatalogBrowseView = catalogResponse

// SearchDiagnosticsView is the per-query search observability object.
type SearchDiagnosticsView = searchDiagnostics

// EffectiveSortView is the order a saved/default sort resolved to.
type EffectiveSortView = effectiveSortResponse

// SortMetricsView is what a sorted listing sorted on.
type SortMetricsView = sortMetricsResponse

// CatalogFiltersView is the facet document of a catalog scope.
type CatalogFiltersView = catalogFiltersResponse

// CatalogFacetSearchView is a v2 facet typeahead answer; see
// catalog.CatalogFacetSearchResult for what each field holds.
type CatalogFacetSearchView = catalog.CatalogFacetSearchResult

// CatalogQueryView is one page of the JSON-body catalog query.
type CatalogQueryView = browseResponse

// CatalogQueryRequest is the JSON-body catalog query.
type CatalogQueryRequest = filterItemsRequest

// AudiobookGroupsView is one page of grouped audiobooks.
type AudiobookGroupsView = audiobookGroupsResponse

// AudiobookGroupView is one author, narrator, or series group.
type AudiobookGroupView = audiobookGroupResponse

// EpisodeView is one episode row.
type EpisodeView = episodeResponse

// EpisodeFileView is one file of an episode row.
type EpisodeFileView = episodeFileResponse

// SeasonView is one season row.
type SeasonView = seasonResponse

// specialsSeasonTitle names season 0.
const specialsSeasonTitle = "Specials"

// Browse answers one page of the catalog: the resolver's page enriched
// into cards, grouped by work when asked.
func (h *CatalogHandler) Browse(ctx context.Context, v ItemViewer, req catalog.CatalogRequest, groupedByWork bool) (CatalogBrowseView, error) {
	if h == nil || h.resolver == nil || h.itemsH == nil {
		return CatalogBrowseView{}, apiError(http.StatusInternalServerError, "internal_error", "Catalog is not configured")
	}
	if req.CursorPaging {
		// A distant window seek may scan a large sorted prefix. Bound the whole
		// resolve/enrichment operation and preserve earlier client cancellation.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	if v.SkipWatchlistPromotion {
		req.SkipWatchlistPromotion = true
	}
	if v.UserID != 0 {
		// A read for another account keeps its search ranking among the
		// caller's own sessions: that account's are capped, and a read on
		// its behalf must not evict the ones its profiles are paging.
		req.SearchSessionAccount = apimw.GetUserID(ctx)
	}
	if groupedByWork {
		result, entries, err := h.resolveGroupedCatalogByWork(ctx, req, v.Access)
		if err != nil {
			return CatalogBrowseView{}, catalogResolveError(ctx, err, true)
		}
		resultItems := groupedCatalogItems(entries)
		items := h.catalogItemResponses(ctx, v, resultItems, catalogSortMetricField(req, result), playableTargetLibraryIDs(req), v.Access)
		for i := range items {
			if i < len(entries) && entries[i].summary != nil {
				applyWorkSummaryToCatalogItem(&items[i], entries[i].summary)
			}
		}
		return catalogBrowseView(result, items), nil
	}
	result, err := h.resolver.Resolve(ctx, req, v.Access)
	if err != nil {
		return CatalogBrowseView{}, catalogResolveError(ctx, err, false)
	}
	items := h.catalogItemResponses(ctx, v, result.Items, catalogSortMetricField(req, result), playableTargetLibraryIDs(req), v.Access)
	return catalogBrowseView(result, items), nil
}

// LetterIndex answers the letter index of a title-ordered query-source
// browse; see catalog.CatalogResolver.LetterIndex.
func (h *CatalogHandler) LetterIndex(ctx context.Context, v ItemViewer, req catalog.CatalogRequest) (catalog.LetterIndex, error) {
	if h == nil || h.resolver == nil {
		return catalog.LetterIndex{}, apiError(http.StatusInternalServerError, "internal_error", "Catalog is not configured")
	}
	// Numbering every match sorts the whole result; bound it like a distant
	// window seek.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	index, err := h.resolver.LetterIndex(ctx, req, v.Access)
	if err != nil {
		return catalog.LetterIndex{}, catalogResolveError(ctx, err, false)
	}
	return index, nil
}

// catalogResolveError keeps grouped and ordinary catalog resolution on the
// same error contract. A grouped search still runs through the bounded
// PostgreSQL path and must report search_timeout rather than hiding a
// deadline behind the generic 500. Superseded live queries cancel their
// request context: there is no client left, so the error passes through
// untouched and the caller writes nothing.
func catalogResolveError(ctx context.Context, err error, groupedByWork bool) error {
	if errors.Is(err, catalog.ErrSearchWindowUnsupported) {
		return apiError(http.StatusNotImplemented, "search_window_unsupported", "The configured search index result window is unsupported")
	}
	if errors.Is(err, catalog.ErrSearchContinuationUnavailable) {
		return apiError(http.StatusServiceUnavailable, "search_continuation_unavailable", "Search continuation storage is unavailable")
	}

	if errors.Is(err, catalog.ErrCatalogStorageUnsupported) {
		return apiError(http.StatusServiceUnavailable, "catalog_storage_unsupported", err.Error())
	}
	if errors.Is(err, catalog.ErrCatalogCursorChanged) {
		return apiError(http.StatusBadRequest, "catalog_cursor_changed", err.Error())
	}
	if errors.Is(err, catalog.ErrInvalidCatalogRequest) {
		return apiError(http.StatusBadRequest, "bad_request", err.Error())
	}
	if errors.Is(err, catalog.ErrCatalogSourceNotFound) {
		return apiError(http.StatusNotFound, "not_found", "Catalog source not found")
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		slog.WarnContext(ctx, "catalog: search deadline exceeded", "component", "api")
		return apiError(http.StatusGatewayTimeout, "search_timeout", "Search took too long and was stopped")
	}
	slog.ErrorContext(ctx, "catalog: resolve failed", "component", "api", "grouped_by_work", groupedByWork, "err_msg", err.Error())
	return apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve catalog")
}

func catalogBrowseView(result *catalog.CatalogResult, items []itemListResponse) CatalogBrowseView {
	for i := range items {
		if progress, ok := result.SectionCardProgress[items[i].ContentID]; ok {
			items[i].ProgressUpdatedAt, items[i].ItemSource = progress.ProgressUpdatedAt, progress.ItemSource
		}
	}
	var snapshot string
	if !result.SnapshotAt.IsZero() {
		snapshot = result.SnapshotAt.Format(time.RFC3339Nano)
	}
	// Search diagnostics are present only when the resolver used a search provider.
	var diag *searchDiagnostics
	if result.Provider != "" {
		diag = &searchDiagnostics{Provider: result.Provider, Mode: result.Mode, SemanticUsed: result.SemanticUsed, FallbackReason: result.FallbackReason, IndexPendingUpdates: result.IndexPendingEvents, ResultWindowLimit: result.ResultWindowLimit, SessionExpiresAt: result.SessionExpiresAt}
	}
	var effectiveSort *effectiveSortResponse
	if field := strings.TrimSpace(result.EffectiveSort.Field); field != "" {
		effectiveSort = &effectiveSortResponse{Field: field, Order: result.EffectiveSort.Order}
	}
	var resolvedSort *catalog.QuerySort
	if result.EffectiveSortResolved {
		resolvedSort = new(result.EffectiveSort)
	}
	return CatalogBrowseView{
		ResolvedSort:      resolvedSort,
		Next:              result.Next,
		CursorScope:       result.CursorScope,
		Total:             result.Total,
		TotalExact:        result.TotalExact,
		HasMore:           result.HasMore,
		Items:             items,
		Snapshot:          snapshot,
		SearchDiagnostics: diag,
		EffectiveSort:     effectiveSort,
	}
}

// Filters answers the facet document of a catalog scope.
func (h *CatalogHandler) Filters(ctx context.Context, v ItemViewer, req catalog.CatalogRequest, includeTechnical bool) (CatalogFiltersView, error) {
	if h == nil || h.resolver == nil || h.itemsH == nil {
		return CatalogFiltersView{}, apiError(http.StatusInternalServerError, "internal_error", "Catalog is not configured")
	}
	filters, err := h.resolver.ListFiltersWithOptions(ctx, req, v.Access, catalog.CatalogFilterOptions{IncludeTechnical: includeTechnical})
	if err != nil {
		if errors.Is(err, catalog.ErrInvalidCatalogRequest) {
			return CatalogFiltersView{}, apiError(http.StatusBadRequest, "bad_request", err.Error())
		}
		return CatalogFiltersView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to list catalog filters")
	}
	view := CatalogFiltersView{
		Genres: filters.Genres, Studios: filters.Studios, Networks: filters.Networks, Countries: filters.Countries,
		OriginalLanguages: filters.OriginalLanguages, ContentRatings: filters.ContentRatings,
		Authors: filters.Authors, Narrators: filters.Narrators, Series: filters.Series,
	}
	if includeTechnical {
		view.Resolutions = &filters.Resolutions
		view.AudioLanguages = &filters.AudioLanguages
		view.SubtitleLanguages = &filters.SubtitleLanguages
	}
	return view, nil
}

// SearchFacet answers a v2 typeahead over one filter facet. limit is
// already validated and clamped by the caller.
func (h *CatalogHandler) SearchFacet(ctx context.Context, v ItemViewer, req catalog.CatalogRequest, facet, q string, limit int) (CatalogFacetSearchView, error) {
	if h == nil || h.resolver == nil || h.itemsH == nil {
		return CatalogFacetSearchView{}, apiError(http.StatusInternalServerError, "internal_error", "Catalog is not configured")
	}
	result, err := h.resolver.SearchFacet(ctx, req, v.Access, facet, q, limit)
	if err != nil {
		return CatalogFacetSearchView{}, facetSearchError(err)
	}
	return *result, nil
}

// facetSearchError maps a facet typeahead failure to its API error.
func facetSearchError(err error) error {
	if errors.Is(err, catalog.ErrInvalidCatalogRequest) {
		return apiError(http.StatusBadRequest, "bad_request", err.Error())
	}
	return apiError(http.StatusInternalServerError, "internal_error", "Failed to search catalog facet")
}

// AudiobookGroups answers one page of authors, narrators, or series of an
// audiobook library with aggregate stats and cover-stack posters. The query
// is already validated by the caller.
func (h *CatalogHandler) AudiobookGroups(ctx context.Context, v ItemViewer, query catalog.AudiobookGroupsQuery) (AudiobookGroupsView, error) {
	if h == nil || h.itemsH == nil || h.itemsH.browseRepo == nil {
		return AudiobookGroupsView{}, apiError(http.StatusInternalServerError, "internal_error", "Catalog is not configured")
	}
	if query.CursorPaging {
		if h.itemsH.storeProvider == nil {
			return AudiobookGroupsView{}, catalogResolveError(ctx, catalog.ErrCatalogStorageUnsupported, false)
		}
		store, err := h.itemsH.storeProvider.ForUser(ctx, v.Access.UserID)
		if err != nil {
			return AudiobookGroupsView{}, catalogResolveError(ctx, err, false)
		}
		if !userstore.HasCatalogSQLState(store) {
			return AudiobookGroupsView{}, catalogResolveError(ctx, catalog.ErrCatalogStorageUnsupported, false)
		}
	}
	result, err := catalog.ListAudiobookGroups(ctx, h.itemsH.browseRepo.Pool(), query, v.Access)
	if err != nil {
		if query.CursorPaging {
			return AudiobookGroupsView{}, catalogResolveError(ctx, err, false)
		}
		return AudiobookGroupsView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to list audiobook groups")
	}
	return h.audiobookGroupsView(ctx, result, v.Access), nil
}

// ItemDetail answers the full detail of one item, a synthetic season
// included, enriched with the viewer's state.
func (h *CatalogResourceHandler) ItemDetail(ctx context.Context, v ItemViewer, id string) (*catalog.ItemDetail, error) {
	// Neither view carries playback previews, and only curators see folder
	// paths, so the detail leaves out what the response would drop.
	curates := h.items.canViewFilePaths(ctx, v)
	detail, err := h.items.detailSvc.GetItemDetailWithOptions(ctx, id, v.Access, catalog.ItemDetailOptions{SkipPlaybackPreviews: true, SkipFolderPaths: !curates})
	if err != nil {
		if isNotFound(err) {
			syntheticDetail, syntheticErr := h.syntheticSeasonDetail(ctx, v, id)
			if syntheticErr != nil {
				if isNotFound(syntheticErr) {
					return nil, apiError(http.StatusNotFound, "not_found", "Item not found")
				}
				return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to get item detail")
			}
			h.enrichItemDetail(ctx, v, syntheticDetail, curates)
			h.items.maybeRequestStaleDetailMetadataRefresh(ctx, syntheticDetail)
			return syntheticDetail, nil
		}
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to get item detail")
	}
	// A curator's Edit Metadata form starts from these tags and saves the
	// whole list, so a detail that silently left them out would let the
	// next save erase them. A viewer the curation lookup refused gets none
	// and no tag field.
	if curates {
		if err := h.items.detailSvc.AttachCustomTags(ctx, detail); err != nil {
			slog.ErrorContext(ctx, "catalog: reading custom tags failed", "component", "api", "content_id", detail.ContentID, "error", err)
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to get item detail")
		}
	}
	h.enrichItemDetail(ctx, v, detail, curates)
	h.items.maybeRequestStaleDetailMetadataRefresh(ctx, detail)
	return detail, nil
}

// ItemVersions answers the file versions of one item; a synthetic season
// has none. File paths and names are stripped for viewers without file-path
// visibility.
func (h *CatalogResourceHandler) ItemVersions(ctx context.Context, v ItemViewer, id string) ([]catalog.FileVersion, error) {
	opts := catalog.ItemVersionsOptions{HideFileIdentity: !h.items.CanViewFilePaths(ctx)}
	versions, err := h.items.detailSvc.GetItemVersionsWithOptions(ctx, id, v.Access, opts)
	if err != nil {
		if isNotFound(err) {
			if _, _, ok := parseSyntheticSeasonID(id); ok {
				return []catalog.FileVersion{}, nil
			}
			return nil, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to get item versions")
	}
	return versions, nil
}

// MangaFiles answers the local file listing of a manga series: folder paths
// plus per-chapter file rows. Paths are stripped for viewers without
// file-path visibility, matching ItemVersions; names and sizes remain.
func (h *CatalogResourceHandler) MangaFiles(ctx context.Context, v ItemViewer, id string) (*catalog.MangaSeriesFiles, error) {
	files, err := h.items.detailSvc.GetMangaChapterFiles(ctx, id, v.Access)
	if err != nil {
		if isNotFound(err) {
			return nil, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to get manga files")
	}
	if !h.items.CanViewFilePaths(ctx) {
		files.FolderPaths = nil
		for i := range files.Files {
			files.Files[i].FilePath = ""
		}
	}
	return files, nil
}

// ItemEpisodes answers the episodes of one season item, stored or synthetic.
func (h *CatalogResourceHandler) ItemEpisodes(ctx context.Context, v ItemViewer, id string) ([]EpisodeView, error) {
	const failed = "Failed to list item episodes"
	if h.items.seasonRepo == nil {
		return nil, apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	season, err := h.items.seasonRepo.GetByID(ctx, id)
	if err != nil {
		if !errors.Is(err, catalog.ErrSeasonNotFound) {
			return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
		}
		seriesID, seasonNum, ok := parseSyntheticSeasonID(id)
		if !ok {
			return nil, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		if err := h.ensureSeriesVisible(ctx, v, seriesID, failed); err != nil {
			return nil, err
		}
		episodes, err := h.items.episodeRepo.ListBySeason(ctx, seriesID, seasonNum)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
		}
		if len(episodes) == 0 {
			return nil, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		return h.items.buildEpisodeResponses(ctx, v, episodes), nil
	}
	if err := h.ensureSeriesVisible(ctx, v, season.SeriesID, failed); err != nil {
		return nil, err
	}
	episodes, err := h.items.episodeRepo.ListBySeasonID(ctx, season.ContentID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	h.items.maybeRequestStaleSeasonMetadataRefresh(ctx, season.ContentID, episodes)
	return h.items.buildEpisodeResponses(ctx, v, episodes), nil
}

// ItemUnavailableEpisodes answers the listed, dated episodes of a stored
// season item that no library has a file for: the ones still to air and the
// aired ones still missing. The client tells them apart by its own date. A
// synthetic season has no provider listing, so it has none.
func (h *CatalogResourceHandler) ItemUnavailableEpisodes(ctx context.Context, v ItemViewer, id string) ([]EpisodeView, error) {
	const failed = "Failed to list unavailable episodes"
	if h.items.seasonRepo == nil {
		return nil, apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	season, err := h.items.seasonRepo.GetByID(ctx, id)
	if errors.Is(err, catalog.ErrSeasonNotFound) {
		return []EpisodeView{}, h.ensureSyntheticSeasonVisible(ctx, v, id, failed)
	}
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	if err := h.ensureSeriesVisible(ctx, v, season.SeriesID, failed); err != nil {
		return nil, err
	}
	episodes, err := h.items.episodeRepo.ListFilelessBySeasonID(ctx, season.ContentID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	return h.items.buildEpisodeResponses(ctx, v, episodes), nil
}

// SeasonRequestTitle keeps the visible series identity separate from its
// numbering. Follows refer to the title even when its seasons cannot be requested.
func (h *CatalogResourceHandler) SeasonRequestTitle(ctx context.Context, v ItemViewer, id string) (mediarequests.SeasonRequestTitle, error) {
	const failed = "Failed to read the season's request state"
	if h.items.seasonRepo == nil {
		return mediarequests.SeasonRequestTitle{}, apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	var seriesID string
	var number int
	season, err := h.items.seasonRepo.GetByID(ctx, id)
	switch {
	case err == nil:
		if err := h.ensureSeriesVisible(ctx, v, season.SeriesID, failed); err != nil {
			return mediarequests.SeasonRequestTitle{}, err
		}
		seriesID, number = season.SeriesID, season.SeasonNumber
	case errors.Is(err, catalog.ErrSeasonNotFound):
		if err := h.ensureSyntheticSeasonVisible(ctx, v, id, failed); err != nil {
			return mediarequests.SeasonRequestTitle{}, err
		}
		seriesID, number, _ = parseSyntheticSeasonID(id)
	default:
		return mediarequests.SeasonRequestTitle{}, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	series, err := h.items.itemRepo.GetByID(ctx, seriesID)
	if err != nil {
		if isNotFound(err) {
			return mediarequests.SeasonRequestTitle{}, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		return mediarequests.SeasonRequestTitle{}, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	out := mediarequests.SeasonRequestTitle{SeriesContentID: seriesID, Season: number, Title: series.Title}
	if season != nil {
		out.SeasonContentID = season.ContentID
	}
	out.Order, err = h.items.itemRepo.SeasonRequestOrder(ctx, seriesID, h.DefaultEpisodeProvider)
	if err != nil {
		return mediarequests.SeasonRequestTitle{}, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	out.SetProviderIDs(series.TmdbID, series.TvdbID, series.ImdbID)
	if series.Year > 0 {
		year := series.Year
		out.Year = &year
	}
	return out, nil
}

// ensureSyntheticSeasonVisible checks a season ID with no season row: a
// synthetic season ID of a series the viewer can see, with an episode in a
// library.
func (h *CatalogResourceHandler) ensureSyntheticSeasonVisible(ctx context.Context, v ItemViewer, id, failed string) error {
	seriesID, number, ok := parseSyntheticSeasonID(id)
	if !ok {
		return apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	if err := h.ensureSeriesVisible(ctx, v, seriesID, failed); err != nil {
		return err
	}
	return h.ensureSyntheticSeasonExists(ctx, seriesID, number, failed)
}

// ensureSyntheticSeasonExists answers 404 for a synthetic season ID whose
// season has no episodes, as item detail does (syntheticSeasonDetail).
func (h *CatalogResourceHandler) ensureSyntheticSeasonExists(ctx context.Context, seriesID string, number int, failed string) error {
	episodes, err := h.items.episodeRepo.ListBySeason(ctx, seriesID, number)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	if len(episodes) == 0 {
		return apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	return nil
}

// ensureSeriesVisible is the access and presentation-library check every
// series-scoped read runs first; failed names the 500 message of the caller.
func (h *CatalogResourceHandler) ensureSeriesVisible(ctx context.Context, v ItemViewer, seriesID, failed string) error {
	if err := h.items.itemRepo.EnsureAccessible(ctx, seriesID, v.Access); err != nil {
		if isNotFound(err) {
			return apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		return apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	if err := h.items.ensurePresentationLibraryAccess(ctx, seriesID, v.Access); err != nil {
		if isNotFound(err) {
			return apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		return apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	return nil
}

// SeriesSeasons answers the seasons of a series with their episode rollups,
// with optional poster artwork.
func (h *CatalogResourceHandler) SeriesSeasons(ctx context.Context, v ItemViewer, id string, includeArtwork bool) ([]SeasonView, error) {
	return h.seriesSeasons(ctx, v, id, includeArtwork)
}

// seriesSeasons is SeriesSeasons with the season-list artwork switch. A
// text-only selector passes includeArtwork=false to skip every poster URL
// signature and thumbhash; the remaining metadata is unchanged.
func (h *CatalogResourceHandler) seriesSeasons(ctx context.Context, v ItemViewer, id string, includeArtwork bool) ([]SeasonView, error) {
	const failed = "Failed to list seasons"
	if err := h.ensureSeriesVisible(ctx, v, id, failed); err != nil {
		return nil, err
	}
	filter := v.Access
	if h.items.seasonRepo != nil {
		seasons, err := h.items.seasonRepo.ListBySeries(ctx, id)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
		}
		if len(seasons) > 0 {
			if h.items.detailSvc != nil {
				if localized, locErr := h.items.detailSvc.LocalizeSeasonModels(ctx, seasons, filter); locErr == nil && len(localized) == len(seasons) {
					seasons = localized
				}
			}
			episodeCounts, userData, err := h.items.seriesSeasonRollups(ctx, v, id)
			if err != nil {
				return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
			}

			// Sign every season poster in one batch instead of resolving each
			// season again; a text-only selector skips the batch entirely.
			var posterURLs map[string]catalog.ResolvedImageURL
			if includeArtwork && h.items.detailSvc != nil {
				paths := make([]string, 0, len(seasons))
				for _, season := range seasons {
					if episodeCounts[season.SeasonNumber] > 0 && season.PosterPath != "" {
						paths = append(paths, sizedPosterPath(season.PosterPath, filter.ImageSizeFor(imagesize.SlotPoster)))
					}
				}
				posterURLs = h.items.detailSvc.PresignURLsWithExpiry(ctx, paths, requestVariantHint("featured", filter.ImageSizeFor(imagesize.SlotPoster)))
			}
			resp := make([]seasonResponse, 0, len(seasons))
			for _, s := range seasons {
				episodeCount := episodeCounts[s.SeasonNumber]
				if episodeCount == 0 {
					continue
				}
				// Construct metadata without resolving each season again.
				season := *s
				season.PosterPath = ""
				if !includeArtwork {
					season.PosterThumbhash = ""
				}
				sr := h.items.localizedSeasonResponse(ctx, v, &season, episodeCount, userData[s.SeasonNumber], filter.ImageSizeFor(imagesize.SlotPoster))
				sr.PosterURL = posterURLs[sizedPosterPath(s.PosterPath, filter.ImageSizeFor(imagesize.SlotPoster))].URL
				resp = append(resp, sr)
			}
			h.items.enrichSeasonPlayTargets(ctx, v, id, resp)
			if v.IncludeCardAvailability {
				h.items.attachSeasonListAvailability(ctx, filter, id, resp)
			}
			return resp, nil
		}
	}
	summaries, err := h.items.episodeRepo.ListSeasons(ctx, id)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	resp := make([]seasonResponse, 0, len(summaries))
	for _, s := range summaries {
		title := "Season " + strconv.Itoa(s.SeasonNumber)
		if s.SeasonNumber == 0 {
			title = specialsSeasonTitle
		}
		episodes, err := h.items.episodeRepo.ListBySeason(ctx, id, s.SeasonNumber)
		if filter.HasQualityCeiling() {
			if err == nil {
				episodes, err = h.items.episodeRepo.WithinQualityCeiling(ctx, episodes, filter)
			}
			if err != nil {
				return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
			}
			if len(episodes) == 0 {
				continue
			}
			s.EpisodeCount = len(episodes)
		}
		resp = append(resp, seasonResponse{
			ContentID:    fmt.Sprintf("%s-S%02d", id, s.SeasonNumber),
			SeasonNumber: s.SeasonNumber,
			IsSpecials:   s.SeasonNumber == 0,
			EpisodeCount: s.EpisodeCount,
			Title:        title,
			UserData:     h.items.getAggregateUserData(ctx, v, episodes),
		})
	}
	h.items.enrichSeasonPlayTargets(ctx, v, id, resp)
	if v.IncludeCardAvailability {
		h.items.attachSeasonListAvailability(ctx, filter, id, resp)
	}
	return resp, nil
}

// SeriesSeason answers one season of a series by number.
func (h *CatalogResourceHandler) SeriesSeason(ctx context.Context, v ItemViewer, id string, num int) (SeasonView, error) {
	const failed = "Failed to get season"
	if err := h.ensureSeriesVisible(ctx, v, id, failed); err != nil {
		return SeasonView{}, err
	}
	if h.items.seasonRepo != nil {
		season, err := h.items.seasonRepo.GetBySeriesAndNumber(ctx, id, num)
		switch {
		case err == nil:
			episodes, err := h.items.episodeRepo.ListBySeasonID(ctx, season.ContentID)
			if err != nil {
				return SeasonView{}, apiError(http.StatusInternalServerError, "internal_error", failed)
			}
			// The SQL rollup groups by season row, so it answers only when
			// the episodes are linked to this row. The by-number fallback
			// for unlinked episodes folds their progress instead.
			var userData *catalog.SeasonUserData
			rolledUp := false
			if len(episodes) > 0 {
				userData, rolledUp = h.items.parentRollupUserData(ctx, v, "season", season.ContentID)
			} else {
				episodes, err = h.items.episodeRepo.ListBySeason(ctx, id, season.SeasonNumber)
				if err != nil {
					return SeasonView{}, apiError(http.StatusInternalServerError, "internal_error", failed)
				}
			}
			h.items.maybeRequestStaleSeasonMetadataRefresh(ctx, season.ContentID, episodes)
			episodes, err = h.items.episodeRepo.WithinQualityCeiling(ctx, episodes, v.Access)
			if err != nil {
				return SeasonView{}, apiError(http.StatusInternalServerError, "internal_error", failed)
			}
			if !rolledUp {
				userData = h.items.getAggregateUserData(ctx, v, episodes)
			}
			resp := h.items.toSeasonResponseFromEpisodes(ctx, v, id, season, episodes, userData, v.Access.ImageSizeFor(imagesize.SlotPoster))
			h.items.resolveSeasonPlayTarget(ctx, v, id, &resp)
			return h.withSeasonAvailability(ctx, v, id, resp), nil
		case !errors.Is(err, catalog.ErrSeasonNotFound):
			return SeasonView{}, apiError(http.StatusInternalServerError, "internal_error", failed)
		}
	}
	episodes, err := h.items.episodeRepo.ListBySeason(ctx, id, num)
	if err != nil {
		return SeasonView{}, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	if len(episodes) == 0 {
		return SeasonView{}, apiError(http.StatusNotFound, "not_found", "Season not found")
	}
	episodes, err = h.items.episodeRepo.WithinQualityCeiling(ctx, episodes, v.Access)
	if err != nil {
		return SeasonView{}, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	title := "Season " + strconv.Itoa(num)
	if num == 0 {
		title = specialsSeasonTitle
	}
	resp := seasonResponse{
		ContentID:    fmt.Sprintf("%s-S%02d", id, num),
		SeasonNumber: num,
		IsSpecials:   num == 0,
		Title:        title,
		EpisodeCount: len(episodes),
		UserData:     h.items.getAggregateUserData(ctx, v, episodes),
	}
	h.items.resolveSeasonPlayTarget(ctx, v, id, &resp)
	return h.withSeasonAvailability(ctx, v, id, resp), nil
}

// withSeasonAvailability fills Availability the same way the season list does,
// so opening one season keeps the badge the collection already showed. It is a
// no-op for v1 viewers: Availability is json:"-" there.
func (h *CatalogResourceHandler) withSeasonAvailability(ctx context.Context, v ItemViewer, seriesID string, season seasonResponse) seasonResponse {
	if !v.IncludeCardAvailability {
		return season
	}
	seasons := []seasonResponse{season}
	h.items.attachSeasonListAvailability(ctx, v.Access, seriesID, seasons)
	return seasons[0]
}

// SeasonEpisodes answers the episodes of a series' season by number.
func (h *CatalogResourceHandler) SeasonEpisodes(ctx context.Context, v ItemViewer, id string, num int) ([]EpisodeView, error) {
	const failed = "Failed to list episodes"
	if err := h.ensureSeriesVisible(ctx, v, id, failed); err != nil {
		return nil, err
	}
	episodes, err := h.items.episodeRepo.ListBySeason(ctx, id, num)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", failed)
	}
	if h.items.seasonRepo != nil {
		if season, seasonErr := h.items.seasonRepo.GetBySeriesAndNumber(ctx, id, num); seasonErr == nil && season != nil {
			h.items.maybeRequestStaleSeasonMetadataRefresh(ctx, season.ContentID, episodes)
		}
	}
	return h.items.buildEpisodeResponses(ctx, v, episodes), nil
}

func (h *CatalogHandler) SearchContinuationCapabilities(ctx context.Context) (catalog.SearchContinuationCapabilities, error) {
	if h == nil || h.resolver == nil {
		return catalog.SearchContinuationCapabilities{}, apiError(http.StatusServiceUnavailable, "dependency_unavailable", "Catalog is not configured")
	}
	result, err := h.resolver.SearchContinuationCapabilities(ctx)
	if err != nil {
		return result, catalogResolveError(ctx, err, false)
	}
	return result, nil
}
