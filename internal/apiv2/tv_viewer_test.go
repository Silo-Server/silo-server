package apiv2

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// fakeTVViewer is a profile's projection held in memory. It pages the guide
// the way the projector does: the listed channels of the query, from an
// offset, a limit at a time. Whatever it does not hold is tv.ErrNotFound,
// and so is an id in withheld: something that exists and is outside the
// profile's projection, whose error says so in words no response may carry.
type fakeTVViewer struct {
	withheld    []string
	revision    string
	channels    []tv.VisibleChannel
	collections []tv.VisibleCollection
	programs    map[string]tv.VisibleProgram
	timezone    string
	// writes are the marks it was asked to make, in order.
	writes []string
	// collectionQueries are the collection lists it was asked for, in order.
	collectionQueries []tv.CollectionQuery
	// lineupReads counts the reads of the profile's lineup the collections
	// list made (a projector's cached lineup lookup each).
	lineupReads int
	// cells lays out one channel's row; nil leaves the window unavailable.
	cells func(channel tv.VisibleChannel, from, to time.Time) []tv.GuideCell
	// refused makes a tune say that a live session would be refused.
	refused bool
	// tunedAt records the instant of the last tune.
	tunedAt time.Time
	// summaries is what the catalog shows the profile, by item id, and
	// summaryCalls the item ids and artwork sizes it was asked for, in order.
	summaries    map[string]tv.ProgramSummary
	summaryCalls []fakeTVSummaryCall
	// credits are the people the catalog credits, by item id.
	credits map[string][]tv.Credit
	// onNowQueries are the on-now reads it answered, in order.
	onNowQueries []tv.OnNowQuery
	// signs makes it give the channels it is asked to sign a logo, and
	// signed records them.
	signs  bool
	signed []string
}

// TVTune answers as the projector does: the first cell of the channel's row
// from at, an hour ahead.
func (f *fakeTVViewer) TVTune(_ context.Context, _ access.Scope, channelID string, at time.Time) (tv.Tune, error) {
	f.tunedAt = at
	i := slices.IndexFunc(f.channels, func(c tv.VisibleChannel) bool { return c.ID == channelID })
	if i < 0 {
		return tv.Tune{}, f.missing(channelID)
	}
	cell := tv.GuideCell{StartAt: at, EndAt: at.Add(time.Hour), Unavailable: tv.UnavailableNoProgram}
	if f.cells != nil {
		cell = f.cells(f.channels[i], at, at.Add(time.Hour))[0]
	}
	tune := tv.Tune{Refused: f.refused, LineupRevision: f.revision, Channel: f.channels[i], Program: cell.Program, Unavailable: cell.Unavailable, Until: cell.EndAt}
	if cell.Program != nil {
		tune.Until, tune.Position = cell.Program.EndAt, at.Sub(cell.Program.StartAt)
		// The projector names the item of a scheduled slot it admitted, the
		// one the program read names.
		if cell.Program.Origin == tv.ProgramOriginScheduled && cell.Program.FileID != nil {
			tune.MediaItemID = cmp.Or(cell.MediaItemID, f.programs[cell.Program.ID].MediaItemID)
		}
	}
	return tune, nil
}

// TVCollections leaves out a collection marked Hidden unless query asks for
// it, as the projector does.
func (f *fakeTVViewer) TVCollections(_ context.Context, _ access.Scope, query tv.CollectionQuery) ([]tv.VisibleCollection, string, int, error) {
	f.collectionQueries = append(f.collectionQueries, query)
	f.lineupReads++
	var collections []tv.VisibleCollection
	// The channels no shown collection holds, counted as the projector does.
	collected := map[string]bool{}
	for _, collection := range f.collections {
		if query.IncludeHidden || !collection.Hidden {
			collections = append(collections, collection)
		}
		if !collection.Hidden {
			for _, id := range collection.ChannelIDs {
				collected[id] = true
			}
		}
	}
	uncollected := 0
	for _, channel := range f.channels {
		if !collected[channel.ID] {
			uncollected++
		}
	}
	return collections, f.revision, uncollected, nil
}

// tvWithheldDetail is what the fake's error says of a withheld id.
const tvWithheldDetail = "exists and is withheld from this profile"

// missing is the error for an id the projection does not hold.
func (f *fakeTVViewer) missing(id string) error {
	if slices.Contains(f.withheld, id) {
		return fmt.Errorf("%s %s: %w", id, tvWithheldDetail, tv.ErrNotFound)
	}
	return tv.ErrNotFound
}

func (f *fakeTVViewer) TVChannels(_ context.Context, _ access.Scope, query tv.ChannelQuery) ([]tv.VisibleChannel, string, error) {
	channels := f.channels
	if query.CollectionID != "" {
		i := slices.IndexFunc(f.collections, func(c tv.VisibleCollection) bool { return c.ID == query.CollectionID && !c.Hidden })
		if i < 0 {
			return nil, "", f.missing(query.CollectionID)
		}
		channels = nil
		for _, channel := range f.channels {
			if slices.Contains(f.collections[i].ChannelIDs, channel.ID) {
				channels = append(channels, channel)
			}
		}
	}
	if query.FavoritesOnly {
		channels = slices.DeleteFunc(slices.Clone(channels), func(c tv.VisibleChannel) bool { return !c.Favorite })
	}
	if query.Mode != "" {
		channels = slices.DeleteFunc(slices.Clone(channels), func(c tv.VisibleChannel) bool {
			return (c.SourceID == tv.ScheduledSourceID) != (query.Mode == tv.ModeScheduled)
		})
	}
	if words := strings.Fields(tv.SearchKey(query.Search)); len(words) > 0 {
		// Every word in the name, as the projector keeps a search's
		// channels; the fake does not rank.
		holds := func(text string) bool {
			text = strings.ToLower(text)
			return !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(text, w) })
		}
		// Every word in the name, or in the program a test said the channel
		// has on air or later: those after the others, as the projector
		// ranks them.
		var byName, byProgram, byUpcoming []tv.VisibleChannel
		for _, c := range channels {
			switch {
			case c.Match != nil && c.Match.Program && holds(c.Match.ProgramTitle):
				byProgram = append(byProgram, c)
			case c.Match != nil && c.Match.Upcoming && holds(c.Match.ProgramTitle):
				byUpcoming = append(byUpcoming, c)
			case (c.Match == nil || !c.Match.Program && !c.Match.Upcoming) && holds(c.Name):
				c.Match = &tv.SearchMatch{}
				byName = append(byName, c)
			}
		}
		channels = slices.Concat(byName, byProgram, byUpcoming)
	} else if slices.ContainsFunc(channels, func(c tv.VisibleChannel) bool { return c.Match != nil }) {
		// A list read without q says nothing of a search.
		channels = slices.Clone(channels)
		for i := range channels {
			channels[i].Match = nil
		}
	}
	if query.Group != "" {
		// As the projector reads it.
		group := tv.ViewerGroup(query.Group)
		channels = slices.DeleteFunc(slices.Clone(channels), func(c tv.VisibleChannel) bool { return group == "" || c.Group != group })
	}
	return channels, f.revision, nil
}

// TVChannelPage cuts a page from what TVChannels lists, as the projector
// does.
func (f *fakeTVViewer) TVChannelPage(ctx context.Context, scope access.Scope, query tv.ChannelQuery, at tv.ListPosition, limit int) (
	[]tv.VisibleChannel, int, int, tv.PageRevision, error,
) {
	channels, revision, err := f.TVChannels(ctx, scope, query)
	if err != nil {
		return nil, 0, 0, tv.PageRevision{}, err
	}
	offset, err := fakeOpening(channels, at, limit)
	if err != nil {
		return nil, 0, 0, tv.PageRevision{}, err
	}
	if at.Backward {
		offset = max(min(at.Offset, len(channels))-limit, 0)
		limit = min(at.Offset, len(channels)) - offset
	}
	page := channels[min(offset, len(channels)):]
	return page[:min(limit, len(page))], offset, len(channels), tv.PageRevision{Lineup: revision}, nil
}

// fakeOpening resolves a first page's position as the projector does, over
// a list in lineup order whose numbers are whole numbers.
func fakeOpening(channels []tv.VisibleChannel, at tv.ListPosition, limit int) (int, error) {
	switch {
	case at.Around != "":
		i := slices.IndexFunc(channels, func(c tv.VisibleChannel) bool { return c.ID == at.Around })
		if i < 0 {
			return 0, tv.ErrNotInList
		}
		return min(max(i-limit/2, 0), max(len(channels)-limit, 0)), nil
	case at.FromNumber != "":
		want, err := strconv.Atoi(at.FromNumber)
		if err != nil {
			return 0, &tv.FieldError{Field: "from_number", Detail: "must be a channel number such as 5 or 5.1"}
		}
		i := slices.IndexFunc(channels, func(c tv.VisibleChannel) bool { n, _ := strconv.Atoi(c.Number); return n >= want })
		if i < 0 {
			i = max(len(channels)-limit, 0)
		}
		return i, nil
	}
	return at.Offset, nil
}

// TVGroups counts the groups of the listed channels, in the order their
// first channel comes.
func (f *fakeTVViewer) TVGroups(_ context.Context, _ access.Scope) ([]tv.VisibleGroup, string, error) {
	var groups []tv.VisibleGroup
	for _, channel := range f.channels {
		if channel.Group == "" || !channel.Listed {
			continue
		}
		if i := slices.IndexFunc(groups, func(g tv.VisibleGroup) bool { return g.Name == channel.Group }); i >= 0 {
			groups[i].Channels++
		} else {
			groups = append(groups, tv.VisibleGroup{Name: channel.Group, Channels: 1})
		}
	}
	return groups, f.revision, nil
}

func (f *fakeTVViewer) TVChannel(_ context.Context, _ access.Scope, channelID string) (tv.VisibleChannel, error) {
	if i := slices.IndexFunc(f.channels, func(c tv.VisibleChannel) bool { return c.ID == channelID }); i >= 0 {
		return f.channels[i], nil
	}
	return tv.VisibleChannel{}, f.missing(channelID)
}

// fakeWindow is the page a guide or On Now read covers: one channel read by
// id, or a page of the list as TVChannelPage cuts it.
func (f *fakeTVViewer) fakeWindow(ctx context.Context, scope access.Scope, query tv.ChannelQuery, channelID string, at tv.ListPosition, limit int) (
	[]tv.VisibleChannel, int, int, error,
) {
	if channelID == "" {
		channels, offset, total, _, err := f.TVChannelPage(ctx, scope, query, at, limit)
		return channels, offset, total, err
	}
	// One channel by id, listed or not, as the channel read finds it.
	channel, err := f.TVChannel(ctx, scope, channelID)
	if err != nil {
		return nil, 0, 0, err
	}
	offset := min(max(at.Offset, 0), 1)
	page := []tv.VisibleChannel{channel}[offset:]
	return page[:min(limit, len(page))], offset, 1, nil
}

func (f *fakeTVViewer) TVGuidePage(ctx context.Context, scope access.Scope, query tv.GuideQuery) (tv.GuidePage, error) {
	channels, offset, total, err := f.fakeWindow(ctx, scope, query.ChannelQuery, query.ChannelID, query.ListPosition, query.Limit)
	if err != nil {
		return tv.GuidePage{}, err
	}
	page := tv.GuidePage{Guide: tv.Guide{LineupRevision: f.revision}, Channels: total, Offset: offset}
	for _, channel := range channels {
		cells := []tv.GuideCell{{StartAt: query.From, EndAt: query.To, Unavailable: tv.UnavailableNoProgram}}
		if f.cells != nil {
			cells = f.cells(channel, query.From, query.To)
		}
		page.Rows = append(page.Rows, tv.GuideRow{Channel: channel, Cells: cells})
	}
	return page, nil
}

func (f *fakeTVViewer) TVProgram(_ context.Context, _ access.Scope, programID string) (tv.VisibleProgram, error) {
	if program, ok := f.programs[programID]; ok {
		return program, nil
	}
	return tv.VisibleProgram{}, f.missing(programID)
}

// TVSetFavorite records the write. Like the projector, it marks only a
// channel the projection holds and unmarks whatever it is asked to.
func (f *fakeTVViewer) TVSetFavorite(ctx context.Context, scope access.Scope, channelID string, favorite bool) error {
	if favorite {
		if _, err := f.TVChannel(ctx, scope, channelID); err != nil {
			return err
		}
	}
	f.writes = append(f.writes, fmt.Sprintf("%s favorite %s %v", scope.ProfileID, channelID, favorite))
	return nil
}

// TVSetCollectionHidden records the write, as TVSetFavorite does.
func (f *fakeTVViewer) TVSetCollectionHidden(_ context.Context, scope access.Scope, collectionID string, hidden bool) error {
	if hidden && !slices.ContainsFunc(f.collections, func(c tv.VisibleCollection) bool { return c.ID == collectionID }) {
		return f.missing(collectionID)
	}
	f.writes = append(f.writes, fmt.Sprintf("%s hidden %s %v", scope.ProfileID, collectionID, hidden))
	return nil
}

func (f *fakeTVViewer) TVTimezone(context.Context, access.Scope) string { return f.timezone }

// numberedTVChannels are n listed scheduled channels, ch-000 on.
func numberedTVChannels(n int) []tv.VisibleChannel {
	channels := make([]tv.VisibleChannel, n)
	for i := range channels {
		channels[i] = tv.VisibleChannel{Listed: true, Channel: tv.Channel{
			ID: fmt.Sprintf("ch-%03d", i), SourceID: tv.ScheduledSourceID, Number: strconv.Itoa(i + 1), Name: fmt.Sprintf("Channel %d", i+1),
		}}
	}
	return channels
}

// evenTVCells tiles a window with n programs of equal length, each titled
// title.
func evenTVCells(n int, title string) func(tv.VisibleChannel, time.Time, time.Time) []tv.GuideCell {
	return func(channel tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
		cells := make([]tv.GuideCell, n)
		step := to.Sub(from) / time.Duration(n)
		for i := range cells {
			start := from.Add(time.Duration(i) * step)
			cells[i] = tv.GuideCell{StartAt: start, EndAt: start.Add(step), Program: &tv.Program{
				ID: fmt.Sprintf("%s-%d", channel.ID, i), ChannelID: channel.ID, StartAt: start, EndAt: start.Add(step), Title: title,
			}}
		}
		cells[n-1].EndAt = to
		return cells
	}
}

var tvTestViewer = with(bearer(memberToken), "X-Profile-Id", "p-owner")

// tvTestHandler serves the TV routes with TV channels on, from viewer.
func tvTestHandler(t *testing.T, viewer *fakeTVViewer) http.Handler {
	t.Helper()
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV = fakeTV{settings: settings}
	deps.TVViewer = viewer
	return newTestHandler(t, deps)
}

const tvTestStart = "2026-01-02T18:00:00Z"

// tvGuideQuery is a six-hour window from tvTestStart with extra parameters.
func tvGuideQuery(extra url.Values) string {
	query := url.Values{"start": {tvTestStart}, "end": {"2026-01-03T00:00:00Z"}}
	for name, values := range extra {
		query[name] = values
	}
	return Prefix + "/tv/guide?" + query.Encode()
}

// readTVGuidePages follows page.next_cursor from the first page of path to
// the last and returns every page, failing on a page over a limit.
func readTVGuidePages(t *testing.T, h http.Handler, path string) []TVGuide {
	t.Helper()
	var pages []TVGuide
	for cursor := ""; ; {
		target := path
		if cursor != "" {
			target += "&cursor=" + url.QueryEscape(cursor)
		}
		rec := do(t, h, http.MethodGet, target, "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d: status %d: %s", len(pages)+1, rec.Code, rec.Body.String())
		}
		if size := rec.Body.Len(); size > tvGuideMaxBytes {
			t.Fatalf("page %d is %d bytes, over the %d limit", len(pages)+1, size, tvGuideMaxBytes)
		}
		var page TVGuide
		decodeBody(t, rec.Body, &page)
		cells := 0
		for _, row := range page.Items {
			cells += len(row.Cells)
		}
		if cells > tvGuideMaxCells {
			t.Fatalf("page %d holds %d cells, over the %d limit", len(pages)+1, cells, tvGuideMaxCells)
		}
		pages = append(pages, page)
		if page.Page == nil || !page.Page.HasMore {
			return pages
		}
		if len(page.Items) == 0 || len(pages) > 200 {
			t.Fatalf("page %d has more to come and no row: paging would not end", len(pages))
		}
		cursor = page.Page.NextCursor
	}
}

// requireEveryTVChannelOnce fails unless the pages' rows are the channels,
// each once, in order.
func requireEveryTVChannelOnce(t *testing.T, pages []TVGuide, channels []tv.VisibleChannel) {
	t.Helper()
	var got, want []string
	for _, page := range pages {
		for _, row := range page.Items {
			got = append(got, string(row.Channel.ID))
		}
	}
	for _, channel := range channels {
		want = append(want, channel.ID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("pages hold channels %v; want each of %v once, in order", got, want)
	}
}

// TestTVGuideRefusesAWindowOrPageOverItsLimits pins the two limits a request
// states itself: the window is at most six hours and a page at most fifty
// channels, twenty-five when the request does not say.
func TestTVGuideRefusesAWindowOrPageOverItsLimits(t *testing.T) {
	channels := numberedTVChannels(60)
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC"})
	rows := func(query string) int {
		t.Helper()
		rec := do(t, h, http.MethodGet, Prefix+"/tv/guide?"+query, "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", query, rec.Code, rec.Body.String())
		}
		var page TVGuide
		decodeBody(t, rec.Body, &page)
		return len(page.Items)
	}
	if got := rows("start=" + tvTestStart + "&end=2026-01-03T00:00:00Z"); got != tvGuideDefaultChannels {
		t.Errorf("a six-hour window with no limit holds %d channels, want %d", got, tvGuideDefaultChannels)
	}
	if got := rows("start=" + tvTestStart + "&limit=50"); got != tvGuideMaxChannels {
		t.Errorf("limit=50 holds %d channels, want %d", got, tvGuideMaxChannels)
	}
	for name, c := range map[string]struct{ query, location, code string }{
		"a second over six hours": {"start=" + tvTestStart + "&end=2026-01-03T00:00:01Z", locationQueryEnd, codeOutOfRange},
		"an end at the start":     {"start=" + tvTestStart + "&end=" + tvTestStart, locationQueryEnd, codeInvalid},
		"fifty-one channels":      {"start=" + tvTestStart + "&limit=51", "query.limit", codeOutOfRange},
	} {
		doc := requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/guide?"+c.query, "", tvTestViewer), TypeValidationFailed)
		if len(doc.Errors) != 1 || doc.Errors[0].Location != c.location || doc.Errors[0].Code != c.code {
			t.Errorf("%s: errors = %+v, want %s at %s", name, doc.Errors, c.code, c.location)
		}
	}
}

// TestTVGuidePagesStayWithinTheCellLimit pins the 1,500-cell limit: forty
// channels of a hundred cells each do not fit one page of fifty, so pages
// end early, and following the cursor still gives every channel once.
func TestTVGuidePagesStayWithinTheCellLimit(t *testing.T) {
	channels := numberedTVChannels(40)
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", cells: evenTVCells(100, "Short")})
	pages := readTVGuidePages(t, h, tvGuideQuery(url.Values{"limit": {"50"}}))
	requireEveryTVChannelOnce(t, pages, channels)
	if len(pages) != 3 || len(pages[0].Items) != 15 {
		t.Errorf("%d pages, the first of %d channels; want 3 pages, the first of 15 (1,500 cells)", len(pages), len(pages[0].Items))
	}
}

// longTVCells tiles a window with n programs of equal length whose text
// fills the guide's bounds: about 3 KiB a cell.
func longTVCells(n int) func(tv.VisibleChannel, time.Time, time.Time) []tv.GuideCell {
	even := evenTVCells(n, strings.Repeat("t", tvGuideTextChars))
	categories := slices.Repeat([]string{strings.Repeat("c", tvGuideListItemChars)}, tvGuideListItems)
	return func(channel tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
		cells := even(channel, from, to)
		for i := range cells {
			cells[i].Program.Subtitle, cells[i].Program.Categories = strings.Repeat("s", tvGuideTextChars), categories
		}
		return cells
	}
}

// TestTVGuidePagesStayWithinTheSizeLimit pins the 2 MiB limit: thirty
// channels whose rows are about 125 KiB each are under the cell limit and
// over the size limit, so pages end early on size, and following the cursor
// still gives every channel once.
func TestTVGuidePagesStayWithinTheSizeLimit(t *testing.T) {
	channels := numberedTVChannels(30)
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", cells: longTVCells(40)})
	pages := readTVGuidePages(t, h, tvGuideQuery(url.Values{"limit": {"50"}}))
	requireEveryTVChannelOnce(t, pages, channels)
	if len(pages) < 2 {
		t.Errorf("%d pages for about 3.6 MiB of rows; want at least 2", len(pages))
	}
}

// TestTVGuideCutsALongChannelToTheSizeLimit pins the size limit inside the
// one row a page always holds: a channel of 1,400 cells is under the cell
// limit and, at about 3 KiB a cell, twice the size limit, so its page is the
// cells that fit, it says where they end, and a request from there reads on.
func TestTVGuideCutsALongChannelToTheSizeLimit(t *testing.T) {
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1), timezone: "UTC", cells: longTVCells(1400)})
	pages := readTVGuidePages(t, h, tvGuideQuery(nil))
	if len(pages) != 1 || len(pages[0].Items) != 1 {
		t.Fatalf("%d pages; want the one channel on one page", len(pages))
	}
	cells := pages[0].Items[0].Cells
	asked, _ := time.Parse(time.RFC3339, "2026-01-03T00:00:00Z")
	if len(cells) == 0 || len(cells) >= 1400 || !pages[0].End.Before(asked) || !pages[0].End.Equal(cells[len(cells)-1].EndAt.Time) {
		t.Errorf("the page holds %d of 1,400 cells and ends at %s; want fewer, ending where the last kept cell does", len(cells), pages[0].End)
	}
}

// TestTVGuideRowTextIsBounded pins what makes the size limit hold when a
// single cell is all a page has room for: however long a channel's and a
// program's stored text is, the guide carries a bounded cut of it, so one
// cell of text that is megabytes long, in characters that take the most
// bytes to encode, is a page far under the limit. getTVProgram still carries
// the text whole.
func TestTVGuideRowTextIsBounded(t *testing.T) {
	huge := strings.Repeat("\x01", 3<<20)
	list := slices.Repeat([]string{huge[:1<<16]}, 200)
	channels := numberedTVChannels(1)
	channels[0].Name, channels[0].Number, channels[0].Callsign, channels[0].ContentRating, channels[0].Tags = huge, huge, huge, huge, list
	program := tv.Program{ID: "p1", ChannelID: channels[0].ID, Title: huge, Subtitle: huge, Rating: huge, Categories: list}
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC",
		programs: map[string]tv.VisibleProgram{"p1": {Program: program}},
		cells: func(_ tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
			slot := program
			slot.StartAt, slot.EndAt = from, to
			return []tv.GuideCell{{StartAt: from, EndAt: to, Program: &slot}}
		}})
	rec := do(t, h, http.MethodGet, tvGuideQuery(nil), "", tvTestViewer)
	if rec.Code != http.StatusOK || rec.Body.Len() > 64<<10 {
		t.Fatalf("a page of one cell with megabytes of text: status %d, %d bytes; want 200 and at most 64 KiB", rec.Code, rec.Body.Len())
	}
	var page TVGuide
	decodeBody(t, rec.Body, &page)
	row := page.Items[0]
	if got := row.Cells[0].Program; len(got.Title) != tvGuideTextChars || len(got.Subtitle) != tvGuideTextChars ||
		len(got.Rating) != tvGuideLabelChars || len(got.Categories) != tvGuideListItems || len(got.Categories[0]) != tvGuideListItemChars {
		t.Errorf("the program's text is not cut to the guide's bounds: title %d, subtitle %d, rating %d, %d categories",
			len(got.Title), len(got.Subtitle), len(got.Rating), len(got.Categories))
	}
	if got := row.Channel; len(got.Name) != tvGuideTextChars || len(got.Number) != tvGuideLabelChars || len(got.Callsign) != tvGuideLabelChars ||
		len(got.ContentRating) != tvGuideLabelChars || len(got.Tags) != tvGuideListItems || len(got.Tags[0]) != tvGuideListItemChars {
		t.Errorf("the channel's text is not cut to the guide's bounds: %d %d %d %d, %d tags",
			len(got.Name), len(got.Number), len(got.Callsign), len(got.ContentRating), len(got.Tags))
	}
}

// TestTVGuideCutsTextBetweenCharacters pins where the guide cuts text that is
// not ASCII: after a whole character, so what the client reads is the start
// of the stored title and never half of a character's bytes (which the wire
// would carry as a replacement character), and not between a character and
// the marks, modifier or joined emoji that render as part of it. The cut
// costs at most the one sequence the bound fell in.
func TestTVGuideCutsTextBetweenCharacters(t *testing.T) {
	const (
		accented = "e\u0301"                                    // e and a combining acute
		family   = "\U0001F468\u200d\U0001F469\u200d\U0001F467" // three emoji joined by zero-width joiners
		waving   = "\U0001F44B\U0001F3FD"                       // an emoji and its skin-tone modifier
	)
	for name, c := range map[string]struct {
		title string
		// want is how many characters of the title the guide carries.
		want int
	}{
		"two-byte letters":     {strings.Repeat("\u00e9", 3*tvGuideTextChars), tvGuideTextChars},
		"three-byte letters":   {strings.Repeat("\u6f22", 3*tvGuideTextChars), tvGuideTextChars},
		"four-byte emoji":      {strings.Repeat("\U0001F3AC", 3*tvGuideTextChars), tvGuideTextChars},
		"a bound between two":  {strings.Repeat(accented, tvGuideTextChars), tvGuideTextChars},
		"a bound before marks": {"x" + strings.Repeat(accented, tvGuideTextChars), tvGuideTextChars - 1},
		"a bound in a family":  {strings.Repeat("x", tvGuideTextChars-2) + strings.Repeat(family, 10), tvGuideTextChars - 2},
		"a bound in a wave":    {strings.Repeat("x", tvGuideTextChars-1) + strings.Repeat(waving, 10), tvGuideTextChars - 1},
		"a bound after a wave": {strings.Repeat("x", tvGuideTextChars-2) + strings.Repeat(waving, 10), tvGuideTextChars},
		// A sequence no reader would call one character is cut at the bound
		// rather than dropped whole.
		"marks without end": {"x" + strings.Repeat("\u0301", 3*tvGuideTextChars), tvGuideTextChars},
	} {
		channels := numberedTVChannels(1)
		channels[0].Name = c.title
		h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", cells: evenTVCells(1, c.title)})
		rec := do(t, h, http.MethodGet, tvGuideQuery(nil), "", tvTestViewer)
		if rec.Code != http.StatusOK || !utf8.Valid(rec.Body.Bytes()) {
			t.Fatalf("%s: status %d, valid UTF-8 %v", name, rec.Code, utf8.Valid(rec.Body.Bytes()))
		}
		var page TVGuide
		decodeBody(t, rec.Body, &page)
		for field, got := range map[string]string{"program title": page.Items[0].Cells[0].Program.Title, "channel name": page.Items[0].Channel.Name} {
			if !strings.HasPrefix(c.title, got) || utf8.RuneCountInString(got) != c.want {
				t.Errorf("%s: the %s is %d characters and a prefix of the stored text: %v; want its first %d",
					name, field, utf8.RuneCountInString(got), strings.HasPrefix(c.title, got), c.want)
			}
		}
	}
}

// TestTVGuideRefusesAWindowOutsideTheCalendar pins that an instant the wire
// cannot carry is the caller's mistake, a validation failure naming the
// parameter, and never a server error: the year 1, which is the zero instant
// responses refuse to encode, and a default window running past the year
// 9999.
func TestTVGuideRefusesAWindowOutsideTheCalendar(t *testing.T) {
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1), timezone: "UTC"})
	for name, c := range map[string]struct{ query, location string }{
		"the zero instant":                {"start=0001-01-01T00:00:00Z", locationQueryStart},
		"a start before 1970":             {"start=1969-12-31T23:59:59Z&end=1970-01-01T01:00:00Z", locationQueryStart},
		"a start in the year 0":           {"start=0000-06-01T00:00:00Z&end=0000-06-01T01:00:00Z", locationQueryStart},
		"an end of the zero instant":      {"end=0001-01-01T00:00:00Z", locationQueryEnd},
		"a default end past year 9999":    {"start=9999-12-31T23:00:00Z", locationQueryStart},
		"an offset that passes year 9999": {"start=9999-12-31T23:00:00-05:00&end=9999-12-31T23:30:00-05:00", locationQueryStart},
	} {
		doc := requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/guide?"+c.query, "", tvTestViewer), TypeValidationFailed)
		if len(doc.Errors) != 1 || doc.Errors[0].Location != c.location || doc.Errors[0].Code != codeOutOfRange {
			t.Errorf("%s: errors = %+v, want %s at %s", name, doc.Errors, codeOutOfRange, c.location)
		}
	}
	rec := do(t, h, http.MethodGet, Prefix+"/tv/guide?start=1970-01-01T00:00:00Z&end=1970-01-01T01:00:00Z", "", tvTestViewer)
	if rec.Code != http.StatusOK {
		t.Errorf("a window at the start of 1970: status %d: %s", rec.Code, rec.Body.String())
	}
}

// TestTVGuideReportsTheServersClock pins server_time: the instant the server
// answered at, which is also where a window with no start begins.
func TestTVGuideReportsTheServersClock(t *testing.T) {
	now := time.Date(2026, 3, 4, 5, 6, 7, int(891*time.Millisecond), time.UTC)
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV, deps.TVViewer = fakeTV{settings: settings}, &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1), timezone: "UTC"}
	deps.Now = func() time.Time { return now }
	rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/tv/guide", "", tvTestViewer)
	var page TVGuide
	decodeBody(t, rec.Body, &page)
	if rec.Code != http.StatusOK || !page.ServerTime.Equal(now) || !page.Start.Equal(now) {
		t.Errorf("status %d, server_time %s, start %s; want both %s", rec.Code, page.ServerTime, page.Start, now)
	}
}

// TestTVGuideCutsAChannelThatAloneIsOverALimit pins what happens when one
// channel's row cannot fit a response: the page is that channel cut short in
// time, it says where the window now ends, the pages after it cover that
// shorter window, and no channel is repeated or skipped.
func TestTVGuideCutsAChannelThatAloneIsOverALimit(t *testing.T) {
	channels := numberedTVChannels(4)
	short := evenTVCells(1, "Whole")
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC",
		cells: func(channel tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
			if channel.ID != "ch-001" {
				return short(channel, from, to)
			}
			return evenTVCells(int(to.Sub(from)/(10*time.Second)), "Clip")(channel, from, to)
		}})
	pages := readTVGuidePages(t, h, tvGuideQuery(nil))
	requireEveryTVChannelOnce(t, pages, channels)
	start, _ := time.Parse(time.RFC3339, tvTestStart)
	cut := start.Add(tvGuideMaxCells * 10 * time.Second)
	if len(pages) != 3 {
		t.Fatalf("%d pages; want the channel before the long one, the long one alone, and the rest", len(pages))
	}
	if !pages[0].End.Equal(start.Add(6 * time.Hour)) {
		t.Errorf("the page before the long channel ends at %s, want the end asked for", pages[0].End)
	}
	long := pages[1]
	if len(long.Items) != 1 || len(long.Items[0].Cells) != tvGuideMaxCells || !long.End.Equal(cut) ||
		!long.Items[0].Cells[tvGuideMaxCells-1].EndAt.Equal(cut) {
		t.Errorf("the long channel's page: %d rows ending at %s; want its first 1,500 cells and an end of %s", len(long.Items), long.End, cut)
	}
	if rest := pages[2]; !rest.End.Equal(cut) || len(rest.Items) != 2 || !rest.Items[0].Cells[0].EndAt.Equal(cut) {
		t.Errorf("the page after ends at %s with %d rows; want the cut window's end %s on both rows", rest.End, len(rest.Items), cut)
	}
}

// TestTVGuideCursorDiesWithTheLineup pins that a cursor does not outlive the
// channel list it was cut from: once the profile's lineup revision moves, an
// offset into the old list would repeat or skip a channel, so the cursor is
// refused and the client starts again.
func TestTVGuideCursorDiesWithTheLineup(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(30), timezone: "UTC"}
	h := tvTestHandler(t, viewer)
	rec := do(t, h, http.MethodGet, tvGuideQuery(nil), "", tvTestViewer)
	var first TVGuide
	decodeBody(t, rec.Body, &first)
	if rec.Code != http.StatusOK || first.Page == nil || first.Page.NextCursor == "" {
		t.Fatalf("first page: status %d, no cursor: %s", rec.Code, rec.Body.String())
	}
	next := tvGuideQuery(url.Values{"cursor": {first.Page.NextCursor}})
	if rec := do(t, h, http.MethodGet, next, "", tvTestViewer); rec.Code != http.StatusOK {
		t.Fatalf("second page of an unchanged lineup: status %d: %s", rec.Code, rec.Body.String())
	}
	viewer.revision = "r2"
	requireProblem(t, do(t, h, http.MethodGet, next, "", tvTestViewer), TypeInvalidCursor)
}

// TestTVGuideCursorBelongsToItsProfileAndQuery pins what a guide cursor is
// good for: the next page of the same profile's same query. An offset into
// one profile's channel list is not a position in another's, and an offset
// into all channels is not one into the favorites or a collection, so each
// such use is refused instead of answered with rows from the wrong list.
func TestTVGuideCursorBelongsToItsProfileAndQuery(t *testing.T) {
	channels := numberedTVChannels(30)
	for i := range channels {
		channels[i].Favorite = true
	}
	ids := make([]string, len(channels))
	for i, channel := range channels {
		ids[i] = channel.ID
	}
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC",
		collections: []tv.VisibleCollection{{Collection: tv.Collection{ID: "col-1"}, ChannelIDs: ids}}})
	rec := do(t, h, http.MethodGet, tvGuideQuery(nil), "", tvTestViewer)
	var first TVGuide
	decodeBody(t, rec.Body, &first)
	if rec.Code != http.StatusOK || first.Page == nil || first.Page.NextCursor == "" {
		t.Fatalf("first page: status %d, no cursor: %s", rec.Code, rec.Body.String())
	}
	cursor := url.Values{"cursor": {first.Page.NextCursor}}
	also := func(name, value string) url.Values {
		return url.Values{"cursor": cursor["cursor"], name: {value}}
	}
	if rec := do(t, h, http.MethodGet, tvGuideQuery(cursor), "", tvTestViewer); rec.Code != http.StatusOK {
		t.Fatalf("the cursor with its own profile and query: status %d: %s", rec.Code, rec.Body.String())
	}
	// Another profile of the same account.
	other := with(bearer(memberToken), "X-Profile-Id", "p-kid")
	if rec := do(t, h, http.MethodGet, tvGuideQuery(nil), "", other); rec.Code != http.StatusOK {
		t.Fatalf("the other profile's own first page: status %d: %s", rec.Code, rec.Body.String())
	}
	requireProblem(t, do(t, h, http.MethodGet, tvGuideQuery(cursor), "", other), TypeInvalidCursor)
	for name, query := range map[string]url.Values{
		"favorites only": also("favorites_only", "true"),
		"one collection": also("collection_id", "col-1"),
		"one group":      also("group", "News"),
		"another start":  also("start", "2026-01-02T19:00:00Z"),
		"another end":    also("end", "2026-01-02T23:00:00Z"),
	} {
		t.Run(name, func(t *testing.T) {
			requireProblem(t, do(t, h, http.MethodGet, tvGuideQuery(query), "", tvTestViewer), TypeInvalidCursor)
		})
	}
}

// TestTVReadsOutsideTheProjectionAnswerOneNotFound pins the answer for a
// channel, a program, a collection, a tune of a channel, a favorite and a
// hidden collection that exist and are
// withheld from the profile: the same status, headers and body, byte for byte, as for an id
// that never existed, and none of what the service's error says about why.
// The response says nothing about whether the id exists for someone else.
func TestTVReadsOutsideTheProjectionAnswerOneNotFound(t *testing.T) {
	const withheld = "withheld-from-this-profile"
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1), timezone: "UTC", withheld: []string{withheld}})
	send := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, Prefix+path, nil)
		for name, value := range tvTestViewer {
			r.Header.Set(name, value)
		}
		// Every request gets the same id, the one thing a problem echoes.
		r = r.WithContext(context.WithValue(r.Context(), chimw.RequestIDKey, fixtureRequestID(0)))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	for path, method := range map[string]string{
		"/tv/channels/%s": http.MethodGet, "/tv/programs/%s": http.MethodGet,
		"/tv/channels?collection_id=%s": http.MethodGet, "/tv/guide?collection_id=%s": http.MethodGet,
		"/tv/guide?channel_id=%s": http.MethodGet,
		"/tv/channels/%s/tune":    http.MethodPost,
		"/tv/favorites/%s":        http.MethodPut, "/tv/hidden-collections/%s": http.MethodPut,
	} {
		path = method + " " + path
		hidden, unknown := send(method, fmt.Sprintf(path[len(method)+1:], withheld)), send(method, fmt.Sprintf(path[len(method)+1:], "never-existed"))
		requireProblem(t, hidden, TypeNotFound)
		if strings.Contains(hidden.Body.String(), tvWithheldDetail) || strings.Contains(hidden.Body.String(), withheld) {
			t.Errorf("%s: the answer repeats the service's error or the id: %s", path, hidden.Body.String())
		}
		if hidden.Body.String() != unknown.Body.String() {
			t.Errorf("%s: the two answers differ:\n%s\n%s", path, hidden.Body.String(), unknown.Body.String())
		}
		if got, want := fmt.Sprint(hidden.Header()), fmt.Sprint(unknown.Header()); got != want {
			t.Errorf("%s: the two answers' headers differ:\n%s\n%s", path, got, want)
		}
	}
}

// TestTVChannelListIsPaged pins the paged channel list: 500 a page unless a
// smaller limit is asked for, the pages of one read join into the lineup
// with nothing twice, each carries the lineup revision, and a cursor cut
// from a lineup that has changed since is refused rather than answered
// from the new one.
func TestTVChannelListIsPaged(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1201), timezone: "UTC"}
	h := tvTestHandler(t, viewer)
	read := func(query string) (TVChannelList, *httptest.ResponseRecorder) {
		rec := do(t, h, http.MethodGet, Prefix+"/tv/channels"+query, "", tvTestViewer)
		var page TVChannelList
		if rec.Code == http.StatusOK {
			decodeBody(t, rec.Body, &page)
		}
		return page, rec
	}
	var ids []ID
	sizes, query := []int{}, ""
	for {
		page, rec := read(query)
		if rec.Code != http.StatusOK || page.LineupRevision != "r1" || page.Page == nil {
			t.Fatalf("page %d = %d %s", len(sizes)+1, rec.Code, rec.Body.String())
		}
		sizes = append(sizes, len(page.Items))
		for _, channel := range page.Items {
			ids = append(ids, channel.ID)
		}
		if !page.Page.HasMore {
			break
		}
		query = "?cursor=" + page.Page.NextCursor
	}
	if !slices.Equal(sizes, []int{500, 500, 201}) {
		t.Fatalf("page sizes %v, want 500, 500, 201", sizes)
	}
	for i, id := range ids {
		if string(id) != viewer.channels[i].ID {
			t.Fatalf("item %d of the joined pages is %s, want %s", i, id, viewer.channels[i].ID)
		}
	}

	first, _ := read("?limit=2")
	if len(first.Items) != 2 || !first.Page.HasMore {
		t.Fatalf("limit=2 answered %d items", len(first.Items))
	}
	viewer.revision = "r2"
	_, rec := read("?limit=2&cursor=" + first.Page.NextCursor)
	requireProblem(t, rec, TypeInvalidCursor)
	_, rec = read("?limit=501")
	requireProblem(t, rec, TypeValidationFailed)
	// A cursor belongs to the query it was cut for.
	viewer.revision = "r1"
	_, rec = read("?limit=2&favorites_only=true&cursor=" + first.Page.NextCursor)
	requireProblem(t, rec, TypeInvalidCursor)
}

// SignTVChannelLogos records the channels and gives each a logo.
func (f *fakeTVViewer) SignTVChannelLogos(_ context.Context, channels []tv.VisibleChannel) {
	if !f.signs {
		return
	}
	for i := range channels {
		f.signed = append(f.signed, channels[i].ID)
		channels[i].LogoURL = "/logos/" + channels[i].ID
	}
}

// TestTVChannelListSignsOnlyItsPage pins that a page of the channel list
// has its logos signed, and nothing else of the lineup: a lineup of tens of
// thousands of live channels must not sign them all for a page. The page is
// a copy, so the signed addresses never reach a cached lineup.
func TestTVChannelListSignsOnlyItsPage(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(50), timezone: "UTC", signs: true}
	h := tvTestHandler(t, viewer)
	rec := do(t, h, http.MethodGet, Prefix+"/tv/channels?limit=3", "", tvTestViewer)
	var page TVChannelList
	decodeBody(t, rec.Body, &page)
	if rec.Code != http.StatusOK || len(page.Items) != 3 {
		t.Fatalf("page = %d %s", rec.Code, rec.Body.String())
	}
	want := []string{viewer.channels[0].ID, viewer.channels[1].ID, viewer.channels[2].ID}
	if !slices.Equal(viewer.signed, want) {
		t.Errorf("signed %v, want the page %v", viewer.signed, want)
	}
	for _, item := range page.Items {
		if item.LogoURL != "/logos/"+string(item.ID) {
			t.Errorf("item %s answered logo %q", item.ID, item.LogoURL)
		}
	}
	// The list the service answered may be its cached lineup's own: the
	// signed page is a copy.
	if logo := viewer.channels[0].LogoURL; logo != "" {
		t.Errorf("signing the page wrote %q into the service's list", logo)
	}
}
