package apiv2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvListPage is what the three list reads share: the ids of a page, its
// cursors and its position.
type tvListPage struct {
	IDs      []ID
	Next     string
	Position TVListPosition
}

// tvListRead reads one page of a list route and returns what tvListPage
// holds.
type tvListRead func(t *testing.T, query url.Values) tvListPage

func tvListReader(h http.Handler, route string) tvListRead {
	return func(t *testing.T, query url.Values) tvListPage {
		t.Helper()
		path := Prefix + route + "?" + query.Encode()
		if route == "/tv/guide" {
			path = tvGuideQuery(query)
		}
		rec := do(t, h, http.MethodGet, path, "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		var body struct {
			Items []struct {
				ID      ID `json:"id"`
				Channel struct {
					ID ID `json:"id"`
				} `json:"channel"`
			} `json:"items"`
			Page     *PageInfo       `json:"page"`
			Position *TVListPosition `json:"position"`
		}
		decodeBody(t, rec.Body, &body)
		if body.Position == nil {
			t.Fatalf("%s: no position", path)
		}
		page := tvListPage{Position: *body.Position}
		if body.Page != nil {
			page.Next = body.Page.NextCursor
		}
		for _, item := range body.Items {
			page.IDs = append(page.IDs, cmpOr(item.ID, item.Channel.ID))
		}
		return page
	}
}

func cmpOr(a, b ID) ID {
	if a != "" {
		return a
	}
	return b
}

// TestTVListsOpenAtAPositionAndPageBothWays pins, on the channel list, the
// guide and On Now, a first page opened around a channel or at a number,
// with its position in the list; and that from there the previous cursors
// lead back to the start and the next cursors on to the end, with any
// limit, each channel once, in order. The guide's channels are long enough
// that its cell limit cuts pages short, and a page read backward is cut
// from its start, so nothing between two pages is skipped.
func TestTVListsOpenAtAPositionAndPageBothWays(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(60), timezone: "UTC", cells: evenTVCells(200, "Clip")}
	h := tvTestHandler(t, viewer)
	want := make([]ID, 60)
	for i := range want {
		want[i] = ID(fmt.Sprintf("ch-%03d", i))
	}
	for _, route := range []string{"/tv/channels", "/tv/guide", "/tv/on-now"} {
		t.Run(route, func(t *testing.T) {
			read := tvListReader(h, route)
			first := read(t, url.Values{"around": {"ch-030"}, "limit": {"10"}})
			if first.Position.Total != 60 || first.Position.Offset > 30 || first.Position.PreviousCursor == "" || !slices.Contains(first.IDs, "ch-030") {
				t.Fatalf("around ch-030: %v at %+v", first.IDs, first.Position)
			}
			seen := slices.Clone(first.IDs)
			for page, limit := first, 3; page.Position.PreviousCursor != ""; limit = 7 - limit {
				page = read(t, url.Values{"cursor": {page.Position.PreviousCursor}, "limit": {strconv.Itoa(limit)}})
				if len(page.IDs) == 0 {
					t.Fatal("a page before has no channel")
				}
				seen = append(slices.Clone(page.IDs), seen...)
			}
			for page, limit := first, 4; page.Next != ""; limit = 9 - limit {
				page = read(t, url.Values{"cursor": {page.Next}, "limit": {strconv.Itoa(limit)}})
				seen = append(seen, page.IDs...)
			}
			if !slices.Equal(seen, want) {
				t.Errorf("walked %v, want the 60 channels once each in order", seen)
			}
			at := read(t, url.Values{"from_number": {"45"}, "limit": {"5"}})
			if len(at.IDs) == 0 || at.IDs[0] != "ch-044" || at.Position.Offset != 44 {
				t.Errorf("from_number=45: %v at %+v, want ch-044 first at 44", at.IDs, at.Position)
			}
		})
	}
}

// TestTVListsSearch pins q on the three list reads: the channels it keeps,
// counted in position.total, and a cursor that belongs to its search as the
// server reads it: other spacing and case are the same search, other words
// another. Word order is part of it, since it decides which names begin
// with the search.
func TestTVListsSearch(t *testing.T) {
	channels := numberedTVChannels(30)
	for i := range channels {
		if i%3 == 0 {
			channels[i].Name = fmt.Sprintf("World News %d", i)
		}
	}
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC"})
	for _, route := range []string{"/tv/channels", "/tv/guide", "/tv/on-now"} {
		t.Run(route, func(t *testing.T) {
			read := tvListReader(h, route)
			first := read(t, url.Values{"q": {"News  WORLD"}, "limit": {"4"}})
			if first.Position.Total != 10 || len(first.IDs) != 4 || first.IDs[1] != "ch-003" || first.Next == "" {
				t.Fatalf("q: %v at %+v", first.IDs, first.Position)
			}
			if rest := read(t, url.Values{"q": {" news world "}, "limit": {"4"}, "cursor": {first.Next}}); rest.IDs[0] != "ch-012" {
				t.Errorf("the cursor with the search spelled another way: %v", rest.IDs)
			}
			path := Prefix + route + "?" + url.Values{"q": {"world"}, "cursor": {first.Next}}.Encode()
			if route == "/tv/guide" {
				path = tvGuideQuery(url.Values{"q": {"world"}, "cursor": {first.Next}})
			}
			requireProblem(t, do(t, h, http.MethodGet, path, "", tvTestViewer), TypeInvalidCursor)
		})
	}
}

// TestTVListsOfOneMode pins mode on the three list reads: the page, its
// position and its total are of that mode's channels alone, and a cursor goes
// on only with the mode it was made with.
func TestTVListsOfOneMode(t *testing.T) {
	channels := numberedTVChannels(12)
	for i := range channels {
		if i%3 != 0 {
			channels[i].SourceID = "list"
		}
	}
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC"})
	for _, route := range []string{"/tv/channels", "/tv/guide", "/tv/on-now"} {
		t.Run(route, func(t *testing.T) {
			read := tvListReader(h, route)
			first := read(t, url.Values{"mode": {"scheduled"}, "limit": {"2"}})
			if !slices.Equal(first.IDs, []ID{"ch-000", "ch-003"}) || first.Position.Total != 4 || first.Next == "" {
				t.Fatalf("scheduled: %v at %+v", first.IDs, first.Position)
			}
			if rest := read(t, url.Values{"mode": {"scheduled"}, "cursor": {first.Next}}); !slices.Equal(rest.IDs, []ID{"ch-006", "ch-009"}) || rest.Position.Offset != 2 || rest.Next != "" {
				t.Errorf("the rest: %v at %+v", rest.IDs, rest.Position)
			}
			if live := read(t, url.Values{"mode": {"live"}}); live.Position.Total != 8 {
				t.Errorf("live: %v at %+v", live.IDs, live.Position)
			}
			path := func(query url.Values) string {
				if route == "/tv/guide" {
					return tvGuideQuery(query)
				}
				return Prefix + route + "?" + query.Encode()
			}
			for _, query := range []url.Values{{"cursor": {first.Next}}, {"cursor": {first.Next}, "mode": {"live"}}} {
				requireProblem(t, do(t, h, http.MethodGet, path(query), "", tvTestViewer), TypeInvalidCursor)
			}
			problem := requireProblem(t, do(t, h, http.MethodGet, path(url.Values{"mode": {"radio"}}), "", tvTestViewer), TypeValidationFailed)
			if len(problem.Errors) != 1 || problem.Errors[0].Location != "query.mode" {
				t.Errorf("an unknown mode: %+v", problem.Errors)
			}
		})
	}
}

// TestTVListPositionsRefuse pins the refusals of a search and a position:
// each names its parameter, and a page opened around a channel the list
// does not hold is the channel's not-found answer, whether or not the
// channel exists.
func TestTVListPositionsRefuse(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(6), timezone: "UTC", withheld: []string{"ch-hidden"}}
	h := tvTestHandler(t, viewer)
	read := tvListReader(h, "/tv/channels")
	cursor := read(t, url.Values{"limit": {"2"}}).Next
	for name, c := range map[string]struct{ query, location string }{
		"around with a cursor":      {"around=ch-001&cursor=" + url.QueryEscape(cursor), "query.around"},
		"a number with a cursor":    {"from_number=3&cursor=" + url.QueryEscape(cursor), "query.from_number"},
		"a number that is not one":  {"from_number=three", "query.from_number"},
		"a number and a channel":    {"from_number=3&around=ch-001", "query.from_number"},
		"one channel and a search":  {"channel_id=ch-001&q=a", locationQueryChannelID},
		"one channel and a channel": {"channel_id=ch-001&around=ch-002", locationQueryChannelID},
		"one channel and a mode":    {"channel_id=ch-001&mode=live", locationQueryChannelID},
	} {
		t.Run(name, func(t *testing.T) {
			route := "/tv/channels?"
			if c.location == locationQueryChannelID {
				route = "/tv/on-now?"
			}
			requireTVValidationError(t, do(t, h, http.MethodGet, Prefix+route+c.query, "", tvTestViewer), c.location, codeInvalid)
		})
	}
	for _, id := range []string{"ch-hidden", "ch-never"} {
		doc := requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/channels?around="+id, "", tvTestViewer), TypeNotFound)
		if doc.Detail != "TV channel not found." {
			t.Errorf("around %s: %q", id, doc.Detail)
		}
	}
}

// tvSearchFixtureCases are a search of the channel list and a page opened
// around a channel. They come last among the fixture cases, so they
// renumber no other case's request id.
func tvSearchFixtureCases(viewer map[string]string) []fixtureCase {
	channels := numberedTVChannels(12)
	for i := range channels {
		channels[i].SourceID = "list"
		if i%4 == 0 {
			channels[i].Name = fmt.Sprintf("World News %d", i/4+1)
		}
	}
	// What one channel has on air, which a search of its title finds.
	onAir := time.Date(2026, 1, 2, 18, 0, 0, 0, time.UTC)
	channels[5].Match = &tv.SearchMatch{Program: true, ProgramID: "prog-505", ProgramTitle: "Evening News Hour", StartAt: onAir, EndAt: onAir.Add(time.Hour)}
	// And what another has later.
	channels[7].Match = &tv.SearchMatch{Upcoming: true, ProgramID: "prog-731", ProgramTitle: "Late News", StartAt: onAir.Add(5 * time.Hour), EndAt: onAir.Add(5*time.Hour + 30*time.Minute)}
	read := func(name, path, scenario string) fixtureCase {
		return fixtureCase{name: name, operationID: opListTVChannels, method: http.MethodGet, path: Prefix + path, headers: viewer,
			status: http.StatusOK, schema: "#/components/schemas/TVChannelList", assertHeaders: []string{"Content-Type"}, scenario: scenario,
			deps: func(_ *testing.T, deps *Dependencies) {
				settings := tv.DefaultSettings()
				settings.Enabled = true
				deps.TV = fakeTV{settings: settings}
				deps.TVViewer = &fakeTVViewer{revision: "7c2e9a4b1d3f5e6a8b0c2d4e6f8a0b1c", channels: channels, timezone: "UTC"}
				deps.Now = func() time.Time { return time.Date(2026, 1, 2, 18, 4, 5, 0, time.UTC) }
			}}
	}
	return []fixtureCase{
		read("tv_channels_search", "/tv/channels?q=news&limit=2",
			"A search of the channel list: the channels whose name holds every word, a page of two, and position.total counting all three."),
		read("tv_channels_search_by_program", "/tv/channels?q=news&limit=4",
			"A search that also finds a channel by the title of what it has on air: the channels found by name first, then the one found by its program, whose matched.program_title the client shows under its name."),
		read("tv_channels_live_only", "/tv/channels?mode=live&limit=4",
			"The channels of one mode: position.total counts them alone, and page.next_cursor continues with the same mode."),
		read("tv_channels_offset", "/tv/channels?offset=8&limit=4",
			"A page opened at a place in the list, as a client that knows position.total jumps after a scrollbar drag: position.offset echoes it, page.next_cursor and position.previous_cursor read on both ways."),
		read("tv_channels_offset_past_end", "/tv/channels?offset=50&limit=4",
			"An offset past the list's end: no channel, position.offset as sent, position.total, and position.previous_cursor to the list's last page."),
		read("tv_channels_around", "/tv/channels?around=ch-006&limit=4",
			"A page opened around a channel, as the player opens its list on the channel playing: the page holds it near its middle, position.offset says where the page starts, and position.previous_cursor reads the page before."),
	}
}

// walkBothWays reads the page first opens, then every page before it by
// position.previous_cursor and every page after it by page.next_cursor,
// checking each page with check, and answers the channel ids of the whole
// list in the order the pages lay them out.
func walkBothWays(t *testing.T, h http.Handler, route string, first url.Values, check func(t *testing.T, body []byte)) []ID {
	t.Helper()
	readPage := func(query url.Values) tvListPage {
		t.Helper()
		path := Prefix + route + "?" + query.Encode()
		if route == "/tv/guide" {
			path = tvGuideQuery(query)
		}
		rec := do(t, h, http.MethodGet, path, "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		raw := rec.Body.Bytes()
		check(t, raw)
		return tvListReader(h, route)(t, query)
	}
	opened := readPage(first)
	seen := slices.Clone(opened.IDs)
	for page := opened; page.Position.PreviousCursor != ""; {
		query := url.Values{"cursor": {page.Position.PreviousCursor}, "limit": first["limit"], "include": first["include"], "upcoming": first["upcoming"]}
		if page = readPage(query); len(page.IDs) == 0 {
			t.Fatal("a page before has no channel")
		}
		seen = append(slices.Clone(page.IDs), seen...)
	}
	for page := opened; page.Next != ""; {
		page = readPage(url.Values{"cursor": {page.Next}, "limit": first["limit"], "include": first["include"], "upcoming": first["upcoming"]})
		seen = append(seen, page.IDs...)
	}
	return seen
}

// TestTVPagesUnderABudgetKeepTheirChannels pins how the guide's and On
// Now's size budgets meet positions: a page opened around a channel holds
// that channel however the budget cuts it; a page read backward is cut
// from its start, so paging both ways from there covers the list once, in
// order; and a guide page's summaries are those of the rows it holds.
func TestTVPagesUnderABudgetKeepTheirChannels(t *testing.T) {
	ids := func(n int) []ID {
		out := make([]ID, n)
		for i := range out {
			out[i] = ID(fmt.Sprintf("ch-%03d", i))
		}
		return out
	}
	none := func(*testing.T, []byte) {}

	t.Run("guide, around a channel of dense rows", func(t *testing.T) {
		h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: numberedTVChannels(60), timezone: "UTC", cells: evenTVCells(100, "Clip")})
		page := tvListReader(h, "/tv/guide")(t, url.Values{"around": {"ch-040"}, "limit": {"50"}})
		if !slices.Contains(page.IDs, "ch-040") || page.IDs[0] != ID(fmt.Sprintf("ch-%03d", page.Position.Offset)) {
			t.Errorf("around ch-040: %v at %d", page.IDs, page.Position.Offset)
		}
	})

	t.Run("guide, around a channel of dense rows, with summaries", func(t *testing.T) {
		// Fifteen rows fit. The channel is the seventeenth, so the page is
		// laid out again from a row the first layout held too, and still
		// asks for each item's summary once.
		viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(60), timezone: "UTC",
			cells: itemTVCells(100, func(channel tv.VisibleChannel, i int) string { return fmt.Sprintf("episode:%s-%d", channel.ID, i) })}
		tvListReader(tvTestHandler(t, viewer), "/tv/guide")(t, url.Values{"around": {"ch-016"}, "limit": {"50"}, "include": {"summary"}})
		asked := map[string]int{}
		for _, call := range viewer.summaryCalls {
			for _, id := range call.ItemIDs {
				if asked[id]++; asked[id] == 2 {
					t.Fatalf("the summary of %s was read twice in %d reads", id, len(viewer.summaryCalls))
				}
			}
		}
		if len(viewer.summaryCalls) < 2 {
			t.Fatalf("%d summary reads: the page was laid out once, so this shows nothing", len(viewer.summaryCalls))
		}
	})

	t.Run("guide summaries of the rows a page holds", func(t *testing.T) {
		// Sixty channels of fifty programs: a page of fifty passes the
		// 1,500 cells the summaries are read for.
		channels := numberedTVChannels(60)
		viewer := &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", summaries: map[string]tv.ProgramSummary{},
			cells: itemTVCells(50, func(channel tv.VisibleChannel, i int) string { return fmt.Sprintf("episode:%s-%d", channel.ID, i) })}
		for _, channel := range channels {
			for i := range 50 {
				id := fmt.Sprintf("episode:%s-%d", channel.ID, i)
				viewer.summaries[id] = typicalTVSummary(id, true)
			}
		}
		h := tvTestHandler(t, viewer)
		check := func(t *testing.T, body []byte) {
			var page TVGuide
			decodeBody(t, bytes.NewBuffer(body), &page)
			for _, row := range page.Items {
				for _, cell := range row.Cells {
					if _, ok := page.Summaries[string(*cell.Program.MediaItemID)]; !ok {
						t.Fatalf("row %s names %s and the page has no summary of it", row.Channel.ID, *cell.Program.MediaItemID)
					}
				}
			}
		}
		// Opened near the end, so the page before is a full fifty.
		seen := walkBothWays(t, h, "/tv/guide", url.Values{"from_number": {"60"}, "limit": {"50"}, "include": {"summary"}}, check)
		if !slices.Equal(seen, ids(60)) {
			t.Errorf("walked %v, want the 60 channels once each in order", seen)
		}
	})

	t.Run("On Now, around a channel and both ways under the size limit", func(t *testing.T) {
		channels := numberedTVChannels(100)
		long := longTVCells(7)
		viewer := &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", summaries: map[string]tv.ProgramSummary{},
			cells: func(channel tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
				cells := long(channel, from, to)
				for i := range cells {
					cells[i].Program.Origin, cells[i].Program.FileID = tv.ProgramOriginScheduled, new(i+1)
					cells[i].MediaItemID = fmt.Sprintf("movie:%s-%d", channel.ID, i)
				}
				return cells
			}}
		for _, channel := range channels {
			for i := range 7 {
				id := fmt.Sprintf("movie:%s-%d", channel.ID, i)
				summary := typicalTVSummary(id, true)
				summary.Title, summary.SeriesTitle, summary.Overview = strings.Repeat("\u0001", 600), strings.Repeat("\u0001", 600), strings.Repeat("\u0001", 600)
				viewer.summaries[id] = summary
			}
		}
		h := tvOnNowHandler(t, viewer)
		page := tvListReader(h, "/tv/on-now")(t, url.Values{"around": {"ch-080"}, "limit": {"100"}, "upcoming": {"5"}})
		if len(page.IDs) > 60 {
			t.Fatalf("a page holds %d of 100 channels: the size limit does not cut it, and the test tests nothing", len(page.IDs))
		}
		if !slices.Contains(page.IDs, "ch-080") {
			t.Errorf("around ch-080: %v at %d", page.IDs, page.Position.Offset)
		}
		// Opened near the end, so the page before is cut by the size limit.
		seen := walkBothWays(t, h, "/tv/on-now", url.Values{"from_number": {"90"}, "limit": {"100"}, "upcoming": {"5"}}, none)
		if !slices.Equal(seen, ids(100)) {
			t.Errorf("walked %d channels %v, want the 100 once each in order", len(seen), seen)
		}
	})
}

// TestTVListRefusalsOnEveryRoute pins each refusal on the routes that take
// it: channel_id with a search or a position on the guide and On Now, a
// number with a search or a collection, and a search past its length.
func TestTVListRefusalsOnEveryRoute(t *testing.T) {
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: numberedTVChannels(6), timezone: "UTC",
		collections: []tv.VisibleCollection{{Collection: tv.Collection{ID: "col-1"}, ChannelIDs: []string{"ch-001"}}}})
	path := func(route string, query url.Values) string {
		if route == "/tv/guide" {
			return tvGuideQuery(query)
		}
		return Prefix + route + "?" + query.Encode()
	}
	for _, route := range []string{"/tv/guide", "/tv/on-now"} {
		for _, extra := range []url.Values{{"q": {"a"}}, {"around": {"ch-002"}}, {"from_number": {"3"}}} {
			query := url.Values{"channel_id": {"ch-001"}}
			for name, values := range extra {
				query[name] = values
			}
			t.Run(route+" "+query.Encode(), func(t *testing.T) {
				requireTVValidationError(t, do(t, h, http.MethodGet, path(route, query), "", tvTestViewer), locationQueryChannelID, codeInvalid)
			})
		}
	}
	for _, route := range []string{"/tv/channels", "/tv/guide", "/tv/on-now"} {
		for _, extra := range []url.Values{{"q": {"a"}}, {"collection_id": {"col-1"}}} {
			query := url.Values{"from_number": {"3"}}
			for name, values := range extra {
				query[name] = values
			}
			t.Run(route+" "+query.Encode(), func(t *testing.T) {
				requireTVValidationError(t, do(t, h, http.MethodGet, path(route, query), "", tvTestViewer), "query.from_number", codeInvalid)
			})
		}
		t.Run(route+" a search past 200 characters", func(t *testing.T) {
			doc := requireProblem(t, do(t, h, http.MethodGet, path(route, url.Values{"q": {strings.Repeat("a", 201)}}), "", tvTestViewer), TypeValidationFailed)
			if len(doc.Errors) != 1 || doc.Errors[0].Location != "query.q" {
				t.Errorf("errors %+v, want one at query.q", doc.Errors)
			}
		})
	}
}

// TestTVListCursorsBelongToTheList pins what a cursor of a search or a
// position belongs to: a search of no words is no search, so its cursor and
// a cursor of no search are one; other words in another order are another
// search; a lineup that changed refuses a previous cursor too; and the
// first page and the last have no cursor past them.
func TestTVListCursorsBelongToTheList(t *testing.T) {
	channels := numberedTVChannels(10)
	for i := range channels {
		channels[i].Name = fmt.Sprintf("News World %d", i)
	}
	viewer := &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC"}
	h := tvTestHandler(t, viewer)
	read := tvListReader(h, "/tv/channels")
	status := func(query url.Values) int {
		return do(t, h, http.MethodGet, Prefix+"/tv/channels?"+query.Encode(), "", tvTestViewer).Code
	}

	blank := read(t, url.Values{"q": {" \t\u200b"}, "limit": {"3"}})
	if code := status(url.Values{"cursor": {blank.Next}, "limit": {"3"}}); code != http.StatusOK {
		t.Errorf("a cursor of a search of no words, sent with no search: %d", code)
	}
	plain := read(t, url.Values{"limit": {"3"}})
	if code := status(url.Values{"cursor": {plain.Next}, "q": {"  "}, "limit": {"3"}}); code != http.StatusOK {
		t.Errorf("a cursor of no search, sent with a search of no words: %d", code)
	}

	ordered := read(t, url.Values{"q": {"news world"}, "limit": {"3"}})
	if code := status(url.Values{"cursor": {ordered.Next}, "q": {"world news"}, "limit": {"3"}}); code != http.StatusBadRequest {
		t.Errorf("the cursor of %q sent with %q: %d, want 400", "news world", "world news", code)
	}

	middle := read(t, url.Values{"around": {"ch-005"}, "limit": {"3"}})
	viewer.revision = "r2"
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/channels?"+url.Values{"cursor": {middle.Position.PreviousCursor}}.Encode(), "", tvTestViewer), TypeInvalidCursor)
	viewer.revision = "r1"

	if first := read(t, url.Values{"around": {"ch-000"}, "limit": {"3"}}); first.Position.Offset != 0 || first.Position.PreviousCursor != "" || first.Next == "" {
		t.Errorf("around the first channel: %+v, next %q", first.Position, first.Next)
	}
	if last := read(t, url.Values{"around": {"ch-009"}, "limit": {"3"}}); last.Next != "" || last.Position.PreviousCursor == "" || last.IDs[len(last.IDs)-1] != "ch-009" {
		t.Errorf("around the last channel: %v %+v, next %q", last.IDs, last.Position, last.Next)
	}
}

// TestTVListsSayWhatASearchFoundBy pins matched on the lists read with q:
// by channel for a channel found by its name, by program or upcoming with
// the program for one found by what it has on air or later; and no matched on
// a list read without q.
func TestTVListsSayWhatASearchFoundBy(t *testing.T) {
	channels := numberedTVChannels(3)
	at := time.Date(2026, 1, 2, 18, 0, 0, 0, time.UTC)
	channels[0].Name, channels[1].Name = "Weather One", "Weather Two"
	channels[0].Match = &tv.SearchMatch{}
	channels[1].Match = &tv.SearchMatch{Program: true, ProgramID: "p-1", ProgramTitle: "Weather Watch", StartAt: at, EndAt: at.Add(time.Hour)}
	channels[2].Match = &tv.SearchMatch{Upcoming: true, ProgramID: "p-2", ProgramTitle: "Weather Later", StartAt: at.Add(time.Hour), EndAt: at.Add(2 * time.Hour)}
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC"})
	var page struct {
		Items []struct {
			ID      ID              `json:"id"`
			Matched json.RawMessage `json:"matched"`
		} `json:"items"`
	}
	rec := do(t, h, http.MethodGet, Prefix+"/tv/channels?q=weather", "", tvTestViewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	decodeBody(t, rec.Body, &page)
	want := []string{`{"by":"channel"}`,
		`{"by":"program","program_title":"Weather Watch","program_id":"p-1","program_start_at":"2026-01-02T18:00:00.000Z","program_end_at":"2026-01-02T19:00:00.000Z"}`,
		`{"by":"upcoming","program_title":"Weather Later","program_id":"p-2","program_start_at":"2026-01-02T19:00:00.000Z","program_end_at":"2026-01-02T20:00:00.000Z"}`}
	var got []string
	for _, item := range page.Items {
		got = append(got, string(item.Matched))
	}
	if !slices.Equal(got, want) {
		t.Errorf("matched %q, want %q", got, want)
	}

	channels[0].Match, channels[1].Match, channels[2].Match = nil, nil, nil
	rec = do(t, h, http.MethodGet, Prefix+"/tv/channels", "", tvTestViewer)
	if strings.Contains(rec.Body.String(), `"matched"`) {
		t.Errorf("a list read without q says matched: %s", rec.Body.String())
	}
}
