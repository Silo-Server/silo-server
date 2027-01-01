package apiv2

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvOnNowChannelFixtureCases is the on-now read of one channel with the
// programs after the one on air. It comes last among the fixture cases.
func tvOnNowChannelFixtureCases(viewer map[string]string) []fixtureCase {
	return []fixtureCase{{
		name: "tv_on_now_channel", operationID: "getTVOnNow", method: http.MethodGet,
		path:    Prefix + "/tv/on-now?channel_id=ch-000&upcoming=5&backdrop_width=640",
		headers: viewer, status: http.StatusOK, schema: "#/components/schemas/TVOnNow", assertHeaders: []string{"Content-Type"},
		scenario: "What is playing on one channel and what follows: the page holds that channel's item alone, with upcoming listing the programs after the one on air, the first of them equal to next.",
		deps: func(_ *testing.T, deps *Dependencies) {
			settings := tv.DefaultSettings()
			settings.Enabled = true
			deps.TV, deps.TVViewer = fakeTV{settings: settings}, fixtureTVOnNowViewer()
			deps.Now = func() time.Time { return tvOnNowTime }
		},
	}}
}

// TestTVOnNowOfOneChannel pins the on-now read of one channel through the
// route: channel_id answers that channel's item alone with no further page,
// for a channel the profile unlisted too; upcoming lists the programs after
// the one on air, each with its summary, the first equal to next, and the
// response without it carries no list; the parameters reach the service as
// sent; and the refusals are the guide's and the channel read's.
func TestTVOnNowOfOneChannel(t *testing.T) {
	viewer := fixtureTVOnNowViewer()
	viewer.channels[1].Listed = false
	h := tvOnNowHandler(t, viewer)

	page := readTVOnNow(t, h, "channel_id=ch-000&upcoming=5")
	if len(page.Items) != 1 || page.Page == nil || page.Page.HasMore || page.Page.NextCursor != "" || !page.ServerTime.Equal(tvOnNowTime) || page.LineupRevision != viewer.revision {
		t.Fatalf("page = %+v; want the one channel's item and no further page", page)
	}
	item := page.Items[0]
	if string(item.Channel.ID) != "ch-000" || item.Now == nil || string(item.Now.Program.ID) != "prog-1" || item.Next == nil || len(item.Upcoming) != 1 ||
		item.Upcoming[0].Program.ID != item.Next.Program.ID || item.Upcoming[0].Summary == nil || item.Upcoming[0].Summary.SeriesTitle != "The Long Voyage" {
		t.Errorf("item = %+v; want the film on air and the one episode after it, listed with its summary", item)
	}
	if query := viewer.onNowQueries[len(viewer.onNowQueries)-1]; query.ChannelID != "ch-000" || query.Upcoming != 5 || query.CollectionID != "" {
		t.Errorf("the service was asked %+v; want the channel and a list of five", query)
	}
	// An unlisted channel has an item here, and none in the lineup read.
	if unlisted := readTVOnNow(t, h, "channel_id=ch-001&upcoming=2"); len(unlisted.Items) != 1 || unlisted.Items[0].Channel.Listed ||
		unlisted.Items[0].Now != nil || unlisted.Items[0].Reason != "no_program" || len(unlisted.Items[0].Upcoming) != 1 {
		t.Errorf("the unlisted channel = %+v; want its item, not listed, with nothing on air and what is next", unlisted.Items)
	}
	for _, query := range []string{"", "channel_id=ch-000", "upcoming=0"} {
		rec := do(t, h, http.MethodGet, Prefix+"/tv/on-now?"+query, "", tvTestViewer)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"upcoming"`) {
			t.Errorf("?%s: status %d with an upcoming list; want the response as it was before the parameter", query, rec.Code)
		}
	}
	if lists := readTVOnNow(t, h, "upcoming=3"); len(lists.Items[0].Upcoming) != 1 || len(lists.Items[2].Upcoming) != 0 {
		t.Errorf("the lineup read with upcoming: %+v; want a list on the channel that has something after", lists.Items)
	}

}

// TestTVOnNowOfOneChannelRefusals pins what the read refuses: a channel
// outside the projection as the channel read refuses it, channel_id with a
// list filter, a list longer than five, and a cursor of another query.
func TestTVOnNowOfOneChannelRefusals(t *testing.T) {
	h := tvOnNowHandler(t, fixtureTVOnNowViewer())
	for _, id := range []string{"ch-withheld", "ch-never"} {
		a := requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?channel_id="+id, "", tvTestViewer), TypeNotFound)
		b := requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/channels/"+id, "", tvTestViewer), TypeNotFound)
		if a.Detail != b.Detail || a.Title != b.Title || a.Detail != "TV channel not found." {
			t.Errorf("%s: on-now answers %+v, the channel read %+v; want the same problem", id, a, b)
		}
	}
	for _, filter := range []string{"collection_id=col-1", "favorites_only=true", "group=News"} {
		requireTVValidationError(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?channel_id=ch-000&"+filter, "", tvTestViewer), locationQueryChannelID, codeInvalid)
	}
	for _, query := range []string{"upcoming=6", "upcoming=-1"} {
		requireTVValidationError(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?"+query, "", tvTestViewer), "query.upcoming", codeOutOfRange)
	}
	// A cursor of the lineup read is not one of a channel's read, nor of a
	// read with lists.
	first := readTVOnNow(t, h, "limit=1")
	for _, other := range []string{"channel_id=ch-000", "upcoming=2"} {
		requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?limit=1&"+other+"&cursor="+first.Page.NextCursor, "", tvTestViewer), TypeInvalidCursor)
	}
}

// TestTVOnNowOfOneChannelIsRefusedWhileTVIsOff pins the gate: with TV
// channels turned off the read answers the capability problem and nothing
// of the channel.
func TestTVOnNowOfOneChannelIsRefusedWhileTVIsOff(t *testing.T) {
	deps := fixtureDeps()
	deps.TV, deps.TVViewer = fakeTV{settings: tv.DefaultSettings()}, fixtureTVOnNowViewer()
	rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/tv/on-now?channel_id=ch-000&upcoming=5", "", tvTestViewer)
	if rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "ch-000") {
		t.Errorf("status %d %s; want 409 and nothing of the channel", rec.Code, rec.Body.String())
	}
}

// upcomingTVViewer is channels of hour-long programs from 22:00 UTC on
// 28 March 2026, each playing a film of its own with a summary of its own.
// In Europe/Berlin the clocks go forward at 01:00 UTC on the 29th.
func upcomingTVViewer(channels int) *fakeTVViewer {
	start := time.Date(2026, 3, 28, 22, 0, 0, 0, time.UTC)
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(channels), timezone: "Europe/Berlin", summaries: map[string]tv.ProgramSummary{}}
	programs := map[string][]tv.Program{}
	for _, channel := range viewer.channels {
		for hour := range 8 {
			at := start.Add(time.Duration(hour) * time.Hour)
			item := fmt.Sprintf("movie:%s-%d", channel.ID, hour)
			programs[channel.ID] = append(programs[channel.ID], tv.Program{ID: fmt.Sprintf("%s-%d", channel.ID, hour), ChannelID: channel.ID,
				StartAt: at, EndAt: at.Add(time.Hour), Title: "Film", Origin: tv.ProgramOriginScheduled, FileID: new(hour + 1)})
			summary := typicalTVSummary(item, false)
			summary.Title = fmt.Sprintf("Film %d of %s", hour, channel.ID)
			viewer.summaries[item] = summary
		}
	}
	viewer.cells = func(channel tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
		var cells []tv.GuideCell
		for hour, program := range programs[channel.ID] {
			if program.EndAt.After(from) && program.StartAt.Before(to) {
				cells = append(cells, tv.GuideCell{StartAt: program.StartAt, EndAt: program.EndAt, Program: &program, MediaItemID: fmt.Sprintf("movie:%s-%d", channel.ID, hour)})
			}
		}
		return cells
	}
	return viewer
}

func upcomingTVHandler(t *testing.T, viewer *fakeTVViewer) http.Handler {
	t.Helper()
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV, deps.TVViewer = fakeTV{settings: settings}, viewer
	deps.Now = func() time.Time { return time.Date(2026, 3, 28, 22, 30, 0, 0, time.UTC) }
	return newTestHandler(t, deps)
}

// TestTVOnNowListsSeveralProgramsWithTheirSummaries pins a list of more than
// one: each of five programs after the one on air carries the summary of its
// own item, the catalog is asked once for each item once (next is the first
// of the list), and utc_offsets reaches the end of the last listed program,
// across the change of the zone's offset that lies only within the list.
func TestTVOnNowListsSeveralProgramsWithTheirSummaries(t *testing.T) {
	viewer := upcomingTVViewer(1)
	h := upcomingTVHandler(t, viewer)
	rec := do(t, h, http.MethodGet, Prefix+"/tv/on-now?channel_id=ch-000&upcoming=5", "", tvTestViewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var page TVOnNow
	decodeBody(t, rec.Body, &page)
	item := page.Items[0]
	if item.Now == nil || item.Now.Summary == nil || item.Now.Summary.Title != "Film 0 of ch-000" || len(item.Upcoming) != 5 {
		t.Fatalf("item = %s; want the first film on air and five after it", rec.Body.String())
	}
	for i, slot := range item.Upcoming {
		want := fmt.Sprintf("Film %d of ch-000", i+1)
		if slot.Summary == nil || slot.Summary.Title != want || string(*slot.Program.MediaItemID) != fmt.Sprintf("movie:ch-000-%d", i+1) {
			t.Errorf("upcoming[%d] = %+v with summary %+v; want %s", i, slot.Program, slot.Summary, want)
		}
	}
	if len(viewer.summaryCalls) != 1 || len(viewer.summaryCalls[0].ItemIDs) != 6 {
		t.Errorf("catalog reads = %+v; want one, of the six items each once", viewer.summaryCalls)
	}
	// The offset changes at 01:00 UTC, an hour after next ends: only the
	// rest of the list reaches it.
	if !item.Next.Program.EndAt.Equal(time.Date(2026, 3, 29, 0, 0, 0, 0, time.UTC)) || len(page.UTCOffsets) != 2 ||
		page.UTCOffsets[0].UTCOffsetSeconds != 3600 || page.UTCOffsets[1].UTCOffsetSeconds != 7200 ||
		!page.UTCOffsets[1].From.Equal(time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC)) {
		t.Errorf("utc_offsets = %+v; want the offset before and after the change at 01:00 UTC", page.UTCOffsets)
	}
	t.Logf("an item with upcoming=5 and typical summaries is %d bytes", rec.Body.Len())
}

// TestTVOnNowPagesWithListsStayWithinTheSizeLimit pins the lineup read with
// lists: a hundred channels with five programs listed on each are read to
// the end with every channel once and no page over the size limit, and a
// cursor of a read with one list length is not one of a read with another.
func TestTVOnNowPagesWithListsStayWithinTheSizeLimit(t *testing.T) {
	viewer := upcomingTVViewer(100)
	for id, summary := range viewer.summaries {
		summary.Overview, summary.Title = strings.Repeat("\u0001", 600), strings.Repeat("\u0001", 600)
		viewer.summaries[id] = summary
	}
	h := upcomingTVHandler(t, viewer)
	seen, pages, cursor := 0, 0, ""
	for {
		rec := do(t, h, http.MethodGet, Prefix+"/tv/on-now?limit=100&upcoming=5&cursor="+cursor, "", tvTestViewer)
		if rec.Code != http.StatusOK || rec.Body.Len() > tvGuideMaxBytes {
			t.Fatalf("page %d: status %d, %d bytes", pages+1, rec.Code, rec.Body.Len())
		}
		var page TVOnNow
		decodeBody(t, rec.Body, &page)
		for _, item := range page.Items {
			if len(item.Upcoming) != 5 {
				t.Fatalf("%s lists %d programs, want five", item.Channel.ID, len(item.Upcoming))
			}
		}
		seen, pages = seen+len(page.Items), pages+1
		if !page.Page.HasMore {
			break
		}
		if len(page.Items) == 0 || pages > 100 {
			t.Fatalf("page %d has more to come and no item", pages)
		}
		cursor = page.Page.NextCursor
	}
	if seen != 100 || pages < 2 {
		t.Errorf("%d pages gave %d channels; want more than one page and each channel once", pages, seen)
	}
	first := readTVOnNow(t, h, "limit=1&upcoming=2")
	for _, other := range []string{"", "&upcoming=0", "&upcoming=3"} {
		requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?limit=1"+other+"&cursor="+first.Page.NextCursor, "", tvTestViewer), TypeInvalidCursor)
	}
	if next := readTVOnNow(t, h, "limit=1&upcoming=2&cursor="+first.Page.NextCursor); len(next.Items) != 1 || string(next.Items[0].Channel.ID) != "ch-001" {
		t.Errorf("the cursor with its own list length: %+v; want the second channel", next.Items)
	}
}
