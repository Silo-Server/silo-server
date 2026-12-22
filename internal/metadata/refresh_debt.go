package metadata

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

const (
	RefreshDebtReasonEpisodeIncomplete      int64 = 1
	RefreshDebtReasonStaleProviderID        int64 = 2
	RefreshDebtReasonRefreshFailure         int64 = 4
	RefreshDebtReasonCoreMetadataIncomplete int64 = 8
	RefreshDebtReasonProviderIDIncomplete   int64 = 16
	// RefreshDebtReasonTrailersRequested marks a refresh a viewer asked for
	// through the trailer action. It exists so that request survives a restart
	// that kills the detached goroutine actually doing the work, and it is
	// deliberately not a "something is wrong with this item" reason: it carries
	// no priority case (so it sits at the default band and never front-runs
	// real debt) and nothing recomputes it, so the next successful refresh
	// clears it like any resolved reason.
	RefreshDebtReasonTrailersRequested int64 = 32
	// RefreshDebtReasonProviderArtwork marks an item the stored-artwork
	// release (StoredArtworkReleaser) queued while metadata.cache_images is
	// off, so the refresh fills artwork only a provider can supply. Like
	// trailers_requested it carries no priority case and nothing recomputes
	// it: the next successful refresh clears it.
	RefreshDebtReasonProviderArtwork int64 = 64
	// A saved match can share a queue row with ordinary refresh work.
	// Keep its reason distinct so losing the library cancels only the match.
	refreshDebtReasonSavedMatch int64 = 128
)

const (
	RefreshTargetItem    = "item"
	RefreshTargetSeason  = "season"
	RefreshTargetEpisode = "episode"
)

type matchRefreshKey struct{}

// WithNewMatchRefresh ties Identify and its immediate retry to the marker
// written by this split. Older refreshes have no key or a different one.
func WithNewMatchRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, matchRefreshKey{}, uuid.NewString())
}

func matchRefreshID(ctx context.Context) any {
	return ctx.Value(matchRefreshKey{})
}

func NormalizeRefreshTargetType(targetType string) string {
	switch strings.ToLower(strings.TrimSpace(targetType)) {
	case "", RefreshTargetItem:
		return RefreshTargetItem
	case RefreshTargetSeason:
		return RefreshTargetSeason
	case RefreshTargetEpisode:
		return RefreshTargetEpisode
	default:
		return ""
	}
}

func hasRefreshDebtReason(mask, reason int64) bool {
	return mask&reason != 0
}

const (
	// refreshDebtEpisodeTerminalAttempts is the number of fruitless attempts after
	// which episode-incomplete debt is treated as "the provider has no data" and given
	// up on: demoted off the priority-300 band and re-checked only rarely. We give up
	// fast — with the stepped backoff below (1d, 1d, 3d, ...) attempt 3 lands after
	// ~5 days of trying. This is safe because operators can force an immediate re-check
	// anytime via the library "refresh incomplete" / per-item refresh endpoints, and
	// because media_items.episode_metadata_incomplete is left untouched so those paths
	// still find the item.
	refreshDebtEpisodeTerminalAttempts = 3
	// refreshDebtTerminalPriority sorts terminal debt below the default band (100) so it
	// never front-runs legitimately-due content.
	refreshDebtTerminalPriority = 50
	// refreshDebtTerminalDelay is the rare automatic safety re-check for terminal debt,
	// so late-arriving provider data is eventually picked up without operator action.
	refreshDebtTerminalDelay = 90 * 24 * time.Hour
)

// isTerminalEpisodeDebt reports that an episode-incomplete debt row has exhausted its
// attempts and almost certainly cannot be improved by another provider fetch. The signal
// is purely the persistent attempt_count on the row: resolved rows are deleted, so a row
// that still exists with a high attempt count has been re-processed many times without
// ever completing.
func isTerminalEpisodeDebt(reasonMask int64, attemptCount int) bool {
	return attemptCount >= refreshDebtEpisodeTerminalAttempts &&
		hasRefreshDebtReason(reasonMask, RefreshDebtReasonEpisodeIncomplete)
}

// isParkedEpisodeDebt reports terminal episode-incomplete debt with no other reason, the
// debt nextRefreshDelay parks on the rare terminal cadence. A row that also carries a
// still-fixable reason keeps that reason's normal backoff.
func isParkedEpisodeDebt(reasonMask int64, attemptCount int) bool {
	return isTerminalEpisodeDebt(reasonMask, attemptCount) &&
		reasonMask&^RefreshDebtReasonEpisodeIncomplete == 0
}

// effectiveRefreshDebtPriority demotes terminal episode-incomplete debt off the priority-300
// band. If the row also carries a still-fixable reason it falls to that reason's band (not
// the floor), so a series with real core/provider-id debt keeps refreshing at the right
// cadence; pure episode-incomplete debt falls to the terminal floor.
func effectiveRefreshDebtPriority(reasonMask int64, attemptCount int) int {
	if isTerminalEpisodeDebt(reasonMask, attemptCount) {
		if demoted := reasonMask &^ RefreshDebtReasonEpisodeIncomplete; demoted != 0 {
			return refreshDebtPriority(demoted)
		}
		return refreshDebtTerminalPriority
	}
	return refreshDebtPriority(reasonMask)
}

func refreshDebtPriority(reasonMask int64) int {
	switch {
	case hasRefreshDebtReason(reasonMask, RefreshDebtReasonEpisodeIncomplete|refreshDebtReasonSavedMatch):
		return 300
	case hasRefreshDebtReason(reasonMask, RefreshDebtReasonStaleProviderID):
		return 250
	case hasRefreshDebtReason(reasonMask, RefreshDebtReasonProviderIDIncomplete):
		return 240
	case hasRefreshDebtReason(reasonMask, RefreshDebtReasonRefreshFailure):
		return 200
	case hasRefreshDebtReason(reasonMask, RefreshDebtReasonCoreMetadataIncomplete):
		return 150
	default:
		return 100
	}
}

func nextRefreshDelay(reasonMask int64, attemptCount int) time.Duration {
	// Only pure episode-incomplete debt is parked on the rare terminal cadence. If the row
	// also carries a still-fixable reason, that reason keeps driving the normal backoff (the
	// priority demotion in effectiveRefreshDebtPriority handles the queue ordering).
	if isParkedEpisodeDebt(reasonMask, attemptCount) {
		return refreshDebtTerminalDelay
	}
	if hasRefreshDebtReason(reasonMask, RefreshDebtReasonEpisodeIncomplete) {
		switch {
		case attemptCount <= 1:
			return 24 * time.Hour
		case attemptCount == 2:
			return 3 * 24 * time.Hour
		case attemptCount == 3:
			return 7 * 24 * time.Hour
		case attemptCount == 4:
			return 14 * 24 * time.Hour
		default:
			return 30 * 24 * time.Hour
		}
	}

	switch {
	case attemptCount <= 1:
		return 24 * time.Hour
	case attemptCount == 2:
		return 3 * 24 * time.Hour
	case attemptCount == 3:
		return 7 * 24 * time.Hour
	case attemptCount == 4:
		return 14 * 24 * time.Hour
	default:
		return 30 * 24 * time.Hour
	}
}

func nextRefreshAtForDebt(reasonMask int64, attemptCount int, now time.Time) time.Time {
	return now.Add(nextRefreshDelay(reasonMask, attemptCount))
}

// nextRefreshAtForEpisodeDebt is nextRefreshAtForDebt for debt held by
// episodes. A recent episode can owe debt only because it is recent (a TBA/TBD
// title or a missing still), so the row is due again no later than the moment
// the first of them leaves EpisodeRecentStillWindow. Without that, terminal
// parking would hold the debt for up to 90 days after the rule stops applying.
// A TBA/TBD title is also due a day after the episode airs, while that time is
// still ahead: providers usually replace the placeholder by then, and parking
// would otherwise hold it until the window closes, up to 45 days later. This
// covers an episode that aired within the last day too, so a sweep in that day
// keeps the check.
func nextRefreshAtForEpisodeDebt(reasonMask int64, attemptCount int, now time.Time, episodes ...*models.Episode) time.Time {
	next := nextRefreshAtForDebt(reasonMask, attemptCount, now)
	earlier := func(at time.Time) {
		if at.After(now) && at.Before(next) {
			next = at
		}
	}
	for _, ep := range episodes {
		if ep == nil || ep.AirDate == nil {
			continue
		}
		// The window still covers an air date exactly EpisodeRecentStillWindow
		// old, so wake just after it closes.
		windowEnd := ep.AirDate.Add(EpisodeRecentStillWindow + time.Minute)
		earlier(windowEnd)
		if titleutil.IsProvisionalEpisodeTitle(ep.Title) {
			earlier(ep.AirDate.Add(24 * time.Hour))
		}
	}
	return next
}

// logRefreshDebtTerminal emits a one-time notice when an episode-incomplete debt row first
// crosses into the terminal give-up state, so the demotion is observable in logs rather
// than silent. Logging on the exact transition attempt keeps it to a single line per row,
// so only the sync for the target whose claim or failure set the count may call it;
// series-wide sweeps that re-sync other rows must not. attemptCounted says whether that
// claim or failure counted an attempt: an on-demand or manual refresh that succeeds counts
// none and leaves the row at the terminal count, so its sync must not report it again.
func logRefreshDebtTerminal(targetType, contentID string, reasonMask int64, attemptCount int, attemptCounted bool) {
	if attemptCounted &&
		attemptCount == refreshDebtEpisodeTerminalAttempts &&
		isTerminalEpisodeDebt(reasonMask, attemptCount) {
		slog.Warn("metadata: episode-incomplete refresh debt reached terminal attempts; demoting off top priority",
			"target_type", NormalizeRefreshTargetType(targetType),
			"content_id", contentID,
			"attempt_count", attemptCount,
			"reason_mask", reasonMask,
		)
	}
}

// countedRefreshAttemptKey carries the debt target whose claim counted the attempt that
// the refresh on this context serves. ClaimDue counts the attempt when it claims the row,
// so the refresh and its debt syncs never count it again themselves.
type countedRefreshAttemptKey struct{}

// withCountedRefreshAttempt marks ctx as serving a claimed attempt on the target.
func withCountedRefreshAttempt(ctx context.Context, targetType, contentID string) context.Context {
	return context.WithValue(ctx, countedRefreshAttemptKey{}, refreshTargetKey(targetType, contentID))
}

// refreshAttemptCounted reports whether ctx serves a claimed attempt on the target.
func refreshAttemptCounted(ctx context.Context, targetType, contentID string) bool {
	key, _ := ctx.Value(countedRefreshAttemptKey{}).(string)
	return key != "" && key == refreshTargetKey(targetType, contentID)
}

func refreshDebtReasonsForItem(item *models.MediaItem) int64 {
	if item == nil {
		return 0
	}

	var reasonMask int64
	if hasCoreMetadataRefreshDebt(item) {
		reasonMask |= RefreshDebtReasonCoreMetadataIncomplete
	}
	if hasProviderIDRefreshDebt(item) {
		reasonMask |= RefreshDebtReasonProviderIDIncomplete
	}
	if item.RefreshFailures > 0 && strings.EqualFold(strings.TrimSpace(item.Status), "matched") {
		reasonMask |= RefreshDebtReasonRefreshFailure
	}
	return reasonMask
}

func hasProviderIDRefreshDebt(item *models.MediaItem) bool {
	if item == nil || !strings.EqualFold(strings.TrimSpace(item.Status), "matched") {
		return false
	}
	if strings.TrimSpace(item.TmdbID) != "" {
		return false
	}
	return strings.TrimSpace(item.TvdbID) != "" || strings.TrimSpace(item.ImdbID) != ""
}

func hasCoreMetadataRefreshDebt(item *models.MediaItem) bool {
	if item == nil || !strings.EqualFold(strings.TrimSpace(item.Status), "matched") {
		return false
	}
	hasRatings := item.RatingIMDB != nil ||
		item.RatingTMDB != nil ||
		item.RatingRTCritic != nil ||
		item.RatingRTAudience != nil

	return strings.TrimSpace(item.Overview) == "" ||
		strings.TrimSpace(item.PosterPath) == "" ||
		strings.TrimSpace(item.BackdropPath) == "" ||
		!hasRatings
}
