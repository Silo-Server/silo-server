package tv

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// Time of a live channel that no guide listing covers.
//
// Nothing is stored for it. A read makes one slot of each stretch between
// two listings, from the end of the one to the start of the other, however
// long: a slot of origin placeholder, titled with the channel's name, that
// the access rules decide by the channel alone (viewer.admitsLiveSlot). So
// every live channel has something on at every moment, whether or not a
// guide knows it.
//
// Servers before this one stored such slots, an hour each, two days ahead.
// Every read leaves stored ones out; they age out with other old rows.

// minNoListing is the shortest stretch that is a slot of its own. A shorter
// one is a guide's rounding between two programs, and stays unavailable time.
const minNoListing = time.Minute

// noListingDay is what a stretch with no listing before it, or none after
// it, is cut to: the days (UTC) the read touches, and a day at least.
const noListingDay = 24 * time.Hour

// noListingPrefix begins the id of such a slot: the prefix, the end of the
// listing before it (microseconds, base 36, 0 when none is stored), a dot
// and the channel. The id is the same through every window that shows the
// slot, and names it without a row.
const noListingPrefix = "nl."

func noListingID(channelID string, after time.Time) string {
	var micros int64
	if !after.IsZero() {
		micros = after.UnixMicro()
	}
	return noListingPrefix + strconv.FormatInt(micros, 36) + "." + channelID
}

// parseNoListingID reads an id noListingID made.
func parseNoListingID(id string) (channelID string, after time.Time, ok bool) {
	rest, ok := strings.CutPrefix(id, noListingPrefix)
	if !ok {
		return "", time.Time{}, false
	}
	number, channelID, ok := strings.Cut(rest, ".")
	micros, err := strconv.ParseInt(number, 36, 64)
	if !ok || err != nil || micros < 0 || channelID == "" {
		return "", time.Time{}, false
	}
	if micros > 0 {
		after = time.UnixMicro(micros).UTC()
	}
	return channelID, after, true
}

// hasNoListings reports a channel whose time without a listing is such a
// slot: a live one, unless an administrator set it to show nothing there.
func (c Channel) hasNoListings() bool { return c.isLive() && !c.GuideBlank }

// noListing is the slot of a stretch of the channel from after, the end of
// the listing before it, to before, the start of the one after it, for a
// read of [from, to]. Either is zero when no such listing is stored, and
// that end of the slot is then the edge of a day outside the read. It
// answers nil when the stretch is too short to be a slot.
func (c Channel) noListing(after, before, from, to time.Time) *Program {
	slot := &Program{ID: noListingID(c.ID, after), ChannelID: c.ID, StartAt: after, EndAt: before,
		Title: c.Name, Categories: []string{}, Origin: ProgramOriginPlaceholder}
	if after.IsZero() {
		if first := before.Add(-noListingDay); !before.IsZero() && first.Before(from) {
			from = first
		}
		slot.StartAt = from.UTC().Truncate(noListingDay)
	}
	if before.IsZero() {
		if last := after.Add(noListingDay); last.After(to) {
			to = last
		}
		slot.EndAt = to.UTC().Truncate(noListingDay).Add(noListingDay)
	}
	if slot.EndAt.Sub(slot.StartAt) < minNoListing {
		return nil
	}
	return slot
}

// getNoListing reads the slot id names, as it is at now: the channel's name
// is left for the caller, which reads the channel anyway. It is ErrNotFound
// when the listing it follows is gone, or another has taken its time.
func (r *Repository) getNoListing(ctx context.Context, id string, now time.Time) (Program, error) {
	channelID, after, ok := parseNoListingID(id)
	if !ok {
		return Program{}, ErrNotFound
	}
	var previous, next *time.Time
	err := r.db.QueryRow(ctx, `
		SELECT (SELECT end_at FROM tv_epg_programs WHERE channel_id = $1 AND start_at < $2 AND origin <> 'placeholder' ORDER BY start_at DESC LIMIT 1),
			(SELECT start_at FROM tv_epg_programs WHERE channel_id = $1 AND start_at >= $2 AND origin <> 'placeholder' ORDER BY start_at LIMIT 1)`,
		channelID, after).Scan(&previous, &next)
	if err != nil {
		return Program{}, storeError(err)
	}
	if !after.IsZero() && (previous == nil || !previous.Equal(after)) {
		return Program{}, ErrNotFound
	}
	var before time.Time
	if next != nil {
		before = *next
	}
	slot := Channel{ID: channelID}.noListing(after, before, now, now)
	if slot == nil {
		return Program{}, ErrNotFound
	}
	return *slot, nil
}

// listingGaps finds the stretches without a listing as one channel's stored
// slots pass in order, those the profile may not see included: a hidden
// program is not time without one.
type listingGaps struct {
	channel  Channel
	from, to time.Time
	// after is the end of the last slot passed; zero before the first.
	after time.Time
}

// upTo answers the slot for the stretch before a stored slot that starts at
// start, or, for a zero start, after the last; nil when there is none. An
// inactive value answers none.
func (g *listingGaps) upTo(start time.Time) *Program {
	if !g.channel.hasNoListings() || !start.IsZero() && !start.After(g.after) {
		return nil
	}
	return g.channel.noListing(g.after, start, g.from, g.to)
}

// pass moves past a stored slot that ends at end.
func (g *listingGaps) pass(end time.Time) {
	if end.After(g.after) {
		g.after = end
	}
}
