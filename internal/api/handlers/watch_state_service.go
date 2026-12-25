package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/watchstate"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// Leaf item types whose progress is per item rather than aggregated.
const (
	itemTypeMovie     = "movie"
	itemTypeEpisode   = "episode"
	itemTypeEbook     = "ebook"
	itemTypeAudiobook = "audiobook"
)

// WatchedStateView is what marking an item watched or unwatched answers:
// the target, the kind it resolved to, and how many leaf items changed.
type WatchedStateView = watchedStateResponse

// WatchDetail resolves the playable detail v1 GET /watch/{id} answers, with
// the profile's progress on a leaf item folded in (none when profileID is
// empty: the route does not require a profile). A series is not directly
// playable (400 invalid_watch_target); an unknown or inaccessible target is
// 404. The v1 handler and the v2 operation share it.
func (h *ItemsHandler) WatchDetail(ctx context.Context, userID int, profileID, contentID string, filter catalog.AccessFilter) (*catalog.WatchDetail, error) {
	detail, err := h.watchDetailRead(ctx, contentID, filter)
	if err != nil {
		return nil, err
	}

	if !h.CanViewFilePaths(ctx) {
		detail.HideFileIdentity()
	}
	if detail.Type == itemTypeMovie || detail.Type == itemTypeEpisode || detail.Type == itemTypeEbook || detail.Type == itemTypeAudiobook {
		h.orderWatchVariants(ctx, userID, profileID, detail, filter)
		detail.Intro, detail.Credits, detail.Recap, detail.Preview = catalog.SelectPlaybackMarkers(
			detail.Versions, detail.PlaybackVariants, filter.SelectedFileID,
			detail.Intro, detail.Credits, detail.Recap, detail.Preview,
		)
	}
	if detail.Type == itemTypeMovie || detail.Type == itemTypeEpisode {
		h.populateWatchMarkers(ctx, detail, filter.SelectedFileID)
	}
	return detail, nil
}

// PlayDetail is WatchDetail for a read that only needs which version Play
// starts and where it resumes, of a movie or episode: the profile's progress
// folded in and the variants ordered for it. It prepares no file, queues no
// work and resolves no marker, which a play does and a read of a title page, on
// every view, must not.
func (h *ItemsHandler) PlayDetail(ctx context.Context, userID int, profileID, contentID string, filter catalog.AccessFilter) (*catalog.WatchDetail, error) {
	filter.OmitWatchPreparation = true
	detail, err := h.watchDetailRead(ctx, contentID, filter)
	if err != nil {
		return nil, err
	}
	h.orderWatchVariants(ctx, userID, profileID, detail, filter)
	return detail, nil
}

// watchDetailRead reads the watch detail of contentID, answering the errors
// WatchDetail does.
func (h *ItemsHandler) watchDetailRead(ctx context.Context, contentID string, filter catalog.AccessFilter) (*catalog.WatchDetail, error) {
	detail, err := h.detailSvc.GetWatchDetail(ctx, contentID, filter)
	switch {
	case err == nil:
		return detail, nil
	case catalog.IsWatchTargetNotPlayable(err):
		return nil, apiError(http.StatusBadRequest, "invalid_watch_target", "Content is not directly playable")
	case isNotFound(err):
		return nil, apiError(http.StatusNotFound, "not_found", "Watch target not found")
	default:
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to get watch detail").WithCause(err)
	}
}

// orderWatchVariants folds the profile's progress on a leaf item into detail
// and orders its playback variants for the profile.
func (h *ItemsHandler) orderWatchVariants(ctx context.Context, userID int, profileID string, detail *catalog.WatchDetail, filter catalog.AccessFilter) {
	detail.UserData = h.leafUserData(ctx, userID, profileID, detail.ContentID, detail.Type)
	applyEffectiveEditionPreference(detail.UserData, &detail.EffectiveVersionEditionKey)
	projectEditionPreference(detail.EditionAliases, detail.UserData, &detail.EffectiveVersionEditionKey)
	catalog.OrderPlaybackVariants(detail.PlaybackVariants, filter.SelectedFileID, detail.EffectiveVersionEditionKey, detail.UserData)
}

func (h *ItemsHandler) populateWatchMarkers(ctx context.Context, detail *catalog.WatchDetail, selectedFileID int) {
	if h.MarkerPopulation == nil || h.MarkerFileResolver == nil || len(detail.Versions) == 0 {
		return
	}
	if selectedFileID == 0 && len(detail.PlaybackVariants) > 0 {
		selectedFileID = detail.PlaybackVariants[0].DefaultFileID
	}
	if selectedFileID == 0 {
		selectedFileID = detail.Versions[0].FileID
	}
	// Only a version returned by the access-filtered detail may cause a lookup.
	var selected *catalog.FileVersion
	for i := range detail.Versions {
		if detail.Versions[i].FileID == selectedFileID {
			selected = &detail.Versions[i]
			break
		}
	}
	if selected == nil {
		return
	}
	file := detail.File(selectedFileID)
	if file == nil {
		var err error
		if file, err = h.MarkerFileResolver.GetByID(ctx, selectedFileID); err != nil {
			slog.WarnContext(ctx, "watch marker file lookup failed", "file_id", selectedFileID, "error", err)
			return
		}
	}
	file = populateFileMarkers(ctx, h.MarkerPopulation, file)
	if file == nil {
		return
	}
	selected.SetMarkers(file)
	if h.MarkerImageURLs != nil {
		selected.MarkerPreviews = catalog.BuildMarkerPreviews(ctx, file, h.MarkerImageURLs.ResolveURLs)
	}
	detail.Intro, detail.Credits, detail.Recap, detail.Preview = selected.Intro, selected.Credits, selected.Recap, selected.Preview
	for i := range detail.PlaybackVariants {
		for j := range detail.PlaybackVariants[i].Parts {
			for k := range detail.PlaybackVariants[i].Parts[j].Versions {
				version := &detail.PlaybackVariants[i].Parts[j].Versions[k]
				if version.FileID == selectedFileID {
					version.SetMarkers(file)
					version.MarkerPreviews = selected.MarkerPreviews
				}
			}
		}
	}
}

// SetWatchedState marks a movie, book, audiobook, ebook, episode, season or
// series watched (played) or unwatched for the profile; a season or series
// expands to its episodes and an ebook's read state lives in the
// reader-progress store. Marking a book marks the edition its play button
// opens, and unmarking it every finished edition. It is the command behind v1
// POST/DELETE /watched/{id} and the v2 operations. recordRewatch lets marking a
// watched movie, episode or audiobook that has a resume position record another
// play; it never applies to a season or series.
//
// The presentation library of filter is the one a book was opened from. With
// ScopeFilesToLibrary its play button opens an edition there. Other items ignore both.
func (h *ItemsHandler) SetWatchedState(ctx context.Context, userID int, profileID, contentID string, played, recordRewatch bool, filter catalog.AccessFilter) (WatchedStateView, error) {
	target, err := h.lookupWatchedTarget(ctx, contentID, filter)
	filter = filter.WithoutPresentationLibrary() // It chose the edition of a book.
	var targetType, seriesID string
	var targets []watchedLeafTarget
	if err == nil && target.Book == nil {
		targetType, seriesID, targets, err = h.resolveWatchedTargets(ctx, target, played, filter)
	}
	if err != nil {
		if isNotFound(err) {
			return WatchedStateView{}, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		return WatchedStateView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to update watched state")
	}
	if !played && h.watchState != nil && (targetType == watchstate.ParentSeries || targetType == watchstate.ParentSeason) {
		ids, err := h.watchState.ParentUnwatchTargets(ctx, userID, profileID, h.episodeRepo, targetType, contentID)
		if err != nil {
			return WatchedStateView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to update watched state")
		}
		for _, id := range ids {
			targets = append(targets, watchedLeafTarget{ContentID: id})
		}
	}

	changed := []string{contentID}
	affected := len(targets)
	switch {
	case target.Book != nil && h.watchState != nil:
		targetType = itemTypeBook
		err = h.setBookWatchedState(ctx, userID, profileID, target.Book, played, recordRewatch, filter)
		affected = len(target.Book.named())
		changed = append(changed, target.Book.named()...)
	case targetType == itemTypeEbook:
		// Ebook read state lives in ebook_reader_progress, not in
		// user_watch_progress/user_watch_history; watch providers do not sync
		// books, so no local watch event is dispatched.
		err = h.setEbookReadState(ctx, userID, profileID, contentID, played, filter)
	case h.watchState == nil:
		return WatchedStateView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	case played:
		err = h.markLeafTargetsWatched(ctx, userID, profileID, targets,
			recordRewatch && (targetType == itemTypeMovie || targetType == itemTypeEpisode || targetType == itemTypeAudiobook))
	default:
		err = h.markLeafTargetsUnwatched(ctx, userID, profileID, targets)
	}
	if err != nil {
		if isNotFound(err) {
			return WatchedStateView{}, apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		return WatchedStateView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to update watched state")
	}

	notifySignalsChanged(ctx, h.signalsNotifier, userID, profileID)
	for _, id := range h.books.withBooks(ctx, changed...) {
		publishUserStateEvent(ctx, h.EventsHub, userID, profileID, id, seriesID, "watched", userStateEventState{
			Played: playedAfter(played, slices.Contains(changed, id)),
		})
	}

	return WatchedStateView{
		ContentID:     contentID,
		Type:          targetType,
		AffectedCount: affected,
		Played:        played,
	}, nil
}

// ClearResumePosition clears the profile's resume position on a movie or
// episode and keeps its watched state and watch history; an item without a
// resume position is a no-op. A season, series or ebook has no single resume
// position (400 invalid_watch_target); an unknown or inaccessible item is 404,
// and so is an audiobook, which this operation does not cover.
// It is the command behind the v2 operation; the frozen v1 API has none.
func (h *ItemsHandler) ClearResumePosition(ctx context.Context, userID int, profileID, contentID string, filter catalog.AccessFilter) error {
	// Only the target's type is needed: a season or series is rejected
	// without loading its episodes.
	target, err := h.lookupWatchedTarget(ctx, contentID, filter)
	if err != nil {
		if isNotFound(err) {
			return apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to clear resume position")
	}
	if target.Type == itemTypeAudiobook {
		// The resolver finds audiobooks for mark watched; this operation
		// keeps answering them as it did before it did.
		return apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	if target.Type != itemTypeMovie && target.Type != itemTypeEpisode {
		return apiError(http.StatusBadRequest, "invalid_watch_target", "Only a movie or an episode has a resume position")
	}
	if h.watchState == nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	cleared, err := h.watchState.ClearResumePosition(ctx, userID, profileID, contentID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to clear resume position")
	}
	if !cleared {
		return nil
	}
	notifySignalsChanged(ctx, h.signalsNotifier, userID, profileID)
	publishUserStateEvent(ctx, h.EventsHub, userID, profileID, contentID, target.seriesID(), userStateChangeProgress, userStateEventState{})
	return nil
}

// markLeafTargetsWatched records a manual play for every leaf target the
// profile has not already completed and queues one outbound provider event
// for the plays it recorded. A target already completed is a no-op: no
// history row, no event, so a retried mark never double-counts a play. With
// recordRewatch, a completed target that has a resume position records
// another play instead.
func (h *ItemsHandler) markLeafTargetsWatched(ctx context.Context, userID int, profileID string, targets []watchedLeafTarget, recordRewatch bool) error {
	leafTargets := make([]watchstate.LeafWatchTarget, 0, len(targets))
	for _, target := range targets {
		leafTargets = append(leafTargets, watchstate.LeafWatchTarget{
			MediaItemID:     target.ContentID,
			DurationSeconds: target.DurationSeconds,
			RecordRewatch:   recordRewatch,
		})
	}
	result, err := h.watchState.RecordManualMarkWatchedWithResult(ctx, userID, profileID, leafTargets, time.Now().UTC())
	if err != nil {
		return err
	}
	h.dispatchLocalWatchEvent(ctx, watchsync.LocalWatchEventMarkedWatched, userID, profileID, result)
	return nil
}

// markLeafTargetsUnwatched clears the targets' watched state and progress.
// Their plays stay in watch history, here and on watch providers.
func (h *ItemsHandler) markLeafTargetsUnwatched(ctx context.Context, userID int, profileID string, targets []watchedLeafTarget) error {
	targetIDs := make([]string, 0, len(targets))
	for _, target := range targets {
		targetIDs = append(targetIDs, target.ContentID)
	}
	return h.watchState.RecordManualMarkUnwatched(ctx, userID, profileID, targetIDs)
}
