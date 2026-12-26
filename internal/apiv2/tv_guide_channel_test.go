package apiv2

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestTVGuideOfOneChannel pins the single-channel guide read: channel_id
// answers that channel's row and no other, under the window rules of any
// guide read, with nothing more to page. The channel is read as getTVChannel
// reads it, so one the profile took out of its lists still has a row: a
// remembered last channel can show what is on next.
func TestTVGuideOfOneChannel(t *testing.T) {
	channels := numberedTVChannels(3)
	channels[2].Listed = false
	viewer := &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", cells: evenTVCells(4, "Show")}
	h := tvTestHandler(t, viewer)
	for _, id := range []string{"ch-001", "ch-002"} {
		rec := do(t, h, http.MethodGet, tvGuideQuery(url.Values{"channel_id": {id}}), "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", id, rec.Code, rec.Body.String())
		}
		var page TVGuide
		decodeBody(t, rec.Body, &page)
		if len(page.Items) != 1 || string(page.Items[0].Channel.ID) != id || len(page.Items[0].Cells) != 4 ||
			page.Page == nil || page.Page.HasMore || page.Page.NextCursor != "" || page.LineupRevision != "r1" {
			t.Errorf("%s: guide = %s; want that channel's four cells and no further page", id, rec.Body.String())
		}
		if page.Start.Format(time.RFC3339) != tvTestStart || !page.End.Equal(page.Start.Add(6*time.Hour)) {
			t.Errorf("%s: window %s to %s; want the six hours asked for", id, page.Start.Time, page.End.Time)
		}
	}
	// A window over its limit is refused as on any guide read.
	rec := do(t, h, http.MethodGet, Prefix+"/tv/guide?channel_id=ch-001&start="+tvTestStart+"&end=2026-01-03T00:00:01Z", "", tvTestViewer)
	requireTVValidationError(t, rec, locationQueryEnd, codeOutOfRange)
}

// requireTVValidationError fails unless rec is a validation problem with
// the one error code at location.
func requireTVValidationError(t *testing.T, rec *httptest.ResponseRecorder, location, code string) {
	t.Helper()
	doc := requireProblem(t, rec, TypeValidationFailed)
	if len(doc.Errors) != 1 || doc.Errors[0].Location != location || doc.Errors[0].Code != code {
		t.Errorf("errors = %+v, want %s at %s", doc.Errors, code, location)
	}
}

// TestTVGuideOfOneChannelAnswersAsTheChannelReadDoes pins the not-found
// answer: a channel the guide cannot show by id is the problem getTVChannel
// answers for the same id, byte for byte, so the parameter is no second way
// to ask whether a channel exists.
func TestTVGuideOfOneChannelAnswersAsTheChannelReadDoes(t *testing.T) {
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1), timezone: "UTC", withheld: []string{"ch-withheld"}})
	for _, id := range []string{"ch-withheld", "ch-never"} {
		guide := do(t, h, http.MethodGet, Prefix+"/tv/guide?channel_id="+id, "", tvTestViewer)
		channel := do(t, h, http.MethodGet, Prefix+"/tv/channels/"+id, "", tvTestViewer)
		a, b := requireProblem(t, guide, TypeNotFound), requireProblem(t, channel, TypeNotFound)
		if a.Status != b.Status || a.Type != b.Type || a.Title != b.Title || a.Detail != b.Detail || a.Detail != "TV channel not found." {
			t.Errorf("%s: the guide answers %+v, the channel read %+v; want the same problem", id, a, b)
		}
	}
}

// TestTVGuideOfOneChannelTakesNoListFilter pins that channel_id and the
// filters over the listed channels are refused together, naming channel_id,
// and that a cursor of another query is not one of this query.
func TestTVGuideOfOneChannelTakesNoListFilter(t *testing.T) {
	channels := numberedTVChannels(3)
	channels[0].Favorite = true
	viewer := &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC",
		collections: []tv.VisibleCollection{{Collection: tv.Collection{ID: "col-1", Name: "All"}, ChannelIDs: []string{"ch-000"}}}}
	h := tvTestHandler(t, viewer)
	for _, filter := range []url.Values{{"collection_id": {"col-1"}}, {"favorites_only": {"true"}}, {"group": {"News"}}} {
		filter.Set("channel_id", "ch-000")
		rec := do(t, h, http.MethodGet, tvGuideQuery(filter), "", tvTestViewer)
		requireTVValidationError(t, rec, locationQueryChannelID, codeInvalid)
	}

	first := do(t, h, http.MethodGet, tvGuideQuery(url.Values{"limit": {"1"}}), "", tvTestViewer)
	var page TVGuide
	decodeBody(t, first.Body, &page)
	if page.Page == nil || page.Page.NextCursor == "" {
		t.Fatalf("a one-channel page of three channels has no cursor: %s", first.Body.String())
	}
	rec := do(t, h, http.MethodGet, tvGuideQuery(url.Values{"limit": {"1"}, "channel_id": {"ch-001"}, "cursor": {page.Page.NextCursor}}), "", tvTestViewer)
	requireProblem(t, rec, TypeInvalidCursor)
}

// zoneOffsets reads location's offsets over [from, to] as "instant offset"
// pairs.
func zoneOffsets(t *testing.T, zone, from, to string) []string {
	t.Helper()
	location, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatalf("load %s: %v", zone, err)
	}
	parse := func(raw string) time.Time {
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	var out []string
	for _, offset := range tvZoneOffsets(location, parse(from), parse(to)) {
		out = append(out, offset.From.Format(time.RFC3339)+" "+time.Duration(offset.UTCOffsetSeconds*int(time.Second)).String())
	}
	return out
}

// TestTVZoneOffsetsFollowTheZonesRules pins utc_offsets against the time
// zone database: one entry while the offset holds, one more at each change
// inside the span, the change's own instant included at either edge, and
// offsets that are not whole hours.
func TestTVZoneOffsetsFollowTheZonesRules(t *testing.T) {
	for name, c := range map[string]struct {
		zone, from, to string
		want           []string
	}{
		"UTC":             {"UTC", "2026-03-29T00:00:00Z", "2026-03-29T06:00:00Z", []string{"2026-03-29T00:00:00Z 0s"}},
		"no change":       {"Europe/Berlin", "2026-01-02T18:00:00Z", "2026-01-03T00:00:00Z", []string{"2026-01-02T18:00:00Z 1h0m0s"}},
		"clocks forward":  {"Europe/Berlin", "2026-03-28T23:00:00Z", "2026-03-29T05:00:00Z", []string{"2026-03-28T23:00:00Z 1h0m0s", "2026-03-29T01:00:00Z 2h0m0s"}},
		"clocks back":     {"America/New_York", "2026-11-01T03:00:00Z", "2026-11-01T09:00:00Z", []string{"2026-11-01T03:00:00Z -4h0m0s", "2026-11-01T06:00:00Z -5h0m0s"}},
		"ends at change":  {"Europe/Berlin", "2026-03-28T22:00:00Z", "2026-03-29T01:00:00Z", []string{"2026-03-28T22:00:00Z 1h0m0s", "2026-03-29T01:00:00Z 2h0m0s"}},
		"starts at it":    {"Europe/Berlin", "2026-03-29T01:00:00Z", "2026-03-29T04:00:00Z", []string{"2026-03-29T01:00:00Z 2h0m0s"}},
		"ends before it":  {"Europe/Berlin", "2026-03-28T22:00:00Z", "2026-03-29T00:59:59Z", []string{"2026-03-28T22:00:00Z 1h0m0s"}},
		"a half hour":     {"Australia/Lord_Howe", "2026-04-04T12:00:00Z", "2026-04-04T18:00:00Z", []string{"2026-04-04T12:00:00Z 11h0m0s", "2026-04-04T15:00:00Z 10h30m0s"}},
		"a quarter hour":  {"Asia/Kathmandu", "2026-06-01T00:00:00Z", "2026-06-01T06:00:00Z", []string{"2026-06-01T00:00:00Z 5h45m0s"}},
		"two in one span": {"Europe/Berlin", "2026-03-01T00:00:00Z", "2026-11-01T00:00:00Z", []string{"2026-03-01T00:00:00Z 1h0m0s", "2026-03-29T01:00:00Z 2h0m0s", "2026-10-25T01:00:00Z 1h0m0s"}},
	} {
		if got := zoneOffsets(t, c.zone, c.from, c.to); !slices.Equal(got, c.want) {
			t.Errorf("%s: offsets of %s = %v; want %v", name, c.zone, got, c.want)
		}
	}
}

// TestTVGuideCarriesItsZonesOffsets pins what a client with no time zone
// database gets from a guide page whose window crosses a daylight saving
// change: the zone's name as before and, beside it, the offset at the
// page's first instant and the new offset from the change on. The page's
// first instant is the start of a program that began before the window,
// because a client renders that time too. Applying the entries turns each
// cell's instants into the wall-clock times the zone's own rules give.
func TestTVGuideCarriesItsZonesOffsets(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	// Clocks in Berlin go from 02:00 to 03:00 at 2026-03-29T01:00:00Z.
	began := time.Date(2026, 3, 29, 0, 30, 0, 0, time.UTC)
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1), timezone: "Europe/Berlin",
		cells: func(channel tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
			film := &tv.Program{ID: "film", ChannelID: channel.ID, StartAt: began, EndAt: from.Add(time.Hour), Title: "Film"}
			late := &tv.Program{ID: "late", ChannelID: channel.ID, StartAt: film.EndAt, EndAt: to.Add(20 * time.Minute), Title: "Late"}
			return []tv.GuideCell{{StartAt: from, EndAt: film.EndAt, Program: film}, {StartAt: film.EndAt, EndAt: to, Program: late}}
		}}
	h := tvTestHandler(t, viewer)
	read := func(query string) TVGuide {
		t.Helper()
		rec := do(t, h, http.MethodGet, Prefix+"/tv/guide?"+query, "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("guide: status %d: %s", rec.Code, rec.Body.String())
		}
		var page TVGuide
		decodeBody(t, rec.Body, &page)
		return page
	}
	// wallClock renders an instant as a client with only the entries does.
	wallClock := func(page TVGuide, at time.Time) string {
		seconds := page.UTCOffsets[0].UTCOffsetSeconds
		for _, entry := range page.UTCOffsets {
			if !entry.From.After(at) {
				seconds = entry.UTCOffsetSeconds
			}
		}
		return at.UTC().Add(time.Duration(seconds) * time.Second).Format("15:04")
	}

	// The window starts ten minutes after the change: the program on air
	// began before it, at the old offset.
	page := read("start=2026-03-29T01:10:00Z&end=2026-03-29T03:10:00Z")
	if page.Timezone != "Europe/Berlin" || len(page.UTCOffsets) != 2 ||
		!page.UTCOffsets[0].From.Equal(began) || page.UTCOffsets[0].UTCOffsetSeconds != 3600 ||
		page.UTCOffsets[1].From.Format(time.RFC3339) != "2026-03-29T01:00:00Z" || page.UTCOffsets[1].UTCOffsetSeconds != 7200 {
		t.Fatalf("utc_offsets = %+v in %s; want +1 h from the program's start and +2 h from the change", page.UTCOffsets, page.Timezone)
	}
	var instants []time.Time
	for _, cell := range page.Items[0].Cells {
		instants = append(instants, cell.StartAt.Time, cell.EndAt.Time, cell.Program.StartAt.Time, cell.Program.EndAt.Time)
	}
	for _, at := range instants {
		if got, want := wallClock(page, at), at.In(berlin).Format("15:04"); got != want {
			t.Errorf("%s reads %s from the entries, %s by the zone's rules", at.Format(time.RFC3339), got, want)
		}
	}

	// The change inside the window: before it +1 h, from it +2 h.
	page = read("start=2026-03-28T23:00:00Z&end=2026-03-29T03:00:00Z")
	if len(page.UTCOffsets) != 2 || !page.UTCOffsets[0].From.Equal(page.Start.Time) || page.UTCOffsets[0].UTCOffsetSeconds != 3600 ||
		page.UTCOffsets[1].UTCOffsetSeconds != 7200 {
		t.Errorf("utc_offsets = %+v; want +1 h from start and +2 h from the change", page.UTCOffsets)
	}
	if got := wallClock(page, time.Date(2026, 3, 29, 0, 59, 59, 0, time.UTC)) + " " + wallClock(page, time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC)); got != "01:59 03:00" {
		t.Errorf("the last second before the change and the change read %s; want 01:59 03:00", got)
	}

	// A zone the server cannot compute in reads as UTC by name and by
	// offset, never one of each.
	viewer.timezone = "Nowhere/Never"
	page = read("start=2026-03-28T23:00:00Z&end=2026-03-29T03:00:00Z")
	if page.Timezone != "UTC" || len(page.UTCOffsets) != 1 || page.UTCOffsets[0].UTCOffsetSeconds != 0 {
		t.Errorf("guide in an unknown zone = %s %+v; want UTC at offset zero", page.Timezone, page.UTCOffsets)
	}
}
