package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations"
)

// Recommendation seams: the profile-scoped /recommendations reads the v1
// handlers and the v2 operations share. Each returns the view the v1 handler
// writes verbatim and, on failure, an *APIError. The *Cards variants render
// the scored identifiers the engine answers with into the section cards the
// discover and section reads already build, so a v2 listing is the same card
// surface as discover rather than a list of bare identifiers.

// DiscoverView is the discover page: its rows with their cards.
type DiscoverView = discoverResponse

// DiscoverRowView is one recommendation row with its cards.
type DiscoverRowView = discoverRowResponse

// SectionDetailView is one recommendation section in full.
type SectionDetailView = sectionDetailResponse

const (
	recommendationsDefaultLimit = 20
	// discoverClusterRowType is the row type of every taste-cluster row,
	// including the main For You row.
	discoverClusterRowType = "cluster"
)

func recommendationsUnavailable(message string) *APIError {
	return apiError(http.StatusInternalServerError, "internal_error", message)
}

// BecauseWatched answers "because you watched {item}" candidates the viewer
// can see, minus the profile's watched and low-rated items. An unavailable
// engine, and an anchor the viewer cannot see, answer an empty list.
func (h *RecommendationsHandler) BecauseWatched(ctx context.Context, userID int, profileID, itemID string, limit int, filter catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	if h.engineUnavailable() {
		return []recommendations.ScoredItem{}, nil
	}
	if limit <= 0 {
		limit = recommendationsDefaultLimit
	}
	limit = min(limit, recommendations.MaxRowReadLimit)
	visible, err := h.anchorVisible(ctx, itemID, filter)
	if err != nil {
		return nil, err
	}
	if !visible {
		return []recommendations.ScoredItem{}, nil
	}
	items, err := h.engine.BecauseYouWatched(ctx, userID, profileID, itemID, limit, filter)
	if err != nil {
		slog.WarnContext(ctx, "BecauseWatched failed", "component", "api", "user_id", userID, "profile_id", profileID, "item_id", itemID, "error", err)
		return nil, recommendationsUnavailable("Failed to fetch recommendations")
	}
	items = h.filterRecommendations(ctx, userID, profileID, items)
	if items == nil {
		items = []recommendations.ScoredItem{}
	}
	return h.excludeWatchedRecommendations(ctx, userID, profileID, items), nil
}

// ForYouMain answers the profile's main For You row; nil when the reader is
// not wired or has nothing cached yet.
func (h *RecommendationsHandler) ForYouMain(ctx context.Context, userID int, profileID string, limit int, filter catalog.AccessFilter) (*recommendations.ForYouRow, error) {
	if h.reader == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = recommendationsDefaultLimit
	}
	row, err := h.reader.GetForYouMain(ctx, userID, profileID, limit, filter)
	if err != nil {
		slog.ErrorContext(ctx, "ForYouMain failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return nil, recommendationsUnavailable("Failed to fetch recommendations")
	}
	return row, nil
}

// ForYouRows answers the profile's For You rows; empty, never nil.
func (h *RecommendationsHandler) ForYouRows(ctx context.Context, userID int, profileID string, limit int, filter catalog.AccessFilter) ([]recommendations.ForYouRow, error) {
	if h.reader == nil {
		return []recommendations.ForYouRow{}, nil
	}
	if limit <= 0 {
		limit = recommendationsDefaultLimit
	}
	rows, err := h.reader.GetForYouRows(ctx, userID, profileID, limit, filter)
	if err != nil {
		slog.ErrorContext(ctx, "ForYouRows failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return nil, recommendationsUnavailable("Failed to fetch recommendations")
	}
	if rows == nil {
		rows = []recommendations.ForYouRow{}
	}
	return rows, nil
}

// PopularItems answers up to limit of the server-wide popular items of the
// last days that the viewer can see and the profile has not watched. Unlike
// the cached Popular row, a title one account watched counts.
func (h *RecommendationsHandler) PopularItems(ctx context.Context, userID int, profileID string, days, limit int, filter catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	items, err := h.visibleListItems(ctx, userID, profileID, limit, filter, func(n int) ([]recommendations.ScoredItem, error) {
		return h.recsRepo.GetPopularItems(ctx, days, 1, n)
	})
	if err != nil {
		slog.WarnContext(ctx, "PopularItems failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return nil, recommendationsUnavailable("Failed to fetch popular items")
	}
	return items, nil
}

// liveListMaxRead bounds how deep a live list reads to fill its limit with
// titles the viewer can see.
const liveListMaxRead = 1000

// visibleListItems reads a server-wide list with read(n), n rows at a time,
// and keeps the titles the viewer can see and the profile has neither watched
// nor marked Not interested.
// The list is filtered after its LIMIT, so it reads deeper until limit
// titles are kept, the list runs out, or liveListMaxRead rows were read.
func (h *RecommendationsHandler) visibleListItems(ctx context.Context, userID int, profileID string, limit int, filter catalog.AccessFilter, read func(n int) ([]recommendations.ScoredItem, error)) ([]recommendations.ScoredItem, error) {
	watchedSet, err := h.skippedItemIDSet(ctx, userID, profileID)
	if err != nil {
		slog.WarnContext(ctx, "loading the watched set failed; recommendations are not filtered for it", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		watchedSet = nil
	}
	for n := min(limit*3, liveListMaxRead); ; n = min(n*4, liveListMaxRead) {
		items, err := read(n)
		if err != nil {
			return nil, err
		}
		unwatched := make([]recommendations.ScoredItem, 0, len(items))
		for _, item := range items {
			if _, watched := watchedSet[item.MediaItemID]; !watched {
				unwatched = append(unwatched, item)
			}
		}
		kept, err := h.keepAccessible(ctx, unwatched, filter)
		if err != nil {
			return nil, err
		}
		if len(kept) >= limit || len(items) < n || n >= liveListMaxRead {
			return kept[:min(len(kept), limit)], nil
		}
	}
}

// RecentlyAddedItems answers up to limit of the items added in the last
// days that the viewer can see and the profile has not watched.
func (h *RecommendationsHandler) RecentlyAddedItems(ctx context.Context, userID int, profileID string, days, limit int, filter catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	items, err := h.visibleListItems(ctx, userID, profileID, limit, filter, func(n int) ([]recommendations.ScoredItem, error) {
		return h.recsRepo.GetRecentlyAddedItems(ctx, days, n)
	})
	if err != nil {
		slog.WarnContext(ctx, "RecentlyAddedItems failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return nil, recommendationsUnavailable("Failed to fetch recently added items")
	}
	return items, nil
}

// Discover answers the discover page: the cached rows blended with upcoming
// airings and rendered as cards. Rows with no visible card are dropped.
func (h *RecommendationsHandler) Discover(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter) (DiscoverView, error) {
	if h.reader == nil || h.Fetcher == nil {
		return discoverResponse{Rows: []discoverRowResponse{}}, nil
	}
	// The rows and the airings blend both leave out what the profile watched;
	// read that once.
	ctx = recommendations.WithSignalMemo(ctx)
	rows, err := h.reader.GetDiscoverRows(ctx, userID, profileID, recommendationsDefaultLimit, filter)
	if err != nil {
		slog.ErrorContext(ctx, "Discover failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return discoverResponse{}, recommendationsUnavailable("Failed to fetch recommendations")
	}

	discoverRows := discoverRowModelsFromRecommendations(rows)
	discoverRows, upcomingErr := h.blendUpcomingIntoDiscoverRows(ctx, userID, profileID, filter, discoverRows, rows)
	if upcomingErr != nil {
		slog.WarnContext(ctx,
			"Discover: schedule-aware blending unavailable; falling back to legacy rows", "component", "api",
			"user_id", userID,
			"profile_id", profileID,
			"error", upcomingErr,
		)
	}
	if len(discoverRows) == 0 {
		return discoverResponse{Rows: []discoverRowResponse{}}, nil
	}
	rendered, err := h.renderDiscoverRows(ctx, userID, profileID, filter, discoverRows)
	if err != nil {
		return discoverResponse{}, err
	}
	return discoverResponse{Rows: rendered}, nil
}

// Section answers one recommendation row in full. An unknown or empty
// section is an empty row carrying the kind and key asked for.
func (h *RecommendationsHandler) Section(ctx context.Context, userID int, profileID, kind, key string, limit int, filter catalog.AccessFilter) (SectionDetailView, error) {
	if h.reader == nil || h.Fetcher == nil {
		return sectionDetailResponse{}, apiError(http.StatusNotFound, "not_found", "Section not found")
	}
	if limit <= 0 || limit > recommendations.CacheCandidateLimit {
		limit = recommendations.CacheCandidateLimit
	}
	row, err := h.reader.GetSection(ctx, userID, profileID, kind, key, limit, filter)
	if err != nil {
		slog.ErrorContext(ctx,
			"Section failed", "component", "api",
			"user_id", userID,
			"profile_id", profileID,
			"kind", kind,
			"key", key,
			"error", err,
		)
		return sectionDetailResponse{}, recommendationsUnavailable("Failed to fetch section")
	}
	if row == nil {
		return sectionDetailResponse{Kind: kind, Key: key, Items: []sectionItemResponse{}}, nil
	}
	rendered, err := h.renderDiscoverRows(ctx, userID, profileID, filter, []discoverRowModel{{Type: row.Type, Label: row.Label, Items: row.Items}})
	if err != nil {
		return sectionDetailResponse{}, err
	}
	items := []sectionItemResponse{}
	if len(rendered) > 0 {
		items = rendered[0].Items
	}
	return sectionDetailResponse{Kind: kind, Key: key, Type: row.Type, Label: row.Label, Items: items}, nil
}

// renderDiscoverRows loads every row's items once and renders each row's
// cards; a row with no visible card is dropped.
func (h *RecommendationsHandler) renderDiscoverRows(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter, discoverRows []discoverRowModel) ([]discoverRowResponse, error) {
	seen := make(map[string]struct{})
	var allIDs []string
	for _, row := range discoverRows {
		for _, item := range row.Items {
			if _, ok := seen[item.MediaItemID]; ok {
				continue
			}
			seen[item.MediaItemID] = struct{}{}
			allIDs = append(allIDs, item.MediaItemID)
		}
	}
	enrichment, err := h.loadItemEnrichment(ctx, userID, profileID, filter, allIDs)
	if err != nil {
		slog.WarnContext(ctx, "recommendation cards: item details failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return nil, recommendationsUnavailable("Failed to fetch item details")
	}
	artwork := h.featuredCardArtwork(ctx, enrichment.items, filter.Artwork())
	out := make([]discoverRowResponse, 0, len(discoverRows))
	for _, row := range discoverRows {
		kind, key := discoverRowSectionKey(row.Type, row.Label, row.ClusterIndex)
		respRow := discoverRowResponse{
			Type:        row.Type,
			Label:       row.Label,
			SectionKind: kind,
			SectionKey:  key,
			Items:       h.buildSectionItems(ctx, row.Items, enrichment, row.UpcomingEvents, artwork),
		}
		if len(respRow.Items) > 0 {
			out = append(out, respRow)
		}
	}
	return out, nil
}

// cardsOf renders scored identifiers as cards; an identifier the viewer may
// not see, or that no longer exists, is dropped.
func (h *RecommendationsHandler) cardsOf(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter, items []recommendations.ScoredItem) ([]SectionItemView, error) {
	rendered, err := h.renderDiscoverRows(ctx, userID, profileID, filter, []discoverRowModel{{Items: items}})
	if err != nil {
		return nil, err
	}
	if len(rendered) == 0 {
		return []SectionItemView{}, nil
	}
	return rendered[0].Items, nil
}

// BecauseWatchedCards is BecauseWatched rendered as cards.
func (h *RecommendationsHandler) BecauseWatchedCards(ctx context.Context, userID int, profileID, itemID string, limit int, filter catalog.AccessFilter) ([]SectionItemView, error) {
	items, err := h.BecauseWatched(ctx, userID, profileID, itemID, limit, filter)
	if err != nil {
		return nil, err
	}
	return h.cardsOf(ctx, userID, profileID, filter, items)
}

// PopularCards is PopularItems rendered as cards.
func (h *RecommendationsHandler) PopularCards(ctx context.Context, userID int, profileID string, days, limit int, filter catalog.AccessFilter) ([]SectionItemView, error) {
	items, err := h.PopularItems(ctx, userID, profileID, days, limit, filter)
	if err != nil {
		return nil, err
	}
	return h.cardsOf(ctx, userID, profileID, filter, items)
}

// RecentlyAddedCards is RecentlyAddedItems rendered as cards.
func (h *RecommendationsHandler) RecentlyAddedCards(ctx context.Context, userID int, profileID string, days, limit int, filter catalog.AccessFilter) ([]SectionItemView, error) {
	items, err := h.RecentlyAddedItems(ctx, userID, profileID, days, limit, filter)
	if err != nil {
		return nil, err
	}
	return h.cardsOf(ctx, userID, profileID, filter, items)
}

// ForYouMainCards is ForYouMain rendered as a row of cards. A profile with
// no For You row yet gets the row empty rather than absent.
func (h *RecommendationsHandler) ForYouMainCards(ctx context.Context, userID int, profileID string, limit int, filter catalog.AccessFilter) (DiscoverRowView, error) {
	empty := discoverRowResponse{Type: discoverClusterRowType, Label: discoverForYouLabel, SectionKind: recommendations.SectionKindForYouMain, Items: []sectionItemResponse{}}
	row, err := h.ForYouMain(ctx, userID, profileID, limit, filter)
	if err != nil {
		return discoverRowResponse{}, err
	}
	if row == nil {
		return empty, nil
	}
	rendered, err := h.renderDiscoverRows(ctx, userID, profileID, filter, discoverRowModelsFromRecommendations([]recommendations.ForYouRow{*row}))
	if err != nil {
		return discoverRowResponse{}, err
	}
	if len(rendered) == 0 {
		return empty, nil
	}
	return rendered[0], nil
}

// ForYouRowCards is ForYouRows rendered as rows of cards; rows with no
// visible card are dropped.
func (h *RecommendationsHandler) ForYouRowCards(ctx context.Context, userID int, profileID string, limit int, filter catalog.AccessFilter) ([]DiscoverRowView, error) {
	rows, err := h.ForYouRows(ctx, userID, profileID, limit, filter)
	if err != nil {
		return nil, err
	}
	return h.renderDiscoverRows(ctx, userID, profileID, filter, discoverRowModelsFromRecommendations(rows))
}

// SimilarItems answers items similar to itemID for the profile, without the
// titles it marked Not interested; an unavailable engine, and an anchor the
// viewer cannot see, answer an empty list. The engine leaves out
// titles the viewer cannot see before it ranks; v1 filters again with
// keepAccessible and v2 as it renders the cards. withReasons asks the engine
// for each item's connection reason, which v1 answers and the v2 cards do not
// carry.
func (h *RecommendationsHandler) SimilarItems(ctx context.Context, userID int, profileID, itemID string, limit int, filter catalog.AccessFilter, withReasons bool) ([]recommendations.ScoredItem, error) {
	if h.engineUnavailable() {
		return []recommendations.ScoredItem{}, nil
	}
	if limit <= 0 {
		limit = recommendationsDefaultLimit
	}
	visible, err := h.anchorVisible(ctx, itemID, filter)
	if err != nil {
		return nil, err
	}
	if !visible {
		return []recommendations.ScoredItem{}, nil
	}
	similar := h.engine.SimilarItems
	if withReasons {
		similar = h.engine.SimilarItemsWithReasons
	}
	items, err := similar(ctx, userID, profileID, itemID, limit, filter)
	if err != nil {
		slog.WarnContext(ctx, "SimilarItems failed", "component", "api", "item_id", itemID, "error", err)
		return nil, recommendationsUnavailable("Failed to fetch similar items")
	}
	if items == nil {
		items = []recommendations.ScoredItem{}
	}
	return items, nil
}

// SimilarUsersLiked answers what similar profiles liked; an unavailable
// reader answers an empty list.
func (h *RecommendationsHandler) SimilarUsersLiked(ctx context.Context, userID int, profileID string, limit int, filter catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	if h.reader == nil {
		return []recommendations.ScoredItem{}, nil
	}
	if limit <= 0 {
		limit = recommendationsDefaultLimit
	}
	items, err := h.reader.GetSimilarUsersLiked(ctx, userID, profileID, limit, filter)
	if err != nil {
		slog.WarnContext(ctx, "SimilarUsersLiked failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return nil, recommendationsUnavailable("Failed to fetch recommendations")
	}
	if items == nil {
		items = []recommendations.ScoredItem{}
	}
	return items, nil
}

// SimilarCards is SimilarItems rendered as cards for the acting profile.
func (h *RecommendationsHandler) SimilarCards(ctx context.Context, userID int, profileID, itemID string, limit int, filter catalog.AccessFilter) ([]SectionItemView, error) {
	items, err := h.SimilarItems(ctx, userID, profileID, itemID, limit, filter, false)
	if err != nil {
		return nil, err
	}
	return h.cardsOf(ctx, userID, profileID, filter, items)
}

// SimilarUsersCards is SimilarUsersLiked rendered as cards.
func (h *RecommendationsHandler) SimilarUsersCards(ctx context.Context, userID int, profileID string, limit int, filter catalog.AccessFilter) ([]SectionItemView, error) {
	items, err := h.SimilarUsersLiked(ctx, userID, profileID, limit, filter)
	if err != nil {
		return nil, err
	}
	return h.cardsOf(ctx, userID, profileID, filter, items)
}

// TasteProfile answers the profile's taste summary; an unavailable engine,
// a failed read, or a profile without a summary all answer the empty
// summary, as v1 does.
func (h *RecommendationsHandler) TasteProfile(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter) recommendations.TasteProfileSummary {
	if h.engineUnavailable() {
		return emptyTasteProfileSummary()
	}
	summary, err := h.engine.GetTasteProfileSummary(ctx, userID, profileID, filter)
	if err != nil {
		slog.WarnContext(ctx, "TasteProfile failed; answering an empty summary", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return emptyTasteProfileSummary()
	}
	if summary == nil {
		return emptyTasteProfileSummary()
	}
	return *summary
}

// keepAccessible drops the items filter does not admit, keeping their order.
// The v1 lists answer bare identifiers, so they filter here; the v2 card
// renderings filter as they hydrate. Without an access check nothing is shown.
func (h *RecommendationsHandler) keepAccessible(ctx context.Context, items []recommendations.ScoredItem, filter catalog.AccessFilter) ([]recommendations.ScoredItem, error) {
	if len(items) == 0 {
		return items, nil
	}
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.MediaItemID
	}
	accessible, err := h.accessibleItemIDs(ctx, ids, filter)
	if err != nil {
		return nil, err
	}
	kept := make([]recommendations.ScoredItem, 0, len(items))
	for _, item := range items {
		if _, ok := accessible[item.MediaItemID]; ok {
			kept = append(kept, item)
		}
	}
	return kept, nil
}

// anchorVisible reports whether the viewer can see the item a list is
// anchored on. A list anchored on a hidden item answers as one anchored on an
// unknown item does, so it cannot confirm that the item exists or show what
// it resembles. The playback-quality ceiling does not hide an anchor: a movie
// it rules out still opens by ID, and the list it anchors stays under the
// ceiling.
func (h *RecommendationsHandler) anchorVisible(ctx context.Context, itemID string, filter catalog.AccessFilter) (bool, error) {
	accessible, err := h.accessibleItemIDs(ctx, []string{itemID}, filter.ForPersonalRecords())
	if err != nil {
		return false, err
	}
	_, ok := accessible[itemID]
	return ok, nil
}

// accessibleItemIDs is the subset of ids filter admits; with no access check
// wired it is empty.
func (h *RecommendationsHandler) accessibleItemIDs(ctx context.Context, ids []string, filter catalog.AccessFilter) (map[string]struct{}, error) {
	if h.accessibleIDs == nil {
		return map[string]struct{}{}, nil
	}
	accessible, err := h.accessibleIDs.FilterAccessibleItemIDs(ctx, ids, filter)
	if err != nil {
		slog.WarnContext(ctx, "recommendations: access check failed", "component", "api", "user_id", filter.UserID, "profile_id", filter.ProfileID, "error", err)
		return nil, recommendationsUnavailable("Failed to fetch recommendations")
	}
	return accessible, nil
}

// TasteSeedItems answers one offset page of taste-seeding picker cards. The
// candidate window holds only titles filter admits; hydration filters again.
// candidates is how many candidate identifiers the page window held before
// hydration; a window as large as limit means a next page may exist. An
// unwired repository or fetcher answers no cards.
func (h *RecommendationsHandler) TasteSeedItems(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter, limit, offset int) (items []SectionItemView, candidates int, err error) {
	if h.recsRepo == nil || h.Fetcher == nil {
		return []SectionItemView{}, 0, nil
	}
	candidateIDs, err := h.recsRepo.GetTasteSeedCandidates(ctx, filter, limit, offset)
	if err != nil {
		slog.ErrorContext(ctx, "TasteSeedItems: candidate query failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return nil, 0, recommendationsUnavailable("Failed to fetch taste seed candidates")
	}
	if len(candidateIDs) == 0 {
		return []SectionItemView{}, 0, nil
	}
	mediaItems, err := h.Fetcher.FetchItemsByContentIDs(ctx, candidateIDs, filter)
	if err != nil {
		slog.ErrorContext(ctx, "TasteSeedItems: hydrate failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return nil, 0, recommendationsUnavailable("Failed to hydrate taste seed items")
	}
	// Hydration checks current access. A cached title can also have lost
	// its match or poster since it was ranked.
	itemMap := make(map[string]*models.MediaItem, len(mediaItems))
	for _, mi := range mediaItems {
		if mi.Status == "matched" && mi.PosterPath != "" {
			itemMap[mi.ContentID] = mi
		}
	}
	stateMap := h.resolveTasteSeedUserStates(ctx, userID, profileID, mediaItems)
	posters := h.tasteSeedPosterURLs(ctx, mediaItems, filter.Artwork())
	items = make([]SectionItemView, 0, len(candidateIDs))
	for _, id := range candidateIDs {
		mi, ok := itemMap[id]
		if !ok || mi == nil {
			continue
		}
		items = append(items, tasteSeedSectionItem(mi, stateMap, posters[mi.ContentID]))
	}
	return items, len(candidateIDs), nil
}

// SubmitTasteSeed favorites every picked item for the profile and, when
// any was added, refreshes its taste profile and cached rows, waiting a few
// seconds for the refresh so the client's next read shows the picks' effect;
// a slower refresh finishes in the background. All picks must first be visible
// in the acting profile's access-filtered catalog. It answers how many picks
// were newly recorded; an item that fails to record is skipped, not fatal.
// Favouriting is set membership, so a duplicate pick, an item the profile
// already favorited, or a retried submission adds nothing: the store's
// insert is a no-op that the count leaves out, and a submission that added
// nothing refreshes nothing.
func (h *RecommendationsHandler) SubmitTasteSeed(ctx context.Context, userID int, profileID string, itemIDs []string, filter catalog.AccessFilter) (int, error) {
	if h.storeProvider == nil {
		return 0, apiError(http.StatusServiceUnavailable, "unavailable", "User store unavailable")
	}
	if h.Fetcher == nil {
		return 0, recommendationsUnavailable("Catalog unavailable")
	}
	items, err := h.Fetcher.FetchItemsByContentIDs(ctx, itemIDs, filter)
	if err != nil {
		slog.WarnContext(ctx, "TasteSeed: validating picks failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		return 0, recommendationsUnavailable("Failed to validate taste-seed items")
	}
	visible := make(map[string]bool, len(items))
	for _, item := range items {
		visible[item.ContentID] = true
	}
	// Validate the whole submission before recording any favorite. Missing
	// and inaccessible IDs share one answer so hidden catalog data is not exposed.
	for _, id := range itemIDs {
		if !visible[id] {
			return 0, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
	}
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil || store == nil {
		slog.ErrorContext(ctx, "TasteSeed: failed to load user store", "component", "api", "user_id", userID, "error", err)
		return 0, recommendationsUnavailable("Failed to load user store")
	}
	added := 0
	addedAt := time.Now().UTC()
	for _, id := range itemIDs {
		if id == "" {
			continue
		}
		inserted, err := store.AddFavoriteAt(ctx, profileID, id, addedAt)
		if err != nil {
			slog.WarnContext(ctx, "TasteSeed: failed to add favorite", "component", "api", "user_id", userID, "profile_id", profileID, "item_id", id, "error", err)
			continue
		}
		if inserted {
			added++
		}
	}
	if added > 0 && h.RecWorker != nil {
		h.RecWorker.RefreshProfileNow(ctx, userID, profileID)
	}
	return added, nil
}
