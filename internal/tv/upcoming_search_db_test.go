package tv

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
)

// TestASearchFindsWhatIsComingUpDB pins the search for programs that start
// within a day: a channel is found once, by its name, else by what is on,
// else by its soonest program that answers and that the profile may see, in
// that order and the last by time; each match names the program; and once
// that program begins, it is what is on.
func TestASearchFindsWhatIsComingUpDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	p := NewProjector(f.repo)
	p.EnableLineupCache()
	clock := time.Now().UTC().Truncate(time.Second)
	p.clock = func() time.Time { return clock }
	adult := f.addProfile(t, "adult", false)
	limited := restricted(f.addProfile(t, "limited", false), "PG-13", false)
	token := strings.ReplaceAll(f.prefix, "-", "")
	title := "The " + token + "ing Tr\u00e4il, or How the Long Way Home Began Again"
	create := func(program Program, in, length time.Duration) string {
		t.Helper()
		program.StartAt, program.EndAt = clock.Add(in), clock.Add(in+length)
		created, err := f.repo.CreateProgram(ctx, program)
		if err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	add := func(channelID, title, rating string, in, length time.Duration) string {
		t.Helper()
		return create(Program{ChannelID: channelID, Title: title, Rating: rating, Origin: ProgramOriginXMLTV}, in, length)
	}
	named, onAir, soon, later := f.addLive(t, token+"ing trail", ""), f.addLive(t, "On air", ""), f.addLive(t, "Soon", "PG"), f.addLive(t, "Later", "")
	far, over := f.addLive(t, "Far", ""), f.addLive(t, "Over", "")
	add(named, title, "", time.Hour, time.Hour)
	onAirID := add(onAir, title, "", -time.Hour, 2*time.Hour)
	add(onAir, title, "", 3*time.Hour, time.Hour)
	mature := add(soon, title, "R", 2*time.Hour, time.Hour)
	gentle := add(soon, title, "PG", 5*time.Hour, time.Hour)
	laterID := add(later, title, "", 4*time.Hour, time.Hour)
	add(far, title, "", 24*time.Hour+time.Minute, time.Hour)
	add(over, title, "", -3*time.Hour, time.Hour)
	file := f.addMovie(t, movie{Name: "coming up", Folder: f.folderID, Age: 18})
	film := create(Program{ChannelID: f.channelID, Title: title, Origin: ProgramOriginScheduled, FileID: &file}, 6*time.Hour, time.Hour)

	type found struct {
		channel, by, program string
	}
	var state SearchState
	search := func(scope access.Scope, query string) []found {
		t.Helper()
		channels, _, total, revision, err := p.VisibleChannelPage(ctx, scope, ChannelQuery{Search: query}, ListPosition{}, 50)
		if err != nil || total != len(channels) {
			t.Fatalf("%q: %d of %d channels, %v", query, len(channels), total, err)
		}
		state = revision.Search
		var out []found
		for _, c := range channels {
			by := "channel"
			switch {
			case c.Match.Program:
				by = "program"
			case c.Match.Upcoming:
				by = "upcoming"
			}
			if by != "channel" && (c.Match.ProgramTitle == "" || !c.Match.StartAt.Before(c.Match.EndAt)) {
				t.Errorf("%s found by %s: %+v", c.Name, by, c.Match)
			}
			out = append(out, found{c.ID, by, c.Match.ProgramID})
		}
		return out
	}
	query := strings.ToLower(token) + "ing trail"
	search(adult, query)
	eventually(t, "the first read of what is coming up", func() bool { search(adult, query); return !state.Partial })

	got := search(adult, query)
	want := []found{{named, "channel", ""}, {onAir, "program", onAirID}, {soon, "upcoming", mature}, {later, "upcoming", laterID}, {f.channelID, "upcoming", film}}
	if !slices.Equal(got, want) {
		t.Errorf("found %+v; want %+v", got, want)
	}
	// The R program and the film for adults are not this profile's, and neither is
	// an unrated channel with only unrated programs, whatever its name.
	if got, want := search(limited, query), []found{{soon, "upcoming", gentle}}; !slices.Equal(got, want) {
		t.Errorf("under a rating limit: %+v; want %+v", got, want)
	}
	// Words after the eighth narrow nothing: a title pasted whole finds it.
	if got := search(adult, title+" and words that no title holds"); !slices.ContainsFunc(got, func(m found) bool { return m.channel == later }) {
		t.Errorf("a long title pasted whole: %+v", got)
	}

	// The page after the program begins says it is on, and is another list.
	search(adult, query)
	before := state
	clock = clock.Add(4*time.Hour + time.Minute)
	eventually(t, "the program on air", func() bool {
		return slices.Contains(search(adult, query), found{later, "program", laterID})
	})
	if state.Revision == before.Revision {
		t.Error("the search kept its revision though a program began")
	}
	guide, err := p.GuidePage(ctx, adult, GuideQuery{ChannelQuery: ChannelQuery{Search: query}, Limit: 50, From: clock, To: clock.Add(time.Hour)})
	if err != nil || !slices.ContainsFunc(guide.Rows, func(r GuideRow) bool { return r.Channel.ID == soon && r.Channel.Match.Upcoming }) {
		t.Errorf("the guide by what is coming up: %d rows, %v", len(guide.Rows), err)
	}
}

// TestADroppedLineupTakesItsIndexesDB: the titles of what is coming up are
// read once for every profile, one with a lineup of its own included, and a
// lineup the cache drops is let go whole.
func TestADroppedLineupTakesItsIndexesDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := t.Context()
	p := NewProjector(f.repo)
	p.EnableLineupCache()
	granted, other := f.addLive(t, "Granted", "PG"), f.addLive(t, "Other", "PG")
	title := "Ztrail " + strings.ReplaceAll(f.prefix, "-", "")
	now := time.Now().UTC().Truncate(time.Second)
	for _, id := range []string{granted, other} {
		if _, err := f.repo.CreateProgram(ctx, Program{ChannelID: id, Title: title, Rating: "PG", Origin: ProgramOriginXMLTV,
			StartAt: now.Add(time.Hour), EndAt: now.Add(2 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	child := f.addProfile(t, "child", true)
	f.exec(t, `INSERT INTO tv_profile_collection_grants (user_id, profile_id, collection_id) VALUES ($1, $2, $3)`,
		child.UserID, child.ProfileID, f.addCollection(t, "kids", granted))
	search := func(scope access.Scope) (n int, partial bool) {
		t.Helper()
		_, _, n, result, err := p.VisibleChannelPage(ctx, scope, ChannelQuery{Search: title}, ListPosition{}, 50)
		if err != nil {
			t.Fatal(err)
		}
		return n, result.Search.Partial
	}
	read := false
	for _, who := range []struct {
		name  string
		scope access.Scope
		want  int
	}{
		{"an adult", f.addProfile(t, "adult", false), 2},
		{"a rating-limited profile", restricted(f.addProfile(t, "limited", false), "PG", false), 2},
		{"a child", child, 1},
		{"a child once more", child, 1},
	} {
		if n, partial := search(who.scope); read && (n != who.want || partial) {
			t.Errorf("%s: %d found, partial %v, with the titles read before; want %d at once", who.name, n, partial, who.want)
		}
		eventually(t, "the titles", func() bool {
			n, partial := search(who.scope)
			return n == who.want && !partial
		})
		read = true
		base := weakBase(t, p, who.scope)
		p.InvalidateLineups()
		eventually(t, who.name+"'s dropped lineup to be let go", func() bool {
			runtime.GC()
			return base.Value() == nil
		})
	}
}

// weakBase points at the base of a profile's cached lineup without keeping
// it.
func weakBase(t *testing.T, p *Projector, scope access.Scope) weak.Pointer[lineupBase] {
	t.Helper()
	l, err := p.cachedLineup(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	return weak.Make(l.base)
}

// TestUpcomingTitlesAreKeptOnce pins what the snapshot of a large guide
// holds: a program costs its few numbers, whatever its title's length, and
// is let go when no search asks for it.
func TestUpcomingTitlesAreKeptOnce(t *testing.T) {
	at := time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC)
	const channels, programs = 1000, 48
	ids := make([]string, channels)
	b := newUpcomingBuilder(ids, at)
	for c := range ids {
		ids[c] = strconv.Itoa(c)
		for n := range programs {
			start := at.Add(time.Duration(n) * 30 * time.Minute)
			b.add(int32(c), newProgramID(), fmt.Sprintf("A Title Of Some Length Number %d", (c+n)%500), "", ProgramOriginXMLTV, 0, start, start.Add(30*time.Minute))
		}
	}
	s := b.snapshot()
	if each := float64(s.bytes) / (channels * programs); each > 48 || len(s.titles) != 500 {
		t.Errorf("%.0f bytes a program, %d titles; want about 40 and 500", each, len(s.titles))
	}
	for _, entry := range []int32{0, 47, 48, 12345, channels*programs - 1} {
		first, end := s.of(int32(slices.Index(s.titles, s.titleOf(entry))))
		if entry < first || entry >= end {
			t.Errorf("entry %d reads the title of %d to %d", entry, first, end)
		}
	}
	h := &upcomingHolder{used: at}
	h.held.Store(s)
	h.sleep(at.Add(-time.Minute))
	if h.cost() == 0 {
		t.Error("let go though a search had come since")
	}
	h.idle.Stop()
	h.sleep(at)
	if h.cost() != 0 {
		t.Error("kept with no search")
	}
}

// TestProgramsComingUpKeepToTheirRoomDB pins the budget against a guide
// larger than it: the snapshot search reads keeps the programs of the hours
// before, within the room the lineup leaves, so the profiles' lineups stay
// cached; what it holds is found, and the answer is whole. A lineup that
// grows until nothing fits beside it lets the snapshot go.
func TestProgramsComingUpKeepToTheirRoomDB(t *testing.T) {
	// No other package's writes: any change of a channel is one of the lineup.
	t.Setenv("SILO_TEST_DATABASE_URL", dbtest.Own(t))
	f := newLiveFixture(t, true)
	ctx := t.Context()
	p := NewProjector(f.repo)
	p.EnableLineupCache()
	adult := f.addProfile(t, "adult", false)
	now := time.Now().UTC().Truncate(time.Second)
	token := "ztoken" + strings.ReplaceAll(f.prefix, "-", "")
	first, last := f.addLive(t, "First", ""), f.addLive(t, "Last", "")
	filler := f.addLive(t, "Filler", "")
	for id, in := range map[string]time.Duration{first: time.Hour, last: 23 * time.Hour} {
		if _, err := f.repo.CreateProgram(ctx, Program{ChannelID: id, Title: token, Origin: ProgramOriginXMLTV, StartAt: now.Add(in), EndAt: now.Add(in + time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	// A program a minute, each with a title of its own.
	f.exec(t, `INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin)
		SELECT gen_random_uuid()::text, $1, $2::timestamptz + n * interval '1 minute', $2::timestamptz + (n + 1) * interval '1 minute', repeat('filler ', 20) || n, 'xmltv'
		FROM generate_series(1, 1430) n`, filler, now)

	search := func() (found []string, partial bool) {
		t.Helper()
		channels, _, _, revision, err := p.VisibleChannelPage(ctx, adult, ChannelQuery{Search: token}, ListPosition{}, 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range channels {
			found = append(found, c.ID)
		}
		return found, revision.Search.Partial
	}
	eventually(t, "the programs of a whole day", func() bool { found, _ := search(); return slices.Equal(found, []string{first, last}) })
	whole := int(p.upcoming.cost())

	base, err := p.sharedBase(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	budget := base.cost() + whole
	p.SetLineupCacheBudget(func() int { return budget })
	p.upcoming.held.Store(nil)
	eventually(t, "the programs that fit", func() bool { found, partial := search(); return !partial && slices.Equal(found, []string{first}) })
	builds := 0
	key := lineupKey(adult, true)
	if _, err := p.cache.get(ctx, key, func() (lineup, error) { builds++; return p.viewLineup(ctx, adult, true) }); err != nil || builds != 0 {
		t.Errorf("the profile's lineup was not kept beside the programs: %v", err)
	}
	held := func() (all, upcoming int) {
		p.cache.mu.Lock()
		defer p.cache.mu.Unlock()
		p.cache.recountLocked()
		return p.cache.bytes + p.cache.baseBytes, int(p.upcoming.cost())
	}
	if all, upcoming := held(); all > budget || upcoming == 0 {
		t.Errorf("%d bytes held of %d, %d of them programs coming up", all, budget, upcoming)
	}

	budget = base.cost()
	p.TrimLineupCache()
	if _, upcoming := held(); upcoming != 0 {
		t.Errorf("%d bytes of programs coming up held with no room beside the lineup", upcoming)
	}
	// With no room at all, search finds nothing coming up and says so once:
	// it neither reads the guide again for every search nor stays partial.
	budget = base.cost() - 1
	p.TrimLineupCache()
	eventually(t, "a whole answer with no room for programs", func() bool { found, partial := search(); return !partial && len(found) == 0 })
	kept := p.upcoming.held.Load()
	p.TrimLineupCache()
	if _, partial := search(); partial || kept == nil || p.upcoming.held.Load() != kept {
		t.Errorf("with no room the programs are read again for each search, partial %t", partial)
	}
}
