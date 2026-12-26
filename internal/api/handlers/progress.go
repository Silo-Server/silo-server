package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/clientclock"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
)

const syncProgressStatusError = "error"

// ProgressLibraryLookup resolves which progress items belong to a library.
type ProgressLibraryLookup interface {
	GetItemsInFolder(ctx context.Context, contentIDs []string, folderID int) (map[string]bool, error)
	FilterProgressWriteIDs(ctx context.Context, ids []string, scope access.Scope) (map[string]bool, error)
	FilterListedContentIDs(ctx context.Context, ids []string, scope access.Scope) (map[string]bool, error)
	// FilterAccessibleContentIDs returns the subset of contentIDs the viewer
	// may access given their library scope and content-rating ceiling.
	FilterAccessibleContentIDs(ctx context.Context, contentIDs []string, allowedFolderIDs, disabledFolderIDs []int, limits access.MaturityLimits) (map[string]bool, error)
}

// ProgressEpisodeLookup finds the episodes among content IDs, so a progress
// event can name an episode's series.
type ProgressEpisodeLookup interface {
	GetByIDs(ctx context.Context, contentIDs []string) ([]*models.Episode, error)
}

// ProgressHandler handles watch progress and sync endpoints.
type ProgressHandler struct {
	storeProvider   userstore.UserStoreProvider
	LibraryLookup   ProgressLibraryLookup
	EpisodeLookup   ProgressEpisodeLookup
	SettingsRepo    PlaybackSettingsReader
	EventsHub       *evt.Hub
	signalsNotifier SignalsChangedNotifier
	// CompletionObserver hears about each item a write marks watched; it
	// takes a finished movie off the watchlist. Optional.
	CompletionObserver watchstate.CompletionObserver
	// Books tells a book, which has no progress of its own, from its editions.
	Books *BookEditions
}

// NewProgressHandler creates a new ProgressHandler.
func NewProgressHandler(provider userstore.UserStoreProvider) *ProgressHandler {
	return &ProgressHandler{storeProvider: provider}
}

// SetSignalsChangedNotifier configures where changes to a profile's
// recommendation signals are reported. Without it they are not reported.
func (h *ProgressHandler) SetSignalsChangedNotifier(notifier SignalsChangedNotifier) {
	h.signalsNotifier = notifier
}

// --- Request/Response types ---

type syncProgressResultItem struct {
	FailureStatus int    `json:"-"`
	MediaItemID   string `json:"media_item_id"`
	Status        string `json:"status"`
	Error         string `json:"error,omitempty"`
}

// --- Handler methods ---

// ProgressQuery is the status listing's filter and window.
type ProgressQuery struct {
	Status    string
	LibraryID int
	Limit     int
	Offset    int
}

// ListProgress is the status/offset listing v1 GET /progress (without
// ?since=) serves: the store window, then the viewer access and library
// filters. A failure is an *APIError.
func (h *ProgressHandler) ListProgress(ctx context.Context, userID int, profileID string, q ProgressQuery) ([]userstore.WatchProgress, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	return h.listProgressFrom(ctx, store, profileID, q)
}

// maxProgressRefillBatch caps one store read in ListProgressPage's refill
// loop, and with it the IDs one access-filter query checks.
const maxProgressRefillBatch = 1000

// ListProgressPage is the keyset listing v2 listProgress serves: up to limit
// rows the viewer may see, in the requested library, ordered by
// (updated_at DESC, media_item_id DESC) and strictly after the key; the bool
// reports whether at least one more matching row follows. A failure is an
// *APIError.
//
// The store cannot apply the access and library filters, so a store batch of
// limit+1 rows can shrink after filterProgress. The loop keeps fetching the
// next batch (after the last RAW row, filtered or not) until it holds limit+1
// matches or the store runs dry, so has_more is decided on matching rows, not
// on the raw batch. The caller's next cursor is the key of the last EMITTED
// row; because the store resumes strictly after that key, rows filtered out
// between two emitted rows are simply re-read and re-dropped on the next
// page, which costs a little work and never skips or repeats a match. The
// loop is bounded by the profile's own progress rows (its personal data).
// Rows the filters drop can still be most of them (removed titles, or IDs a
// client wrote that never named a catalog item), so each refill doubles the
// batch up to maxProgressRefillBatch: a long run of dropped rows costs a few
// large queries, not a query pair per limit+1 rows.
func (h *ProgressHandler) ListProgressPage(ctx context.Context, userID int, profileID string, status string, libraryID int, after *userstore.ProgressKey, limit int) ([]userstore.WatchProgress, bool, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	want := limit + 1
	size := want
	matches := make([]userstore.WatchProgress, 0, want)
	for len(matches) < want {
		batch, err := store.ListProgressPage(ctx, profileID, status, after, size)
		if err != nil {
			return nil, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to list progress")
		}
		kept, err := h.filterProgress(ctx, batch, libraryID, true)
		if err != nil {
			return nil, false, err
		}
		matches = append(matches, kept...)
		if len(batch) < size {
			break
		}
		last := batch[len(batch)-1]
		after = &userstore.ProgressKey{UpdatedAt: last.UpdatedAt, MediaItemID: last.MediaItemID}
		size = max(want, min(size*2, maxProgressRefillBatch))
	}
	if len(matches) > limit {
		return matches[:limit], true, nil
	}
	return matches, false, nil
}

func (h *ProgressHandler) listProgressFrom(ctx context.Context, store userstore.UserStore, profileID string, q ProgressQuery) ([]userstore.WatchProgress, error) {
	entries, err := store.ListProgress(ctx, profileID, q.Status, q.Limit, q.Offset)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list progress")
	}
	return h.filterProgress(ctx, entries, q.LibraryID, false)
}

// filterProgress drops the rows the viewer may not see, then the rows outside
// the requested library. everyViewer is the v2 listing's rule; the frozen v1
// listings keep checking restricted viewers only, because their offset pages
// fetch no replacement for a dropped row and would come back short.
func (h *ProgressHandler) filterProgress(ctx context.Context, entries []userstore.WatchProgress, libraryID int, everyViewer bool) ([]userstore.WatchProgress, error) {
	var err error
	// Drop entries the viewer can't open before they reach the client, or the
	// client fans out per-item detail fetches that 404: a dead Continue
	// Watching tile it cannot clear. That covers items outside a restricted
	// profile's scope (e.g. an XXX title) and, with everyViewer, removed
	// titles: deleting an item leaves its progress rows behind. Bootstrap pages
	// use the same listing rule. Uploads use the detail access rule.
	scope, ok := access.GetScope(ctx)
	if everyViewer || (ok && (scope.AllowedLibraryIDs != nil || len(scope.DisabledLibraryIDs) > 0 || scope.Active())) {
		if h.LibraryLookup == nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to apply access filter")
		}
		entries, err = filterProgressEntriesByAccess(ctx, entries, scope, h.LibraryLookup, everyViewer)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to apply access filter")
		}
	}

	if libraryID > 0 {
		if h.LibraryLookup == nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to apply library filter")
		}
		entries, err = filterProgressEntriesByLibrary(ctx, entries, libraryID, h.LibraryLookup)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to apply library filter")
		}
	}
	return entries, nil
}

// progressContentIDs collects the media item IDs from a progress slice.
func progressContentIDs(entries []userstore.WatchProgress) []string {
	contentIDs := make([]string, 0, len(entries))
	for _, entry := range entries {
		contentIDs = append(contentIDs, entry.MediaItemID)
	}
	return contentIDs
}

// keepAccessibleEntries returns, in order, the entries whose media item ID maps
// to true in accessible.
func keepAccessibleEntries(entries []userstore.WatchProgress, accessible map[string]bool) []userstore.WatchProgress {
	filtered := make([]userstore.WatchProgress, 0, len(entries))
	for _, entry := range entries {
		if accessible[entry.MediaItemID] {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func filterProgressEntriesByLibrary(
	ctx context.Context,
	entries []userstore.WatchProgress,
	libraryID int,
	lookup ProgressLibraryLookup,
) ([]userstore.WatchProgress, error) {
	if len(entries) == 0 {
		return entries, nil
	}

	allowed, err := lookup.GetItemsInFolder(ctx, progressContentIDs(entries), libraryID)
	if err != nil {
		return nil, err
	}

	return keepAccessibleEntries(entries, allowed), nil
}

// filterProgressEntriesByAccess removes progress entries whose item falls
// outside the viewer's access scope (allowed/disabled libraries and the
// content-rating ceiling).
func filterProgressEntriesByAccess(
	ctx context.Context,
	entries []userstore.WatchProgress,
	scope access.Scope,
	lookup ProgressLibraryLookup,
	listed bool,
) ([]userstore.WatchProgress, error) {
	if len(entries) == 0 {
		return entries, nil
	}

	ids := progressContentIDs(entries)
	var accessible map[string]bool
	var err error
	if listed {
		accessible, err = lookup.FilterListedContentIDs(ctx, ids, scope)
	} else {
		accessible, err = lookup.FilterAccessibleContentIDs(ctx, ids, scope.AllowedLibraryIDs, scope.DisabledLibraryIDs, scope.MaturityLimits)
	}
	if err != nil {
		return nil, err
	}

	return keepAccessibleEntries(entries, accessible), nil
}

// ProgressSyncUpdate is one progress write of a sync batch.
type ProgressSyncUpdate struct {
	// CheckAccess enables the native v2 per-item visibility gate; v1 keeps its frozen behavior.
	CheckAccess    bool
	MediaItemID    string
	Position       float64
	Duration       float64
	ForceOverwrite bool
	// UpdatedAt is the client event time of an offline-queued item; nil
	// for a live write.
	UpdatedAt *time.Time
	// invalidUpdatedAt marks a v1 wire value that did not parse; the item is
	// answered as an error rather than written.
	invalidUpdatedAt bool
}

// ProgressSyncResultView is the per-item answer of a sync batch.
type ProgressSyncResultView = syncProgressResultItem

// SyncProgress applies a batch of progress writes for the profile and
// answers one result per item, in order. A failed write is an error result,
// never a failed batch; only a store that cannot be opened fails the whole
// call. The v1 handler and the v2 operation share it.
func (h *ProgressHandler) SyncProgress(ctx context.Context, userID int, profileID string, updates []ProgressSyncUpdate) ([]ProgressSyncResultView, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}

	// Resolve visibility before writes using the same viewer scope as progress reads.
	var checkedIDs []string
	for _, item := range updates {
		if item.CheckAccess {
			checkedIDs = append(checkedIDs, item.MediaItemID)
		}
	}
	var accessible map[string]bool
	if len(checkedIDs) > 0 {
		if h.LibraryLookup == nil {
			return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Catalog access is unavailable")
		}
		scope, ok := access.GetScope(ctx)
		if !ok {
			return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Viewer access is unavailable")
		}
		// Bind the detail check to the profile receiving this batch.
		scope.UserID, scope.ProfileID = userID, profileID
		accessible, err = h.LibraryLookup.FilterProgressWriteIDs(ctx, checkedIDs, scope)
		if err != nil {
			return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Catalog access is unavailable")
		}
	}
	books, err := h.Books.editionsOf(ctx, checkedIDs)
	if err != nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Catalog access is unavailable")
	}
	thresholds := userstore.ThresholdsFromSettings(ctx, h.SettingsRepo)

	// The progress a write replaces tells whether it turns the item watched and
	// whether it can change recommendations. One read for the batch: a device
	// that was offline sends up to 100 items.
	itemIDs := make([]string, len(updates))
	for i, item := range updates {
		itemIDs[i] = item.MediaItemID
	}
	progress, progressErr := store.ListProgressByMediaItems(ctx, profileID, itemIDs)
	if progressErr != nil {
		slog.WarnContext(ctx, "read progress before sync", "component", "api", "profile_id", profileID, "error", progressErr)
	}
	if progress == nil {
		progress = make(map[string]userstore.WatchProgress, len(updates))
	}

	results := make([]syncProgressResultItem, 0, len(updates))
	hadSuccessfulUpdate := false
	signalsChanged := false
	var newlyWatched []string

	for _, item := range updates {
		result := syncProgressResultItem{
			MediaItemID: item.MediaItemID,
		}

		if item.CheckAccess && !accessible[item.MediaItemID] {
			result.Status = syncProgressStatusError
			result.Error = "catalog item not found"
			result.FailureStatus = http.StatusNotFound
			results = append(results, result)
			continue
		}
		if len(books[item.MediaItemID]) > 0 {
			result.Status = syncProgressStatusError
			result.Error = "media_item_id is a book"
			result.FailureStatus = http.StatusUnprocessableEntity
			results = append(results, result)
			continue
		}
		if item.MediaItemID == "" {
			result.Status = syncProgressStatusError
			result.Error = "media_item_id is required"
			results = append(results, result)
			continue
		}
		if item.invalidUpdatedAt {
			result.Status = syncProgressStatusError
			result.Error = "updated_at must be RFC3339"
			results = append(results, result)
			continue
		}

		pos, watched, skip := userstore.ResolveProgressState(item.Position, item.Duration, thresholds)
		now := time.Now()
		eventAt := now
		var updateErr error
		applied := !skip
		switch {
		case item.UpdatedAt != nil:
			// Offline-queued event: clamp the client event time and merge
			// last-write-wins on the bounded event_at. synced_seq (the cursor) is
			// stamped server-side; completion still comes from the threshold logic,
			// never the timestamp alone.
			client := item.UpdatedAt.UTC()
			eventAt = clientclock.Clamp(client, now)
			if !client.IsZero() && clientclock.TooFarAhead(client, now) {
				slog.WarnContext(ctx, "clamped future-dated progress event time", "component", "api",
					"profile_id", profileID, "media_item_id", item.MediaItemID)
			}
			if !skip {
				applied, updateErr = store.SetProgressIfNewer(ctx, profileID, item.MediaItemID, pos, item.Duration, watched, eventAt)
				if updateErr == nil && !applied && watched {
					// Another device has newer progress. Its position stays,
					// but finishing the item still counts: the client drops the
					// event on success, and nothing else records it.
					applied, updateErr = store.LatchCompletion(ctx, profileID, item.MediaItemID, eventAt)
				}
			}
		case item.ForceOverwrite:
			updateErr = store.SetProgress(ctx, profileID, item.MediaItemID, item.Position, item.Duration, thresholds)
		default:
			updateErr = store.UpdateProgress(ctx, profileID, item.MediaItemID, item.Position, item.Duration, thresholds)
		}

		if updateErr != nil {
			result.Status = syncProgressStatusError
			result.Error = "failed to update progress"
		} else {
			result.Status = "ok"
			hadSuccessfulUpdate = true
			if applied {
				before := progress[item.MediaItemID]
				after := userstore.WatchProgress{
					PositionSeconds: pos,
					DurationSeconds: item.Duration,
					Completed:       watched || before.Completed, // a position never unwatches
					UpdatedAt:       eventAt.Format(time.RFC3339Nano),
				}
				// Only a write that turns the item watched reports the watch: a
				// retried final snapshot must not take a re-added movie off the
				// watchlist again.
				if after.Completed && !before.Completed && h.CompletionObserver != nil {
					newlyWatched = append(newlyWatched, item.MediaItemID)
				}
				if progressErr != nil || recommendations.ProgressChangesSignals(before, after, now) {
					signalsChanged = true
				}
				progress[item.MediaItemID] = after // the batch can hold the item again
			}
		}

		results = append(results, result)
	}
	// One report for the batch, so the observer looks up its items together.
	if len(newlyWatched) > 0 {
		h.CompletionObserver.HandleWatchedCompleted(ctx, userID, profileID, newlyWatched)
	}

	// Players save their position here every few seconds. Rebuilding the
	// profile's recommendations costs far more than the save, so only a write
	// that can change them asks for it.
	if signalsChanged {
		notifySignalsChanged(ctx, h.signalsNotifier, userID, profileID)
	}
	if hadSuccessfulUpdate {
		var published, checked []string
		for i, item := range updates {
			if item.CheckAccess && results[i].Status != "ok" {
				continue
			}
			if item.MediaItemID == "" {
				continue
			}
			published = append(published, item.MediaItemID)
			if item.CheckAccess {
				checked = append(checked, item.MediaItemID)
			}
		}
		seriesByEpisode := h.episodeSeries(ctx, published, checked)
		for _, id := range published {
			publishUserStateEvent(
				ctx,
				h.EventsHub,
				userID,
				profileID,
				id,
				seriesByEpisode[id],
				userStateChangeProgress,
				userStateEventState{},
			)
		}
	}

	return results, nil
}

// episodeSeries maps the episodes among contentIDs to their series, so a
// client that hasn't cached an episode can still refresh its series and
// seasons (#796). Without a lookup, or if it fails, events go out without a
// series, as before.
//
// A series is named only for an episode the viewer may see: one in checked,
// which the sync already filtered, or one the viewer's scope allows. The v1
// sync writes unchecked IDs as given, and naming their series would tell a
// restricted profile which series an out-of-scope episode belongs to.
func (h *ProgressHandler) episodeSeries(ctx context.Context, contentIDs, checked []string) map[string]string {
	if h.EventsHub == nil || h.EpisodeLookup == nil || len(contentIDs) == 0 {
		return nil
	}
	visible := make(map[string]bool, len(contentIDs))
	for _, id := range checked {
		visible[id] = true
	}
	var unchecked []string
	for _, id := range contentIDs {
		if !visible[id] {
			unchecked = append(unchecked, id)
		}
	}
	h.markInScope(ctx, unchecked, visible)
	ids := make([]string, 0, len(visible))
	for _, id := range contentIDs {
		if visible[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	episodes, err := h.EpisodeLookup.GetByIDs(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "look up progress events' series", "component", "api", "error", err)
		return nil
	}
	series := make(map[string]string, len(episodes))
	for _, episode := range episodes {
		if episode != nil && episode.SeriesID != "" {
			series[episode.ContentID] = episode.SeriesID
		}
	}
	return series
}

// markInScope marks the ids the viewer's scope allows as visible. Without a
// scope or a library lookup, none are; on a lookup error, the ones it did
// return are.
func (h *ProgressHandler) markInScope(ctx context.Context, ids []string, visible map[string]bool) {
	if len(ids) == 0 || h.LibraryLookup == nil {
		return
	}
	scope, ok := access.GetScope(ctx)
	if !ok {
		return
	}
	allowed, err := h.LibraryLookup.FilterAccessibleContentIDs(ctx, ids, scope.AllowedLibraryIDs, scope.DisabledLibraryIDs, scope.MaturityLimits)
	if err != nil {
		slog.WarnContext(ctx, "check progress events' series access", "component", "api", "error", err)
	}
	for id, ok := range allowed {
		if ok {
			visible[id] = true
		}
	}
}
