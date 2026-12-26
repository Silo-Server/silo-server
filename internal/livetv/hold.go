package livetv

import (
	"fmt"
	"time"
)

// A provider sometimes answers a refresh with a degraded document: a
// fraction of its usual entries, an error page that parses as a few lines,
// another account's list. Applied, it would mark thousands of channels
// absent (gone from viewers' lineups until the next good refresh, the
// shared-guide-id clock started, list numbers moved) or blank the guide. A
// refresh that would shrink what is there by most of it is held instead:
// nothing it read is applied, and the source's status says so.
//
// A hold lasts until a later refresh is back within bounds, the source's
// address is changed (a different list is expected then), or an
// administrator applies it: a forced refresh applies what it reads, once.
// Nothing applies a held refresh on its own: a provider's outage often
// answers the same stub list, or a guide of channels and no programs, for a
// day or a weekend, and applying it would wipe a working lineup.

// SourceHeld is the status of a source whose last refresh was held; its
// StatusCode is HeldShrank, HeldExpired or HeldRekeyed.
const SourceHeld SourceStatus = "held"

const (
	// HeldShrank is a held refresh that read far fewer channels, or a guide
	// far fewer channels or programs, than the source has.
	HeldShrank = "shrank"
	// HeldExpired means no show in the document reaches the current or
	// upcoming guide, while the published schedule has future shows.
	HeldExpired = "expired"
	// HeldRekeyed is a held lineup refresh whose channels all changed
	// identity: every present channel's key is gone, and as many new ones or
	// more are listed. Applied, the old channels go absent with their
	// settings, and the new ones are added turned off.
	HeldRekeyed = "rekeyed"
)

const (
	// HoldMinAbsent is how many present channels a refresh must mark
	// absent to be held, beside more than half of them: a source of a few
	// dozen channels is never held.
	HoldMinAbsent = 50
	// HoldMinGuideChannels and HoldMinGuidePrograms are what a guide's last
	// applied document must have held for a refresh of it to be held.
	HoldMinGuideChannels = 20
	HoldMinGuidePrograms = 1000
	// HoldReportEvery is how often a hold that persists is logged again.
	HoldReportEvery = 24 * time.Hour
)

// HeldRefresh is what a held refresh read, beside what the source still
// has. Listed is a lineup's channels, Absent the present ones it would mark
// absent and New the ones it lists that are not present; Channels and
// Programs a guide document's. Since is when the source was first held, of
// the refreshes held since one was last applied.
type HeldRefresh struct {
	Listed, Absent, New int
	Channels, Programs  int
	Since               time.Time
}

// HeldError is a refresh the gate held. Code is HeldShrank, HeldExpired or HeldRekeyed.
// From is what the source has (its present channels, or a guide's
// channels), To what the refresh read; for a lineup, Absent and New are
// HeldRefresh's; for a guide, FromPrograms and ToPrograms are the same of
// its programs. Since is HeldRefresh's. Report is set on the refresh that
// started the hold and on the first of each HoldReportEvery it persists:
// the ones to log.
type HeldError struct {
	Code                     string
	From, To                 int
	Absent, New              int
	FromPrograms, ToPrograms int
	Since                    time.Time
	Report                   bool
}

func (e *HeldError) Error() string {
	if e.Code == HeldExpired {
		return "livetv: refresh held (expired): no current or upcoming programs"
	}
	return fmt.Sprintf("livetv: refresh held (%s): it would shrink %d to %d", e.Code, e.From, e.To)
}

// ShouldHoldLineup reports a lineup refresh to hold: one that would mark
// absent more than half of the source's present channels, and at least
// HoldMinAbsent of them.
func ShouldHoldLineup(present, absent int) bool {
	return absent >= HoldMinAbsent && 2*absent > present
}

// Rekeyed reports a held lineup whose channels all changed identity: none
// of the present ones listed, and as many or more new ones.
func Rekeyed(present, absent, added int) bool {
	return absent == present && added >= absent
}

// ShouldHoldGuide reports a guide refresh to hold: one whose document holds
// fewer than half the channels, or fewer than half the programs, of the
// last applied one, when that one held at least HoldMinGuideChannels
// channels or HoldMinGuidePrograms programs.
func ShouldHoldGuide(lastChannels, channels, lastPrograms, programs int) bool {
	return (lastChannels >= HoldMinGuideChannels && 2*channels < lastChannels) ||
		(lastPrograms >= HoldMinGuidePrograms && 2*programs < lastPrograms)
}

// HoldStart is when a hold read at now started, from the source's status,
// hold start and last refresh before it, and whether to report it: a hold
// starts at the first held refresh, and is reported then and on the first
// refresh of each HoldReportEvery after. A new hold starts at now to the
// microsecond, as the database keeps it.
func HoldStart(status SourceStatus, since, last *time.Time, now time.Time) (time.Time, bool) {
	if status != SourceHeld || since == nil {
		return now.Truncate(time.Microsecond), true
	}
	if last == nil {
		return *since, true
	}
	return *since, now.Sub(*since)/HoldReportEvery > last.Sub(*since)/HoldReportEvery
}
