package handlers

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// watchTonightSectionFetcher provides access to live Continue Watching
// and Next Up data for the Watch Tonight handler.
type watchTonightSectionFetcher interface {
	FetchNextUpItems(ctx context.Context, userID int, profileID string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter, limit int) ([]*models.MediaItem, map[string]sections.SectionItemMeta, error)
	FilterDroppedProgress(ctx context.Context, userID int, profileID string, entries []userstore.WatchProgress) ([]userstore.WatchProgress, error)
}

type watchTonightItemResponse struct {
	sectionItemResponse
	WatchTonightSource string `json:"watch_tonight_source"`
}

type watchTonightResponse struct {
	Items  []watchTonightItemResponse `json:"items"`
	IsCold bool                       `json:"is_cold"`
}

// WatchTonightView is the Watch Tonight list as the v1 handler renders it.
type WatchTonightView = watchTonightResponse

// WatchTonightItemView is one Watch Tonight card: a section card plus the
// source it came from.
type WatchTonightItemView = watchTonightItemResponse

// Watch Tonight ranks titles in progress first, then next episodes, then
// recommendations, whose scores are at most 1.
const (
	baseCWScore     = 2.00 // in-progress items
	baseNextUpScore = 1.50 // next-up items
	// recommendedBoost is how much of its recommendation score an in-progress
	// or next-up item that is also recommended adds to its base score. It is
	// too small to lift a next-up item over one in progress.
	recommendedBoost  = 0.10
	watchTonightLimit = 5
)

// WatchTonight is the Watch Tonight seam: the merged, boosted and enriched
// list the v1 and v2 handlers both answer. limit must already be validated.
func (h *RecommendationsHandler) WatchTonight(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter, limit int) (WatchTonightView, error) {
	return h.watchTonight(ctx, userID, profileID, filter, limit, false)
}

// watchTonight is WatchTonight. With emptyOnFetchError, a failed item lookup
// answers the list without items instead of an error, as the frozen v1 route
// always has.
func (h *RecommendationsHandler) watchTonight(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter, limit int, emptyOnFetchError bool) (WatchTonightView, error) {
	// The reader and the filter below each leave out what the profile
	// watched; read that once. Each Continue Watching page and Next Up leave
	// out the series the profile dropped; read those once too.
	ctx = recommendations.WithSignalMemo(catalog.WithDroppedSeriesMemo(ctx))

	// Fan out: recommendation candidates + live CW/Next-Up in parallel.
	var (
		recResult recommendations.WatchTonightResult
		recErr    error

		cwItems     []scoredCWItem
		nextUpItems []scoredCWItem
		liveErr     error
	)

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		if h.reader != nil {
			recResult, recErr = h.reader.GetWatchTonight(ctx, userID, profileID, limit*3, filter)
		}
	}()

	go func() {
		defer wg.Done()
		cwItems, nextUpItems, liveErr = h.fetchLiveCWAndNextUp(ctx, userID, profileID, filter, limit, false)
	}()

	wg.Wait()

	if recErr != nil {
		slog.ErrorContext(ctx, "WatchTonight: recommendations fetch failed", "component", "api", "user_id", userID, "error", recErr)
		return WatchTonightView{}, recommendationsUnavailable("Failed to fetch recommendations")
	}
	if liveErr != nil {
		slog.WarnContext(ctx, "WatchTonight: live suggestions incomplete", "component", "api", "user_id", userID, "error", liveErr)
	}

	// Filter out already-watched and low-rated items from rec candidates.
	recResult.Items = h.filterRecommendations(ctx, userID, profileID, recResult.Items)

	// Build taste set from recommendation items for boost lookups.
	tasteSet := make(map[string]struct{}, len(recResult.Items))
	for _, item := range recResult.Items {
		tasteSet[item.MediaItemID] = struct{}{}
	}

	// Merge everything into a single scored list.
	byID := make(map[string]mergedItem, len(recResult.Items)+len(cwItems)+len(nextUpItems))

	// Insert recommendation items first, keeping the reader's order.
	for i, item := range recResult.Items {
		byID[item.MediaItemID] = mergedItem{
			scored:  item,
			source:  "recommendation",
			recRank: i,
		}
	}

	// Overlay CW items — these should always rank highly since the user
	// actively started watching them.
	for _, cw := range cwItems {
		existing, exists := byID[cw.contentID]
		if exists {
			// Item is in both CW and recommendations.
			existing.scored.Score = baseCWScore + recommendedBoost*existing.scored.Score
			existing.source = "continue_watching"
			existing.meta = &cw.meta
			byID[cw.contentID] = existing
		} else {
			// Item is in CW only — still high priority.
			byID[cw.contentID] = mergedItem{
				scored: recommendations.ScoredItem{
					MediaItemID: cw.contentID,
					Score:       baseCWScore,
					Reason:      "continue_watching",
				},
				source:  "continue_watching",
				meta:    &cw.meta,
				recRank: len(recResult.Items),
			}
		}
	}

	// Overlay Next-Up items — next episode of something the user watched.
	for _, nu := range nextUpItems {
		existing, exists := byID[nu.contentID]
		if exists {
			if existing.source != "continue_watching" {
				// Item is in both next-up and recommendations.
				existing.scored.Score = baseNextUpScore + recommendedBoost*existing.scored.Score
				existing.source = "next_up"
				existing.meta = &nu.meta
				byID[nu.contentID] = existing
			}
			// CW wins over next-up for same item
		} else {
			// Item is in next-up only — still high priority.
			byID[nu.contentID] = mergedItem{
				scored: recommendations.ScoredItem{
					MediaItemID: nu.contentID,
					Score:       baseNextUpScore,
					Reason:      "next_up",
				},
				source:  "next_up",
				meta:    &nu.meta,
				recRank: len(recResult.Items),
			}
		}
	}

	// Sort and trim.
	merged := make([]mergedItem, 0, len(byID))
	for _, m := range byID {
		merged = append(merged, m)
	}
	slices.SortStableFunc(merged, compareWatchTonight)
	if len(merged) > limit {
		merged = merged[:limit]
	}

	// Collect content IDs for enrichment.
	contentIDs := make([]string, len(merged))
	for i, m := range merged {
		contentIDs[i] = m.scored.MediaItemID
	}

	// Enrich with full media item details.
	resp := watchTonightResponse{
		Items:  make([]watchTonightItemResponse, 0, len(merged)),
		IsCold: recResult.IsCold && len(cwItems) == 0 && len(nextUpItems) == 0,
	}

	enriched, err := h.enrichItems(ctx, userID, profileID, filter, contentIDs)
	if err != nil {
		slog.WarnContext(ctx, "WatchTonight: item details failed", "component", "api", "user_id", userID, "profile_id", profileID, "error", err)
		if emptyOnFetchError {
			return resp, nil
		}
		return WatchTonightView{}, recommendationsUnavailable("Failed to fetch item details")
	}

	artwork := h.featuredCardArtwork(ctx, enriched.items, filter.Artwork())
	for _, m := range merged {
		mi, ok := enriched.items[m.scored.MediaItemID]
		if !ok || mi == nil {
			continue
		}

		item := h.buildSectionItem(mi, enriched.overlays, enriched.states, artwork[mi.ContentID])
		item.ItemSource = m.source

		// Apply CW/Next-Up metadata (position, duration, progress).
		if m.meta != nil {
			item.PositionSeconds = m.meta.PositionSeconds
			item.DurationSeconds = m.meta.DurationSeconds
			item.ProgressUpdatedAt = m.meta.ProgressUpdatedAt
			if m.meta.SeriesID != nil {
				item.SeriesID = *m.meta.SeriesID
			}
			if m.meta.SeriesTitle != "" {
				item.SeriesTitle = m.meta.SeriesTitle
			}
			if m.meta.SeasonNumber != nil {
				item.SeasonNumber = m.meta.SeasonNumber
			}
			if m.meta.EpisodeNumber != nil {
				item.EpisodeNumber = m.meta.EpisodeNumber
			}
		}

		// Fill in episode metadata from the enrichment step for items that came
		// through the episodes table (CW/Next-Up episodes).
		if epMeta, ok := enriched.episodeMeta[m.scored.MediaItemID]; ok {
			if epMeta.SeriesID != nil && item.SeriesID == "" {
				item.SeriesID = *epMeta.SeriesID
			}
			if epMeta.SeriesTitle != "" && item.SeriesTitle == "" {
				item.SeriesTitle = epMeta.SeriesTitle
			}
			if epMeta.SeasonNumber != nil && item.SeasonNumber == nil {
				item.SeasonNumber = epMeta.SeasonNumber
			}
			if epMeta.EpisodeNumber != nil && item.EpisodeNumber == nil {
				item.EpisodeNumber = epMeta.EpisodeNumber
			}
			item.applyEpisodeCardMeta(&epMeta)
		}

		resp.Items = append(resp.Items, watchTonightItemResponse{
			sectionItemResponse: item,
			WatchTonightSource:  m.source,
		})
	}

	if liveErr != nil && len(resp.Items) == 0 && !emptyOnFetchError {
		return WatchTonightView{}, recommendationsUnavailable("Failed to fetch recommendations")
	}
	return resp, nil
}

type mergedItem struct {
	scored recommendations.ScoredItem
	source string // "continue_watching", "next_up", "recommendation"
	meta   *sections.SectionItemMeta
	// recRank is the item's place in the reader's list; items not in it
	// share the rank after the last.
	recRank int
}

// compareWatchTonight orders Watch Tonight's merged items: highest score
// first. Equal scores, such as every Continue Watching or Next Up item the
// recommendations do not hold, go most recent activity first (progress for
// Continue Watching; for Next Up the time its row ranks by, the last watch
// or, with new releases first, a later release), then in the reader's
// order, then by content ID, so every read answers the same list.
func compareWatchTonight(a, b mergedItem) int {
	if c := cmp.Compare(b.scored.Score, a.scored.Score); c != 0 {
		return c
	}
	if c := b.activityAt().Compare(a.activityAt()); c != 0 {
		return c
	}
	if c := cmp.Compare(a.recRank, b.recRank); c != 0 {
		return c
	}
	return strings.Compare(a.scored.MediaItemID, b.scored.MediaItemID)
}

// activityAt is when the profile last acted on the item's Continue Watching
// or Next Up entry; zero for a recommendation only.
func (m mergedItem) activityAt() time.Time {
	if m.meta == nil {
		return time.Time{}
	}
	return m.meta.SortTimestamp
}

type scoredCWItem struct {
	contentID string
	meta      sections.SectionItemMeta
}

// watchTonightProgressMaxPages bounds how many in-progress pages Watch Tonight
// reads to fill its Continue Watching half after dropped series are removed.
const watchTonightProgressMaxPages = 5

// progressPageLister pages a profile's watch progress. userstore.UserStore
// satisfies it.
type progressPageLister interface {
	ListProgress(ctx context.Context, profileID, status string, limit, offset int) ([]userstore.WatchProgress, error)
}

// liveContinueWatchingProgress reads past dropped series and unavailable
// titles until the page fills, the store runs out, or we hit the page cap.
func (h *RecommendationsHandler) liveContinueWatchingProgress(ctx context.Context, store progressPageLister, userID int, profileID string, filter catalog.AccessFilter, limit int) ([]userstore.WatchProgress, error) {
	if limit <= 0 {
		return nil, nil
	}
	var kept []userstore.WatchProgress
	// Offset pages over a live, updated_at-ordered source can repeat a row
	// that a concurrent write or a timestamp tie moved across a boundary.
	seen := make(map[string]struct{}, limit)
	for page := 0; page < watchTonightProgressMaxPages && len(kept) < limit; page++ {
		entries, err := store.ListProgress(ctx, profileID, "in_progress", limit, page*limit)
		if err != nil {
			return kept, err
		}
		raw := len(entries)
		if h.WatchTonightFetcher != nil && raw > 0 {
			filtered, dropErr := h.WatchTonightFetcher.FilterDroppedProgress(ctx, userID, profileID, entries)
			if dropErr != nil {
				slog.WarnContext(ctx, "WatchTonight: dropped-series filter failed", "component", "api", "user_id", userID, "error", dropErr)
			} else {
				entries = filtered
			}
		}
		// Even a short page can displace a playable Next Up card when the
		// sources are ranked together. Only rank entries we could verify.
		var visible map[string]*models.MediaItem
		if h.Fetcher != nil && len(entries) > 0 {
			ids := make([]string, len(entries))
			for i, entry := range entries {
				ids[i] = entry.MediaItemID
			}
			items, _, err := h.watchTonightItems(ctx, filter, ids)
			if err != nil {
				return kept, err
			}
			visible = items.items
		}
		for _, entry := range entries {
			if visible != nil && visible[entry.MediaItemID] == nil {
				continue
			}
			if _, dup := seen[entry.MediaItemID]; dup {
				continue
			}
			seen[entry.MediaItemID] = struct{}{}
			kept = append(kept, entry)
		}
		if raw < limit {
			break
		}
	}
	if len(kept) > limit {
		kept = kept[:limit]
	}
	return kept, nil
}

// fetchLiveCWAndNextUp fetches live Continue Watching and Next Up items from the user store.
func (h *RecommendationsHandler) fetchLiveCWAndNextUp(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter, limit int, requireCompleteProgress bool) (cwItems, nextUpItems []scoredCWItem, err error) {
	if h.storeProvider == nil || userID <= 0 || profileID == "" {
		return nil, nil, nil
	}

	// Fetch in-progress items from user store.
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, nil, err
	}

	// The ranked list can use earlier pages and Next Up after a failed
	// progress read. Swipe cards need the error to avoid a false final page.
	progressEntries, progressErr := h.liveContinueWatchingProgress(ctx, store, userID, profileID, filter, limit)
	if progressErr != nil && requireCompleteProgress {
		return nil, nil, progressErr
	}

	for _, entry := range progressEntries {
		position := entry.PositionSeconds
		duration := entry.DurationSeconds
		updatedAt := entry.UpdatedAt
		// Stores that keep only the whole-second string leave
		// UpdatedAtTime zero.
		progressAt := entry.UpdatedAtTime
		if progressAt.IsZero() {
			progressAt, _ = time.Parse(time.RFC3339, entry.UpdatedAt)
		}
		cwItems = append(cwItems, scoredCWItem{
			contentID: entry.MediaItemID,
			meta: sections.SectionItemMeta{
				PositionSeconds:   &position,
				DurationSeconds:   &duration,
				ProgressUpdatedAt: &updatedAt,
				ItemSource:        "in_progress",
				SortTimestamp:     progressAt,
			},
		})
	}

	// Fetch next-up items.
	if h.WatchTonightFetcher != nil {
		nuItems, nuMeta, nuErr := h.WatchTonightFetcher.FetchNextUpItems(ctx, userID, profileID, nil, nil, filter, limit)
		if nuErr != nil {
			slog.WarnContext(ctx, "WatchTonight: next-up fetch failed", "component", "api", "user_id", userID, "error", nuErr)
		} else {
			for _, item := range nuItems {
				meta, ok := nuMeta[item.ContentID]
				if !ok {
					continue
				}
				nextUpItems = append(nextUpItems, scoredCWItem{
					contentID: item.ContentID,
					meta:      meta,
				})
			}
		}
	}

	return cwItems, nextUpItems, progressErr
}

// watchTonightEnrichment is what enrichItems loads for a set of content IDs.
// An ID missing from items is one the viewer cannot see or that no longer
// exists.
type watchTonightEnrichment struct {
	items       map[string]*models.MediaItem
	overlays    map[string]*models.OverlaySummary
	states      map[string]*itemUserStateResponse
	episodeMeta map[string]sections.SectionItemMeta
}

func (h *RecommendationsHandler) watchTonightItems(ctx context.Context, filter catalog.AccessFilter, contentIDs []string) (watchTonightEnrichment, []*models.MediaItem, error) {
	var out watchTonightEnrichment
	if h.Fetcher == nil || len(contentIDs) == 0 {
		return out, nil, nil
	}

	// Fetch movies/series from media_items table.
	mediaItems, err := h.Fetcher.FetchItemsByContentIDs(ctx, contentIDs, filter)
	if err != nil {
		return out, nil, fmt.Errorf("fetch items: %w", err)
	}

	out.items = make(map[string]*models.MediaItem, len(mediaItems)*2)
	for _, mi := range mediaItems {
		out.items[mi.ContentID] = mi
	}

	// Also fetch episodes — CW/Next-Up content IDs are typically episode IDs.
	episodeItems, epMeta, err := h.Fetcher.FetchPresentEpisodesByContentIDs(ctx, contentIDs, filter)
	if err != nil {
		return out, nil, fmt.Errorf("fetch episodes: %w", err)
	}
	for _, item := range episodeItems {
		out.items[item.ContentID] = item
	}
	out.episodeMeta = epMeta
	return out, append(mediaItems, episodeItems...), nil
}

// enrichItems fetches full MediaItem objects, overlay summaries, and user states
// for the given content IDs. Handles both movies/series (from media_items) and
// episodes (from episodes table) since CW/Next-Up items are episode content IDs.
// A failed item or episode lookup is an error: answering without the items
// would look like an empty list. Overlays and user states are decorations and
// degrade to absent.
func (h *RecommendationsHandler) enrichItems(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter, contentIDs []string) (watchTonightEnrichment, error) {
	out, mediaItems, err := h.watchTonightItems(ctx, filter, contentIDs)
	if err != nil || len(out.items) == 0 {
		return out, err
	}

	overlays, err := h.Fetcher.ListOverlaySummaries(ctx, contentIDs, filter)
	if err != nil {
		slog.WarnContext(ctx, "WatchTonight: overlay summaries failed", "component", "api", "error", err)
	} else {
		out.overlays = overlays
	}

	if h.storeProvider != nil {
		store, storeErr := h.storeProvider.ForUser(ctx, userID)
		if storeErr == nil && store != nil {
			states, stateErr := resolveItemUserStatesWithOptions(ctx, store, profileID, h.EpisodeRepo, mediaItems, itemUserStateOptions{
				UserID:             userID,
				EbookProgressStore: h.EbookProgress,
			})
			if stateErr == nil {
				out.states = states
			}
		}
	}

	return out, nil
}

// buildSectionItem constructs a sectionItemResponse from a MediaItem with its
// resolved artwork (see featuredCardArtwork) and overlay/state lookups.
func (h *RecommendationsHandler) buildSectionItem(mi *models.MediaItem, overlayMap map[string]*models.OverlaySummary, stateMap map[string]*itemUserStateResponse, urls sectionItemImageURLs) sectionItemResponse {
	item := sectionItemFromMediaItem(mi)
	item.PosterURL, item.BackdropURL, item.LogoURL = urls.posterURL, urls.backdropURL, urls.logoURL
	item.ParentArtwork = episodeParentArtworkView(mi.ParentArtwork, urls.parents)
	if overlayMap != nil {
		item.OverlaySummary = overlayMap[mi.ContentID]
	}
	if stateMap != nil {
		item.UserState = stateMap[mi.ContentID]
	}
	return item
}

// Card is the section card the Watch Tonight item wraps.
func (i watchTonightItemResponse) Card() SectionItemView { return i.sectionItemResponse }

// NewWatchTonightItemView wraps a card with its Watch Tonight source; the
// v2 tests build views with it since the embedded card is unexported.
func NewWatchTonightItemView(card SectionItemView, source string) WatchTonightItemView {
	return watchTonightItemResponse{sectionItemResponse: card, WatchTonightSource: source}
}
