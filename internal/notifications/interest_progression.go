package notifications

import (
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// seriesProgression is what a profile's watch progress and history say about
// one series: its interest before Home removals and library access.
// RecomputeSeries and the rebuild's drift check both derive interest from it,
// so they cannot disagree on the rules.
type seriesProgression struct {
	episodeKeys map[string]int
	// started holds the episodes completed, partly watched, or in completed
	// history.
	started []string
	// watched is set when the series has any progress row or completed
	// history.
	watched bool
	// lastCompletedKey is the highest completed episode's key, valid when
	// hasCompleted.
	lastCompletedKey int
	hasCompleted     bool
	// anchor is the completion Home anchors Next Up on, nil without a
	// completed progress row.
	anchor        *nextUpAnchor
	partlyWatched bool
}

// newSeriesProgression derives a series' progression from its episode keys,
// the profile's visible progress rows for those episodes, and the episodes
// among them with visible completed history.
func newSeriesProgression(episodeKeys map[string]int, progress map[string]userstore.WatchProgress, completedHistory []string) seriesProgression {
	p := seriesProgression{episodeKeys: episodeKeys}
	var inProgress []userstore.WatchProgress
	// Home anchors Next Up on the most recently completed episode, ties going
	// to the later episode. A special anchor moves to the most recent regular
	// one; see below.
	anchorKey, hasAnchor := 0, false
	var anchorAt time.Time
	regularAnchorKey, hasRegularAnchor := 0, false
	var regularAnchorAt time.Time
	markCompleted := func(episodeID string) {
		p.watched = true
		if key, ok := episodeKeys[episodeID]; ok && (!p.hasCompleted || key > p.lastCompletedKey) {
			p.lastCompletedKey = key
			p.hasCompleted = true
		}
	}
	for episodeID, entry := range progress {
		p.watched = true
		if entry.Completed || entry.PositionSeconds > 0 {
			p.started = append(p.started, episodeID)
		}
		if !entry.Completed && entry.PositionSeconds > 0 {
			entry.MediaItemID = episodeID
			inProgress = append(inProgress, entry)
		}
		if !entry.Completed {
			continue
		}
		markCompleted(episodeID)
		key, ok := episodeKeys[episodeID]
		if !ok {
			continue
		}
		// Next Up orders completions by the full timestamp, so two within one
		// second keep their order for the anchor (#2878).
		at := progressTime(entry)
		if !hasAnchor || completedLater(at, key, anchorAt, anchorKey) {
			anchorKey, anchorAt, hasAnchor = key, at, true
		}
		if key >= firstRegularEpisodeKey && (!hasRegularAnchor || completedLater(at, key, regularAnchorAt, regularAnchorKey)) {
			regularAnchorKey, regularAnchorAt, hasRegularAnchor = key, at, true
		}
	}
	// Specials carry no airing position, so Home doesn't let one anchor a
	// series that has regular seasons: it resumes after the most recent
	// regular episode, or at the first one (catalog's nextUpAnchorsCTE).
	if hasAnchor {
		p.anchor = &nextUpAnchor{key: anchorKey, at: anchorAt}
		if anchorKey < firstRegularEpisodeKey && hasRegularEpisodes(episodeKeys) {
			p.anchor.moved = true
			p.anchor.key = firstRegularEpisodeKey - 1
			if hasRegularAnchor {
				p.anchor.key, p.anchor.regularAt, p.anchor.hasRegularAt = regularAnchorKey, regularAnchorAt, true
			}
		}
	}
	// Home keeps a partly watched series off Next Up while that progress is
	// newer than the anchor; so do notifications.
	p.partlyWatched = partlyWatchedSinceAnchor(p.anchor, inProgress, episodeKeys)

	// Completed watch history counts too: history imports and watch-provider
	// syncs may record a watched-at fact without ever writing a progress row,
	// and those episodes must still advance the progression cursor. A
	// completed history entry also counts as started for the cursor walk.
	for _, episodeID := range completedHistory {
		markCompleted(episodeID)
		p.started = append(p.started, episodeID)
	}
	return p
}

// cursorAnchor is the episode key the Next Up cursor starts after: Home's
// anchor. A profile with completed history but no completed progress row (an
// import, a watch-provider sync) has no Home anchor; it anchors on the highest
// completed episode instead, so notifications still follow it although Home
// shows no Next Up card.
func (p seriesProgression) cursorAnchor() int {
	if p.anchor != nil {
		return p.anchor.key
	}
	return p.lastCompletedKey
}

// interest is the series' interest without its library. From the anchor the
// cursor walks past the listed episodes the profile has started (nextUpCursor);
// postgresStarted adds those only Home's own test counts
// (postgresStartedEpisodes) and matters only when hasCompleted.
func (p seriesProgression) interest(nextUpCandidate bool, postgresStarted []string) SeriesInterest {
	interest := SeriesInterest{NextUpCandidate: nextUpCandidate}
	if p.hasCompleted {
		cursor := nextUpCursor(p.cursorAnchor(), p.episodeKeys, slices.Concat(p.started, postgresStarted))
		interest.LastCompletedEpisodeKey, interest.NextExpectedEpisodeKey = &p.lastCompletedKey, &cursor
	}
	return interest
}

// inert reports whether the interest can never notify, so that no row is kept
// for it.
func (i SeriesInterest) inert() bool {
	return !i.NextUpCandidate && i.LastCompletedEpisodeKey == nil
}
