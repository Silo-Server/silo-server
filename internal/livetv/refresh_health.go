package livetv

import "time"

// RefreshHealth is how a source's refreshes go, of a live source and of a
// guide source alike. Only a refresh that failed counts here: one that was
// held read the source well.
type RefreshHealth struct {
	// LastSuccessAt is when a refresh was last applied, nil when none is
	// known to have been.
	LastSuccessAt *time.Time
	// FailingSince is when the first of the failed refreshes in a row
	// failed, and Failures how many there are: nil and 0 while Status is
	// not SourceFailed.
	FailingSince *time.Time
	Failures     int
	// MissingFile is, while the source fails with FailureFileNotFound, the
	// file's path inside the import directory. Never an address.
	MissingFile string
}

// refreshRetries are RefreshRetry's answers for 1, 2, 3 and more failures.
var refreshRetries = []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}

// RefreshRetry is how long after the last of failures failed refreshes in a
// row, at least one, the next is tried.
func RefreshRetry(failures int) time.Duration {
	return refreshRetries[min(max(failures, 1), len(refreshRetries))-1]
}

// NextRefresh is when a source that is on is read again by itself: interval
// after its last refresh, sooner after one that failed (RefreshRetry),
// and at once when it was never read. ok is false for an interval of 0,
// which refreshes only when an administrator asks.
func NextRefresh(status SourceStatus, last *time.Time, failures int, interval time.Duration) (at time.Time, ok bool) {
	switch {
	case interval <= 0:
		return time.Time{}, false
	case last == nil:
		return time.Time{}, true
	case status == SourceFailed && failures > 0:
		return last.Add(min(RefreshRetry(failures), interval)), true
	}
	return last.Add(interval), true
}

// RefreshState is what a stored source says of its next refresh, in the
// order both kinds of source select it.
type RefreshState struct {
	ID            string
	Status        SourceStatus
	LastRefreshAt *time.Time
	Failures      int
	IntervalSecs  int
}

// Next is NextRefresh for the source.
func (s RefreshState) Next() (time.Time, bool) {
	return NextRefresh(s.Status, s.LastRefreshAt, s.Failures, time.Duration(s.IntervalSecs)*time.Second)
}

// NextRetryAt is when a failing source is tried again by itself, nil when it
// is not failing or nothing will: it is off, has no address, or refreshes
// only when an administrator asks.
func (h RefreshHealth) NextRetryAt(status SourceStatus, on bool, last *time.Time, interval time.Duration) *time.Time {
	if at, ok := NextRefresh(status, last, h.Failures, interval); ok && on && status == SourceFailed && last != nil {
		return &at
	}
	return nil
}

// GuideEarly is what a guide source keeps for its early refresh. Many
// channels' listings can run out well before the next planned refresh: a
// provider's file often reaches only into the night. The guide is then read
// once in between, GuideEarlyBefore ahead of the time a tenth of its
// channels have run out, and no sooner than halfway: a guide file is large,
// and one that is always short is short again. After an early refresh that
// brought nothing later, there is none for GuideEarlyRest.
type GuideEarly struct {
	// EarlyRefreshAt is when that refresh is due, nil for none.
	EarlyRefreshAt *time.Time
	// ListingsUntil is when a tenth of the channels the source feeds have
	// run out of listings, as its last applied refresh left them.
	ListingsUntil *time.Time
	// EarlyIdleAt is when an early refresh last brought nothing later.
	EarlyIdleAt *time.Time
}

const (
	GuideEarlyBefore = 30 * time.Minute
	GuideEarlyRest   = 7 * 24 * time.Hour
	guideEarlyShare  = 10
)

// NextEarly is GuideEarly after the source was read at now, which left each
// channel it feeds with listings until ends, sorted. A channel that has run
// out counts, with that end: a file read again unchanged would otherwise
// seem to reach further, for having fewer channels.
func (g GuideSource) NextEarly(ends []time.Time, now time.Time) GuideEarly {
	next := GuideEarly{EarlyIdleAt: g.EarlyIdleAt}
	if len(ends) == 0 || g.RefreshInterval <= 0 {
		return next
	}
	until := ends[(len(ends)-1)/guideEarlyShare]
	next.ListingsUntil = &until
	if early := g.EarlyRefreshAt; early != nil && !now.Before(*early) && g.LastRefreshAt != nil && now.Before(g.LastRefreshAt.Add(g.RefreshInterval)) {
		// This was the early one: the next is the planned one.
		if g.ListingsUntil != nil && !until.After(g.ListingsUntil.Add(GuideEarlyBefore)) {
			next.EarlyIdleAt = &now
		}
		return next
	}
	if g.EarlyIdleAt != nil && now.Sub(*g.EarlyIdleAt) < GuideEarlyRest {
		return next
	}
	at := until.Add(-GuideEarlyBefore)
	if half := now.Add(g.RefreshInterval / 2); at.Before(half) {
		at = half
	}
	if at.Before(now.Add(g.RefreshInterval)) {
		next.EarlyRefreshAt = &at
	}
	return next
}
