package tv

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/Silo-Server/silo-server/internal/access"
)

// searchLineup is a small lineup for the search rules: channels by number,
// a group, a favorite, a collection, a channel rated above a ceiling and one
// the profile unlisted.
func searchLineup(v viewer) lineup {
	channels := []Channel{
		{ID: "bbc1", SourceID: "list", Number: "101", Name: "BBC One", Callsign: "BBC1", Group: "UK"},
		{ID: "bbc2", SourceID: "list", Number: "102", Name: "BBC Two", Group: "UK"},
		{ID: "one", SourceID: "list", Number: "1", Name: "Channel \u00c9ins"},
		{ID: "news", SourceID: "list", Number: "10", Name: "World News One", Group: "News"},
		{ID: "late", SourceID: "list", Number: "11", Name: "One Late", ContentRating: "TV-MA"},
		{ID: "hid", SourceID: "list", Number: "12", Name: "One Hidden"},
		{ID: "txt", SourceID: "list", Number: "HD1", Name: "Text One"},
		{ID: "plus", SourceID: "list", Number: "13", Name: "One Plus"},
	}
	collections := []Collection{{ID: "mine", DefaultVisible: true, ChannelOrder: ChannelOrderName}, {ID: "shut", DefaultVisible: true}}
	members := []CollectionChannel{
		{CollectionID: "mine", ChannelID: "news"}, {CollectionID: "mine", ChannelID: "bbc2"}, {CollectionID: "mine", ChannelID: "one"},
		{CollectionID: "shut", ChannelID: "hid"},
	}
	return buildLineup(v, channels, collections, members)
}

func windowIDs(t *testing.T, l lineup, query ChannelQuery, at ListPosition, limit int) ([]string, int, int) {
	t.Helper()
	page, offset, total, err := l.listedWindow(query, at, limit)
	if err != nil {
		t.Fatalf("%+v at %+v: %v", query, at, err)
	}
	return channelIDs(page), offset, total
}

// TestChannelSearchMatchesAndRanks pins what a search keeps and in what
// order: every word of the query must be in the channel's name or call sign
// (anywhere, without regard to case or accents written two ways) or begin
// its number; a channel whose number is the query comes first, then those
// whose name begins with it, then the rest, each in the list's own order.
func TestChannelSearchMatchesAndRanks(t *testing.T) {
	ceiling := access.MaturityLimits{MaxContentRating: "PG-13", AllowUnratedContent: true}
	l := searchLineup(viewer{limits: ceiling, hidden: idSet([]string{"shut"}), favorites: idSet([]string{"bbc2", "news"})})
	cases := []struct {
		name  string
		query ChannelQuery
		want  []string
	}{
		{"names that begin with it, then the rest", ChannelQuery{Search: "one"}, []string{"plus", "news", "bbc1", "txt"}},
		{"the number exactly, then numbers that begin with it", ChannelQuery{Search: "1"}, []string{"one", "news", "plus", "bbc1", "bbc2"}},
		{"a number's beginning, not its middle", ChannelQuery{Search: "02"}, nil},
		{"two words in any order", ChannelQuery{Search: "one bbc"}, []string{"bbc1"}},
		{"name prefix ranks first", ChannelQuery{Search: "BBC"}, []string{"bbc1", "bbc2"}},
		{"case and composition", ChannelQuery{Search: "E\u0301INS"}, []string{"one"}},
		{"a call sign", ChannelQuery{Search: "bbc1"}, []string{"bbc1"}},
		{"a number that is not numeric", ChannelQuery{Search: "hd"}, []string{"txt"}},
		{"with a group", ChannelQuery{Search: "one", Group: "UK"}, []string{"bbc1"}},
		{"with favorites", ChannelQuery{Search: "o", FavoritesOnly: true}, []string{"news", "bbc2"}},
		{"in a collection's order", ChannelQuery{Search: "n", CollectionID: "mine"}, []string{"one", "news"}},
		{"words that read as nothing keep every channel", ChannelQuery{Search: " \t\u200b"}, []string{"one", "news", "plus", "bbc1", "bbc2", "txt"}},
		{"never a channel withheld by a rating or unlisted", ChannelQuery{Search: "late"}, nil},
		{"never an unlisted channel", ChannelQuery{Search: "hidden"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ids, offset, total := windowIDs(t, l, tc.query, ListPosition{}, 50)
			if !slices.Equal(ids, tc.want) || offset != 0 || total != len(tc.want) {
				t.Errorf("%v at %d of %d, want %v of %d", ids, offset, total, tc.want, len(tc.want))
			}
		})
	}
	if _, _, _, err := l.listedWindow(ChannelQuery{Search: strings.Repeat("a", MaxSearchRunes+1)}, ListPosition{}, 10); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("a search too long: %v, want ErrInvalidInput", err)
	}
	if _, _, _, err := l.listedWindow(ChannelQuery{Search: "one", CollectionID: "nope"}, ListPosition{}, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("a collection the profile is not shown: %v, want ErrNotFound", err)
	}
}

// TestAListOfOneModeHoldsOnlyIt: a list kept to scheduled or live channels
// pages, counts and opens as if the others were not in the lineup, whatever
// else narrows it.
func TestAListOfOneModeHoldsOnlyIt(t *testing.T) {
	channels := []Channel{
		{ID: "l1", SourceID: "list", Number: "1", Name: "Live One", Group: "News"},
		{ID: "s2", SourceID: ScheduledSourceID, Number: "2", Name: "Films One"},
		{ID: "l3", SourceID: "list", Number: "3", Name: "Live Two", Group: "News"},
		{ID: "s4", SourceID: ScheduledSourceID, Number: "4", Name: "Films Two"},
		{ID: "s6", SourceID: ScheduledSourceID, Number: "6", Name: "Films Three"},
		{ID: "l7", SourceID: "list", Number: "7", Name: "Live Three"},
	}
	members := []CollectionChannel{{CollectionID: "mine", ChannelID: "s4"}, {CollectionID: "mine", ChannelID: "l1"}, {CollectionID: "mine", ChannelID: "s2"}}
	l := buildLineup(viewer{favorites: idSet([]string{"l3", "s6"})}, channels,
		[]Collection{{ID: "mine", DefaultVisible: true, ChannelOrder: ChannelOrderManual}}, members)
	for _, tc := range []struct {
		name          string
		query         ChannelQuery
		at            ListPosition
		want          []string
		offset, total int
	}{
		{"scheduled", ChannelQuery{Mode: ModeScheduled}, ListPosition{}, []string{"s2", "s4"}, 0, 3},
		{"live", ChannelQuery{Mode: ModeLive}, ListPosition{}, []string{"l1", "l3"}, 0, 3},
		{"the next page", ChannelQuery{Mode: ModeScheduled}, ListPosition{Offset: 2}, []string{"s6"}, 2, 3},
		{"the page before", ChannelQuery{Mode: ModeScheduled}, ListPosition{Offset: 2, Backward: true}, []string{"s2", "s4"}, 0, 3},
		{"at a number", ChannelQuery{Mode: ModeScheduled}, ListPosition{FromNumber: "3"}, []string{"s4", "s6"}, 1, 3},
		{"around a channel", ChannelQuery{Mode: ModeLive}, ListPosition{Around: "l3"}, []string{"l1", "l3"}, 0, 3},
		{"favorites", ChannelQuery{Mode: ModeScheduled, FavoritesOnly: true}, ListPosition{}, []string{"s6"}, 0, 1},
		{"a group", ChannelQuery{Mode: ModeScheduled, Group: "News"}, ListPosition{}, nil, 0, 0},
		{"a collection", ChannelQuery{Mode: ModeScheduled, CollectionID: "mine"}, ListPosition{}, []string{"s4", "s2"}, 0, 2},
		{"in no collection", ChannelQuery{Mode: ModeLive, Uncollected: true}, ListPosition{}, []string{"l3", "l7"}, 0, 2},
		{"a search", ChannelQuery{Mode: ModeLive, Search: "one"}, ListPosition{}, []string{"l1"}, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids, offset, total := windowIDs(t, l, tc.query, tc.at, 2)
			if !slices.Equal(ids, tc.want) || offset != tc.offset || total != tc.total {
				t.Errorf("%v at %d of %d, want %v at %d of %d", ids, offset, total, tc.want, tc.offset, tc.total)
			}
		})
	}
	if _, _, _, err := l.listedWindow(ChannelQuery{Mode: ModeScheduled}, ListPosition{Around: "l3"}, 2); !errors.Is(err, ErrNotInList) {
		t.Errorf("around a live channel among the scheduled: %v, want ErrNotInList", err)
	}
}

// TestChannelListPositions pins how a page is opened: at an offset, ending
// at one (a page before), around a channel, or at a number; and that a
// position answers where the page starts and how many the list holds.
func TestChannelListPositions(t *testing.T) {
	channels := make([]Channel, 0, 100)
	for i := range 100 {
		channels = append(channels, Channel{ID: fmt.Sprintf("c%03d", i), SourceID: "list", Number: strconv.Itoa(10 * (i + 1)), Name: "Channel",
			Group: []string{"Even", "Odd"}[i%2]})
	}
	channels = append(channels, Channel{ID: "plain", SourceID: "list", Name: "No number"})
	l := buildLineup(viewer{}, channels, nil, nil)
	cases := []struct {
		name          string
		query         ChannelQuery
		at            ListPosition
		first         string
		offset, count int
	}{
		{"at an offset", ChannelQuery{}, ListPosition{Offset: 20}, "c020", 20, 5},
		{"the page before an offset", ChannelQuery{}, ListPosition{Offset: 20, Backward: true}, "c015", 15, 5},
		{"the page before near the start", ChannelQuery{}, ListPosition{Offset: 3, Backward: true}, "c000", 0, 3},
		{"around a channel", ChannelQuery{}, ListPosition{Around: "c050"}, "c048", 48, 5},
		{"around one near the end", ChannelQuery{}, ListPosition{Around: "c099"}, "c096", 96, 5},
		{"around one in a group", ChannelQuery{Group: "Odd"}, ListPosition{Around: "c051"}, "c047", 23, 5},
		{"around one in a search", ChannelQuery{Search: "channel"}, ListPosition{Around: "c010"}, "c008", 8, 5},
		{"at a number", ChannelQuery{}, ListPosition{FromNumber: "305"}, "c030", 30, 5},
		{"at a number exactly", ChannelQuery{}, ListPosition{FromNumber: "300"}, "c029", 29, 5},
		{"at a number in a group", ChannelQuery{Group: "Even"}, ListPosition{FromNumber: "305"}, "c030", 15, 5},
		{"at a number past every number", ChannelQuery{}, ListPosition{FromNumber: "5000"}, "plain", 100, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ids, offset, total := windowIDs(t, l, tc.query, tc.at, 5)
			if len(ids) != tc.count || ids[0] != tc.first || offset != tc.offset {
				t.Errorf("page %v at %d (of %d), want %d from %s at %d", ids, offset, total, tc.count, tc.first, tc.offset)
			}
		})
	}
	for name, at := range map[string]ListPosition{
		"around a channel not in the list": {Around: "c050"},
		"around one that does not exist":   {Around: "nope"},
	} {
		if _, _, _, err := l.listedWindow(ChannelQuery{Group: "Odd"}, at, 5); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", name, err)
		}
	}
	for name, test := range map[string]struct {
		query ChannelQuery
		at    ListPosition
	}{
		"a number that is not one": {ChannelQuery{}, ListPosition{FromNumber: "ten"}},
		"a number in a search":     {ChannelQuery{Search: "channel"}, ListPosition{FromNumber: "10"}},
		"a number in a collection": {ChannelQuery{CollectionID: "x"}, ListPosition{FromNumber: "10"}},
		"a number and a channel":   {ChannelQuery{}, ListPosition{FromNumber: "10", Around: "c001"}},
	} {
		if _, _, _, err := l.listedWindow(test.query, test.at, 5); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: %v, want ErrInvalidInput", name, err)
		}
	}
}

// TestASearchPageCopiesOnlyItsWindow pins that a search reads the lineup's
// search index and copies only its page: a page of 25 of a search that
// keeps every one of 20,000 channels allocates about what 25 channels take.
func TestASearchPageCopiesOnlyItsWindow(t *testing.T) {
	channels := make([]Channel, 0, 20_000)
	for i := range 20_000 {
		channels = append(channels, Channel{ID: fmt.Sprintf("c%05d", i), SourceID: "list", Number: strconv.Itoa(i + 1), Name: "Channel " + strconv.Itoa(i)})
	}
	l := buildLineup(viewer{}, channels, nil, nil)
	query := ChannelQuery{Search: "channel"}
	if _, _, _, err := l.listedWindow(query, ListPosition{}, 25); err != nil { // builds the index
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for page := range 20 {
		if _, _, total, err := l.listedWindow(query, ListPosition{Offset: 500 * page}, 25); err != nil || total != 20_000 {
			t.Fatalf("total %d, %v", total, err)
		}
	}
	runtime.ReadMemStats(&after)
	if perPage, limit := (after.TotalAlloc-before.TotalAlloc)/20, uint64(25*unsafe.Sizeof(VisibleChannel{})*4); perPage > limit {
		t.Errorf("a search page of 25 allocated %d bytes, more than %d", perPage, limit)
	}
}

// TestASearchWordStaysInOneField pins that a word is looked for in one
// field of one channel: never across a channel's name and call sign, nor
// across the end of one channel and the start of the next, nor in the
// middle of a number.
func TestASearchWordStaysInOneField(t *testing.T) {
	channels := []Channel{
		{ID: "a", SourceID: "list", Number: "1", Name: "Alpha", Callsign: "XY"},
		{ID: "b", SourceID: "list", Number: "2", Name: "Zulu", Callsign: "QR"},
		{ID: "c", SourceID: "list", Number: "345", Name: "Kilo"},
	}
	l := buildLineup(viewer{}, channels, nil, nil)
	for _, search := range []string{"hax", "yz", "rk", "45", "alphaxy"} {
		if ids, _, total := windowIDs(t, l, ChannelQuery{Search: search}, ListPosition{}, 10); total != 0 {
			t.Errorf("%q found %v", search, ids)
		}
	}
	for search, want := range map[string]string{"pha": "a", "xy": "a", "qr": "b", "34": "c"} {
		if ids, _, _ := windowIDs(t, l, ChannelQuery{Search: search}, ListPosition{}, 10); !slices.Equal(ids, []string{want}) {
			t.Errorf("%q found %v, want %s", search, ids, want)
		}
	}
}

// TestListWindowBounds pins two edges of a list read: a limit as large as
// an int holds pages the rest of the list without overflowing, and a
// group's favorites are read without building the search index.
func TestListWindowBounds(t *testing.T) {
	channels := []Channel{{ID: "a", SourceID: "list", Number: "1", Group: "G"}, {ID: "b", SourceID: "list", Number: "2", Group: "G"}}
	l := buildLineup(viewer{favorites: idSet([]string{"b"})}, channels, nil, nil)
	if ids, _, _ := windowIDs(t, l, ChannelQuery{Group: "G", FavoritesOnly: true}, ListPosition{}, 10); !slices.Equal(ids, []string{"b"}) {
		t.Errorf("the group's favorites: %v", ids)
	}
	if l.base.search.ends != nil {
		t.Error("reading a group's favorites built the search index")
	}
	for _, at := range []ListPosition{{Offset: 1}, {Offset: 2, Backward: true}, {Around: "b"}} {
		page, _, _, err := l.listedWindow(ChannelQuery{}, at, math.MaxInt)
		if err != nil || len(page) == 0 {
			t.Errorf("at %+v with the largest limit: %d channels, %v", at, len(page), err)
		}
	}
}

// TestAReadWithoutASearchBuildsNoTextIndex pins that only a search folds the
// lineup's names into the text index: opening a page around a channel (one
// listed or one the profile unlisted), reading a collection and reading the
// favorites leave it unbuilt, and give the same pages as ever.
func TestAReadWithoutASearchBuildsNoTextIndex(t *testing.T) {
	l := searchLineup(viewer{hidden: idSet([]string{"shut"}), favorites: idSet([]string{"bbc2", "news"})})
	reads := []struct {
		name  string
		query ChannelQuery
		at    ListPosition
		want  []string
		err   error
	}{
		{"around a listed channel", ChannelQuery{}, ListPosition{Around: "bbc1"}, []string{"one", "news", "late", "plus", "bbc1", "bbc2", "txt"}, nil},
		{"around an unlisted channel", ChannelQuery{}, ListPosition{Around: "hid"}, nil, ErrNotInList},
		{"a collection", ChannelQuery{CollectionID: "mine"}, ListPosition{}, []string{"bbc2", "one", "news"}, nil},
		{"the favorites", ChannelQuery{FavoritesOnly: true}, ListPosition{}, []string{"news", "bbc2"}, nil},
		{"a collection around a channel", ChannelQuery{CollectionID: "mine"}, ListPosition{Around: "news"}, []string{"bbc2", "one", "news"}, nil},
	}
	for _, read := range reads {
		page, _, _, err := l.listedWindow(read.query, read.at, 10)
		if !errors.Is(err, read.err) || !slices.Equal(channelIDs(page), read.want) {
			t.Errorf("%s: %v, %v; want %v, %v", read.name, channelIDs(page), err, read.want, read.err)
		}
		if l.base.search.ends != nil {
			t.Fatalf("%s built the text index", read.name)
		}
	}
	if _, _, _, err := l.listedWindow(ChannelQuery{Search: "bbc"}, ListPosition{}, 10); err != nil || l.base.search.ends == nil {
		t.Errorf("a search: %v, and the index built %t", err, l.base.search.ends != nil)
	}
	if s := l.base.search; cap(s.ends) != len(s.ends) || cap(s.numberEnds) != len(s.numberEnds) || cap(s.text) != len(s.text) || cap(s.numbers) != len(s.numbers) {
		t.Error("the index keeps room it does not use")
	}
}

// manyChannels is a lineup of n channels named "Channel <i>", numbered from 1.
func manyChannels(n int) lineup {
	channels := make([]Channel, 0, n)
	for i := range n {
		channels = append(channels, Channel{ID: fmt.Sprintf("c%06d", i), SourceID: "list", Number: strconv.Itoa(i + 1), Name: "Channel " + strconv.Itoa(i)})
	}
	return buildLineup(viewer{}, channels, nil, nil)
}

// TestConcurrentFirstSearchesShareOneResult pins the recent searches under
// concurrent first reads of one lineup (run it with -race): readers of one
// search keep one result between them, readers of different searches each
// get their own search's answer, and no more than recentSearches results
// are kept.
func TestConcurrentFirstSearchesShareOneResult(t *testing.T) {
	_, _, wantTotal := windowIDs(t, manyChannels(20_000), ChannelQuery{Search: "channel 1"}, ListPosition{}, 25)
	l := manyChannels(20_000)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 32 {
		wg.Go(func() {
			<-start
			if _, _, total, err := l.listedWindow(ChannelQuery{Search: "channel 1"}, ListPosition{}, 25); err != nil || total != wantTotal {
				t.Errorf("total %d, %v; want %d", total, err, wantTotal)
			}
		})
	}
	close(start)
	wg.Wait()
	if n := len(l.base.search.recent); n != 1 {
		t.Errorf("%d results kept for one search read at once by 32 readers, want 1", n)
	}

	searches := []string{"2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13"}
	want := map[string][]string{}
	for _, search := range searches {
		ids, _, _ := windowIDs(t, manyChannels(20_000), ChannelQuery{Search: search}, ListPosition{}, 25)
		want[search] = ids
	}
	l = manyChannels(20_000)
	start = make(chan struct{})
	for k := range 48 {
		search := searches[k%len(searches)]
		wg.Go(func() {
			<-start
			page, _, _, err := l.listedWindow(ChannelQuery{Search: search}, ListPosition{}, 25)
			if err != nil || !slices.Equal(channelIDs(page), want[search]) {
				t.Errorf("%q: %v, %v; want %v", search, channelIDs(page), err, want[search])
			}
		})
	}
	close(start)
	wg.Wait()
	if n := len(l.base.search.recent); n > recentSearches {
		t.Errorf("%d results kept, more than %d", n, recentSearches)
	}
	keys := map[string]bool{}
	for _, result := range l.base.search.recent {
		if keys[result.key] {
			t.Errorf("the result of %q is kept twice", result.key)
		}
		keys[result.key] = true
	}
}

// TestListEdges pins the edges of numbers, positions and searches: numbers
// with a minor part and numbers two channels share; a number past the last
// with no unnumbered channel after it, and a number in an empty list; the
// first and last channel opened around; and searches of characters a
// pattern language would read, of a script without spaces, and of a name
// longer than the index keeps.
func TestListEdges(t *testing.T) {
	numbered := buildLineup(viewer{}, []Channel{
		{ID: "a", SourceID: "list", Number: "12", Name: "A"},
		{ID: "b", SourceID: "list", Number: "12.1", Name: "B"},
		{ID: "c", SourceID: "list", Number: "12-2", Name: "C"},
		{ID: "d", SourceID: "list", Number: "13", Name: "D one"},
		{ID: "e", SourceID: "list", Number: "13", Name: "E two"},
		{ID: "f", SourceID: "list", Number: "20", Name: "F"},
	}, nil, nil)
	for from, first := range map[string]string{"12": "a", "12.1": "b", "12.2": "c", "12-2": "c", "12.3": "d", "13": "d", "14": "f"} {
		if ids, _, _ := windowIDs(t, numbered, ChannelQuery{}, ListPosition{FromNumber: from}, 2); len(ids) == 0 || ids[0] != first {
			t.Errorf("from_number %s: %v, want %s first", from, ids, first)
		}
	}
	if ids, offset, _ := windowIDs(t, numbered, ChannelQuery{}, ListPosition{FromNumber: "99"}, 4); !slices.Equal(ids, []string{"c", "d", "e", "f"}) || offset != 2 {
		t.Errorf("a number past the last: %v at %d, want the last full page", ids, offset)
	}
	empty := buildLineup(viewer{}, nil, nil, nil)
	if ids, offset, total := windowIDs(t, empty, ChannelQuery{}, ListPosition{FromNumber: "5"}, 4); len(ids) != 0 || offset != 0 || total != 0 {
		t.Errorf("a number in an empty list: %v at %d of %d", ids, offset, total)
	}
	private := buildLineup(viewer{personal: []personalListing{{ID: "pc_new"}, {ID: "pc_old"}}}, nil, nil, nil)
	for _, query := range []ChannelQuery{{PersonalOnly: true}, {IncludePersonal: true}} {
		ids, offset, total := windowIDs(t, private, query, ListPosition{FromNumber: "5"}, 1)
		if !slices.Equal(ids, []string{"pc_new"}) || offset != 0 || total != 2 {
			t.Errorf("number in an all-personal list (%+v): %v at %d of %d", query, ids, offset, total)
		}
	}
	if ids, offset, _ := windowIDs(t, numbered, ChannelQuery{}, ListPosition{Around: "a"}, 4); ids[0] != "a" || offset != 0 {
		t.Errorf("around the first: %v at %d", ids, offset)
	}
	if ids, offset, _ := windowIDs(t, numbered, ChannelQuery{}, ListPosition{Around: "f"}, 4); ids[len(ids)-1] != "f" || offset != 2 {
		t.Errorf("around the last: %v at %d", ids, offset)
	}

	long := strings.Repeat("\u65b0\u95fb", 20) // 40 characters, 120 bytes
	texts := buildLineup(viewer{}, []Channel{
		{ID: "dot", SourceID: "list", Number: "1", Name: "Radio .* [a-z] 100% | ok"},
		{ID: "cjk", SourceID: "list", Number: "2", Name: "\u4e2d\u6587\u65b0\u95fb\u53f0"},
		{ID: "long", SourceID: "list", Number: "3", Name: long + " Tail"},
		{ID: "plain", SourceID: "list", Number: "4", Name: "Radio ok"},
	}, nil, nil)
	for search, want := range map[string][]string{
		".*": {"dot"}, "[a-z]": {"dot"}, "100%": {"dot"}, "|": {"dot"}, "radio": {"dot", "plain"},
		"\u65b0\u95fb": {"long", "cjk"}, "\u6587\u65b0": {"cjk"}, // the name that begins with it first
		"tail": nil, // past the 64 bytes of a name the index keeps
	} {
		if ids, _, _ := windowIDs(t, texts, ChannelQuery{Search: search}, ListPosition{}, 10); !slices.Equal(ids, want) {
			t.Errorf("%q: %v, want %v", search, ids, want)
		}
	}
}

// TestRecentSearchesAreBounded pins that a lineup keeps the results of its
// latest recentSearches searches and no more, the oldest going first.
func TestRecentSearchesAreBounded(t *testing.T) {
	l := manyChannels(1000)
	for i := range recentSearches + 3 {
		if _, _, _, err := l.listedWindow(ChannelQuery{Search: strconv.Itoa(i + 1)}, ListPosition{}, 5); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(l.base.search.recent); n != recentSearches {
		t.Fatalf("%d results kept, want %d", n, recentSearches)
	}
	if first := l.base.search.recent[0].key; first != "4" {
		t.Errorf("the oldest kept is %q, want the fourth search", first)
	}
}

// TestSearchesFindAccentsAside pins accent-insensitive search: "cafe"
// finds "Caf\u00e9" and "caf\u00e9" finds "Cafe"; within each rank, the channels that
// answer the search with its accents as typed come first; the marks of
// scripts other than Latin, Greek and Cyrillic are kept; and the cursor key
// of a search keeps its accents, since its ranking does.
func TestSearchesFindAccentsAside(t *testing.T) {
	l := buildLineup(viewer{}, []Channel{
		{ID: "accented", SourceID: "list", Number: "1", Name: "Caf\u00e9 Noir"},
		{ID: "plain", SourceID: "list", Number: "2", Name: "Cafe Bleu"},
		{ID: "inside", SourceID: "list", Number: "3", Name: "Le Caf\u00e9"},
		{ID: "nino", SourceID: "list", Number: "4", Name: "Ni\u00f1o TV", Callsign: "\u00d1"},
		{ID: "hindi", SourceID: "list", Number: "5", Name: "\u0915\u093f\u0924\u093e\u092c"},
	}, nil, nil)
	for search, want := range map[string][]string{
		"cafe":               {"plain", "accented", "inside"},
		"caf\u00e9":          {"accented", "plain", "inside"},
		"CAFE\u0301":         {"accented", "plain", "inside"},
		"nino":               {"nino"},
		"n":                  {"nino", "accented"},
		"\u0915\u093f\u0924": {"hindi"},
		"\u0915\u0924":       nil,                 // a Devanagari vowel sign is part of its letter
		"le cafe":            {"inside", "plain"}, // the name that begins with it first; "bleu" holds "le"
	} {
		if ids, _, _ := windowIDs(t, l, ChannelQuery{Search: search}, ListPosition{}, 10); !slices.Equal(ids, want) {
			t.Errorf("%q: %v, want %v", search, ids, want)
		}
	}
	if SearchKey("cafe") == SearchKey("caf\u00e9") {
		t.Error("two searches that rank differently share a cursor key")
	}
}

// TestAPageOpensAtAnyOffset pins a page opened at an offset: the channels of
// the list from there, a filter and a search applied first, and an offset
// at or past the list's end an empty page that still says where it was asked
// to open and how long the list is.
func TestAPageOpensAtAnyOffset(t *testing.T) {
	l := searchLineup(viewer{favorites: idSet([]string{"bbc2", "news"})})
	for _, c := range []struct {
		query  ChannelQuery
		offset int
		want   []string
		total  int
	}{
		{ChannelQuery{}, 2, []string{"late", "hid", "plus"}, 8},
		{ChannelQuery{Search: "1"}, 1, []string{"news", "late", "hid"}, 7},
		{ChannelQuery{FavoritesOnly: true}, 1, []string{"bbc2"}, 2},
		{ChannelQuery{}, 8, nil, 8},
		{ChannelQuery{}, 500, nil, 8},
		{ChannelQuery{Group: "UK"}, 9, nil, 2},
	} {
		page, offset, total, err := l.listedWindow(c.query, ListPosition{Offset: c.offset}, 3)
		if err != nil || !slices.Equal(channelIDs(page), c.want) || offset != c.offset || total != c.total {
			t.Errorf("%+v at %d: %v at %d of %d, %v; want %v at %d of %d", c.query, c.offset, channelIDs(page), offset, total, err,
				c.want, c.offset, c.total)
		}
	}
}

// TestASearchOfMarksAloneIsNoSearch pins that a word made of combining
// marks alone, which accents aside is nothing, matches no channel by
// itself: a search of such words is no search (every channel, in lineup
// order), and beside other words it is left out.
func TestASearchOfMarksAloneIsNoSearch(t *testing.T) {
	l := buildLineup(viewer{}, []Channel{
		{ID: "num1", SourceID: "list", Number: "1", Name: "Alpha"},
		{ID: "cafe", SourceID: "list", Number: "2", Name: "Café"},
		{ID: "unnum", SourceID: "list", Name: "Zulu"},
	}, nil, nil)
	for search, want := range map[string][]string{
		"́":       {"num1", "cafe", "unnum"},
		"́ ̈":     {"num1", "cafe", "unnum"},
		"alpha ́": {"num1"},
		"́ café":  {"cafe"},
	} {
		if ids, _, total := windowIDs(t, l, ChannelQuery{Search: search}, ListPosition{}, 10); !slices.Equal(ids, want) || total != len(want) {
			t.Errorf("%q: %v of %d, want %v", search, ids, total, want)
		}
	}
}

// TestASearchKeyLeavesOutMarksAlone pins that a search's key, which its
// cursors and kept ranking go by, leaves out the words of combining marks
// alone as the search does: a search of such words alone has the key of no
// search and may be sent with from_number.
func TestASearchKeyLeavesOutMarksAlone(t *testing.T) {
	if got := SearchKey("́ ̈"); got != "" {
		t.Errorf("the key of a search of marks alone is %q", got)
	}
	if SearchKey("alpha ́") != SearchKey("alpha") {
		t.Error("a word of marks alone changes a search's key")
	}
	if err := CheckList(ChannelQuery{Search: "́"}, ListPosition{FromNumber: "5"}); err != nil {
		t.Errorf("from_number with a search of marks alone: %v", err)
	}
}
