package tv

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// TestASearchFindsWhatIsOnAirDB pins the search by program through the
// stored rows and the lineup cache: the channel list, the guide and On Now
// find a live channel by the title of the guide's program on air and a
// scheduled channel by its slot's, each saying the title it was found by;
// and a program that has ended is not found once the snapshot it was in has
// had its time.
func TestASearchFindsWhatIsOnAirDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	p := NewProjector(f.repo)
	p.EnableLineupCache()
	clock := time.Now().UTC()
	p.clock = func() time.Time { return clock }
	adult := f.addProfile(t, "searcher", false)
	token := strings.ReplaceAll(f.prefix, "-", "")
	live := f.addLive(t, "Riverside", "")
	title := fmt.Sprintf("Caf\u00e9 de %sFlore", token)
	if _, err := f.repo.CreateProgram(ctx, Program{ChannelID: live, StartAt: clock.Add(-10 * time.Minute), EndAt: clock.Add(5 * time.Minute),
		Title: title, Origin: ProgramOriginXMLTV}); err != nil {
		t.Fatal(err)
	}
	file := f.addMovie(t, movie{Name: "searched", Folder: f.folderID})
	slots := f.addSlots(t, f.channelID, file)

	type found struct{ id, title string }
	list := func(query string) []found {
		t.Helper()
		channels, _, _, _, err := p.VisibleChannelPage(ctx, adult, ChannelQuery{Search: query}, ListPosition{}, 50)
		if err != nil {
			t.Fatal(err)
		}
		var out []found
		for _, c := range channels {
			if c.Match != nil && c.Match.Program {
				out = append(out, found{c.ID, c.Match.ProgramTitle})
			}
		}
		return out
	}
	byTitle := "cafe " + strings.ToLower(token) + "flore"
	if got, want := list(byTitle), []found{{live, title}}; !slices.Equal(got, want) {
		t.Fatalf("the live channel by its program: %v, want %v", got, want)
	}
	if got, want := list(slots[0].Title), []found{{f.channelID, slots[0].Title}}; !slices.Equal(got, want) {
		t.Errorf("the scheduled channel by its slot: %v, want %v", got, want)
	}
	guide, err := p.GuidePage(ctx, adult, GuideQuery{ChannelQuery: ChannelQuery{Search: byTitle}, Limit: 10, From: clock, To: clock.Add(time.Hour)})
	if err != nil || len(guide.Rows) != 1 || guide.Rows[0].Channel.ID != live || guide.Rows[0].Channel.Match == nil || !guide.Rows[0].Channel.Match.Program {
		t.Errorf("the guide by program: %+v, %v", guide.Rows, err)
	}
	onNow, err := p.OnNow(ctx, adult, OnNowQuery{ChannelQuery: ChannelQuery{Search: byTitle}, Limit: 10, At: clock})
	if err != nil || len(onNow.Rows) != 1 || onNow.Rows[0].Now.Channel.ID != live {
		t.Errorf("On Now by program: %d rows, %v", len(onNow.Rows), err)
	}
	// A one-channel read applies no search: one longer than a search may be
	// still reads the channel's row.
	long := strings.TrimSpace(strings.Repeat("word ", MaxSearchWords+1))
	if _, err := p.GuidePage(ctx, adult, GuideQuery{ChannelID: live, ChannelQuery: ChannelQuery{Search: long}, Limit: 10, From: clock, To: clock.Add(time.Hour)}); err != nil {
		t.Errorf("one channel's guide row with a search: %v", err)
	}
	if _, err := p.OnNow(ctx, adult, OnNowQuery{ChannelID: live, ChannelQuery: ChannelQuery{Search: long}, Limit: 10, At: clock}); err != nil {
		t.Errorf("one channel's On Now row with a search: %v", err)
	}

	// The program ends and the next begins: the old title is not found once
	// it has ended, and the new one is once the snapshot has read it.
	next := fmt.Sprintf("Harbor %sLights", token)
	if _, err := f.repo.CreateProgram(ctx, Program{ChannelID: live, StartAt: clock.Add(5 * time.Minute), EndAt: clock.Add(time.Hour),
		Title: next, Origin: ProgramOriginXMLTV}); err != nil {
		t.Fatal(err)
	}
	firstInstant := clock
	clock = clock.Add(10 * time.Minute)
	// On Now pins the program instant to the cursor's first page.
	continued, err := p.OnNow(ctx, adult, OnNowQuery{ChannelQuery: ChannelQuery{Search: byTitle}, Limit: 1, At: firstInstant})
	if err != nil || continued.Channels != 1 || len(continued.Rows) != 1 || continued.Rows[0].Now.Channel.ID != live {
		t.Errorf("continuing after the program ended: %d matches, %d rows, %v", continued.Channels, len(continued.Rows), err)
	}
	if got := list(byTitle); len(got) != 0 {
		t.Errorf("a program that has ended: %v", got)
	}
	byNext := "harbor " + strings.ToLower(token) + "lights"
	eventually(t, "the next program", func() bool { return slices.Equal(list(byNext), []found{{live, next}}) })

	earlier, err := p.OnNow(ctx, adult, OnNowQuery{ChannelQuery: ChannelQuery{Search: byNext}, Limit: 1, At: firstInstant})
	if err != nil || len(earlier.Rows) > 0 && !earlier.Rows[0].Now.Channel.Match.Upcoming {
		t.Errorf("search at the earlier cursor instant found a later program as on air: %d matches, %v", earlier.Channels, err)
	}

	// A guide refresh renames the program on air in place: it is found by
	// its new name once a TV cue has come and the snapshot is read whole.
	renamed := fmt.Sprintf("Harbor %sNights", token)
	f.exec(t, `UPDATE tv_epg_programs SET title = $2 WHERE channel_id = $1 AND title = $3`, live, renamed, next)
	clock = clock.Add(time.Minute)
	if got := list(byNext); !slices.Equal(got, []found{{live, next}}) {
		t.Errorf("before any cue the snapshot holds what it read: %v", got)
	}
	p.Drop(DropAnswers)
	clock = clock.Add(nowFullAfterCue)
	byRenamed := "harbor " + strings.ToLower(token) + "nights"
	eventually(t, "the renamed program", func() bool { return slices.Equal(list(byRenamed), []found{{live, renamed}}) })
}

// TestAListKeepsToAKindOfProgramDB pins ChannelQuery.Kind through the stored
// rows: the channel list, the guide and On Now keep the channels whose program
// on air is of the kind, live by what its guide says and scheduled by the file
// it plays, alone and with a search; a scheduled program that cannot be
// played is of none; and a channel leaves when its program ends, which
// the list's revision says.
func TestAListKeepsToAKindOfProgramDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	p := NewProjector(f.repo)
	p.EnableLineupCache()
	clock := time.Now().UTC()
	p.clock = func() time.Time { return clock }
	adult := f.addProfile(t, "kinds", false)
	film, game := f.addLive(t, "Riverside", ""), f.addLive(t, "Harbor", "")
	program := func(channel, category string, from, to time.Duration) {
		t.Helper()
		if _, err := f.repo.CreateProgram(ctx, Program{ChannelID: channel, StartAt: clock.Add(from), EndAt: clock.Add(to),
			Title: "Untold", Origin: ProgramOriginXMLTV, Categories: []string{category}}); err != nil {
			t.Fatal(err)
		}
	}
	program(film, "Movie", -10*time.Minute, 5*time.Minute)
	program(film, "Sports", 5*time.Minute, 3*time.Hour)
	program(game, "Sports", -10*time.Minute, 3*time.Hour)
	file := f.addMovie(t, movie{Name: "kinds", Folder: f.folderID})
	f.addSlots(t, f.channelID, file)

	// Other tests' channels may be in the lineup: only this one's count.
	mine := map[string]string{film: "film", game: "game", f.channelID: "scheduled"}
	list := func(query ChannelQuery) (string, SearchState) {
		t.Helper()
		channels, _, _, revision, err := p.VisibleChannelPage(ctx, adult, query, ListPosition{}, 500)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range channels {
			if name := mine[c.ID]; name != "" {
				out = append(out, name)
			}
		}
		slices.Sort(out)
		return strings.Join(out, " "), revision.Search
	}
	movies, before := list(ChannelQuery{Kind: programkind.Movie})
	if movies != "film" || before.Revision == "" || before.Partial {
		t.Errorf("movies on now: %q, %+v", movies, before)
	}
	if got, _ := list(ChannelQuery{Kind: programkind.Sports}); got != "game" {
		t.Errorf("sports on now: %q", got)
	}
	// The fixture's slots are episodes.
	if got, _ := list(ChannelQuery{Kind: programkind.Series}); got != "scheduled" {
		t.Errorf("series on now: %q", got)
	}
	if got, _ := list(ChannelQuery{Kind: programkind.News}); got != "" {
		t.Errorf("news on now: %q", got)
	}
	if got, _ := list(ChannelQuery{Kind: programkind.Movie, Search: "Riverside"}); got != "film" {
		t.Errorf("movies on now in a search: %q", got)
	}
	guide, err := p.GuidePage(ctx, adult, GuideQuery{ChannelQuery: ChannelQuery{Kind: programkind.Movie}, Limit: 50, From: clock.Add(time.Hour), To: clock.Add(2 * time.Hour)})
	if err != nil || !slices.ContainsFunc(guide.Rows, func(r GuideRow) bool { return r.Channel.ID == film }) ||
		slices.ContainsFunc(guide.Rows, func(r GuideRow) bool { return r.Channel.ID == game }) {
		t.Errorf("the guide, an hour ahead, by what is on now: %d rows, %v", len(guide.Rows), err)
	}
	onNow, err := p.OnNow(ctx, adult, OnNowQuery{ChannelQuery: ChannelQuery{Kind: programkind.Sports}, Limit: 50, At: clock})
	if err != nil || !slices.ContainsFunc(onNow.Rows, func(r OnNowRow) bool { return r.Now.Channel.ID == game }) ||
		slices.ContainsFunc(onNow.Rows, func(r OnNowRow) bool { return r.Now.Channel.ID == film }) {
		t.Errorf("On Now, sports: %d rows, %v", len(onNow.Rows), err)
	}

	// What an administrator sets on the channel counts at once, over a snapshot
	// read before it.
	f.exec(t, `UPDATE tv_channels SET program_kind = 'news' WHERE id = $1`, game)
	p.Drop(DropAll)
	if got, _ := list(ChannelQuery{Kind: programkind.News}); got != "game" {
		t.Errorf("news on now, with a kind set on a channel: %q", got)
	}
	f.exec(t, `UPDATE tv_channels SET program_kind = '' WHERE id = $1`, game)
	p.Drop(DropAll)

	// The scheduled program's file goes missing: nobody can play it, so it is
	// of no kind to anybody, though the snapshot still holds it.
	f.exec(t, `UPDATE media_files SET missing_since = now() WHERE id = $1`, file)
	if got, _ := list(ChannelQuery{Kind: programkind.Series}); got != "" {
		t.Errorf("series on now, with the file missing: %q", got)
	}

	clock = clock.Add(10 * time.Minute)
	if got, after := list(ChannelQuery{Kind: programkind.Movie}); strings.Contains(got, "film") || after.Revision == before.Revision {
		t.Errorf("movies after the film ended: %q, revision moved %v", got, after.Revision != before.Revision)
	}
	eventually(t, "the game that follows the film", func() bool {
		got, _ := list(ChannelQuery{Kind: programkind.Sports})
		return got == "film game"
	})
}

// eventually polls cond, which reads observable state, until it holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) { //nolint:forbidigo // a wait on observable state, with a deadline: the snapshot is read in the background
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 10 s", what)
		}
	}
}
