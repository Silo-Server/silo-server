package catalog

import (
	"context"
	"fmt"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// playableTargetHistoryStore is the optional history lookup capability used by
// the general (non-Postgres-fast-path) playable-target resolver when
// EnableRewatching is enabled. Both PostgresUserStore and SQLiteUserStore
// implement ListCompletedHistory.
type playableTargetHistoryStore interface {
	ListCompletedHistory(ctx context.Context, query userstore.CompletedHistoryQuery) ([]userstore.WatchHistoryEntry, error)
}

func resolveGeneralPlayableTarget(
	ctx context.Context,
	store PlayableTargetProgressStore,
	profileID string,
	candidates []string,
	seasons map[string]*int,
	progress map[string]userstore.WatchProgress,
	enableRewatching bool,
) (string, error) {
	if !enableRewatching {
		return preferredPlayableTarget(candidates, progress, false), nil
	}
	if resumable, ok := newestResumableCandidate(candidates, seasons, progress); ok {
		return resumable, nil
	}
	primary, specials := splitPrimaryAndSpecialCandidates(candidates, seasons)
	if unwatched, ok := firstUnwatchedCandidate(primary, progress); ok {
		return unwatched, nil
	}
	if next, ok, err := rewatchGeneralCandidate(ctx, store, profileID, primary, progress); err != nil {
		return "", err
	} else if ok {
		return next, nil
	}
	if unwatched, ok := firstUnwatchedCandidate(specials, progress); ok {
		return unwatched, nil
	}
	return candidates[0], nil
}

// newestResumableCandidate mirrors playable_targets_postgres.go's resumable
// CTE when rewatching is enabled: a completed resume is ignored when a later
// episode on the same regular/special track has a newer completion (matching
// Continue Watching's buildSupersededEpisodeProgressQuery rule).
func newestResumableCandidate(candidates []string, seasons map[string]*int, progress map[string]userstore.WatchProgress) (string, bool) {
	best := ""
	for i, candidate := range candidates {
		entry, ok := progress[candidate]
		if !ok || entry.PositionSeconds <= 0 {
			continue
		}
		if entry.Completed && completedResumeSuperseded(i, candidates, seasons, progress, entry.UpdatedAt) {
			continue
		}
		if best == "" || progressUpdatedAfter(entry.UpdatedAt, progress[best].UpdatedAt) {
			best = candidate
		}
	}
	return best, best != ""
}

func completedResumeSuperseded(idx int, candidates []string, seasons map[string]*int, progress map[string]userstore.WatchProgress, resumeUpdatedAt string) bool {
	isSpecial := func(id string) bool {
		s := seasons[id]
		return s != nil && *s == 0
	}
	wantSpecial := isSpecial(candidates[idx])
	for j := idx + 1; j < len(candidates); j++ {
		if isSpecial(candidates[j]) != wantSpecial {
			continue
		}
		later, ok := progress[candidates[j]]
		if ok && later.Completed && progressUpdatedAfter(later.UpdatedAt, resumeUpdatedAt) {
			return true
		}
	}
	return false
}

// splitPrimaryAndSpecialCandidates keeps non-special episodes ahead of
// specials when a card contains both (matching the PostgreSQL resolver's
// series-card ordering), while keeping season-0-only cards in primary.
func splitPrimaryAndSpecialCandidates(candidates []string, seasons map[string]*int) (primary, specials []string) {
	hasRegular := false
	for _, id := range candidates {
		if s := seasons[id]; s == nil || *s != 0 {
			hasRegular = true
			break
		}
	}
	if !hasRegular {
		return candidates, nil
	}
	for _, id := range candidates {
		if s := seasons[id]; s != nil && *s == 0 {
			specials = append(specials, id)
		} else {
			primary = append(primary, id)
		}
	}
	return primary, specials
}

func firstUnwatchedCandidate(candidates []string, progress map[string]userstore.WatchProgress) (string, bool) {
	for _, id := range candidates {
		entry, ok := progress[id]
		if !ok || !entry.Completed {
			return id, true
		}
	}
	return "", false
}

// rewatchGeneralCandidate mirrors rewatchPlayableEpisodeSQL for the general
// resolver (SQLite or non-fast-path stores). Callers only invoke it after
// confirming no candidate is in progress and every primary candidate is
// completed.
func rewatchGeneralCandidate(
	ctx context.Context,
	store PlayableTargetProgressStore,
	profileID string,
	primary []string,
	progress map[string]userstore.WatchProgress,
) (string, bool, error) {
	historyStore, ok := store.(playableTargetHistoryStore)
	if !ok || len(primary) < 2 {
		return "", false, nil
	}
	anchorIdx := newestCompletedCandidateIndex(primary, progress)
	if anchorIdx < 0 || anchorIdx+1 >= len(primary) {
		return "", false, nil
	}
	anchorID := primary[anchorIdx]
	if progress[anchorID].PositionSeconds > 0 {
		return "", false, nil
	}
	nextID := primary[anchorIdx+1]
	if progress[nextID].PositionSeconds > 0 {
		return "", false, nil
	}
	anchorRewatchAt, ok, err := latestGenuineRewatchTime(ctx, historyStore, profileID, anchorID)
	if err != nil || !ok {
		return "", false, err
	}
	anchorSec := anchorRewatchAt.UTC().Truncate(time.Second)
	if nextUpdated, ok := parseProgressSecond(progress[nextID].UpdatedAt); ok && !nextUpdated.Before(anchorSec) {
		return "", false, nil
	}
	if nextHistAt, ok, err := latestCompletedHistoryTime(ctx, historyStore, profileID, nextID); err != nil {
		return "", false, err
	} else if ok && !nextHistAt.UTC().Truncate(time.Second).Before(anchorSec) {
		return "", false, nil
	}
	for i, id := range primary {
		if i == anchorIdx {
			continue
		}
		if otherSec, ok := parseProgressSecond(progress[id].UpdatedAt); ok && otherSec.After(anchorSec) {
			return "", false, nil
		}
	}
	return nextID, true, nil
}

// newestCompletedCandidateIndex selects the anchor matching PostgreSQL's
// ORDER BY updated_at DESC, season_number DESC, episode_number DESC: primary is
// already ordered ascending by (season, episode, content_id), so >= prefers the
// later episode on equal timestamps.
func newestCompletedCandidateIndex(primary []string, progress map[string]userstore.WatchProgress) int {
	bestIdx := -1
	for i, id := range primary {
		entry, ok := progress[id]
		if !ok || !entry.Completed {
			continue
		}
		if bestIdx < 0 || !progressUpdatedAfter(progress[primary[bestIdx]].UpdatedAt, entry.UpdatedAt) {
			bestIdx = i
		}
	}
	return bestIdx
}

func latestGenuineRewatchTime(
	ctx context.Context,
	store playableTargetHistoryStore,
	profileID, mediaItemID string,
) (time.Time, bool, error) {
	entries, err := listAllCompletedHistoryForItem(ctx, store, profileID, mediaItemID)
	if err != nil {
		return time.Time{}, false, err
	}
	if len(entries) < 2 {
		return time.Time{}, false, nil
	}
	var best time.Time
	found := false
	for i, h := range entries {
		if !isRewatchQualifyingSource(h.Source) {
			continue
		}
		hTime, err := time.Parse(time.RFC3339Nano, h.WatchedAt)
		if err != nil {
			continue
		}
		hasEarlier := false
		for j, prev := range entries {
			if i == j || prev.ID == h.ID {
				continue
			}
			prevTime, err := time.Parse(time.RFC3339Nano, prev.WatchedAt)
			if err == nil && !prevTime.After(hTime) {
				hasEarlier = true
				break
			}
		}
		if hasEarlier && (!found || hTime.After(best)) {
			best = hTime
			found = true
		}
	}
	return best, found, nil
}

func latestCompletedHistoryTime(
	ctx context.Context,
	store playableTargetHistoryStore,
	profileID, mediaItemID string,
) (time.Time, bool, error) {
	entries, err := listAllCompletedHistoryForItem(ctx, store, profileID, mediaItemID)
	if err != nil {
		return time.Time{}, false, err
	}
	var best time.Time
	found := false
	for _, h := range entries {
		t, err := time.Parse(time.RFC3339Nano, h.WatchedAt)
		if err != nil {
			continue
		}
		if !found || t.After(best) {
			best = t
			found = true
		}
	}
	return best, found, nil
}

func listAllCompletedHistoryForItem(
	ctx context.Context,
	store playableTargetHistoryStore,
	profileID, mediaItemID string,
) ([]userstore.WatchHistoryEntry, error) {
	var all []userstore.WatchHistoryEntry
	var after *userstore.CompletedHistoryKey
	for {
		page, err := store.ListCompletedHistory(ctx, userstore.CompletedHistoryQuery{
			ProfileID:    profileID,
			MediaItemIDs: []string{mediaItemID},
			After:        after,
			Limit:        500,
		})
		if err != nil {
			return nil, fmt.Errorf("listing completed history for %s: %w", mediaItemID, err)
		}
		all = append(all, page...)
		if len(page) < 500 {
			return all, nil
		}
		last := page[len(page)-1]
		after = &userstore.CompletedHistoryKey{WatchedAt: last.WatchedAt, ID: last.ID}
	}
}

func isRewatchQualifyingSource(source userstore.WatchHistorySource) bool {
	return source == userstore.WatchHistorySourcePlayback ||
		source == userstore.WatchHistorySourceManual ||
		source == userstore.WatchHistorySourceJellycompat
}

func parseProgressSecond(raw string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC().Truncate(time.Second), true
}
