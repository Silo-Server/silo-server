package handlers

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type CatalogHandler struct {
	resolver *catalog.CatalogResolver
	itemsH   *ItemsHandler
	boxSets  *catalog.BoxSetRepository
}

func NewCatalogHandler(resolver *catalog.CatalogResolver, itemsH *ItemsHandler) *CatalogHandler {
	return &CatalogHandler{
		resolver: resolver,
		itemsH:   itemsH,
	}
}

type catalogResponse struct {
	ResolvedSort      *catalog.QuerySort   `json:"-"`
	CursorScope       *catalog.QueryCursor `json:"-"`
	Next              *catalog.QueryCursor `json:"-"`
	Total             int                  `json:"total"`
	TotalExact        bool                 `json:"total_exact"`
	HasMore           bool                 `json:"has_more"`
	Items             []itemListResponse   `json:"items"`
	Snapshot          string               `json:"snapshot,omitempty"`
	SearchDiagnostics *searchDiagnostics   `json:"search_diagnostics,omitempty"`
	// EffectiveSort reports the order a collection or personal-list source
	// actually resolved in after saved/default precedence was applied. Omitted
	// for other sources and when the source kept its own order.
	EffectiveSort *effectiveSortResponse `json:"effective_sort,omitempty"`
}

type effectiveSortResponse struct {
	Field string `json:"field"`
	Order string `json:"order"`
}

// searchDiagnostics is an additive, per-query observability object emitted on
// /api/v1/catalog only when a relevance-sorted search actually ran through a
// CatalogSearchProvider. mode/semantic_used reflect POST-downgrade reality
// (a hybrid request that fell back to keyword reports mode="keyword",
// semantic_used=false). fallback_reason and index_pending_updates are omitted
// when empty.
type searchDiagnostics struct {
	ResultWindowLimit   int        `json:"result_window_limit,omitempty"`
	SessionExpiresAt    *time.Time `json:"session_expires_at,omitempty"`
	Provider            string     `json:"provider"`
	Mode                string     `json:"mode"`
	SemanticUsed        bool       `json:"semantic_used"`
	FallbackReason      string     `json:"fallback_reason,omitempty"`
	IndexPendingUpdates int        `json:"index_pending_updates,omitempty"`
}

type catalogFiltersResponse struct {
	Genres            []string  `json:"genres"`
	Studios           []string  `json:"studios"`
	Networks          []string  `json:"networks"`
	Countries         []string  `json:"countries"`
	OriginalLanguages []string  `json:"original_languages"`
	ContentRatings    []string  `json:"content_ratings"`
	Authors           []string  `json:"authors"`
	Narrators         []string  `json:"narrators"`
	Series            []string  `json:"series"`
	Resolutions       *[]string `json:"resolutions,omitempty"`
	AudioLanguages    *[]string `json:"audio_languages,omitempty"`
	SubtitleLanguages *[]string `json:"subtitle_languages,omitempty"`
}

// catalogSortMetricField is the field the returned items are actually ordered
// by. When the request carries no sort, the resolver may still apply a saved or
// default sort and report it as EffectiveSort; sort_metrics has to explain the
// ordering the client received, not the empty one it asked for.
func catalogSortMetricField(req catalog.CatalogRequest, result *catalog.CatalogResult) string {
	if result != nil && strings.TrimSpace(result.EffectiveSort.Field) != "" {
		return catalog.NormalizeQuerySort(result.EffectiveSort).Field
	}
	return catalog.NormalizeQuerySort(req.Query.Sort).Field
}

func playableTargetLibraryIDs(req catalog.CatalogRequest) []int {
	if req.LibraryID > 0 {
		return []int{req.LibraryID}
	}
	return req.Query.LibraryIDs
}

func (h *CatalogHandler) catalogItemResponses(ctx context.Context, v ItemViewer, resultItems []*models.MediaItem, sortField, mediaScope string, libraryIDs []int, accessFilter catalog.AccessFilter) []itemListResponse {
	if mediaScope == itemTypeAudiobook || mediaScope == itemTypeEbook {
		accessFilter.BookFormat = mediaScope
	}
	var (
		localizedItems   []*models.MediaItem
		overlaySummaries map[string]*models.OverlaySummary
		userStates       map[string]*itemUserStateResponse
		episodeMetadata  map[string]episodeBrowseMetadata
		playTargets      map[string]string
		authors          map[string][]string
		positions        map[string]userstore.WatchProgress
		books            map[string]*BookCardView
	)
	var enrichWG sync.WaitGroup
	enrichWG.Go(func() { authors = h.itemsH.listBookAuthors(ctx, resultItems, accessFilter) })
	enrichWG.Go(func() { positions = h.itemsH.listInProgressPositions(ctx, v, resultItems) })
	enrichWG.Go(func() {
		books = h.itemsH.books.bookCards(ctx, resultItems, libraryIDs, accessFilter, h.itemsH.editionProgressStore(ctx, v.accountID(ctx), v.ProfileID))
	})
	enrichWG.Add(5)
	go func() {
		defer enrichWG.Done()
		localizedItems = h.itemsH.localizeItemListModels(ctx, resultItems, accessFilter)
	}()
	go func() {
		defer enrichWG.Done()
		overlaySummaries = h.itemsH.listOverlaySummaries(ctx, resultItems, accessFilter)
	}()
	go func() {
		defer enrichWG.Done()
		userStates = h.itemsH.listItemUserStates(ctx, v, resultItems)
	}()
	go func() {
		defer enrichWG.Done()
		episodeMetadata = h.itemsH.listEpisodeBrowseMetadata(ctx, resultItems)
	}()
	go func() {
		defer enrichWG.Done()
		playTargets = h.itemsH.listPlayableTargets(ctx, v, resultItems, libraryIDs, accessFilter)
	}()
	// Series cards are known here, so their seasons are counted alongside the
	// other lookups rather than after the cards are assembled.
	var countedSeries []string
	var seriesCounts *seriesAvailability
	if h.itemsH != nil && v.IncludeCardAvailability {
		countedSeries = seriesItemIDs(resultItems)
		enrichWG.Go(func() {
			seriesCounts = loadSeriesAvailability(ctx, h.itemsH.itemRepo, accessFilter, countedSeries)
		})
	}
	enrichWG.Wait()

	var (
		imageURLs   map[string]itemListImageURLs
		sortMetrics map[string]*sortMetricsResponse
	)
	store, profileID, _ := h.itemsH.viewerUserStore(ctx, v)
	var responseWG sync.WaitGroup
	responseWG.Add(2)
	go func() {
		defer responseWG.Done()
		imageURLs = h.itemsH.itemListCardImageURLs(ctx, localizedItems, episodeMetadata, accessFilter.Artwork())
	}()
	go func() {
		defer responseWG.Done()
		// Of the items as the viewer may read them: a metric must not tell what
		// the card leaves out.
		sortMetrics = h.itemsH.listSortMetrics(
			ctx,
			localizedItems,
			sortField,
			accessFilter,
			overlaySummaries,
			store,
			v.accountID(ctx),
			profileID,
		)
		h.itemsH.setBookSortMetrics(ctx, localizedItems, sortField, mediaScope, libraryIDs, accessFilter, userStates, sortMetrics)
	}()
	responseWG.Wait()

	items := make([]itemListResponse, 0, len(localizedItems))
	for _, item := range localizedItems {
		if item == nil {
			continue
		}
		resp := itemListResponseShell(item, overlaySummaries[item.ContentID], userStates[item.ContentID])
		// The resolver validated the item's own hint against this profile, so
		// its answer replaces the unvalidated one carried by the item.
		resp.PlayContentID = playTargets[playableTargetKeyForItem(item)]
		if meta, ok := episodeMetadata[item.ContentID]; ok {
			applyEpisodeBrowseMetadata(&resp, meta)
			if item.Type == itemTypeEpisode {
				resp.ParentArtwork = episodeParentArtworkView(meta.ParentArtwork, imageURLs[item.ContentID].parents)
			}
		}
		resp.PosterURL = imageURLs[item.ContentID].posterURL
		resp.BackdropURL = imageURLs[item.ContentID].backdropURL
		resp.LogoURL = imageURLs[item.ContentID].logoURL
		resp.SortMetrics = sortMetrics[item.ContentID]
		resp.Authors = authors[item.ContentID]
		// A card is finished or partway, never both: played wins, as on a
		// book page's related rows.
		if p, ok := positions[item.ContentID]; ok && (resp.UserState == nil || !resp.UserState.Played) {
			resp.PositionSeconds, resp.DurationSeconds = new(p.PositionSeconds), new(p.DurationSeconds)
		}
		resp.applyBookCard(books[item.ContentID])
		items = append(items, resp)
	}
	if h.itemsH != nil && v.IncludeCardAvailability {
		h.itemsH.attachItemListAvailability(ctx, accessFilter, items, countedSeries, seriesCounts)
	}
	return items
}

func applyEpisodeBrowseMetadata(resp *itemListResponse, meta episodeBrowseMetadata) {
	if resp == nil {
		return
	}
	resp.PosterIsEpisodeStill = new(meta.StillPath != "" && resp.posterPath == meta.StillPath)
	resp.BackdropIsEpisodeStill = new(meta.StillPath != "" && resp.backdropPath == meta.StillPath)
	setEpisodeCardIdentity(resp, meta)
	resp.EpisodeLabels = meta.EpisodeLabels
	if meta.EpisodeLabels != "" {
		resp.AirDate = meta.AirDate
	}
}

// setEpisodeCardIdentity names an episode card's series and its numbers.
func setEpisodeCardIdentity(resp *itemListResponse, meta episodeBrowseMetadata) {
	resp.SeriesID = meta.SeriesID
	resp.SeriesTitle = meta.SeriesTitle
	resp.SeasonNumber = meta.SeasonNumber
	resp.EpisodeNumber = meta.EpisodeNumber
}
