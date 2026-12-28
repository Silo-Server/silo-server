package tv

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// adminListFixture is a small lineup of two sources that the admin list's
// tests read through the real index and the real database. Every name
// starts with the prefix, so a search for the prefix keeps other tests'
// rows out.
type adminListFixture struct {
	t                                  *testing.T
	pool                               *pgxpool.Pool
	repo                               *Repository
	prefix, source, collection, linked string
	stamp                              time.Time
	rows                               int
}

func newAdminListFixture(t *testing.T) *adminListFixture {
	t.Helper()
	pool := testPool(t)
	f := &adminListFixture{t: t, pool: pool, repo: NewRepository(pool), prefix: fmt.Sprintf("tvlist%d-", time.Now().UnixNano()),
		stamp: time.Now().UTC().Truncate(time.Second).Add(-time.Hour)}
	f.source, f.collection, f.linked = f.prefix+"src", f.prefix+"col", f.prefix+"linked"
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM tv_channels WHERE starts_with(id, $1)`, f.prefix)
		_, _ = pool.Exec(bg, `DELETE FROM tv_collections WHERE starts_with(id, $1)`, f.prefix)
		_, _ = pool.Exec(bg, `DELETE FROM tv_sources WHERE id = $1`, f.source)
	})
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, f.source)
	return f
}

func (f *adminListFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// channel stores a channel created after every one before it. A live one
// (source "live") is in group; a scheduled one has none.
func (f *adminListFixture) channel(key, source, number, name string, enabled bool, group string) {
	f.t.Helper()
	if source == "live" {
		source = f.source
	}
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, number, name, callsign, enabled, created_at, source_group)
		VALUES ($1, $2, $1, $3, $4, $5, $6, $7, $8)`,
		f.prefix+key, source, number, f.prefix+name, strings.ToUpper(key)+"CALL", enabled, f.stamp.Add(time.Duration(f.rows)*time.Second), group)
	f.rows++
}

// seed stores, in creation order:
//
//	s1  scheduled  "5"    on   rule     in the collection
//	s2  scheduled  "12"   off  no rule
//	s3  scheduled  ""     on   no rule
//	l1  live       "5.1"  on            in the collection, group Sport
//	l2  live       "5-2"  off           group Sport
//	l3  live       "A7"   on            group Sport
//	l4  live       "100"  on            group News
//
// with an ordinary collection of s1 and l1, and a collection that follows
// the source's group Sport, which holds its channels that are on: l1, l3.
func (f *adminListFixture) seed() *AdminChannels {
	f.channel("s1", ScheduledSourceID, "5", "Delta", true, "")
	f.channel("s2", ScheduledSourceID, "12", "alpha", false, "")
	f.channel("s3", ScheduledSourceID, "", "Charlie", true, "")
	f.channel("l1", "live", "5.1", "bravo", true, "Sport")
	f.channel("l2", "live", "5-2", "Echo", false, "Sport")
	f.channel("l3", "live", "A7", "Foxtrot", true, "Sport")
	f.channel("l4", "live", "100", "golf", true, "News")
	f.exec(`INSERT INTO tv_virtual_rules (channel_id, selector, ordering, seed, anchor_at) VALUES ($1, '{}', 'shuffle', 1, now())`, f.prefix+"s1")
	f.exec(`INSERT INTO tv_collections (id, name, sort_order) VALUES ($1, $1, 3000000)`, f.collection)
	f.exec(`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ($1, $2, 0), ($1, $3, 1)`,
		f.collection, f.prefix+"s1", f.prefix+"l1")
	f.exec(`INSERT INTO tv_collections (id, name, sort_order, channel_order) VALUES ($1, $1, 3000001, 'number')`, f.linked)
	f.exec(`INSERT INTO tv_collection_groups (collection_id, source_id, source_group, position) VALUES ($1, $2, 'Sport', 0)`, f.linked, f.source)
	return NewAdminChannels(f.repo)
}

// read reads every page of the query, two channels at a time, and returns
// the channels' keys in the order they came and the count the pages gave.
// It fails when the pages' counts disagree, or a page is short before the
// list's end.
func (f *adminListFixture) read(list *AdminChannels, query AdminChannelQuery) ([]string, int) {
	f.t.Helper()
	if query.Search == "" {
		query.Search = f.prefix
	}
	query.Limit = 2
	var out []string
	matching := -1
	for range 50 {
		page, err := list.List(context.Background(), query)
		if err != nil {
			f.t.Fatal(err)
		}
		if matching >= 0 && page.Counts.Matching != matching {
			f.t.Fatalf("a later page counted %d channels, the first %d", page.Counts.Matching, matching)
		}
		matching = page.Counts.Matching
		if page.More && len(page.Channels) != query.Limit {
			f.t.Fatalf("a page of %d with more to come; want %d", len(page.Channels), query.Limit)
		}
		for _, channel := range page.Channels {
			out = append(out, strings.TrimPrefix(channel.ID, f.prefix))
		}
		if !page.More {
			return out, matching
		}
		if page.Next == nil {
			f.t.Fatal("a page with more to come and nowhere to continue from")
		}
		query.After = page.Next
	}
	f.t.Fatal("the list never ended")
	return nil, 0
}

// TestAdminChannelListOrdersDB pins the four orders of the admin channel
// list, each read page after page with no channel twice and none missed.
func TestAdminChannelListOrdersDB(t *testing.T) {
	f := newAdminListFixture(t)
	list := f.seed()
	for _, tc := range []struct {
		sort AdminChannelSort
		want string
	}{
		{AdminChannelsOldest, "s1 s2 s3 l1 l2 l3 l4"},
		{"", "s1 s2 s3 l1 l2 l3 l4"},
		{AdminChannelsNewest, "l4 l3 l2 l1 s3 s2 s1"},
		// Numbers by value, 5-2 beside 5.1, then what is no number as text.
		{AdminChannelsByNumber, "s1 l1 l2 s2 l4 s3 l3"},
		// Without case: alpha, bravo, Charlie, Delta, Echo, Foxtrot, golf.
		{AdminChannelsByName, "s2 l1 s3 s1 l2 l3 l4"},
	} {
		got, matching := f.read(list, AdminChannelQuery{Sort: tc.sort})
		if strings.Join(got, " ") != tc.want {
			t.Errorf("sort %q listed %v, want %s", tc.sort, got, tc.want)
		}
		if matching != 7 {
			t.Errorf("sort %q counted %d channels, want 7", tc.sort, matching)
		}
	}
	if _, err := list.List(context.Background(), AdminChannelQuery{Sort: "rating", Limit: 5}); err == nil {
		t.Error("an order the list does not have was not refused")
	}
}

// TestAdminChannelListIsInLineupOrderDB pins that the list's number order
// and name order are the viewers' own, on the numbers and names where a
// second copy of the rule would differ: channels with no number or the
// same number, ordered by name; a ten-digit number and a signed one, which
// read as numbers; and names that differ only in case.
func TestAdminChannelListIsInLineupOrderDB(t *testing.T) {
	f := newAdminListFixture(t)
	seeded := []Channel{}
	add := func(key, number, name string) {
		f.channel(key, "live", number, name, true, "")
		seeded = append(seeded, Channel{ID: f.prefix + key, Number: number, Name: f.prefix + name})
	}
	add("a", "", "Zulu")
	add("b", "", "alpha")
	add("c", "", "Mike")
	add("d", "7", "second")
	add("e", "7", "First")
	add("f", "1000000000", "ten digits")
	add("g", "+5", "signed")
	add("h", "9", "nine")
	add("i", "5.-1", "odd minor")
	add("j", "x1", "echo")
	add("k", "x1", "Echo")
	add("m", " 8 ", "spaced")
	list := NewAdminChannels(f.repo)

	keys := func(channels []Channel) string {
		out := make([]string, len(channels))
		for i, c := range channels {
			out[i] = strings.TrimPrefix(c.ID, f.prefix)
		}
		return strings.Join(out, " ")
	}
	// What the viewers' lineup makes of the same channels.
	byNumber := slices.Clone(seeded)
	slices.SortFunc(byNumber, func(a, b Channel) int { return compareKeys(keyOf(a, 0), keyOf(b, 0)) })
	byName := slices.Clone(seeded)
	slices.SortFunc(byName, func(a, b Channel) int { return cmp.Or(compareNames(a, b), cmp.Compare(a.ID, b.ID)) })

	got, _ := f.read(list, AdminChannelQuery{Sort: AdminChannelsByNumber})
	if strings.Join(got, " ") != keys(byNumber) {
		t.Errorf("by number: %v\nthe lineup: %s", got, keys(byNumber))
	}
	// And said outright, so the lineup's rule cannot move without this failing:
	// +5, 5.-1 (5 and -1), 7 by name, 8, 9, the ten digits; then no number
	// by name; then x1 by name, capital first where only case differs.
	if want := "i g e d m h f b c a k j"; strings.Join(got, " ") != want {
		t.Errorf("by number: %v, want %s", got, want)
	}
	got, _ = f.read(list, AdminChannelQuery{Sort: AdminChannelsByName})
	if strings.Join(got, " ") != keys(byName) {
		t.Errorf("by name: %v\nthe lineup: %s", got, keys(byName))
	}
}

// TestAdminChannelListSharedNumbersDB: a channel shares its number only with
// one viewers can be shown too, and each row says so in any list.
func TestAdminChannelListSharedNumbersDB(t *testing.T) {
	f := newAdminListFixture(t)
	f.seed()
	f.exec(`UPDATE tv_channels SET number = '1700000001' WHERE id = ANY($1)`, []string{f.prefix + "s1", f.prefix + "l2", f.prefix + "l4"})
	sharing := func() (listed []string, said []string) {
		t.Helper()
		// l2 is off and has the number too: it is not among them.
		list := NewAdminChannels(f.repo)
		listed, _ = f.read(list, AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{SharesNumber: true}})
		page, err := list.List(context.Background(), AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{Search: f.prefix}, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, channel := range page.Channels {
			if channel.SharesNumber {
				said = append(said, strings.TrimPrefix(channel.ID, f.prefix))
			}
		}
		return listed, said
	}
	if listed, said := sharing(); strings.Join(listed, " ") != "s1 l4" || !slices.Equal(listed, said) {
		t.Errorf("sharing a number: listed %v, said %v; want s1 l4", listed, said)
	}
	f.exec(`UPDATE tv_sources SET enabled = false WHERE id = $1`, f.source)
	if listed, said := sharing(); len(listed)+len(said) != 0 {
		t.Errorf("with the other's source off: listed %v, said %v; want none", listed, said)
	}
}

// TestAdminChannelListFiltersDB pins what each filter keeps, alone and
// together, with the count the list gives beside the rows.
func TestAdminChannelListFiltersDB(t *testing.T) {
	f := newAdminListFixture(t)
	list := f.seed()
	yes, no := true, false
	for _, tc := range []struct {
		name   string
		filter AdminChannelFilter
		want   string
	}{
		{"on", AdminChannelFilter{Enabled: &yes}, "s1 s3 l1 l3 l4"},
		{"off", AdminChannelFilter{Enabled: &no}, "s2 l2"},
		{"scheduled", AdminChannelFilter{Kind: AdminChannelsScheduled}, "s1 s2 s3"},
		{"live", AdminChannelFilter{Kind: AdminChannelsLive}, "l1 l2 l3 l4"},
		{"one source", AdminChannelFilter{SourceID: f.source}, "l1 l2 l3 l4"},
		{"the scheduled source", AdminChannelFilter{SourceID: ScheduledSourceID}, "s1 s2 s3"},
		{"a source's group", AdminChannelFilter{SourceID: f.source, SourceGroup: "Sport"}, "l1 l2 l3"},
		{"a group of any source", AdminChannelFilter{SourceGroup: "Sport"}, "l1 l2 l3"},
		{"a group in another case, which is another group", AdminChannelFilter{SourceID: f.source, SourceGroup: "sport"}, ""},
		{"a source's group, off", AdminChannelFilter{SourceID: f.source, SourceGroup: "Sport", Enabled: &no}, "l2"},
		{"a collection", AdminChannelFilter{CollectionID: f.collection}, "s1 l1"},
		// A collection that follows a group holds the group's channels that
		// are on, though it stores none of them.
		{"a collection that follows a group", AdminChannelFilter{CollectionID: f.linked}, "l1 l3"},
		{"a collection that does not exist", AdminChannelFilter{CollectionID: f.prefix + "nope"}, ""},
		// In no collection: not the ordinary one's, and not the followed group's.
		{"no collection", AdminChannelFilter{Uncollected: true}, "s2 s3 l2 l4"},
		// A live channel plays its source: it never lacks something to play.
		{"nothing to play", AdminChannelFilter{HasRule: &no}, "s2 s3"},
		{"something to play", AdminChannelFilter{HasRule: &yes}, "s1"},
		{"their source on", AdminChannelFilter{SourceEnabled: &yes}, "l1 l2 l3 l4"},
		{"their source off", AdminChannelFilter{SourceEnabled: &no}, ""},
		{"available", AdminChannelFilter{Available: true}, "s1 s3 l1 l3 l4"},
		{"sharing a number, of which there are none", AdminChannelFilter{SharesNumber: true}, ""},
		{"listed by their source", AdminChannelFilter{Listed: true, Kind: AdminChannelsLive}, "l1 l2 l3 l4"},
		{"live and off", AdminChannelFilter{Kind: AdminChannelsLive, Enabled: &no}, "l2"},
		{"on, in no collection, live", AdminChannelFilter{Kind: AdminChannelsLive, Enabled: &yes, Uncollected: true}, "l4"},
	} {
		got, matching := f.read(list, AdminChannelQuery{AdminChannelFilter: tc.filter})
		if strings.Join(got, " ") != tc.want {
			t.Errorf("%s: listed %v, want %s", tc.name, got, tc.want)
		}
		if matching != len(strings.Fields(tc.want)) {
			t.Errorf("%s: counted %d, want %d", tc.name, matching, len(strings.Fields(tc.want)))
		}
	}
	f.exec(`UPDATE tv_channels SET present = false WHERE id = $1`, f.prefix+"l4")
	list = NewAdminChannels(f.repo)
	if got, _ := f.read(list, AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{Listed: true}}); strings.Join(got, " ") != "s1 s2 s3 l1 l2 l3" {
		t.Errorf("without what the source no longer lists: %v", got)
	}
	// A switch of a group must never pass for one of the whole source.
	if (AdminChannelFilter{SourceID: f.source, SourceGroup: "Sport"}).Whole() {
		t.Error("a source's group is read as the whole source")
	}
	page, err := list.List(context.Background(), AdminChannelQuery{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if c := page.Counts; c.Total < 7 || c.Enabled < 5 || c.Enabled > c.Total || c.Matching != c.Total {
		t.Errorf("the whole lineup counted as %+v", c)
	}
	for name, filter := range map[string]AdminChannelFilter{
		"kind":          {Kind: "tuner"},
		"uncollected":   {CollectionID: f.collection, Uncollected: true},
		"collection_id": {CollectionID: strings.Repeat("x", 65)},
		"source_id":     {SourceID: strings.Repeat("x", 65)},
		"mostly":        {Mostly: programkind.None},
		"q":             {Search: strings.Repeat("w", MaxSearchRunes+1)},
	} {
		_, err := list.List(context.Background(), AdminChannelQuery{AdminChannelFilter: filter, Limit: 5})
		var field *FieldError
		if !asFieldError(err, &field) || field.Field != name {
			t.Errorf("a refused %s answered %v; want it named", name, err)
		}
	}
}

// TestAdminChannelListMostlyDB pins what a channel mostly shows: the kind an
// administrator set, or else the one with more than half of what its guide
// fills over the next day, a program under way counted for what is left of it.
func TestAdminChannelListMostlyDB(t *testing.T) {
	f := newAdminListFixture(t)
	list := f.seed()
	now := time.Now().UTC().Truncate(time.Hour)
	list.now = func() time.Time { return now }
	air := func(key string, from, to int, category string) {
		f.exec(`INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, categories, origin) VALUES ($1, $2, $3, $4, 'Program', $5, 'xmltv')`,
			fmt.Sprintf("%s%s-%d", f.prefix, key, from), f.prefix+key, now.Add(time.Duration(from)*time.Hour), now.Add(time.Duration(to)*time.Hour), []string{category})
	}
	// Three hours of sports to two of news.
	air("l1", 0, 3, "Sports")
	air("l1", 3, 5, "News")
	// Half and half is not mostly either.
	air("l2", 0, 2, "Sports")
	air("l2", 2, 4, "News")
	// Sports has the longer program, most of it over; then more news than is left of it.
	air("l3", -6, 1, "Sports")
	air("l3", 1, 4, "News")
	// Sports in the guide, news by the administrator.
	air("l4", 0, 5, "Sports")
	f.exec(`UPDATE tv_channels SET program_kind = 'news' WHERE id = $1`, f.prefix+"l4")
	for kind, want := range map[programkind.Kind]string{programkind.Sports: "l1", programkind.News: "l3 l4", programkind.Movie: ""} {
		got, matching := f.read(list, AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{Mostly: kind}})
		if strings.Join(got, " ") != want || matching != len(strings.Fields(want)) {
			t.Errorf("mostly %s: listed %v and counted %d, want %s", kind, got, matching, want)
		}
		ids, _, err := list.ListIDs(context.Background(), AdminChannelFilter{Search: f.prefix, Mostly: kind}, 10)
		if err != nil || len(ids) != len(strings.Fields(want)) {
			t.Errorf("mostly %s: ids %v, %v; want %s", kind, ids, err, want)
		}
	}
}

func asFieldError(err error, target **FieldError) bool {
	field, ok := err.(*FieldError) //nolint:errorlint // the store returns it unwrapped
	*target = field
	return ok
}

// TestAdminChannelListSearchIsTheViewersDB pins the list's search as the
// viewers' search: every word, in any order, in the name or the call sign,
// case and accents aside, or at the start of the number; and a search of
// one or two characters, which reads nothing more than any other.
func TestAdminChannelListSearchIsTheViewersDB(t *testing.T) {
	f := newAdminListFixture(t)
	// Names without the fixture's prefix, whose digits a search would find.
	seeded := []Channel{
		{ID: "a", Number: "501", Name: "ESPN 2 HD", Callsign: "ACALL"}, {ID: "b", Number: "502", Name: "Café Tunes", Callsign: "BCALL"},
		{ID: "c", Number: "5", Name: "Cafe Noir", Callsign: "CCALL"}, {ID: "d", Number: "17", Name: "Ελληνικά ΝΈΑ", Callsign: "DCALL"},
		{ID: "e", Number: "18", Name: "100%_real\\deal", Callsign: "ECALL"}, {ID: "f", Number: "19", Name: "Sport", Callsign: "FCALL"},
	}
	for i, c := range seeded {
		f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, number, name, callsign, created_at) VALUES ($1, $2, $1, $3, $4, $5, $6)`,
			f.prefix+c.ID, f.source, c.Number, c.Name, c.Callsign, f.stamp.Add(time.Duration(i)*time.Second))
	}
	list := NewAdminChannels(f.repo)
	for _, tc := range []struct {
		search, want string
	}{
		{"espn hd", "a"},
		{"hd  ESPN", "a"},
		{"cafe", "b c"},
		{"CAFÉ", "b c"},
		{"νεα", "d"},
		{"acall", "a"},   // the call sign
		{"50", "a b"},    // the start of a number
		{"5", "a b c"},   // one character: a number's start, and no name holds it apart from these
		{"hd", "a"},      // two characters
		{"%", "e"},       // a pattern's signs are text
		{"_real", "e"},   //
		{"real\\d", "e"}, //
		{"espn tunes", ""},
		{"01", ""}, // inside a number is not its start
	} {
		// The fixture's own source keeps other tests' channels out.
		page, err := list.List(context.Background(), AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{Search: tc.search, SourceID: f.source}, Sort: AdminChannelsOldest, Limit: 50})
		if err != nil {
			t.Fatalf("%q: %v", tc.search, err)
		}
		var got []string
		for _, channel := range page.Channels {
			got = append(got, strings.TrimPrefix(channel.ID, f.prefix))
		}
		if strings.Join(got, " ") != tc.want || page.Counts.Matching != len(got) {
			t.Errorf("searching %q listed %v (counted %d), want %s", tc.search, got, page.Counts.Matching, tc.want)
		}
		// What a viewer's search of the same text keeps of the same channels.
		search, ok, _ := readSearch(tc.search)
		if !ok {
			t.Fatalf("%q is no search", tc.search)
		}
		base := newLineupBase(slices.Clone(seeded), nil, nil, false)
		places, _ := base.searchIndex().ranked(search, tc.search)
		var viewer []string
		for _, place := range places {
			viewer = append(viewer, base.channels[place].ID)
		}
		slices.Sort(viewer)
		if strings.Join(viewer, " ") != tc.want {
			t.Errorf("a viewer searching %q is kept %v, the administrator %s", tc.search, viewer, tc.want)
		}
	}
}

// TestAdminChannelListSurvivesARebuildDB pins that a cursor is a place in
// the order, not in one snapshot: with the index rebuilt between pages, a
// channel added before the cursor and one deleted before it, the next page
// repeats nothing and passes over nothing.
func TestAdminChannelListSurvivesARebuildDB(t *testing.T) {
	f := newAdminListFixture(t)
	list := f.seed()
	list.Keep()
	t.Cleanup(list.Close)
	ctx := context.Background()
	for _, tc := range []struct {
		sort  AdminChannelSort
		first string
		// added sorts before the cursor in every order tried.
		number, name string
		at           time.Duration
		rest         string
	}{
		{AdminChannelsByNumber, "s1 l1 l2", "1", "aaa", time.Hour, "s2 l4 s3 l3"},
		{AdminChannelsByName, "s2 l1 s3", "1", "aaa", time.Hour, "s1 l2 l3 l4"},
		{AdminChannelsOldest, "s1 s2 s3", "1", "aaa", -time.Minute, "l1 l2 l3 l4"},
		{AdminChannelsNewest, "l4 l3 l2", "1", "aaa", time.Hour, "l1 s3 s2 s1"},
	} {
		query := AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{Search: f.prefix}, Sort: tc.sort, Limit: 3}
		page, err := list.List(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, channel := range page.Channels {
			got = append(got, strings.TrimPrefix(channel.ID, f.prefix))
		}
		if strings.Join(got, " ") != tc.first {
			t.Fatalf("%s: first page %v, want %s", tc.sort, got, tc.first)
		}
		last := page.Channels[2]
		// Meanwhile: a channel that sorts before the cursor arrives, and the
		// first row of the page already read goes.
		f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, number, name, created_at) VALUES ($1, $2, $1, $3, $4, $5)`,
			f.prefix+"new", f.source, tc.number, f.prefix+tc.name, f.stamp.Add(tc.at))
		gone := page.Channels[0]
		f.exec(`DELETE FROM tv_channels WHERE id = $1`, gone.ID)
		list.Drop()

		query.After = &AdminChannelKey{CreatedAt: last.CreatedAt, ID: last.ID, Number: last.Number, Name: last.Name}
		query.Limit = 50
		if page, err = list.List(ctx, query); err != nil {
			t.Fatal(err)
		}
		got = got[:0]
		for _, channel := range page.Channels {
			got = append(got, strings.TrimPrefix(channel.ID, f.prefix))
		}
		if strings.Join(got, " ") != tc.rest {
			t.Errorf("%s: after a rebuild the rest is %v, want %s", tc.sort, got, tc.rest)
		}
		// Put the lineup back for the next order.
		f.exec(`DELETE FROM tv_channels WHERE id = $1`, f.prefix+"new")
		f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, number, name, callsign, enabled, created_at, source_group)
			VALUES ($1, $2, $1, $3, $4, $5, $6, $7, $8)`, gone.ID, gone.SourceID, gone.Number, gone.Name, gone.Callsign, gone.Enabled, gone.CreatedAt, map[bool]string{true: "Sport"}[gone.ID == f.prefix+"l1" || gone.ID == f.prefix+"l2" || gone.ID == f.prefix+"l3"])
		if gone.ID == f.prefix+"s1" {
			f.exec(`INSERT INTO tv_virtual_rules (channel_id, selector, ordering, seed, anchor_at) VALUES ($1, '{}', 'shuffle', 1, now())`, gone.ID)
		}
		list.Drop()
	}
}

// TestAdminChannelListShowsWhatIsStoredNowDB pins what a page shows when
// the index is behind the database, which it is until a cue reaches it: the
// rows are read from the database, so a row shows its values of now; one
// that no longer meets the filter, or is gone, is left out; and the page is
// filled from further on, so it is short only at the list's end.
func TestAdminChannelListShowsWhatIsStoredNowDB(t *testing.T) {
	f := newAdminListFixture(t)
	for i := range 12 {
		f.channel(fmt.Sprintf("c%02d", i), "live", strconv.Itoa(i+1), fmt.Sprintf("Channel %02d", i), true, "")
	}
	list := NewAdminChannels(f.repo)
	list.Keep()
	t.Cleanup(list.Close)
	ctx := context.Background()
	yes := true
	query := AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{Search: f.prefix, Enabled: &yes}, Sort: AdminChannelsByNumber, Limit: 4}
	if page, err := list.List(ctx, query); err != nil || len(page.Channels) != 4 || page.Counts.Matching != 12 {
		t.Fatalf("before: %d rows, %+v, %v", len(page.Channels), page.Counts, err)
	}
	// Behind the index's back, with no cue: two of the first four are turned
	// off, one is deleted, one renamed.
	f.exec(`UPDATE tv_channels SET enabled = false WHERE id = ANY($1)`, []string{f.prefix + "c00", f.prefix + "c02"})
	f.exec(`DELETE FROM tv_channels WHERE id = $1`, f.prefix+"c01")
	f.exec(`UPDATE tv_channels SET name = $2 WHERE id = $1`, f.prefix+"c03", f.prefix+"Renamed")

	page, err := list.List(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, channel := range page.Channels {
		got = append(got, strings.TrimPrefix(channel.ID, f.prefix))
		if !channel.Enabled {
			t.Errorf("%s is listed as on and is off", channel.ID)
		}
	}
	if strings.Join(got, " ") != "c03 c04 c05 c06" || !page.More {
		t.Errorf("the page is %v, more %v; want c03 c04 c05 c06 with more to come", got, page.More)
	}
	if page.Channels[0].Name != f.prefix+"Renamed" {
		t.Errorf("the renamed channel is listed as %q", page.Channels[0].Name)
	}
	// The rest follows without a gap, and ends.
	last := page.Channels[3]
	query.After = &AdminChannelKey{CreatedAt: last.CreatedAt, ID: last.ID, Number: last.Number, Name: last.Name}
	query.Limit = 50
	if page, err = list.List(ctx, query); err != nil || len(page.Channels) != 5 || page.More {
		t.Errorf("the rest: %d rows, more %v, %v; want 5 and the end", len(page.Channels), page.More, err)
	}
	// Told of the change, the counts follow too.
	list.Drop()
	query.After = nil
	if page, err = list.List(ctx, query); err != nil || page.Counts.Matching != 9 {
		t.Errorf("after the cue: %+v, %v; want 9 matching", page.Counts, err)
	}
}

// TestAdminChannelListByIDsIsPagedDB pins ids as a filter like any other:
// they do not keep every channel of the sources they are in, so a page
// that is cut counts what the ids keep, and the page after continues it.
func TestAdminChannelListByIDsIsPagedDB(t *testing.T) {
	f := newAdminListFixture(t)
	list := f.seed()
	ctx := context.Background()
	asked := []string{f.prefix + "l4", f.prefix + "gone", f.prefix + "s2", f.prefix + "l1"}
	if (AdminChannelFilter{IDs: []string{"a"}}).Whole() {
		t.Error("a filter by ids reads as one that keeps whole sources")
	}
	cut, err := list.List(ctx, AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{IDs: asked}, Sort: AdminChannelsByNumber, Limit: 2})
	if err != nil || len(cut.Channels) != 2 || !cut.More || cut.Next == nil || cut.Counts.Matching != 3 {
		t.Fatalf("two of the three at a time: %d rows, more %v, %+v, %v; want 2 rows of 3 matching and more", len(cut.Channels), cut.More, cut.Counts, err)
	}
	rest, err := list.List(ctx, AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{IDs: asked}, Sort: AdminChannelsByNumber, Limit: 2, After: cut.Next})
	if err != nil || len(rest.Channels) != 1 || strings.TrimPrefix(rest.Channels[0].ID, f.prefix) != "l4" || rest.More || rest.Counts.Matching != 3 {
		t.Errorf("the page after: %d rows, more %v, %+v, %v; want l4 alone of 3 matching", len(rest.Channels), rest.More, rest.Counts, err)
	}
}

// TestAdminChannelListByIDsDB pins the two reads a page with a list of ids
// of its own makes: the rows of some ids, where an id that names no channel
// is passed over, so what the answer lacks is what no longer exists; and
// the ids a filter keeps, in lineup order, with the count of all it keeps.
func TestAdminChannelListByIDsDB(t *testing.T) {
	f := newAdminListFixture(t)
	list := f.seed()
	ctx := context.Background()
	asked := []string{f.prefix + "l4", f.prefix + "gone", f.prefix + "s2", f.prefix + "l1"}
	page, err := list.List(ctx, AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{IDs: asked}, Sort: AdminChannelsByNumber, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, channel := range page.Channels {
		got = append(got, strings.TrimPrefix(channel.ID, f.prefix))
	}
	if strings.Join(got, " ") != "l1 s2 l4" || page.Counts.Matching != 3 || page.More {
		t.Errorf("the rows of four ids, one of no channel: %v, %+v; want l1 s2 l4", got, page.Counts)
	}
	// Narrowed further by another filter.
	on := true
	page, err = list.List(ctx, AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{IDs: asked, Enabled: &on}, Limit: 50})
	if err != nil || len(page.Channels) != 2 {
		t.Errorf("of those, the ones that are on: %d, %v; want 2", len(page.Channels), err)
	}
	if _, err := list.List(ctx, AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{IDs: make([]string, MaxAdminChannelIDs+1)}, Limit: 5}); err == nil {
		t.Error("more ids than the list takes were not refused")
	}
	if _, err := list.List(ctx, AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{IDs: []string{""}}, Limit: 5}); err == nil {
		t.Error("an empty id was not refused")
	}

	ids, matching, err := list.ListIDs(ctx, AdminChannelFilter{Search: f.prefix, Enabled: &on}, MaxAdminChannelIDList)
	for i := range ids {
		ids[i] = strings.TrimPrefix(ids[i], f.prefix)
	}
	// Lineup order: 5, 5.1, 100, then no number, then A7.
	if err != nil || strings.Join(ids, " ") != "s1 l1 l4 s3 l3" || matching != 5 {
		t.Errorf("the ids of what is on: %v (%d), %v; want s1 l1 l4 s3 l3", ids, matching, err)
	}
	ids, matching, err = list.ListIDs(ctx, AdminChannelFilter{Search: f.prefix}, 2)
	if err != nil || len(ids) != 2 || matching != 7 {
		t.Errorf("cut at two: %d ids of %d, %v; want 2 of 7", len(ids), matching, err)
	}
	if ids, matching, err = list.ListIDs(ctx, AdminChannelFilter{Search: f.prefix + "nothing"}, 10); err != nil || ids == nil || len(ids) != 0 || matching != 0 {
		t.Errorf("no match: %v (%d), %v; want an empty list", ids, matching, err)
	}
	for _, limit := range []int{0, MaxAdminChannelIDList + 1} {
		if _, _, err := list.ListIDs(ctx, AdminChannelFilter{}, limit); err == nil {
			t.Errorf("a limit of %d was not refused", limit)
		}
	}
}

// TestAdminChannelSwitchTargetsDB pins which channels a switch by filter
// changes: the ones the filter keeps that are not already as asked, a
// source at a time with the scheduled channels first, counted in the same
// snapshot; a collection that follows a group names the group's channels.
func TestAdminChannelSwitchTargetsDB(t *testing.T) {
	f := newAdminListFixture(t)
	list := f.seed()
	plain := func(targets []AdminChannelSwitchTarget) string {
		var out []string
		for _, target := range targets {
			ids := make([]string, len(target.IDs))
			for i, id := range target.IDs {
				ids[i] = strings.TrimPrefix(id, f.prefix)
			}
			out = append(out, strings.TrimPrefix(target.SourceID, f.prefix)+":"+strings.Join(ids, ","))
		}
		return strings.Join(out, " ")
	}
	matched, targets, err := list.SwitchTargets(context.Background(), AdminChannelFilter{Search: f.prefix}, false)
	if err != nil || matched != 7 || plain(targets) != "scheduled:s1,s3 src:l1,l3,l4" {
		t.Errorf("turning off matched %d and would change %q, %v; want 7 and scheduled:s1,s3 src:l1,l3,l4", matched, plain(targets), err)
	}
	matched, targets, err = list.SwitchTargets(context.Background(), AdminChannelFilter{CollectionID: f.linked}, false)
	if err != nil || matched != 2 || plain(targets) != "src:l1,l3" {
		t.Errorf("turning the followed group off matched %d and would change %q, %v; want 2 and src:l1,l3", matched, plain(targets), err)
	}
	matched, targets, err = list.SwitchTargets(context.Background(), AdminChannelFilter{Search: f.prefix, Uncollected: true}, true)
	if err != nil || matched != 4 || plain(targets) != "scheduled:s2 src:l2" {
		t.Errorf("turning what is in no collection on matched %d and would change %q, %v; want 4 and scheduled:s2 src:l2", matched, plain(targets), err)
	}
}

// TestAdminChannelListContinuesFromWhereItWasCutDB pins the cursor against a
// channel renamed or renumbered between the index's read and the row's: the
// page shows the row as stored now, and the next page continues from where
// the index cut this one, so nothing between is passed over and nothing
// before is listed again.
func TestAdminChannelListContinuesFromWhereItWasCutDB(t *testing.T) {
	f := newAdminListFixture(t)
	for i := range 8 {
		f.channel(fmt.Sprintf("c%02d", i), "live", strconv.Itoa(i+1), fmt.Sprintf("Name %02d", i), true, "")
	}
	list := NewAdminChannels(f.repo)
	list.Keep()
	t.Cleanup(list.Close)
	ctx := context.Background()
	for _, tc := range []struct {
		sort         AdminChannelSort
		name, number string
	}{
		{AdminChannelsByName, "Zebra", "4"},    // forward in the order
		{AdminChannelsByName, "Aardvark", "4"}, // back
		{AdminChannelsByNumber, "Name 03", "9999"},
		{AdminChannelsByNumber, "Name 03", "0"},
	} {
		query := AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{SourceID: f.source}, Sort: tc.sort, Limit: 4}
		if _, err := list.List(ctx, query); err != nil {
			t.Fatal(err)
		}
		// Behind the index, with no cue: the page's last row moves in the order.
		f.exec(`UPDATE tv_channels SET name = $2, number = $3 WHERE id = $1`, f.prefix+"c03", f.prefix+tc.name, tc.number)
		first, err := list.List(ctx, query)
		if err != nil || len(first.Channels) != 4 || first.Next == nil {
			t.Fatalf("%s to %s/%s: first page %d rows, next %v, %v", tc.sort, tc.name, tc.number, len(first.Channels), first.Next, err)
		}
		if shown := first.Channels[3]; shown.Name != f.prefix+tc.name || shown.Number != tc.number {
			t.Errorf("the moved row is shown as %q %q; want it as stored now", shown.Name, shown.Number)
		}
		query.After, query.Limit = first.Next, 10
		second, err := list.List(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, channel := range second.Channels {
			got = append(got, strings.TrimPrefix(channel.ID, f.prefix))
		}
		if strings.Join(got, " ") != "c04 c05 c06 c07" {
			t.Errorf("%s, last row moved to %s/%s: the next page is %v; want c04 c05 c06 c07", tc.sort, tc.name, tc.number, got)
		}
		f.exec(`UPDATE tv_channels SET name = $2, number = '4' WHERE id = $1`, f.prefix+"c03", f.prefix+"Name 03")
		list.Drop()
	}
}

// TestAdminChannelListJudgesEveryFilterAgainDB pins what a page shows when
// the index is behind on the parts of a filter a row's own fields answer:
// a channel that left the collection, joined one, lost its rule, or was
// renamed out of the search is not listed under that filter, and a first
// page that is the whole list counts what it lists.
func TestAdminChannelListJudgesEveryFilterAgainDB(t *testing.T) {
	f := newAdminListFixture(t)
	list := f.seed()
	list.Keep()
	t.Cleanup(list.Close)
	ctx := context.Background()
	no := false
	warm := func(filter AdminChannelFilter) {
		t.Helper()
		if _, err := list.List(ctx, AdminChannelQuery{AdminChannelFilter: filter, Limit: 50}); err != nil {
			t.Fatal(err)
		}
	}
	listed := func(filter AdminChannelFilter) (string, int) {
		t.Helper()
		page, err := list.List(ctx, AdminChannelQuery{AdminChannelFilter: filter, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, channel := range page.Channels {
			got = append(got, strings.TrimPrefix(channel.ID, f.prefix))
		}
		return strings.Join(got, " "), page.Counts.Matching
	}
	warm(AdminChannelFilter{CollectionID: f.collection})
	// Behind the index, with no cue.
	f.exec(`DELETE FROM tv_collection_channels WHERE collection_id = $1 AND channel_id = $2`, f.collection, f.prefix+"s1")
	f.exec(`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ($1, $2, 5)`, f.collection, f.prefix+"s3")
	f.exec(`DELETE FROM tv_virtual_rules WHERE channel_id = $1`, f.prefix+"s1")
	f.exec(`UPDATE tv_channels SET name = $2 WHERE id = $1`, f.prefix+"l4", "elsewhere")
	for _, tc := range []struct {
		name   string
		filter AdminChannelFilter
		want   string
	}{
		{"the collection, less the one that left", AdminChannelFilter{CollectionID: f.collection}, "l1"},
		{"in no collection, less the one that joined", AdminChannelFilter{Search: f.prefix, Uncollected: true}, "s2 l2"},
		{"the search, less the one renamed out of it", AdminChannelFilter{Search: f.prefix, Kind: AdminChannelsLive}, "l1 l2 l3"},
	} {
		if got, matching := listed(tc.filter); got != tc.want || matching != len(strings.Fields(tc.want)) {
			t.Errorf("%s: listed %q, counted %d; want %q and its count", tc.name, got, matching, tc.want)
		}
	}
	// has_rule reads the rules now, and the row agrees.
	if got, _ := listed(AdminChannelFilter{Search: f.prefix, HasRule: &no}); got != "s1 s2 s3" {
		t.Errorf("nothing to play: %q; want s1 s2 s3", got)
	}
	// So does source_enabled the sources: a channel's own switch is no part of it.
	f.exec(`UPDATE tv_sources SET enabled = false WHERE id = $1`, f.source)
	if got, matching := listed(AdminChannelFilter{Search: f.prefix, SourceEnabled: &no}); got != "l1 l2 l3" || matching != 3 {
		t.Errorf("their source off: %q, counted %d; want l1 l2 l3", got, matching)
	}
	// A channel turned on is available only while its source is on too.
	if got, _ := listed(AdminChannelFilter{Search: f.prefix, Available: true}); got != "s1 s3" {
		t.Errorf("available, with the source off: %q", got)
	}
	if got, _ := listed(AdminChannelFilter{Search: f.prefix, SourceEnabled: new(true)}); got != "" {
		t.Errorf("their source on: %q; want none", got)
	}
}

// TestAdminChannelListDoesNotWalkAStaleIndexDB pins the bound on reading
// past channels that fell away: when the index lists channels the database
// no longer has, by the hundred, a page is not searched for row by row. The
// index is dropped and built once more, and the page is of the new one.
func TestAdminChannelListDoesNotWalkAStaleIndexDB(t *testing.T) {
	f := newAdminListFixture(t)
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, number, name)
		SELECT $1 || 'gone-' || lpad(g::text, 4, '0'), $2, 'g' || g, g::text, $1 || 'Gone ' || g FROM generate_series(1, 600) g`, f.prefix, f.source)
	f.channel("kept", "live", "9001", "Kept", true, "")
	list := NewAdminChannels(f.repo)
	list.Keep()
	t.Cleanup(list.Close)
	ctx := context.Background()
	query := AdminChannelQuery{AdminChannelFilter: AdminChannelFilter{SourceID: f.source}, Sort: AdminChannelsByNumber, Limit: 50}
	if page, err := list.List(ctx, query); err != nil || page.Counts.Matching != 601 {
		t.Fatalf("before: %+v, %v", page.Counts, err)
	}
	// The source's channels go, behind the index, with no cue.
	f.exec(`DELETE FROM tv_channels WHERE starts_with(id, $1)`, f.prefix+"gone-")
	before := list.builds.Load()
	page, err := list.List(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Channels) != 1 || page.Channels[0].ID != f.prefix+"kept" || page.More || page.Counts.Matching != 1 {
		t.Errorf("after: %d rows, more %v, %+v; want the one channel left, counted as one", len(page.Channels), page.More, page.Counts)
	}
	if n := list.builds.Load() - before; n != 1 {
		t.Errorf("%d builds to answer from a stale index; want one rebuild", n)
	}
}

// TestAdminChannelSearchOfNothingKeepsNothingBackDB pins a search that is no
// search once read as searches are read (invisible, control or combining
// characters alone): it is not a filter, a filter of it alone is whole, and
// a NUL is refused.
func TestAdminChannelSearchOfNothingKeepsNothingBackDB(t *testing.T) {
	for _, empty := range []string{"\u200b", "\u0301", "\ufeff", "   ", "\u00ad \u200d"} {
		if !(AdminChannelFilter{Search: empty}).Whole() || SearchKey(empty) != "" {
			t.Errorf("a search of %q is read as a search", empty)
		}
	}
	if (AdminChannelFilter{Search: "news"}).Whole() {
		t.Error("a search of a word is read as no filter")
	}
	if err := (AdminChannelFilter{Search: "a\x00b"}).check(); err == nil {
		t.Error("a search with a NUL was not refused")
	}
}
