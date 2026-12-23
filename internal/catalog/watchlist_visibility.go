package catalog

import (
	"context"
	"maps"
	"slices"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// watchlistVisibilityItemLookup picks the series out of a watchlist's entry
// IDs. Podcasts have episodes too, so an entry's episodes don't tell. It reads
// only IDs because it covers a whole watchlist, of which a Home row shows a
// few entries. Satisfied by *ItemRepository.
type watchlistVisibilityItemLookup interface {
	ListSeriesIDs(ctx context.Context, contentIDs []string) ([]string, error)
}

// watchlistVisibilityEpisodeLookup lists the available episode IDs of the
// given series. Satisfied by *EpisodeRepository (whose ListIDsBySeriesIDs
// already excludes unaired/unavailable episodes, which is exactly the "is
// there anything left to watch" semantics needed here).
type watchlistVisibilityEpisodeLookup interface {
	ListIDsBySeriesIDs(ctx context.Context, seriesIDs []string) (map[string][]string, error)
	// LastIDsBySeriesIDs returns each series' last available episode by season
	// and episode number, by series ID. A series without one is absent.
	LastIDsBySeriesIDs(ctx context.Context, seriesIDs []string) (map[string]string, error)
}

// watchlistVisibilityStore is the slice of the user store the filter needs.
// Satisfied by userstore.UserStore.
type watchlistVisibilityStore interface {
	RemoveWatchedFromWatchlist(ctx context.Context, profileID string) (bool, error)
	ListProgressByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]userstore.WatchProgress, error)
}

// WatchlistVisibility hides fully-watched series from watchlist reads without
// removing them: the entry stays in the local list (and on any synced external
// provider), and reappears as soon as a new unwatched episode becomes
// available. Movies are untouched — fully-watched movies are removed outright
// by watchlist.Maintainer instead.
//
// Apply it on display surfaces only (watchlist rails, catalogs, and the
// watchlist API). Sync, recommendations, and notification paths must keep
// seeing the full list.
type WatchlistVisibility struct {
	items    watchlistVisibilityItemLookup
	episodes watchlistVisibilityEpisodeLookup
}

func NewWatchlistVisibility(items watchlistVisibilityItemLookup, episodes watchlistVisibilityEpisodeLookup) *WatchlistVisibility {
	return &WatchlistVisibility{items: items, episodes: episodes}
}

// NewWatchlistVisibilityFromRepos builds the filter from concrete repositories,
// tolerating nil repos (the filter then hides nothing).
func NewWatchlistVisibilityFromRepos(items *ItemRepository, episodes *EpisodeRepository) *WatchlistVisibility {
	if items == nil || episodes == nil {
		return nil
	}
	return NewWatchlistVisibility(items, episodes)
}

// HiddenSeriesIDs returns the subset of the given watchlist entry IDs that
// should be hidden: series whose available episodes are all completed for the
// profile. It returns an empty map when the profile has the remove-watched
// preference disabled, when the filter is missing dependencies, or when no
// entry qualifies. Non-series IDs are never returned.
func (v *WatchlistVisibility) HiddenSeriesIDs(ctx context.Context, store watchlistVisibilityStore, profileID string, entryIDs []string) (map[string]struct{}, error) {
	hidden := make(map[string]struct{})
	if v == nil || v.items == nil || v.episodes == nil || store == nil || profileID == "" || len(entryIDs) == 0 {
		return hidden, nil
	}
	enabled, err := store.RemoveWatchedFromWatchlist(ctx, profileID)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return hidden, nil
	}

	seriesIDs, err := v.items.ListSeriesIDs(ctx, entryIDs)
	if err != nil {
		return nil, err
	}
	if len(seriesIDs) == 0 {
		return hidden, nil
	}

	// A series is hidden only when every available episode is completed, its
	// last one included. Checking that one first leaves the full episode read
	// to the few series that can qualify.
	seriesIDs, err = v.lastEpisodeCompleted(ctx, store, profileID, seriesIDs)
	if err != nil {
		return nil, err
	}
	if len(seriesIDs) == 0 {
		return hidden, nil
	}

	episodesBySeries, err := v.episodes.ListIDsBySeriesIDs(ctx, seriesIDs)
	if err != nil {
		return nil, err
	}
	episodeIDs := make([]string, 0, 64)
	for _, eps := range episodesBySeries {
		episodeIDs = append(episodeIDs, eps...)
	}
	if len(episodeIDs) == 0 {
		return hidden, nil
	}
	progress, err := store.ListProgressByMediaItems(ctx, profileID, episodeIDs)
	if err != nil {
		return nil, err
	}

	for _, seriesID := range seriesIDs {
		eps := episodesBySeries[seriesID]
		if len(eps) == 0 {
			// A series with no available episodes has nothing to watch, but
			// hiding it would make a just-added series vanish; keep it visible.
			continue
		}
		fully := true
		for _, episodeID := range eps {
			if p, ok := progress[episodeID]; !ok || !p.Completed {
				fully = false
				break
			}
		}
		if fully {
			hidden[seriesID] = struct{}{}
		}
	}
	return hidden, nil
}

// lastEpisodeCompleted returns the series whose last available episode the
// profile has completed.
func (v *WatchlistVisibility) lastEpisodeCompleted(ctx context.Context, store watchlistVisibilityStore, profileID string, seriesIDs []string) ([]string, error) {
	lastBySeries, err := v.episodes.LastIDsBySeriesIDs(ctx, seriesIDs)
	if err != nil {
		return nil, err
	}
	if len(lastBySeries) == 0 {
		return nil, nil
	}
	progress, err := store.ListProgressByMediaItems(ctx, profileID, slices.Collect(maps.Values(lastBySeries)))
	if err != nil {
		return nil, err
	}
	var completed []string
	for _, seriesID := range seriesIDs {
		if last, ok := lastBySeries[seriesID]; ok && progress[last].Completed {
			completed = append(completed, seriesID)
		}
	}
	return completed, nil
}
