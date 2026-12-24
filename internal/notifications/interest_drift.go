package notifications

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// interestDriftChunk is how many series the drift check reads at a time.
const interestDriftChunk = 200

// driftedSeries returns the series, among those the profile watched and those
// it has interest rows for, whose stored rows are not what RecomputeSeries
// would leave. watched holds every item the profile has visible progress or
// completed history for, and completed those with completed history.
//
// Almost every row a rebuild looks at is already right, and recomputing one
// series takes several reads and two writes. This reads the profile's state
// once and its series in chunks, and writes nothing: the caller recomputes
// the drifted series, which reads them again right before writing. A change
// during the check therefore costs at most a needless recompute.
func (u *InterestUpdater) driftedSeries(ctx context.Context, store userstore.UserStore, userID int, profileID string, seriesIDs, watched, completed map[string]struct{}) ([]string, error) {
	stored, err := u.interests.listForProfile(ctx, userID, profileID)
	if err != nil {
		return nil, err
	}
	all := maps.Clone(seriesIDs)
	for seriesID := range stored {
		all[seriesID] = struct{}{}
	}
	if len(all) == 0 {
		return nil, nil
	}
	started, err := u.postgresStartedItems(ctx, userID, profileID)
	if err != nil {
		return nil, err
	}
	dropped := make(map[string]struct{})
	if u.drops != nil {
		drops, err := u.drops.ListDropped(ctx, userID, profileID, nil)
		if err != nil {
			return nil, fmt.Errorf("load dropped series: %w", err)
		}
		for _, drop := range drops {
			if drop.Active {
				dropped[drop.SeriesID] = struct{}{}
			}
		}
	}
	dismissals, err := store.ListHomeDismissals(ctx, profileID, userstore.HomeSurfaceNextUp)
	if err != nil {
		return nil, fmt.Errorf("load next up dismissals: %w", err)
	}
	scope, err := u.profileScope(ctx, userID, profileID)
	if err != nil {
		return nil, err
	}

	var drifted []string
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(all)), interestDriftChunk) {
		keys, err := u.loadEpisodeKeys(ctx, chunk)
		if err != nil {
			return nil, err
		}
		libraries, err := u.loadSeriesLibraries(ctx, chunk)
		if err != nil {
			return nil, err
		}
		progress, err := progressForEpisodes(ctx, store, profileID, keys, watched)
		if err != nil {
			return nil, err
		}
		for _, seriesID := range chunk {
			episodeKeys := keys[seriesID]
			var completedHistory, postgresStarted []string
			seriesProgress := make(map[string]userstore.WatchProgress)
			for id := range episodeKeys {
				if entry, ok := progress[id]; ok {
					seriesProgress[id] = entry
				}
				if _, ok := completed[id]; ok {
					completedHistory = append(completedHistory, id)
				}
				if _, ok := started[id]; ok {
					postgresStarted = append(postgresStarted, id)
				}
			}
			progression := newSeriesProgression(episodeKeys, seriesProgress, completedHistory)
			_, isDropped := dropped[seriesID]
			nextUpCandidate := progression.watched && !isDropped && !progression.partlyWatched
			if nextUpCandidate && progression.anchor != nil && dismissesAny(dismissals, episodeKeys) {
				// Whether the dismissal still hides the card takes a read of
				// Home's card, which RecomputeSeries makes.
				drifted = append(drifted, seriesID)
				continue
			}
			want := progression.interest(nextUpCandidate, postgresStarted)
			if !sameInterest(want, visibleLibraries(scope, libraries[seriesID]), stored[seriesID]) {
				drifted = append(drifted, seriesID)
			}
		}
	}
	return drifted, nil
}

// sameInterest reports whether rows are exactly want in each of libraryIDs.
func sameInterest(want SeriesInterest, libraryIDs []int, rows []SeriesInterest) bool {
	if want.inert() {
		libraryIDs = nil
	}
	if len(rows) != len(libraryIDs) {
		return false
	}
	for _, row := range rows {
		if !slices.Contains(libraryIDs, row.LibraryID) || row.NextUpCandidate != want.NextUpCandidate ||
			!equalKeys(row.LastCompletedEpisodeKey, want.LastCompletedEpisodeKey) ||
			!equalKeys(row.NextExpectedEpisodeKey, want.NextExpectedEpisodeKey) {
			return false
		}
	}
	return true
}

func equalKeys(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func dismissesAny(dismissals []userstore.HomeItemDismissal, episodeKeys map[string]int) bool {
	return slices.ContainsFunc(dismissals, func(d userstore.HomeItemDismissal) bool {
		_, ok := episodeKeys[d.MediaItemID]
		return ok
	})
}

// progressForEpisodes returns the profile's visible progress rows for the
// watched episodes among keys, which is keyed by series and then episode.
func progressForEpisodes(ctx context.Context, store userstore.UserStore, profileID string, keys map[string]map[string]int, watched map[string]struct{}) (map[string]userstore.WatchProgress, error) {
	var ids []string
	for _, episodeKeys := range keys {
		for id := range episodeKeys {
			if _, ok := watched[id]; ok {
				ids = append(ids, id)
			}
		}
	}
	progress := make(map[string]userstore.WatchProgress, len(ids))
	for chunk := range slices.Chunk(ids, interestQueryChunk) {
		rows, err := store.ListProgressByMediaItems(ctx, profileID, chunk)
		if err != nil {
			return nil, fmt.Errorf("load progress: %w", err)
		}
		maps.Copy(progress, rows)
	}
	return progress, nil
}

// postgresStartedItems is postgresStartedEpisodes for everything the profile
// has started.
func (u *InterestUpdater) postgresStartedItems(ctx context.Context, userID int, profileID string) (map[string]struct{}, error) {
	rows, err := u.pool.Query(ctx, `
		SELECT media_item_id FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2 AND (completed = TRUE OR position_seconds > 0)`, userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("list started items: %w", err)
	}
	defer rows.Close()
	started := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan started item: %w", err)
		}
		started[id] = struct{}{}
	}
	return started, rows.Err()
}

// loadEpisodeKeys returns each series' episode keys (series -> content_id ->
// episode_key).
func (u *InterestUpdater) loadEpisodeKeys(ctx context.Context, seriesIDs []string) (map[string]map[string]int, error) {
	rows, err := u.pool.Query(ctx,
		`SELECT series_id, content_id, season_number, episode_number FROM episodes WHERE series_id = ANY($1)`, seriesIDs)
	if err != nil {
		return nil, fmt.Errorf("load episodes of series: %w", err)
	}
	defer rows.Close()
	keys := make(map[string]map[string]int, len(seriesIDs))
	for rows.Next() {
		var seriesID, contentID string
		var season, episode int
		if err := rows.Scan(&seriesID, &contentID, &season, &episode); err != nil {
			return nil, fmt.Errorf("scan series episode: %w", err)
		}
		if !ValidEpisodeOrdinals(season, episode) {
			continue
		}
		if keys[seriesID] == nil {
			keys[seriesID] = make(map[string]int, 16)
		}
		keys[seriesID][contentID] = EpisodeKey(season, episode)
	}
	return keys, rows.Err()
}

// loadSeriesLibraries returns the libraries holding each series.
func (u *InterestUpdater) loadSeriesLibraries(ctx context.Context, seriesIDs []string) (map[string][]int, error) {
	rows, err := u.pool.Query(ctx,
		`SELECT content_id, media_folder_id FROM media_item_libraries WHERE content_id = ANY($1)`, seriesIDs)
	if err != nil {
		return nil, fmt.Errorf("load libraries of series: %w", err)
	}
	defer rows.Close()
	libraries := make(map[string][]int, len(seriesIDs))
	for rows.Next() {
		var seriesID string
		var libraryID int
		if err := rows.Scan(&seriesID, &libraryID); err != nil {
			return nil, fmt.Errorf("scan series library: %w", err)
		}
		libraries[seriesID] = append(libraries[seriesID], libraryID)
	}
	return libraries, rows.Err()
}
