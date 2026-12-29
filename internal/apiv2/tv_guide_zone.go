package apiv2

import (
	"context"
	"log/slog"
	"time"
	_ "time/tzdata" // zone rules for a host with no zoneinfo directory; a dependency already links it, this names the need
)

// tvGuideMaxOffsets bounds utc_offsets. A zone changes its offset a few
// times a year at most, and a page spans hours, so no real page comes near
// it; it is what stops the walk over a zone whose data would not.
const tvGuideMaxOffsets = 16

// tvGuideOffsets answers a page's utc_offsets: zone's offset from UTC over
// every instant the page names. Those are the window [from, to] and the
// programs of rows, which keep their own start and end and so can begin
// before the window and end after it; a client renders those times too.
//
// It also answers the zone the offsets are of. That is zone, except for a
// zone whose rules cannot be loaded, which reads as UTC with offset zero:
// the name and the offsets must agree, because a client that has a time
// zone database uses the first and a client that has none the second.
//
// The rules are the host's when it has a zoneinfo directory and the copy
// compiled into the server otherwise (time.LoadLocation's order). The names
// a profile may set are the compiled list's (settingscontract.ValidTimeZone),
// so a name always loads.
func tvGuideOffsets(ctx context.Context, zone string, rows []TVGuideRow, from, to time.Time) (string, []TVUTCOffset) {
	zone, location := tvZoneOf(ctx, zone)
	for _, row := range rows {
		for _, cell := range row.Cells {
			// A program and a block keep their own start and end.
			start, end := cell.StartAt.Time, cell.EndAt.Time
			switch {
			case cell.Program != nil:
				start, end = cell.Program.StartAt.Time, cell.Program.EndAt.Time
			case cell.Block != nil:
				start, end = cell.Block.StartAt.Time, cell.Block.EndAt.Time
			}
			if start.Before(from) {
				from = start
			}
			if end.After(to) {
				to = end
			}
		}
	}
	return zone, tvZoneOffsets(location, from, to)
}

// tvZoneOf loads zone's rules. A zone whose rules cannot be loaded reads as
// UTC, by name and by rules alike.
func tvZoneOf(ctx context.Context, zone string) (string, *time.Location) {
	location, err := time.LoadLocation(zone)
	if err != nil {
		slog.WarnContext(ctx, "TV time zone rules unavailable; the guide reads in UTC", "component", "tv", "error", err)
		return "UTC", time.UTC
	}
	return zone, location
}

// tvZoneOffsets lists location's offset from UTC at from and each change of
// it up to and including to, in time order.
func tvZoneOffsets(location *time.Location, from, to time.Time) []TVUTCOffset {
	_, seconds := from.In(location).Zone()
	offsets := []TVUTCOffset{{From: NewInstant(from), UTCOffsetSeconds: seconds}}
	// A zone period can end without the offset changing (a renamed
	// abbreviation); the walk is bounded for those too.
	for at, periods := from, 0; len(offsets) < tvGuideMaxOffsets && periods < 4*tvGuideMaxOffsets; periods++ {
		_, next := at.In(location).ZoneBounds()
		if next.IsZero() || next.After(to) {
			break
		}
		if _, seconds = next.Zone(); seconds != offsets[len(offsets)-1].UTCOffsetSeconds {
			offsets = append(offsets, TVUTCOffset{From: NewInstant(next), UTCOffsetSeconds: seconds})
		}
		at = next
	}
	return offsets
}
