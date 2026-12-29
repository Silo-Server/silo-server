package tv

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func filterOf(scope string, rules ...catalog.QueryRule) *catalog.QueryDefinition {
	return &catalog.QueryDefinition{MediaScope: scope, Match: "all", Groups: []catalog.QueryGroup{{Match: "all", Rules: rules}}}
}

// TestNormalizeContentRefusesPerViewerFields pins that a channel's filter
// takes no field that is different for each viewer, and that the refusal
// names the rule and the field.
func TestNormalizeContentRefusesPerViewerFields(t *testing.T) {
	for field, value := range map[string]any{"watched": true, "favorited": true, "in_watchlist": true, "in_progress": true, "last_watched": "30d"} {
		op := "is"
		if field == "last_watched" {
			op = "in_last"
		}
		_, err := NormalizeContent(Content{Filter: filterOf(ScopeBoth,
			catalog.QueryRule{Field: "genre", Op: "is", Value: "Comedy"}, catalog.QueryRule{Field: field, Op: op, Value: value})})
		refused, ok := errors.AsType[*FieldError](err)
		if !ok || refused.Field != "filter.groups[0].rules[1].field" || !strings.HasPrefix(refused.Detail, field+" is different for each viewer") {
			t.Errorf("a rule on %s: %v, want it refused at filter.groups[0].rules[1].field, named", field, err)
		}
	}
	// A sort is refused whole, a per-viewer one with it.
	sorted := filterOf(ScopeBoth, catalog.QueryRule{Field: "genre", Op: "is", Value: "Comedy"})
	sorted.Sort = catalog.QuerySort{Field: "date_viewed", Order: "desc"}
	if _, err := NormalizeContent(Content{Filter: sorted}); err == nil {
		t.Error("a filter with a per-viewer sort was accepted")
	}
}

func TestNormalizeContentValidates(t *testing.T) {
	comedy := catalog.QueryRule{Field: "genre", Op: "is", Value: "Comedy"}
	many := make([]string, MaxContentSeries+1)
	for i := range many {
		many[i] = "series-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	limit := 5
	limited := filterOf(ScopeBoth, comedy)
	limited.Limit = &limit
	for name, tc := range map[string]struct {
		content Content
		field   string
	}{
		"sources match":   {Content{Sources: ContentSources{Match: "most", SeriesIDs: []string{"a"}}}, "sources.match"},
		"repeated series": {Content{Sources: ContentSources{SeriesIDs: []string{"a", "a"}}}, "sources.series_ids"},
		"too many series": {Content{Sources: ContentSources{SeriesIDs: many}}, "sources.series_ids"},
		"empty id":        {Content{Sources: ContentSources{LibraryCollectionIDs: []string{""}}}, "sources.library_collection_ids"},
		"scope":           {Content{Filter: filterOf("episode", comedy)}, "filter.media_scope"},
		"library id":      {Content{Filter: &catalog.QueryDefinition{LibraryIDs: []int{0}}}, "filter.library_ids"},
		"limit":           {Content{Filter: limited}, "filter"},
		"unknown field":   {Content{Filter: filterOf(ScopeBoth, catalog.QueryRule{Field: "mood", Op: "is", Value: "x"})}, "filter.groups[0].rules[0]"},
		"op of the field": {Content{Filter: filterOf(ScopeBoth, catalog.QueryRule{Field: "genre", Op: "gt", Value: "x"})}, "filter.groups[0].rules[0]"},
	} {
		_, err := NormalizeContent(tc.content)
		if refused, ok := errors.AsType[*FieldError](err); !ok || !strings.HasPrefix(refused.Field, tc.field) {
			t.Errorf("%s: %v, want a refusal at %s", name, err, tc.field)
		}
	}
	got, err := NormalizeContent(Content{Sources: ContentSources{Match: "any", SeriesIDs: []string{"a"}},
		Filter: filterOf("", catalog.QueryRule{Field: "genre", Op: "is_not", Value: "Horror"})})
	if err != nil || got.Sources.Match != "" || got.Scope() != ScopeBoth || got.IsEmpty() {
		t.Fatalf("a valid content = %+v, %v", got, err)
	}
	if !(Content{}).IsEmpty() || !(Content{Filter: &catalog.QueryDefinition{MediaScope: ScopeMovies}}).IsEmpty() {
		t.Error("content that names no source, library or rule is not empty")
	}
}

// TestRuleContentReadsBothShapes pins that a rule stored before sources and
// filter is still read as the selector it is, and what it means in the new
// shape; and that content survives being stored.
func TestRuleContentReadsBothShapes(t *testing.T) {
	stored, err := ParseRuleContent(json.RawMessage(`{"library_ids": [3], "genres": ["Comedy", "Drama"], "series_id": "s", "library_collection_id": "c"}`))
	if err != nil || stored.Legacy == nil || stored.Legacy.SeriesID != "s" {
		t.Fatalf("a stored selector = %+v, %v", stored, err)
	}
	c := stored.Content
	if c.Sources.Match != "all" || !slices.Equal(c.Sources.SeriesIDs, []string{"s"}) || !slices.Equal(c.Sources.LibraryCollectionIDs, []string{"c"}) ||
		!slices.Equal(c.LibraryIDs(), []int{3}) || len(c.Filter.Groups) != 1 || c.Filter.Groups[0].Match != "any" || len(c.Filter.Groups[0].Rules) != 2 {
		t.Fatalf("the selector as content = %+v / %+v", c.Sources, c.Filter)
	}
	if _, err := NormalizeContent(c); err != nil {
		t.Fatalf("the selector as content does not validate: %v", err)
	}
	content, err := NormalizeContent(Content{Sources: ContentSources{LibraryCollectionIDs: []string{"c1", "c2"}},
		Filter: filterOf(ScopeMovies, catalog.QueryRule{Field: "year", Op: "between", Value: []any{float64(1980), float64(1989)}})})
	if err != nil {
		t.Fatal(err)
	}
	read, err := ParseRuleContent(MarshalContent(content))
	if err != nil || read.Legacy != nil || !slices.Equal(read.Content.Sources.LibraryCollectionIDs, []string{"c1", "c2"}) ||
		read.Content.Scope() != ScopeMovies || len(read.Content.Filter.Groups) != 1 {
		t.Fatalf("stored content read back = %+v, %v", read, err)
	}
	if _, err := ParseRuleContent(json.RawMessage(`{"version": 3}`)); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("content of a later version: %v, want refused", err)
	}
	if empty, err := ParseRuleContent(json.RawMessage(`{}`)); err != nil || !empty.IsEmpty() {
		t.Errorf("an empty stored selector = %+v, %v", empty, err)
	}
}

func TestSelectorGenreLimits(t *testing.T) {
	for _, n := range []int{30, 31, 50, 51} {
		genres := make([]string, n)
		for i := range genres {
			genres[i] = "Genre " + strconv.Itoa(i)
		}
		content := Selector{Genres: genres}.Content()
		stored, err := ParseRuleContent(MarshalContent(content))
		if n > 50 {
			if !errors.Is(err, ErrInvalidInput) {
				t.Errorf("%d genres: want a refusal, got %v", n, err)
			}
			continue
		}
		if err != nil || len(stored.Content.Filter.Groups[0].Rules) != n {
			t.Errorf("%d genres failed to round trip: %v", n, err)
		}
		content.Filter.Groups[0].Rules[0].Op = "is_not"
		if _, err := NormalizeContent(content); (err == nil) != (n <= 30) {
			t.Errorf("%d mixed rules: %v, want a limit of 30", n, err)
		}
	}
}

// TestShuffleShowsKeepsEpisodeOrder pins the order that shuffles titles and
// keeps a series in order, over three series of unequal length, a series
// with specials, and movies: every file plays once a pass; each series'
// episodes come in season and episode order with its specials last; a series
// comes up one episode at a time when another has something to play between;
// no series runs out early (its last episode falls in the pass's last
// stretch); and the seed fixes the order.
func TestShuffleShowsKeepsEpisodeOrder(t *testing.T) {
	var candidates []Candidate
	id := 0
	add := func(item string, season, number int) {
		id++
		candidates = append(candidates, Candidate{FileID: id, Duration: 30 * time.Minute, ItemID: item, SeasonNumber: &season, EpisodeNumber: &number})
	}
	lengths := map[string]int{"long": 24, "middle": 9, "short": 3}
	for item, n := range lengths {
		for e := 1; e <= n; e++ {
			add(item, 1+(e-1)/12, 1+(e-1)%12)
		}
	}
	add("short", 0, 1) // a special
	lengths["short"]++
	for i := range 6 {
		id++
		candidates = append(candidates, Candidate{FileID: id, Duration: 90 * time.Minute, ItemID: "movie-" + string(rune('a'+i))})
	}
	order := func(seed int64) []Candidate {
		shuffled := slices.Clone(candidates)
		slices.Reverse(shuffled)
		return orderCandidates(Rule{Ordering: RuleOrderingShuffleShows, Seed: seed}, shuffled)
	}
	pass := order(7)
	if len(pass) != len(candidates) {
		t.Fatalf("a pass has %d files, want each of %d once", len(pass), len(candidates))
	}
	seen := map[int]bool{}
	last := map[string]Candidate{}
	lastAt := map[string]int{}
	back := 0
	for i, c := range pass {
		if seen[c.FileID] {
			t.Fatalf("file %d plays twice in a pass", c.FileID)
		}
		seen[c.FileID] = true
		if !c.IsEpisode() {
			continue
		}
		if prev, ok := last[c.ItemID]; ok && compareEpisodes(prev, c) >= 0 {
			t.Fatalf("%s plays S%dE%d after S%dE%d", c.ItemID, *c.SeasonNumber, *c.EpisodeNumber, *prev.SeasonNumber, *prev.EpisodeNumber)
		}
		if i > 0 && pass[i-1].ItemID == c.ItemID {
			back++
		}
		last[c.ItemID], lastAt[c.ItemID] = c, i
	}
	if special := last["short"]; *special.SeasonNumber != 0 {
		t.Errorf("the special of short is not its last episode of the pass: S%dE%d is", *special.SeasonNumber, *special.EpisodeNumber)
	}
	for item, n := range lengths {
		// The last of n episodes is placed in the pass's last 1/n.
		if earliest := len(pass) - len(pass)/n - 1; lastAt[item] < earliest {
			t.Errorf("%s ends at place %d of %d, before %d: it ran out early", item, lastAt[item], len(pass), earliest)
		}
	}
	// 24 of 43 files are of one series, so some of its episodes must follow
	// one another; the shorter series never do.
	if back > 12 {
		t.Errorf("%d episodes follow one of their own series; the series are not spread", back)
	}
	fileIDs := func(files []Candidate) []int {
		ids := make([]int, len(files))
		for i, c := range files {
			ids[i] = c.FileID
		}
		return ids
	}
	if !slices.Equal(fileIDs(order(7)), fileIDs(pass)) {
		t.Error("the same seed gave another order")
	}
	if slices.Equal(fileIDs(order(8)), fileIDs(pass)) {
		t.Error("another seed gave the same order")
	}
	// A title leaving the selection leaves the others' order as it was.
	without := slices.DeleteFunc(slices.Clone(candidates), func(c Candidate) bool { return c.ItemID == "middle" })
	rest := slices.DeleteFunc(slices.Clone(pass), func(c Candidate) bool { return c.ItemID == "middle" })
	if got := orderCandidates(Rule{Ordering: RuleOrderingShuffleShows, Seed: 7}, without); !slices.Equal(fileIDs(got), fileIDs(rest)) {
		t.Error("a series leaving the selection reordered the others")
	}
}

// TestOrderingsByDateAndList pins newest first as the reverse of oldest
// first among dated files, and a collection's own order.
func TestOrderingsByDateAndList(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2020, 1, d, 0, 0, 0, 0, time.UTC) }
	one, two := 1, 2
	candidates := []Candidate{
		{FileID: 1, Duration: time.Hour, ItemID: "b", AiredAt: day(5), ListRank: 2},
		{FileID: 2, Duration: time.Hour, ItemID: "a", AiredAt: day(9), ListRank: 0},
		{FileID: 3, Duration: time.Hour, ItemID: "show", AiredAt: day(1), ListRank: 1, SeasonNumber: &one, EpisodeNumber: &two},
		{FileID: 4, Duration: time.Hour, ItemID: "show", AiredAt: day(2), ListRank: 1, SeasonNumber: &one, EpisodeNumber: &one},
	}
	for ordering, want := range map[RuleOrdering][]int{
		RuleOrderingOldest:     {3, 4, 1, 2},
		RuleOrderingNewest:     {2, 1, 4, 3},
		RuleOrderingCollection: {2, 4, 3, 1}, // the list's order, a series' episodes in theirs
	} {
		var got []int
		for _, c := range orderCandidates(Rule{Ordering: ordering}, slices.Clone(candidates)) {
			got = append(got, c.FileID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s order = %v, want %v", ordering, got, want)
		}
	}
	if got, ok := ParseRuleOrdering("aired"); !ok || got != RuleOrderingOldest {
		t.Errorf(`ParseRuleOrdering("aired") = %q, %t`, got, ok)
	}
	if _, ok := ParseRuleOrdering("random"); ok {
		t.Error("an unknown ordering was read")
	}
}

func TestNextChannelNumber(t *testing.T) {
	for _, c := range []struct {
		scheduled, live []string
		from            int
		want            string
	}{
		{want: "1"},
		{scheduled: []string{"1"}, want: "2"},
		{scheduled: []string{"5.1", "12", "7"}, want: "13"},
		{scheduled: []string{"5.9", "news", "2a"}, want: "6"},
		{live: []string{"100", "7000"}, want: "1"},
		{scheduled: []string{"1", "9"}, live: []string{"10", "11.2", "12-1", "100"}, want: "13"},
		{scheduled: []string{"1", "9"}, live: []string{"40", "42"}, from: 40, want: "41"},
		{scheduled: []string{"1", "200"}, from: 20, want: "20"},
		// Sixteen digits are numbers like any other, compared by value.
		{scheduled: []string{"1000000000000000", "999999999999999"}, want: "1000000000000001"},
		{scheduled: []string{"9999999999999998"}, want: "9999999999999999"},
		{scheduled: []string{"9999999999999998"}, live: []string{"9999999999999999"}, want: ""},
		{scheduled: []string{"9999999999999999", "100"}, want: ""},
		// More digits than a number may have name no number.
		{scheduled: []string{"100", "99999999999999999999"}, want: "101"},
	} {
		used := &NumbersInUse{given: map[string]struct{}{}, whole: map[int64]struct{}{}}
		for _, number := range c.scheduled {
			used.add(number, true)
		}
		for _, number := range c.live {
			used.add(number, false)
		}
		if got := used.Next(c.from); got != c.want {
			t.Errorf("scheduled %q, live %q, from %d: %q, want %q", c.scheduled, c.live, c.from, got, c.want)
		}
	}
}
