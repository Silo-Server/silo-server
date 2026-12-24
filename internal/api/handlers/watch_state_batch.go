package handlers

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

const (
	// MaxWatchedBatchTargets caps total requested IDs across watched + unwatched.
	MaxWatchedBatchTargets = 100
	// MaxWatchedBatchExpandedLeaves caps total expanded leaf items across
	// watched and unwatched (including historical unwatched episodes).
	MaxWatchedBatchExpandedLeaves = 5000
	// Bound profile reads separately from writes. Episodes without files
	// may need a history check even when there is nothing to clear.
	maxUnwatchEpisodeCandidates = 10_000
)

type watchedBatchEventTarget struct {
	ContentID string
	SeriesID  string
	Played    *bool
}

// ApplyWatchedBatch atomically marks watchedIDs watched and unwatchedIDs
// unwatched for the acting profile inside a single transaction. Seasons and
// series expand to their episodes (bounded to MaxWatchedBatchExpandedLeaves), a
// book to the editions SetWatchedState changes, ebooks are rejected, and any
// overlap between expanded watched and unwatched leaves fails atomically with
// 422 before any write occurs.
//
// Reading progress is not in the user store, so the ebooks of books are written
// before that transaction, once everything that can refuse the request has been
// checked. Writing them again changes nothing, so a request that fails after
// that can be sent again.
func (h *ItemsHandler) ApplyWatchedBatch(
	ctx context.Context,
	userID int,
	profileID string,
	watchedIDs, unwatchedIDs []string,
	filter catalog.AccessFilter,
) error {
	if h.watchState == nil || h.itemRepo == nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access watch state")
	}

	allIDs := make([]string, 0, len(watchedIDs)+len(unwatchedIDs))
	allIDs = append(allIDs, watchedIDs...)
	allIDs = append(allIDs, unwatchedIDs...)

	targetsByID, err := h.lookupWatchedTargetsBatch(ctx, allIDs, filter)
	if err != nil {
		return err
	}
	if err := h.chooseBookEditions(ctx, userID, profileID, watchedIDs, targetsByID); err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve watch targets")
	}

	watchedLeaves, watchedLeafSet, err := h.expandWatchedBatchLeaves(ctx, watchedIDs, targetsByID, filter)
	if err != nil {
		return err
	}
	remaining := MaxWatchedBatchExpandedLeaves - len(watchedLeaves)
	resolve, err := h.prepareUnwatchedBatch(ctx, profileID, unwatchedIDs, targetsByID, filter, remaining, watchedLeafSet)
	if err != nil {
		return err
	}
	if err := h.markBookEbooks(ctx, userID, profileID, targetsByID, resolve, filter); err != nil {
		return watchedBatchError(err)
	}
	result, err := h.watchState.ApplyManualWatchedBatch(ctx, userID, profileID, watchedLeaves, resolve, time.Now().UTC())
	if err != nil {
		return watchedBatchError(err)
	}

	if len(result.Entries) > 0 {
		h.dispatchLocalWatchEvent(ctx, watchsync.LocalWatchEventMarkedWatched, userID, profileID, result)
	}
	notifySignalsChanged(ctx, h.signalsNotifier, userID, profileID)

	events := make([]watchedBatchEventTarget, 0, len(allIDs))
	for _, id := range watchedIDs {
		events = append(events, watchedBatchEventTarget{ContentID: id, SeriesID: targetsByID[id].seriesID(), Played: boolPtr(true)})
	}
	for _, id := range unwatchedIDs {
		events = append(events, watchedBatchEventTarget{ContentID: id, SeriesID: targetsByID[id].seriesID(), Played: boolPtr(false)})
	}
	for _, target := range targetsByID {
		if target.Book == nil {
			continue
		}
		for _, id := range target.Book.named() {
			events = append(events, watchedBatchEventTarget{ContentID: id, Played: boolPtr(target.Book.played)})
		}
	}
	// The book of an edition shows its state too.
	if books, err := h.books.stateOf(ctx, allIDs); err == nil {
		for id, book := range books {
			events = append(events, watchedBatchEventTarget{ContentID: book, Played: playedAfter(slices.Contains(watchedIDs, id), false)})
		}
	}
	for _, ev := range events {
		publishUserStateEvent(ctx, h.EventsHub, userID, profileID, ev.ContentID, ev.SeriesID, "watched", userStateEventState{
			Played: ev.Played,
		})
	}
	return nil
}

// chooseBookEditions decides which editions each book of a batch changes, with
// one progress read for all of them.
func (h *ItemsHandler) chooseBookEditions(ctx context.Context, userID int, profileID string, watchedIDs []string, targets map[string]watchedTarget) error {
	var editions []catalog.BookEdition
	for _, target := range targets {
		if target.Book != nil {
			editions = append(editions, target.Book.refs()...)
		}
	}
	if len(editions) == 0 {
		return nil
	}
	progress, err := h.readEditionProgress(ctx, userID, profileID, editions)
	if err != nil {
		return err
	}
	for id, target := range targets {
		if target.Book != nil {
			target.Book.choose(slices.Contains(watchedIDs, id), progress)
		}
	}
	return nil
}

// markBookEbooks writes the read state of the ebooks that chooseBookEditions
// chose. Before the first write it finds the file of each, and asks resolve
// whether the rest of the batch would be refused as things stand.
func (h *ItemsHandler) markBookEbooks(ctx context.Context, userID int, profileID string, targets map[string]watchedTarget, resolve userstore.ResolveUnwatched, filter catalog.AccessFilter) error {
	var marks []ebookMark
	for _, target := range targets {
		if target.Book == nil {
			continue
		}
		for _, edition := range target.Book.changed {
			if edition.Type != itemTypeEbook {
				continue
			}
			mark, err := h.prepareEbookMark(ctx, userID, profileID, edition.ContentID, target.Book.played, filter)
			if err != nil {
				return err
			}
			marks = append(marks, mark)
		}
	}
	if len(marks) == 0 {
		return nil
	}
	if resolve != nil {
		store, ok := h.userStoreFor(ctx, userID, profileID)
		if !ok {
			return errors.New("user store not found")
		}
		if _, err := resolve(store); err != nil {
			return err
		}
	}
	for _, mark := range marks {
		if err := h.writeEbookMark(ctx, userID, profileID, mark); err != nil {
			return err
		}
	}
	return nil
}

func watchedBatchError(err error) error {
	if problem, ok := errors.AsType[*APIError](err); ok {
		return problem
	}
	if isNotFound(err) {
		return apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	return apiError(http.StatusInternalServerError, "internal_error", "Failed to update watched state")
}

func (h *ItemsHandler) lookupWatchedTargetsBatch(
	ctx context.Context,
	ids []string,
	filter catalog.AccessFilter,
) (map[string]watchedTarget, error) {
	items, err := h.itemRepo.GetByIDsWithAccess(ctx, ids, filter)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve watch targets")
	}

	resolved := make(map[string]watchedTarget, len(ids))
	books, err := h.loadBookTargets(ctx, ids, filter)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve watch targets")
	}
	for id, book := range books {
		resolved[id] = watchedTarget{Type: itemTypeBook, Item: book.item, Book: book}
	}
	for _, item := range items {
		switch item.Type {
		case itemTypeEbook:
			return nil, apiError(http.StatusUnprocessableEntity, "invalid_watch_target",
				"Ebooks are not supported in batch watched updates; update them individually.")
		case itemTypeMovie, itemTypeAudiobook, itemTypeSeries:
			resolved[item.ContentID] = watchedTarget{Type: item.Type, Item: item}
		}
	}

	remaining := make([]string, 0)
	for _, id := range ids {
		if _, ok := resolved[id]; !ok {
			remaining = append(remaining, id)
		}
	}
	if len(remaining) == 0 {
		return resolved, nil
	}

	if err := h.resolveSeasonAndEpisodeTargetsBatch(ctx, remaining, filter, resolved); err != nil {
		return nil, err
	}
	if len(resolved) != len(ids) {
		return nil, apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	return resolved, nil
}

func (h *ItemsHandler) resolveSeasonAndEpisodeTargetsBatch(
	ctx context.Context,
	ids []string,
	filter catalog.AccessFilter,
	resolved map[string]watchedTarget,
) error {
	parentSet := make(map[string]struct{})
	seasonsByID := make(map[string]*models.Season)
	if h.seasonRepo != nil {
		seasons, err := h.seasonRepo.GetByIDs(ctx, ids)
		if err != nil {
			return apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve watch targets")
		}
		for _, season := range seasons {
			seasonsByID[season.ContentID] = season
			parentSet[season.SeriesID] = struct{}{}
		}
	}

	episodeLookup := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seasonsByID[id]; !ok {
			episodeLookup = append(episodeLookup, id)
		}
	}
	episodesByID := make(map[string]*models.Episode)
	if len(episodeLookup) > 0 && h.episodeRepo != nil {
		episodes, err := h.episodeRepo.GetByIDs(ctx, episodeLookup)
		if err != nil {
			return apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve watch targets")
		}
		for _, ep := range episodes {
			episodesByID[ep.ContentID] = ep
			parentSet[ep.SeriesID] = struct{}{}
		}
	}

	if len(parentSet) == 0 {
		return nil
	}
	parentIDs := make([]string, 0, len(parentSet))
	for seriesID := range parentSet {
		parentIDs = append(parentIDs, seriesID)
	}
	accessibleParents, err := h.itemRepo.EnsureAccessibleIDs(ctx, parentIDs, filter)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve watch targets")
	}
	for id, season := range seasonsByID {
		if accessibleParents[season.SeriesID] {
			resolved[id] = watchedTarget{Type: itemTypeSeason, Season: season}
		}
	}
	for id, ep := range episodesByID {
		if accessibleParents[ep.SeriesID] {
			resolved[id] = watchedTarget{Type: itemTypeEpisode, Episode: ep}
		}
	}
	return nil
}

type watchedLeafCollector struct {
	leaves    []watchstate.LeafWatchTarget
	indexByID map[string]int
}

func (c *watchedLeafCollector) add(leaf watchstate.LeafWatchTarget) error {
	if idx, exists := c.indexByID[leaf.MediaItemID]; exists {
		if leaf.RecordRewatch {
			c.leaves[idx].RecordRewatch = true
		}
		if c.leaves[idx].DurationSeconds <= 0 && leaf.DurationSeconds > 0 {
			c.leaves[idx].DurationSeconds = leaf.DurationSeconds
		}
		return nil
	}
	if len(c.leaves) >= MaxWatchedBatchExpandedLeaves {
		return apiError(http.StatusUnprocessableEntity, "invalid_watch_target",
			"Expanded watched batch exceeds the 5,000-item limit.")
	}
	c.indexByID[leaf.MediaItemID] = len(c.leaves)
	c.leaves = append(c.leaves, leaf)
	return nil
}

func partitionWatchedTargetIDs(ids []string, targetsByID map[string]watchedTarget) (movies, episodes, series, seasons []string) {
	for _, id := range ids {
		switch targetsByID[id].Type {
		case itemTypeMovie:
			movies = append(movies, id)
		case itemTypeEpisode:
			episodes = append(episodes, id)
		case itemTypeSeries:
			series = append(series, id)
		case itemTypeSeason:
			seasons = append(seasons, id)
		}
	}
	return movies, episodes, series, seasons
}

func (h *ItemsHandler) expandWatchedBatchLeaves(
	ctx context.Context,
	watchedIDs []string,
	targetsByID map[string]watchedTarget,
	filter catalog.AccessFilter,
) ([]watchstate.LeafWatchTarget, map[string]int, error) {
	if len(watchedIDs) == 0 {
		return nil, map[string]int{}, nil
	}
	movieIDs, directEpisodeIDs, seriesIDs, seasonIDs := partitionWatchedTargetIDs(watchedIDs, targetsByID)

	var movieFiles map[string][]*models.MediaFile
	if len(movieIDs) > 0 && h.fileRepo != nil {
		if files, err := h.fileRepo.ListByContentIDs(ctx, movieIDs); err == nil {
			movieFiles = files
		}
	}
	episodeFiles, err := h.loadDirectEpisodeFiles(ctx, directEpisodeIDs)
	if err != nil {
		return nil, nil, err
	}

	collector := watchedLeafCollector{
		leaves:    make([]watchstate.LeafWatchTarget, 0, len(watchedIDs)),
		indexByID: make(map[string]int, len(watchedIDs)),
	}
	for _, id := range watchedIDs {
		if err := h.collectDirectWatchedLeaf(ctx, id, targetsByID[id], movieFiles, episodeFiles, filter, &collector); err != nil {
			return nil, nil, err
		}
	}
	if err := h.collectParentWatchedLeaves(ctx, seriesIDs, seasonIDs, &collector); err != nil {
		return nil, nil, err
	}
	return collector.leaves, collector.indexByID, nil
}

func (h *ItemsHandler) loadDirectEpisodeFiles(ctx context.Context, directEpisodeIDs []string) (map[string][]*models.MediaFile, error) {
	if len(directEpisodeIDs) == 0 || h.fileRepo == nil {
		return nil, nil
	}
	files, err := h.listEpisodeFilesStrict(ctx, directEpisodeIDs)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve episode files")
	}
	return files, nil
}

func (h *ItemsHandler) collectDirectWatchedLeaf(
	ctx context.Context,
	id string,
	t watchedTarget,
	movieFiles, episodeFiles map[string][]*models.MediaFile,
	filter catalog.AccessFilter,
	collector *watchedLeafCollector,
) error {
	switch t.Type {
	case itemTypeBook:
		for _, edition := range t.Book.changed {
			if edition.Type == itemTypeEbook {
				continue
			}
			if err := h.collectDirectWatchedLeaf(ctx, edition.ContentID, watchedTarget{Type: edition.Type, Item: edition.MediaItem}, nil, nil, filter, collector); err != nil {
				return err
			}
		}
		return nil
	case itemTypeMovie:
		dur := mediaFileDurationSeconds(movieFiles[id], "", t.Item.Runtime)
		return collector.add(watchstate.LeafWatchTarget{MediaItemID: id, DurationSeconds: dur, RecordRewatch: true})
	case itemTypeAudiobook:
		dur, err := h.audiobookDurationSeconds(ctx, id, t.Item.Runtime, filter)
		if err != nil {
			return apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve audiobook duration")
		}
		return collector.add(watchstate.LeafWatchTarget{MediaItemID: id, DurationSeconds: dur, RecordRewatch: true})
	case itemTypeEpisode:
		files := episodeFiles[id]
		dur := mediaFileDurationSeconds(files, id, t.Episode.Runtime)
		if err := collector.add(watchstate.LeafWatchTarget{MediaItemID: id, DurationSeconds: dur, RecordRewatch: true}); err != nil {
			return err
		}
		folded, err := h.foldedEpisodeTargets(ctx, t.Episode, files, filter)
		if err != nil {
			return apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve episode files")
		}
		for _, f := range folded {
			if err := collector.add(watchstate.LeafWatchTarget{MediaItemID: f.ContentID, DurationSeconds: f.DurationSeconds, RecordRewatch: true}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *ItemsHandler) collectParentWatchedLeaves(
	ctx context.Context,
	seriesIDs, seasonIDs []string,
	collector *watchedLeafCollector,
) error {
	if len(seriesIDs) == 0 && len(seasonIDs) == 0 {
		return nil
	}
	if h.episodeRepo == nil {
		return apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	episodes, truncated, err := h.episodeRepo.ListAvailableByParentsLimited(ctx, seriesIDs, seasonIDs, MaxWatchedBatchExpandedLeaves)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to expand watch targets")
	}
	if truncated {
		return apiError(http.StatusUnprocessableEntity, "invalid_watch_target",
			"Expanded watched batch exceeds the 5,000-item limit.")
	}
	for _, target := range h.episodeTargets(ctx, episodes) {
		if err := collector.add(watchstate.LeafWatchTarget{
			MediaItemID:     target.ContentID,
			DurationSeconds: target.DurationSeconds,
			RecordRewatch:   false,
		}); err != nil {
			return err
		}
	}
	return nil
}

type unwatchedLeafCollector struct {
	watched map[string]int
	leaves  []string
	seen    map[string]struct{}
	limit   int
}

func (c *unwatchedLeafCollector) add(id string) error {
	if _, conflict := c.watched[id]; conflict {
		return apiError(http.StatusUnprocessableEntity, "invalid_watch_target",
			"Watched and unwatched targets overlap after expanding seasons, series, or multi-episode files.")
	}
	if _, ok := c.seen[id]; ok {
		return nil
	}
	if len(c.leaves) >= c.limit {
		return apiError(http.StatusUnprocessableEntity, "invalid_watch_target",
			"Expanded watched batch exceeds the 5,000-item limit.")
	}
	c.seen[id] = struct{}{}
	c.leaves = append(c.leaves, id)
	return nil
}

func (h *ItemsHandler) prepareUnwatchedBatch(
	ctx context.Context,
	profileID string,
	unwatchedIDs []string,
	targetsByID map[string]watchedTarget,
	filter catalog.AccessFilter,
	limit int,
	watched map[string]int,
) (userstore.ResolveUnwatched, error) {
	if len(unwatchedIDs) == 0 {
		return nil, nil
	}
	_, directEpisodeIDs, seriesIDs, seasonIDs := partitionWatchedTargetIDs(unwatchedIDs, targetsByID)
	episodeFiles, err := h.loadDirectEpisodeFiles(ctx, directEpisodeIDs)
	if err != nil {
		return nil, err
	}

	collector := unwatchedLeafCollector{
		watched: watched,
		leaves:  make([]string, 0, len(unwatchedIDs)),
		seen:    make(map[string]struct{}, len(unwatchedIDs)),
		limit:   limit,
	}
	for _, id := range unwatchedIDs {
		if err := h.collectDirectUnwatchedLeaf(ctx, id, targetsByID[id], episodeFiles, filter, &collector); err != nil {
			return nil, err
		}
	}
	if len(seriesIDs) == 0 && len(seasonIDs) == 0 {
		return userstore.UnwatchIDs(collector.leaves...), nil
	}
	if h.episodeRepo == nil {
		return nil, apiError(http.StatusNotFound, "not_found", "Item not found")
	}

	// Read the catalog before taking the profile lock. A series and one
	// of its seasons may name the same episodes, which count only once.
	available, fileless, truncated, err := h.episodeRepo.PartitionIDsByParentsLimited(ctx, seriesIDs, seasonIDs, maxUnwatchEpisodeCandidates)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to expand unwatched targets")
	}
	if truncated {
		return nil, apiError(http.StatusUnprocessableEntity, "invalid_watch_target",
			"The series and seasons to clear contain more than 10,000 episodes. Split the request into smaller groups.")
	}
	for _, id := range available {
		if err := collector.add(id); err != nil {
			return nil, err
		}
	}
	if len(fileless) == 0 {
		return userstore.UnwatchIDs(collector.leaves...), nil
	}

	// A competing mark can make a fileless episode eligible while we wait.
	// Recheck profile state under the write lock on every transaction attempt.
	return func(reader userstore.WatchedItemReader) ([]string, error) {
		ids, err := watchstate.WatchedItemIDs(ctx, reader, profileID, fileless)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to expand unwatched targets")
		}
		if len(ids) == 0 {
			return collector.leaves, nil
		}
		attempt := collector
		attempt.seen = maps.Clone(collector.seen)
		attempt.leaves = slices.Clone(collector.leaves)
		for _, id := range ids {
			if err := attempt.add(id); err != nil {
				return nil, err
			}
		}
		return attempt.leaves, nil
	}, nil
}

func (h *ItemsHandler) collectDirectUnwatchedLeaf(
	ctx context.Context,
	id string,
	t watchedTarget,
	episodeFiles map[string][]*models.MediaFile,
	filter catalog.AccessFilter,
	collector *unwatchedLeafCollector,
) error {
	switch t.Type {
	case itemTypeBook:
		for _, edition := range t.Book.changed {
			if edition.Type == itemTypeEbook {
				continue
			}
			if err := collector.add(edition.ContentID); err != nil {
				return err
			}
		}
	case itemTypeMovie, itemTypeAudiobook:
		return collector.add(id)
	case itemTypeEpisode:
		if err := collector.add(id); err != nil {
			return err
		}
		folded, err := h.foldedEpisodeTargets(ctx, t.Episode, episodeFiles[id], filter)
		if err != nil {
			return apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve episode files")
		}
		for _, f := range folded {
			if err := collector.add(f.ContentID); err != nil {
				return err
			}
		}
	}
	return nil
}
