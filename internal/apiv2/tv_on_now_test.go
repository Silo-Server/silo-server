package apiv2

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/tv"
)

type fakeTVSummaryCall struct {
	ItemIDs []string
	Art     imagesize.Request
}

// TVOnNow answers as the projector does: of each listed channel, the tune
// answer for the instant and the first later cell that holds a program.
func (f *fakeTVViewer) TVOnNow(ctx context.Context, scope access.Scope, query tv.OnNowQuery) (tv.OnNowPage, error) {
	channels, offset, total, err := f.fakeWindow(ctx, scope, query.ChannelQuery, query.ChannelID, query.ListPosition, query.Limit)
	if err != nil {
		return tv.OnNowPage{}, err
	}
	f.onNowQueries = append(f.onNowQueries, query)
	page := tv.OnNowPage{LineupRevision: f.revision, Channels: total, Offset: offset}
	for _, channel := range channels {
		now, _ := f.TVTune(ctx, scope, channel.ID, query.At)
		row := tv.OnNowRow{Now: now}
		if f.cells != nil {
			cells := f.cells(channel, query.At, query.At.Add(24*time.Hour))
			for i := 1; i < len(cells); i++ {
				if cells[i].Program == nil {
					continue
				}
				if row.Next == nil {
					row.Next = &cells[i]
				}
				if len(row.Upcoming) < query.Upcoming {
					row.Upcoming = append(row.Upcoming, cells[i])
				}
			}
		}
		page.Rows = append(page.Rows, row)
	}
	return page, nil
}

// TVProgramSummaries answers the summaries it holds of the ids asked for.
func (f *fakeTVViewer) TVProgramSummaries(_ context.Context, _ access.Scope, itemIDs []string, art imagesize.Request) (map[string]tv.ProgramSummary, error) {
	f.summaryCalls = append(f.summaryCalls, fakeTVSummaryCall{ItemIDs: slices.Clone(itemIDs), Art: art})
	out := map[string]tv.ProgramSummary{}
	for _, id := range itemIDs {
		if summary, ok := f.summaries[id]; ok {
			out[id] = summary
		}
	}
	return out, nil
}

// TVProgramDetails answers the summary it holds of the item with its credits.
func (f *fakeTVViewer) TVProgramDetails(ctx context.Context, scope access.Scope, itemID string, art imagesize.Request) (tv.ProgramDetails, error) {
	found, err := f.TVProgramSummaries(ctx, scope, []string{itemID}, art)
	summary, ok := found[itemID]
	if err != nil || !ok {
		return tv.ProgramDetails{}, err
	}
	return tv.ProgramDetails{ProgramSummary: summary, Credits: f.credits[itemID]}, nil
}

// tvSignedURL is an artwork URL of the length the artwork route signs: a
// key of a cached variant, an expiry and a signature.
func tvSignedURL(kind, id string) string {
	return "/api/v2/artwork/metadata/items/" + id + "/" + kind + "/w780.3f6c1d0a9b8e4c57.webp?exp=1767380645&sig=" + strings.Repeat("a", 43)
}

// typicalTVSummary is a summary of the size a matched catalog item gives:
// three signed URLs, two placeholders, three genres and a full overview.
func typicalTVSummary(id string, episode bool) tv.ProgramSummary {
	summary := tv.ProgramSummary{
		MediaItemID: id, Type: "movie", Title: "The Long Voyage Home", Year: 1995, Runtime: 112, ContentRating: "PG-13",
		Genres: []string{"Drama", "Adventure", "Science Fiction"}, Overview: strings.Repeat("An overview sentence. ", 13)[:tvSummaryOverviewChars],
		BackdropURL: tvSignedURL("backdrop", id), BackdropThumbhash: "3OcRJYB4d3h/iIeHeEh3eIhw+j3A",
		PosterURL: tvSignedURL("poster", id), PosterThumbhash: "1QcSHQRnh493V4dIh4eXh1h4kJUI", LogoURL: tvSignedURL("logo", id),
	}
	if episode {
		summary.Type, summary.Title = "episode", "Landfall"
		summary.SeriesID, summary.SeriesTitle = "series:the-long-voyage", "The Long Voyage"
		summary.SeasonNumber, summary.EpisodeNumber, summary.Runtime = new(2), new(5), 52
		summary.BackdropIsEpisodeStill = new(true)
	}
	return summary
}

// itemTVCells tiles a window with n scheduled programs of equal length, the
// i-th playing the catalog item item(channel, i) names.
func itemTVCells(n int, item func(channel tv.VisibleChannel, i int) string) func(tv.VisibleChannel, time.Time, time.Time) []tv.GuideCell {
	even := evenTVCells(n, "Show")
	return func(channel tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
		cells := even(channel, from, to)
		for i := range cells {
			cells[i].Program.Origin, cells[i].Program.FileID = tv.ProgramOriginScheduled, new(i+1)
			cells[i].MediaItemID = item(channel, i)
		}
		return cells
	}
}

// TestTVGuideCarriesSummariesOnlyWhenAsked pins the guide's opt-in: a read
// without include answers no item id and no summary, and asks the catalog
// nothing; with include=summary each program names its item, the page holds one
// summary for each item however many cells play it, and a program whose item
// the catalog does not show the profile still has its cell and no summary.
func TestTVGuideCarriesSummariesOnlyWhenAsked(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(2), timezone: "UTC",
		// Both channels play the same film first, then one of their own.
		cells: itemTVCells(2, func(channel tv.VisibleChannel, i int) string {
			if i == 0 {
				return "movie:shared"
			}
			return "movie:" + channel.ID
		}),
		summaries: map[string]tv.ProgramSummary{
			"movie:shared": typicalTVSummary("movie:shared", false),
			"movie:ch-000": typicalTVSummary("movie:ch-000", true),
		}}
	h := tvTestHandler(t, viewer)

	plain := do(t, h, http.MethodGet, tvGuideQuery(nil), "", tvTestViewer)
	if plain.Code != http.StatusOK || strings.Contains(plain.Body.String(), "media_item_id") || strings.Contains(plain.Body.String(), "summaries") {
		t.Errorf("a guide read without include: status %d, body %s; want no item id and no summaries", plain.Code, plain.Body.String())
	}
	if len(viewer.summaryCalls) != 0 {
		t.Errorf("a guide read without include asked the catalog for %v", viewer.summaryCalls)
	}

	rec := do(t, h, http.MethodGet, tvGuideQuery(url.Values{"include": {"summary"}, "backdrop_width": {"640"}, "image_size": {"small"}}), "", tvTestViewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var page TVGuide
	decodeBody(t, rec.Body, &page)
	for _, row := range page.Items {
		for i, cell := range row.Cells {
			want := "movie:shared"
			if i == 1 {
				want = "movie:" + string(row.Channel.ID)
			}
			if cell.Program == nil || cell.Program.MediaItemID == nil || string(*cell.Program.MediaItemID) != want {
				t.Errorf("%s cell %d: program %+v; want media_item_id %s", row.Channel.ID, i, cell.Program, want)
			}
		}
	}
	if len(page.Summaries) != 2 || page.Summaries["movie:shared"].Type != "movie" || page.Summaries["movie:ch-000"].SeriesTitle != "The Long Voyage" {
		t.Errorf("summaries = %+v; want the shared film once and the one episode, and none for the item the catalog withholds", page.Summaries)
	}
	if strings.Count(rec.Body.String(), `"overview"`) != 2 {
		t.Errorf("the page carries %d overviews, want one for each of the two items", strings.Count(rec.Body.String(), `"overview"`))
	}
	if len(viewer.summaryCalls) != 1 || !slices.Equal(viewer.summaryCalls[0].ItemIDs, []string{"movie:shared", "movie:ch-000", "movie:ch-001"}) {
		t.Fatalf("catalog reads = %+v; want one, of the three items, each once", viewer.summaryCalls)
	}
	if art := viewer.summaryCalls[0].Art; art.Size != imagesize.Small || art.Widths.Backdrop != 640 {
		t.Errorf("artwork asked for = %+v; want image_size small and backdrop_width 640", art)
	}
}

// TestTVGuideSummariesCountAgainstTheSizeLimit pins the budget with
// summaries on: 1,500 cells that each play an item of their own are under
// the cell limit and, with a summary each, over the size limit, so a page
// ends early on size, no page passes 2 MiB (readTVGuidePages checks every
// body), each page holds exactly the summaries its own cells name, and
// following the cursor still gives every channel once. The same lineup
// without summaries is one page.
func TestTVGuideSummariesCountAgainstTheSizeLimit(t *testing.T) {
	channels := numberedTVChannels(30)
	viewer := &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", summaries: map[string]tv.ProgramSummary{},
		cells: itemTVCells(50, func(channel tv.VisibleChannel, i int) string { return fmt.Sprintf("episode:%s-%d", channel.ID, i) })}
	for _, channel := range channels {
		for i := range 50 {
			id := fmt.Sprintf("episode:%s-%d", channel.ID, i)
			viewer.summaries[id] = typicalTVSummary(id, true)
		}
	}
	h := tvTestHandler(t, viewer)
	if pages := readTVGuidePages(t, h, tvGuideQuery(url.Values{"limit": {"50"}})); len(pages) != 1 {
		t.Fatalf("without summaries: %d pages, want the 1,500 cells on one", len(pages))
	}
	pages := readTVGuidePages(t, h, tvGuideQuery(url.Values{"limit": {"50"}, "include": {"summary"}}))
	requireEveryTVChannelOnce(t, pages, channels)
	if len(pages) < 2 {
		t.Errorf("%d pages for 1,500 cells with a summary each; want at least 2", len(pages))
	}
	for n, page := range pages {
		named := map[string]bool{}
		for _, row := range page.Items {
			for _, cell := range row.Cells {
				named[string(*cell.Program.MediaItemID)] = true
			}
		}
		if len(page.Summaries) != len(named) {
			t.Errorf("page %d holds %d summaries for %d items its cells name", n+1, len(page.Summaries), len(named))
		}
		for id := range page.Summaries {
			if !named[id] {
				t.Errorf("page %d holds a summary of %s, which none of its cells plays", n+1, id)
			}
		}
	}
}

// TestTVGuideCutsAChannelWithSummariesToTheSizeLimit pins the size limit
// inside the one row a page always holds, with summaries on: a channel of
// 1,400 short programs, each of another item, is cut where its cells and
// their summaries reach 2 MiB, and the page carries the summaries of the
// cells it kept and no other.
func TestTVGuideCutsAChannelWithSummariesToTheSizeLimit(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1), timezone: "UTC", summaries: map[string]tv.ProgramSummary{},
		cells: itemTVCells(1400, func(_ tv.VisibleChannel, i int) string { return fmt.Sprintf("episode:clip-%d", i) })}
	for i := range 1400 {
		id := fmt.Sprintf("episode:clip-%d", i)
		summary := typicalTVSummary(id, true)
		// As long as a summary can be: text in the character that takes the
		// most bytes to encode.
		summary.Overview, summary.Title = strings.Repeat("\u0001", 1000), strings.Repeat("\u0001", 1000)
		viewer.summaries[id] = summary
	}
	h := tvTestHandler(t, viewer)
	pages := readTVGuidePages(t, h, tvGuideQuery(url.Values{"include": {"summary"}}))
	if len(pages) != 1 || len(pages[0].Items) != 1 {
		t.Fatalf("%d pages; want the one channel on one page", len(pages))
	}
	cells := pages[0].Items[0].Cells
	if len(cells) == 0 || len(cells) >= 1400 || len(pages[0].Summaries) != len(cells) || !pages[0].End.Equal(cells[len(cells)-1].EndAt.Time) {
		t.Errorf("the page holds %d of 1,400 cells and %d summaries, ending at %s; want fewer cells, a summary for each, ending where the last kept cell does",
			len(cells), len(pages[0].Summaries), pages[0].End)
	}
}

// TestTVProgramSummaryIsBounded pins what keeps a cell with its summary
// under the size limit whatever the catalog stores: text and lists are cut,
// an over-long URL is left out with its placeholder, and a placeholder is
// never sent for an image that is not.
func TestTVProgramSummaryIsBounded(t *testing.T) {
	huge := strings.Repeat("\u0001", 1<<20)
	in := tv.ProgramSummary{
		MediaItemID: "movie:m", Type: "movie", Title: huge, SeriesTitle: huge, ContentRating: huge, Overview: huge,
		Genres:      slices.Repeat([]string{huge}, 50),
		BackdropURL: "https://example.test/" + huge, BackdropThumbhash: "hash",
		PosterURL: "/api/v2/artwork/p.webp?exp=1&sig=s", PosterThumbhash: huge, LogoURL: "/api/v2/artwork/l.webp?exp=1&sig=s",
	}
	out := tvProgramSummaryOf(in)
	if len([]rune(out.Title)) != tvGuideTextChars || len([]rune(out.SeriesTitle)) != tvGuideTextChars || len([]rune(out.Overview)) != tvSummaryOverviewChars ||
		len([]rune(out.ContentRating)) != tvGuideLabelChars || len(out.Genres) != tvSummaryGenres || len([]rune(out.Genres[0])) != tvGuideListItemChars {
		t.Errorf("text bounds: title %d, series %d, overview %d, rating %d, %d genres", len([]rune(out.Title)), len([]rune(out.SeriesTitle)),
			len([]rune(out.Overview)), len([]rune(out.ContentRating)), len(out.Genres))
	}
	if out.BackdropURL != "" || out.BackdropThumbhash != "" || out.PosterURL == "" || out.PosterThumbhash != "" || out.LogoURL == "" {
		t.Errorf("artwork = %q %q %q %q %q; want the over-long backdrop and its hash dropped, the poster kept without its over-long hash, the logo kept",
			out.BackdropURL, out.BackdropThumbhash, out.PosterURL, out.PosterThumbhash, out.LogoURL)
	}
}

// TestTVSummaryBytesPerGuideCell reports what a summary adds to a guide
// page: the figures docs/tv-api.md quotes.
func TestTVSummaryBytesPerGuideCell(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(25), timezone: "UTC", summaries: map[string]tv.ProgramSummary{},
		cells: itemTVCells(6, func(channel tv.VisibleChannel, i int) string { return fmt.Sprintf("episode:%s-%d", channel.ID, i) })}
	for _, channel := range viewer.channels {
		for i := range 6 {
			id := fmt.Sprintf("episode:%s-%d", channel.ID, i)
			viewer.summaries[id] = typicalTVSummary(id, true)
		}
	}
	h := tvTestHandler(t, viewer)
	plain := do(t, h, http.MethodGet, tvGuideQuery(nil), "", tvTestViewer).Body.Len()
	full := do(t, h, http.MethodGet, tvGuideQuery(url.Values{"include": {"summary"}}), "", tvTestViewer).Body.Len()
	const cells = 25 * 6
	perCell := (full - plain) / cells
	t.Logf("a page of 25 channels and %d cells: %d bytes without summaries, %d with; %d bytes a cell before, %d added by a summary",
		cells, plain, full, plain/cells, perCell)
	// A summary this size on every one of 1,500 cells would pass the page's
	// limit, which is why it is asked for and counted, not always sent.
	if perCell*tvGuideMaxCells < tvGuideMaxBytes/2 {
		t.Errorf("a typical summary adds %d bytes a cell; the opt-in and the per-page map assume it is large", perCell)
	}
	if perCell > 2048 {
		t.Errorf("a typical summary adds %d bytes a cell, more than 2 KiB", perCell)
	}
}

// tvOnNowTime is the instant the on-now tests ask at.
var tvOnNowTime = time.Date(2026, 1, 2, 18, 4, 5, 0, time.UTC)

func tvOnNowHandler(t *testing.T, viewer *fakeTVViewer) http.Handler {
	t.Helper()
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV, deps.TVViewer = fakeTV{settings: settings}, viewer
	deps.Now = func() time.Time { return tvOnNowTime }
	return newTestHandler(t, deps)
}

// fixtureTVOnNowViewer is the lineup the on-now fixtures read: a channel
// with a film on air and an episode next, a channel with nothing scheduled
// now and an episode later, and a channel with nothing at all.
func fixtureTVOnNowViewer() *fakeTVViewer {
	channels := numberedTVChannels(3)
	channels[0].Name, channels[0].Favorite, channels[0].Color = "Movies", true, "indigo"
	channels[0].LogoURL = "/api/v2/artwork/tv-channel-images/ch-000/logo/w300.9b8e4c57a1d2e3f4.webp?exp=1767380645&sig=c2lnbmVk"
	channels[1].Name, channels[1].Color = "Comedy", "amber"
	channels[2].Name = "Late Night"
	start := time.Date(2026, 1, 2, 17, 30, 0, 0, time.UTC)
	film := tv.Program{ID: "prog-1", ChannelID: "ch-000", StartAt: start, EndAt: start.Add(112 * time.Minute), Title: "The Glass Horizon",
		Categories: []string{"Science Fiction"}, Rating: "PG-13", Origin: tv.ProgramOriginScheduled, FileID: new(4217)}
	episode := func(id, channelID string, at time.Time) tv.Program {
		return tv.Program{ID: id, ChannelID: channelID, StartAt: at, EndAt: at.Add(52 * time.Minute), Title: "The Long Voyage", Subtitle: "Landfall",
			SeasonNumber: new(2), EpisodeNumber: new(5), Categories: []string{"Drama"}, Rating: "TV-14", Origin: tv.ProgramOriginScheduled, FileID: new(4218)}
	}
	next, later := episode("prog-2", "ch-000", film.EndAt), episode("prog-3", "ch-001", start.Add(2*time.Hour))
	filmSummary := typicalTVSummary("movie:the-glass-horizon", false)
	filmSummary.Title, filmSummary.Year, filmSummary.Genres = "The Glass Horizon", 2024, []string{"Science Fiction", "Thriller"}
	filmSummary.Overview = "When an orbital weather array begins recording echoes from the future, a climatologist races to prevent a coastal catastrophe."
	episodeSummary := typicalTVSummary("episode:the-long-voyage-s02e05", true)
	episodeSummary.Year, episodeSummary.ContentRating, episodeSummary.Genres = 2021, "TV-14", []string{"Drama"}
	episodeSummary.Overview = "The crew sights land after ninety days at sea."
	return &fakeTVViewer{
		revision: "3f6c1d0a9b8e4c57a1d2e3f405162738", channels: channels, timezone: "Europe/Berlin",
		summaries: map[string]tv.ProgramSummary{filmSummary.MediaItemID: filmSummary, episodeSummary.MediaItemID: episodeSummary},
		cells: func(channel tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
			switch channel.ID {
			case "ch-000":
				return []tv.GuideCell{
					{StartAt: from, EndAt: film.EndAt, Program: &film, MediaItemID: filmSummary.MediaItemID},
					{StartAt: film.EndAt, EndAt: next.EndAt, Program: &next, MediaItemID: episodeSummary.MediaItemID},
					{StartAt: next.EndAt, EndAt: to, Unavailable: tv.UnavailableNoProgram},
				}
			case "ch-001":
				return []tv.GuideCell{
					{StartAt: from, EndAt: later.StartAt, Unavailable: tv.UnavailableNoProgram},
					{StartAt: later.StartAt, EndAt: later.EndAt, Program: &later, MediaItemID: episodeSummary.MediaItemID},
					{StartAt: later.EndAt, EndAt: to, Unavailable: tv.UnavailableNoProgram},
				}
			}
			return []tv.GuideCell{{StartAt: from, EndAt: to, Unavailable: tv.UnavailableNoProgram}}
		},
	}
}

// tvS13FixtureCases are the on-now read and the guide read with summaries.
// They come last among the fixture cases, so they renumber no other case's
// request id.
func tvS13FixtureCases(viewer map[string]string) []fixtureCase {
	read := func(name, operationID, path, body, scenario string) fixtureCase {
		return fixtureCase{name: name, operationID: operationID, method: http.MethodGet, path: Prefix + path, headers: viewer,
			status: http.StatusOK, schema: "#/components/schemas/" + body, assertHeaders: []string{"Content-Type"}, scenario: scenario,
			deps: func(_ *testing.T, deps *Dependencies) {
				settings := tv.DefaultSettings()
				settings.Enabled = true
				deps.TV, deps.TVViewer = fakeTV{settings: settings}, fixtureTVOnNowViewer()
				deps.Now = func() time.Time { return tvOnNowTime }
			}}
	}
	return []fixtureCase{
		read("tv_on_now", "getTVOnNow", "/tv/on-now?backdrop_width=640", "TVOnNow",
			"What every listed channel has on air: a channel with a color and a logo that has a film on now and an episode next, each with its catalog summary; a channel with nothing to play now, its reason, and what is next; and a channel with nothing scheduled."),
		read("tv_guide_summaries", "getTVGuide", "/tv/guide?start=2026-01-02T18:04:05Z&end=2026-01-02T21:04:05Z&include=summary&limit=2", "TVGuide",
			"A guide page with include=summary: each program names its catalog item, and summaries holds each item once though two channels play the same episode."),
	}
}

// tvOnNowLine says what an on-now item holds in one comparable line.
func tvOnNowLine(item TVOnNowItem) string {
	slot := func(s *TVOnNowProgram) string {
		if s == nil {
			return "none"
		}
		line := string(s.Program.ID)
		if s.Program.MediaItemID != nil {
			line += " " + string(*s.Program.MediaItemID)
		}
		if s.Summary != nil {
			line += " (" + cmp.Or(s.Summary.SeriesTitle, s.Summary.Title) + ")"
		}
		return line
	}
	return fmt.Sprintf("%s color=%s logo=%v now=%s reason=%s next=%s", item.Channel.ID, item.Channel.Color, item.Channel.LogoURL != "",
		slot(item.Now), item.Reason, slot(item.Next))
}

func readTVOnNow(t *testing.T, h http.Handler, query string) TVOnNow {
	t.Helper()
	rec := do(t, h, http.MethodGet, Prefix+"/tv/on-now?"+query, "", tvTestViewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var page TVOnNow
	decodeBody(t, rec.Body, &page)
	return page
}

// TestTVOnNowListsEveryChannel pins the on-now read: one item for each
// listed channel in lineup order, with what is on air and what is next and a
// summary of each, and for a channel with nothing to play no now and a
// reason.
func TestTVOnNowListsEveryChannel(t *testing.T) {
	viewer := fixtureTVOnNowViewer()
	page := readTVOnNow(t, tvOnNowHandler(t, viewer), "poster_width=352")
	if page.Page == nil || page.Page.HasMore || !page.ServerTime.Equal(tvOnNowTime) || page.LineupRevision != viewer.revision || page.Timezone != "Europe/Berlin" {
		t.Errorf("page = %+v; want one page for the instant asked, at the lineup's revision, in the profile's zone", page)
	}
	if len(page.UTCOffsets) != 1 || !page.UTCOffsets[0].From.Equal(time.Date(2026, 1, 2, 17, 30, 0, 0, time.UTC)) || page.UTCOffsets[0].UTCOffsetSeconds != 3600 {
		t.Errorf("utc_offsets = %+v; want one, from the start of the program on air", page.UTCOffsets)
	}
	want := []string{
		"ch-000 color=indigo logo=true now=prog-1 movie:the-glass-horizon (The Glass Horizon) reason= next=prog-2 episode:the-long-voyage-s02e05 (The Long Voyage)",
		"ch-001 color=amber logo=false now=none reason=no_program next=prog-3 episode:the-long-voyage-s02e05 (The Long Voyage)",
		"ch-002 color= logo=false now=none reason=no_program next=none",
	}
	var got []string
	for _, item := range page.Items {
		got = append(got, tvOnNowLine(item))
	}
	if !slices.Equal(got, want) {
		t.Errorf("items:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if now := page.Items[0].Now; now == nil || now.Summary == nil || now.Summary.BackdropURL == "" {
		t.Errorf("the film on air carries no backdrop: %+v", now)
	}
	if len(viewer.summaryCalls) != 1 || viewer.summaryCalls[0].Art.Widths.Poster != 352 || len(viewer.summaryCalls[0].ItemIDs) != 2 {
		t.Errorf("catalog reads = %+v; want one for the page, at the poster width asked for", viewer.summaryCalls)
	}
}

// TestTVOnNowAnswersAsATuneDoes pins that what a card shows as on air is what
// a tune of the channel answers: the same slot and item, or the same reason.
func TestTVOnNowAnswersAsATuneDoes(t *testing.T) {
	h := tvOnNowHandler(t, fixtureTVOnNowViewer())
	for _, item := range readTVOnNow(t, h, "").Items {
		tuned := do(t, h, http.MethodPost, Prefix+"/tv/channels/"+string(item.Channel.ID)+"/tune", "", tvTestViewer)
		var tune TVTune
		decodeBody(t, tuned.Body, &tune)
		got, want := "reason "+item.Reason, "reason "+tune.Reason
		if item.Now != nil {
			got = string(item.Now.Program.ID) + " " + string(*item.Now.Program.MediaItemID)
		}
		if tune.Status == tvTuneOnAir {
			want = string(tune.Program.ID) + " " + string(*tune.MediaItemID)
		}
		if got != want {
			t.Errorf("%s: on-now says %s, a tune %s", item.Channel.ID, got, want)
		}
	}
}

// TestTVOnNowPages pins paging: pages follow the lineup once each, every
// page of one read is for the first page's instant though the clock moved,
// the list filters apply, and a cursor does not outlive the lineup it was
// cut from or serve another query.
func TestTVOnNowPages(t *testing.T) {
	channels := numberedTVChannels(120)
	channels[7].Favorite = true
	viewer := &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", cells: evenTVCells(3, "Show"),
		collections: []tv.VisibleCollection{{Collection: tv.Collection{ID: "col-1", Name: "Two"}, ChannelIDs: []string{"ch-005", "ch-002"}}}}
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV, deps.TVViewer = fakeTV{settings: settings}, viewer
	clock := tvOnNowTime
	deps.Now = func() time.Time { return clock }
	h := newTestHandler(t, deps)

	var seen []string
	cursor := ""
	for pages := 1; ; pages++ {
		rec := do(t, h, http.MethodGet, Prefix+"/tv/on-now?cursor="+url.QueryEscape(cursor), "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d: status %d: %s", pages, rec.Code, rec.Body.String())
		}
		var page TVOnNow
		decodeBody(t, rec.Body, &page)
		if !page.ServerTime.Equal(tvOnNowTime) {
			t.Errorf("page %d is for %s, want the first page's instant %s", pages, page.ServerTime.Time, tvOnNowTime)
		}
		for _, item := range page.Items {
			seen = append(seen, string(item.Channel.ID))
		}
		if !page.Page.HasMore {
			if pages != 3 {
				t.Errorf("%d pages for 120 channels at the default 50 a page, want 3", pages)
			}
			break
		}
		cursor = page.Page.NextCursor
		clock = clock.Add(2 * time.Minute)
	}
	want := make([]string, len(channels))
	for i, channel := range channels {
		want[i] = channel.ID
	}
	if !slices.Equal(seen, want) {
		t.Errorf("paged channels = %v; want each of the 120 once, in lineup order", seen)
	}

	ids := func(query string) []string {
		rec := do(t, h, http.MethodGet, Prefix+"/tv/on-now?"+query, "", tvTestViewer)
		var page TVOnNow
		decodeBody(t, rec.Body, &page)
		out := []string{}
		for _, item := range page.Items {
			out = append(out, string(item.Channel.ID))
		}
		return out
	}
	if got := ids("favorites_only=true"); !slices.Equal(got, []string{"ch-007"}) {
		t.Errorf("favorites = %v, want the one favorite", got)
	}
	if got := ids("collection_id=col-1"); !slices.Equal(got, []string{"ch-002", "ch-005"}) {
		t.Errorf("collection = %v, want its two channels", got)
	}
	if doc := requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?collection_id=col-9", "", tvTestViewer), TypeNotFound); doc.Detail != "TV collection not found." {
		t.Errorf("an unknown collection: %+v", doc)
	}
	requireTVValidationError(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?limit=101", "", tvTestViewer), "query.limit", codeOutOfRange)

	first := do(t, h, http.MethodGet, Prefix+"/tv/on-now?limit=10", "", tvTestViewer)
	var page TVOnNow
	decodeBody(t, first.Body, &page)
	next := url.QueryEscape(page.Page.NextCursor)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?limit=10&favorites_only=true&cursor="+next, "", tvTestViewer), TypeInvalidCursor)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?limit=10&image_size=small&cursor="+next, "", tvTestViewer), TypeInvalidCursor)
	viewer.revision = "r2"
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?limit=10&cursor="+next, "", tvTestViewer), TypeInvalidCursor)
}

// TestTVOnNowPagesStayWithinTheSizeLimit pins the 2 MiB limit on the on-now
// read: a hundred channels whose two programs each carry text and a summary
// as long as they can be are over it, so pages end early on size and still
// give every channel once.
func TestTVOnNowPagesStayWithinTheSizeLimit(t *testing.T) {
	channels := numberedTVChannels(100)
	long := longTVCells(2)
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
		for i := range 2 {
			id := fmt.Sprintf("movie:%s-%d", channel.ID, i)
			summary := typicalTVSummary(id, true)
			summary.Title, summary.SeriesTitle, summary.Overview = strings.Repeat("\u0001", 600), strings.Repeat("\u0001", 600), strings.Repeat("\u0001", 600)
			viewer.summaries[id] = summary
		}
	}
	h := tvOnNowHandler(t, viewer)
	var seen []string
	pages := 0
	for cursor := ""; ; pages++ {
		rec := do(t, h, http.MethodGet, Prefix+"/tv/on-now?limit=100&cursor="+url.QueryEscape(cursor), "", tvTestViewer)
		if rec.Code != http.StatusOK || rec.Body.Len() > tvGuideMaxBytes {
			t.Fatalf("page %d: status %d, %d bytes", pages+1, rec.Code, rec.Body.Len())
		}
		var page TVOnNow
		decodeBody(t, rec.Body, &page)
		for _, item := range page.Items {
			seen = append(seen, string(item.Channel.ID))
		}
		if !page.Page.HasMore {
			break
		}
		if len(page.Items) == 0 || pages > 100 {
			t.Fatalf("page %d has more to come and no item", pages+1)
		}
		cursor = page.Page.NextCursor
	}
	if pages < 1 || len(seen) != 100 || slices.Compact(slices.Sorted(slices.Values(seen)))[99] != "ch-099" {
		t.Errorf("%d pages gave %d channels; want more than one page and each channel once", pages+1, len(seen))
	}
}

// TestTVOnNowCursorExpires pins the age of an on-now cursor. Every page of
// one read answers for the first page's instant, so a cursor followed long
// after would show programs that have ended and report an old server_time.
// Up to five minutes after the first page it reads on; after that, and for
// an instant ahead of a clock that was set back, it is the invalid-cursor
// problem a client already restarts from the first page on.
func TestTVOnNowCursorExpires(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(30), timezone: "UTC", cells: evenTVCells(3, "Show")}
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV, deps.TVViewer = fakeTV{settings: settings}, viewer
	clock := tvOnNowTime
	deps.Now = func() time.Time { return clock }
	h := newTestHandler(t, deps)
	next := "limit=10&cursor=" + url.QueryEscape(readTVOnNow(t, h, "limit=10").Page.NextCursor)

	clock = tvOnNowTime.Add(tvOnNowCursorMaxAge)
	if page := readTVOnNow(t, h, next); !page.ServerTime.Equal(tvOnNowTime) || len(page.Items) != 10 {
		t.Errorf("a cursor five minutes old: %d items for %s; want the next page, for the first page's instant", len(page.Items), page.ServerTime.Time)
	}
	for name, at := range map[string]time.Time{
		"a second past five minutes":   tvOnNowTime.Add(tvOnNowCursorMaxAge + time.Second),
		"hours later":                  tvOnNowTime.Add(9 * time.Hour),
		"a clock set back ten minutes": tvOnNowTime.Add(-10 * time.Minute),
	} {
		clock = at
		rec := do(t, h, http.MethodGet, Prefix+"/tv/on-now?"+next, "", tvTestViewer)
		if doc := requireProblem(t, rec, TypeInvalidCursor); rec.Code != http.StatusBadRequest || !strings.Contains(doc.Detail, "first page") {
			t.Errorf("%s: status %d, detail %q; want 400 telling the client to start again", name, rec.Code, doc.Detail)
		}
		// A read from the first page works at once, for the clock as it is.
		if page := readTVOnNow(t, h, "limit=10"); !page.ServerTime.Equal(at) {
			t.Errorf("%s: a new first page is for %s, want %s", name, page.ServerTime.Time, at)
		}
	}
}

// TestTVCursorsAreGoodAtAnyLimit pins that limit is not part of the query a
// TV cursor belongs to. A cursor is a position in the channel list, so a
// page asked for at another limit than the page before continues from the
// same channel, on the guide and on on-now alike, and the pages still give
// every channel once.
func TestTVCursorsAreGoodAtAnyLimit(t *testing.T) {
	channels := numberedTVChannels(12)
	h := tvOnNowHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", cells: evenTVCells(2, "Show")})
	read := func(path string) (ids []string, next string) {
		t.Helper()
		rec := do(t, h, http.MethodGet, Prefix+path, "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body.String())
		}
		var page struct {
			Items []struct {
				Channel TVChannel `json:"channel"`
			} `json:"items"`
			Page PageInfo `json:"page"`
		}
		decodeBody(t, rec.Body, &page)
		for _, item := range page.Items {
			ids = append(ids, string(item.Channel.ID))
		}
		return ids, url.QueryEscape(page.Page.NextCursor)
	}
	for _, route := range []string{"/tv/on-now?", "/tv/guide?start=" + tvTestStart + "&end=2026-01-02T20:00:00Z&"} {
		first, cursor := read(route + "limit=5")
		second, cursor := read(route + "limit=3&cursor=" + cursor)
		rest, _ := read(route + "limit=50&cursor=" + cursor)
		got := slices.Concat(first, second, rest)
		want := make([]string, len(channels))
		for i, channel := range channels {
			want[i] = channel.ID
		}
		if len(first) != 5 || len(second) != 3 || len(rest) != 4 || !slices.Equal(got, want) {
			t.Errorf("%s pages of 5, then 3, then the rest: %v; want each of the twelve channels once, in order", route, got)
		}
	}
}
