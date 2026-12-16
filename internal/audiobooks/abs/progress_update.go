package abs

import (
	"math"
	"time"

	"github.com/google/uuid"
)

// markAsFinishedTimeRemaining is Audiobookshelf's default library setting
// markAsFinishedTimeRemaining: progress with less than this many seconds left
// is finished. Silo has no per-library Audiobookshelf settings, so every
// library uses the default, and markAsFinishedPercentComplete stays unset.
const markAsFinishedTimeRemaining = 10.0

// ProgressPatch is one update of a profile's progress on a book, in the
// fields of an Audiobookshelf progress payload. A nil field is absent from
// the payload and leaves the stored value as it is.
type ProgressPatch struct {
	UserID    string
	ProfileID string
	ContentID string

	CurrentTime      *float64
	Duration         *float64
	IsFinished       *bool
	HideFromContinue *bool

	// LastUpdate is the client's time for the update (Audiobookshelf's
	// lastUpdate), which becomes an updated row's update time. A new row,
	// or a zero LastUpdate, takes the time of the write.
	LastUpdate time.Time
	// SkipIfStoredNewer skips the update when the stored row's update time
	// is after LastUpdate: an offline session uploaded late does not
	// overwrite newer progress (Audiobookshelf syncLocalSession).
	SkipIfStoredNewer bool
	// NotResetSince skips the update when the book's progress was reset or
	// hidden at or after this time, so a play that began before a reset
	// cannot bring the cleared progress back. Zero disables the check.
	NotResetSince time.Time
	// RequireOpenSessionID, when non-empty, requires that the named
	// abs_playback_sessions row is still open (closed_at IS NULL) while the
	// progress update commits, preventing a delayed periodic sync from
	// overwriting a final close position.
	RequireOpenSessionID string
}

// parseABSUnixMillis converts a client-supplied Unix millisecond timestamp
// into a time.Time bounded to (0, now]. Non-finite or non-positive values are
// rejected, and future values are clamped to now so a client cannot poison
// progress ordering or overflow int64 conversion.
func parseABSUnixMillis(v float64, now time.Time) (time.Time, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return time.Time{}, false
	}
	nowMs := float64(now.UnixMilli())
	if v >= nowMs {
		return now, true
	}
	return time.UnixMilli(int64(v)), true
}

// ApplyProgressPatch returns the progress an update leaves, following
// Audiobookshelf's User.createUpdateMediaProgressFromPayload and
// MediaProgress.applyProgressUpdate:
//
//   - A new row takes the payload as it is; no finish threshold applies.
//   - Un-finishing a finished row resets its position to 0 and ignores the
//     payload's currentTime.
//   - Moving the position clears hideFromContinueListening unless the
//     payload sets it.
//   - Less than markAsFinishedTimeRemaining seconds left finishes the row;
//     moving a finished row's position anywhere else un-finishes it.
//
// Silo stores no position on a finished row (its native Continue Watching
// reads a position as a resume point), so a finished row reads back at 0.
func ApplyProgressPatch(cur *ProgressRow, p ProgressPatch) ProgressRow {
	if cur == nil {
		return newProgressRow(p)
	}
	next := *cur
	currentTime := p.CurrentTime
	if p.IsFinished != nil && !*p.IsFinished && cur.IsFinished {
		next.CurrentSeconds = 0
		currentTime = nil
	}
	if currentTime != nil {
		next.CurrentSeconds = *currentTime
	}
	if p.Duration != nil {
		next.DurationSeconds = *p.Duration
	}
	if p.IsFinished != nil {
		next.IsFinished = *p.IsFinished
	}
	if p.HideFromContinue != nil {
		next.HideFromContinue = *p.HideFromContinue
	}
	moved := next.CurrentSeconds != cur.CurrentSeconds
	if moved && (p.HideFromContinue == nil || !*p.HideFromContinue) {
		next.HideFromContinue = false
	}
	nearEnd := next.DurationSeconds > 0 && next.DurationSeconds-next.CurrentSeconds < markAsFinishedTimeRemaining
	switch {
	case !next.IsFinished && nearEnd:
		next.IsFinished = true
	case next.IsFinished && moved && !nearEnd:
		next.IsFinished = false
	}
	return next
}

// newProgressRow is the row a payload creates: the payload as it is.
func newProgressRow(p ProgressPatch) ProgressRow {
	next := ProgressRow{UserID: p.UserID, ProfileID: p.ProfileID, ContentID: p.ContentID}
	if p.Duration != nil {
		next.DurationSeconds = *p.Duration
	}
	if p.CurrentTime != nil {
		next.CurrentSeconds = *p.CurrentTime
	}
	if p.IsFinished != nil {
		next.IsFinished = *p.IsFinished
	}
	if p.HideFromContinue != nil {
		next.HideFromContinue = *p.HideFromContinue
	}
	return next
}

// progressIDSpace namespaces the UUIDs ProgressID derives.
var progressIDSpace = uuid.MustParse("4f0f4c1e-58a7-4c63-9d0e-6a7c3b2d1e90")

// ProgressID is the Audiobookshelf mediaProgress id of a profile's progress
// on a book: a UUID derived from the row's key, so it is stable across
// servers, differs between profiles of one account, and never equals a
// library item id.
func ProgressID(userID, profileID, contentID string) string {
	return uuid.NewSHA1(progressIDSpace, []byte(userID+"\x00"+profileID+"\x00"+contentID)).String()
}
