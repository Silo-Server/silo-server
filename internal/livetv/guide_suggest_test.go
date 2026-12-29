package livetv

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

func suggestKeys(got []GuideSuggestion) []string {
	out := make([]string, len(got))
	for i, s := range got {
		out[i] = fmt.Sprintf("%s/%s:%s", s.GuideSourceID, s.ChannelKey, s.Reason)
	}
	return out
}

func suggestionGuide() *GuideNames {
	return NewGuideNames("g1", []GuideChannel{
		{Key: "alphasports.test", DisplayNames: []string{"Alpha Sports"}},
		{Key: "alphasports2.test", DisplayNames: []string{"Alpha Sports 2"}},
		{Key: "alphasportsextra.test", DisplayNames: []string{"Alpha Sports Extra Plus"}},
		{Key: "alphanews.test", DisplayNames: []string{"Alpha News"}},
		{Key: "betasports.test", DisplayNames: []string{"Beta Sports"}},
		{Key: "harbor.test", DisplayNames: []string{"Harbor City"}},
	})
}

// TestGuideSuggestionsRankWhatResembles pins how a channel's guide
// suggestions are ranked: the guide channel its guide id names, then those
// with its very name, then those whose names resemble it by the matching
// rules, the fewest words apart first. The id's own guide channel is offered
// whatever its names: the playlist names it, and the administrator judges.
func TestGuideSuggestionsRankWhatResembles(t *testing.T) {
	guide := suggestionGuide()
	for _, tc := range []struct {
		name, id string
		limit    int
		want     []string
	}{
		{"Alpha Sports", "", 10, []string{"g1/alphasports.test:same_name", "g1/alphasports2.test:similar", "g1/alphasportsextra.test:similar"}},
		{"Alpha Sports HD", "", 10, []string{"g1/alphasports.test:similar", "g1/alphasports2.test:similar", "g1/alphasportsextra.test:similar"}},
		{"Alpha Sports", "HARBOR.test", 10, []string{"g1/harbor.test:guide_id", "g1/alphasports.test:same_name",
			"g1/alphasports2.test:similar", "g1/alphasportsextra.test:similar"}},
		{"Alpha Sports", "harbor.test", 2, []string{"g1/harbor.test:guide_id", "g1/alphasports.test:same_name"}},
		{"Harbor City", "harbor.test", 10, []string{"g1/harbor.test:guide_id"}},
	} {
		got := suggestKeys(SuggestGuideChannels(SuggestionFor{Name: tc.name, GuideID: tc.id}, tc.limit, guide))
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q (id %q, limit %d): %v, want %v", tc.name, tc.id, tc.limit, got, tc.want)
		}
	}
}

// TestGuideSuggestionsKeepTheMatchersRefusals pins that what the matcher
// refuses to call one channel is not offered either: numbers that disagree,
// a generic word shared and nothing else, a name in another script, a name
// of nothing.
func TestGuideSuggestionsKeepTheMatchersRefusals(t *testing.T) {
	guide := suggestionGuide()
	for _, tc := range []struct {
		name string
		want []string
	}{
		// "Alpha Sports 3" may be a feed of "Alpha Sports", never "Alpha Sports 2".
		{"Alpha Sports 3", []string{"g1/alphasports.test:similar", "g1/alphasportsextra.test:similar"}},
		// "Sports" and "News" are no evidence: "Beta News" is neither "Beta
		// Sports" nor "Alpha News".
		{"Beta News", nil},
		{"Sports", nil},
		{"Новости Города", nil},
		{"HD", nil},
	} {
		if got := suggestKeys(SuggestGuideChannels(SuggestionFor{Name: tc.name}, 10, guide)); !slices.Equal(got, tc.want) {
			t.Errorf("%q: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestNoSuggestionRestsOnALetterOrAFillerWord pins that a guide channel is
// not offered for one letter or a word like "up" it has in common with a
// longer name. A brand of two letters, or the number beside a letter, is
// enough, and one whose whole name is that short is still found by it.
func TestNoSuggestionRestsOnALetterOrAFillerWord(t *testing.T) {
	guide := NewGuideNames("g1", []GuideChannel{
		{Key: "a.test", DisplayNames: []string{"MX: A+"}},
		{Key: "q7.test", DisplayNames: []string{"Q 7"}},
		{Key: "qx.test", DisplayNames: []string{"QX"}},
		{Key: "qx11.test", DisplayNames: []string{"QX 11"}},
		{Key: "up.test", DisplayNames: []string{"UP"}},
		{Key: "city.test", DisplayNames: []string{"新聞"}},
	})
	for name, want := range map[string][]string{
		"A Lantern Winter Story (1965)": nil,
		"Q Harbor":                      nil,
		"Lantern 7 Q":                   {"g1/q7.test:similar"},
		"What Is Up Harbor":             nil,
		"UP HD":                         {"g1/up.test:similar"},
		"QX East":                       {"g1/qx.test:similar", "g1/qx11.test:similar"},
		"QX":                            {"g1/qx.test:same_name", "g1/qx11.test:similar"},
		"QX 11 Harbor City":             {"g1/qx11.test:similar", "g1/qx.test:similar"},
		"新聞 Extra":                      {"g1/city.test:similar"},
	} {
		if got := suggestKeys(SuggestGuideChannels(SuggestionFor{Name: name}, 10, guide)); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
}

// TestGuideSuggestionsSpanGuideSources pins that suggestions come from every
// guide source asked, ranked together, each guide channel once, and that a
// name two guide channels share, which the matcher gives to neither, offers
// both.
func TestGuideSuggestionsSpanGuideSources(t *testing.T) {
	first := []GuideChannel{
		{Key: "zed.east", DisplayNames: []string{"Zed Channel East"}},
		{Key: "zed.copy", DisplayNames: []string{"Zed Channel", "ZED CHANNEL HD", "Zed Channel"}},
	}
	second := []GuideChannel{{Key: "zed", DisplayNames: []string{"Zed Channel"}}, {Key: "other", DisplayNames: []string{"Other"}}}
	got := suggestKeys(SuggestGuideChannels(SuggestionFor{Name: "Zed Channel"}, 10, NewGuideNames("g1", first), NewGuideNames("g2", second)))
	want := []string{"g1/zed.copy:same_name", "g2/zed:same_name", "g1/zed.east:similar"}
	if !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	shared := append(slices.Clone(first), GuideChannel{Key: "zed.again", DisplayNames: []string{"Zed Channel"}})
	if m := MatchGuide("g1", []MappableChannel{{ID: "c", Name: "Zed Channel"}}, shared); m["c"].Match.Matched() {
		t.Fatalf("the matcher matched a name two guide channels share: %+v", m["c"])
	}
	got = suggestKeys(SuggestGuideChannels(SuggestionFor{Name: "Zed Channel"}, 10, NewGuideNames("g1", shared)))
	want = []string{"g1/zed.again:same_name", "g1/zed.copy:same_name", "g1/zed.east:similar"}
	if !slices.Equal(got, want) {
		t.Fatalf("shared name: %v, want %v", got, want)
	}
}

// TestGuideSuggestionsAgreeWithTheResemblanceTable runs every row of the
// resemblance table, its guide channel stored as a refresh stores it, with
// its declarations: a name is offered the row's guide channel exactly when
// the matcher would keep it on that guide channel for its name (it
// resembles an offer that is not a stray's, and the guide channel is not
// one declared for unrelated channels), so every name the table loses for
// its name is not offered. The guide channel sits among unrelated ones and
// is found through the index: with few channels, or a scan of them all, a
// kind of resemblance candidateKeys leaves out would go unseen.
func TestGuideSuggestionsAgreeWithTheResemblanceTable(t *testing.T) {
	refused := 0
	var others []GuideChannel
	for i, name := range distinctNames(256, "Unrelated%s Filler") {
		others = append(others, GuideChannel{Key: fmt.Sprintf("unrelated%d.test", i), DisplayNames: []string{name}})
	}
	for _, row := range resemblanceTable() {
		g := GuideChannel{Key: row.key, DisplayNames: row.names, Declarations: 1, Declared: row.names[:min(1, len(row.names))]}
		if row.declared() {
			g.Declarations, g.Declared = len(row.names), row.names
		}
		guide := NewGuideNames("g1", append([]GuideChannel{g}, others...))
		if guide.buckets == nil {
			guide.indexCandidates(math.MaxInt64)
		}
		if guide.buckets == nil {
			t.Fatalf("%s: did not exercise the guide index", row.name)
		}
		d := readDeclarations(g)
		offered, stray := guideOffers(g, d)
		// Check full keys before reducing them to bucket numbers. A collision
		// could otherwise let the lookup pass even with a missing key.
		keys := make(map[uint64]bool)
		for i, offer := range offered {
			if !stray[i] {
				candidateKeys(offer, false, func(key uint64) { keys[key] = true })
			}
		}
		var wrong []string
		for _, name := range append(append([]string(nil), row.keep...), row.lose...) {
			query := parseName(name)
			keeps := !d.ambiguous && judge(query, offered, stray).resembles
			if keeps {
				overlap := false
				candidateKeys(query, true, func(key uint64) { overlap = overlap || keys[key] })
				if !overlap {
					t.Errorf("%s: no candidate key for %q", row.name, name)
				}
			}
			got := SuggestGuideChannels(SuggestionFor{Name: name}, 10, guide)
			if (len(got) > 0) != keeps {
				wrong = append(wrong, fmt.Sprintf("%q offered %v, kept for its name %v", name, suggestKeys(got), keeps))
			}
			if !keeps && slices.Contains(row.lose, name) {
				refused++
			}
		}
		if len(wrong) > 0 {
			t.Errorf("%s: %s", row.name, strings.Join(wrong, "; "))
		}
	}
	if refused < 80 {
		t.Fatalf("only %d of the table's lost names are refused for their names", refused)
	}
}

// TestASharedGuideIDIsShownAsSharedNotOffered pins that the guide channel a
// channel's guide id names is no one-click offer when matching refused it
// (the channel is shared_id: the id is stamped onto unrelated channels), or
// when the guide declared it for unrelated channels: it comes last, as
// shared, behind the guide channels its name finds.
func TestASharedGuideIDIsShownAsSharedNotOffered(t *testing.T) {
	guide := NewGuideNames("g1", []GuideChannel{
		{Key: "alphasports.test", DisplayNames: []string{"Alpha Sports"}},
		{Key: "stamped.test", DisplayNames: []string{"Toon Town", "Valley Sports"}, Declarations: 2, Declared: []string{"Toon Town", "Valley Sports"}},
		{Key: "harbor.test", DisplayNames: []string{"Harbor City"}},
	})
	for _, tc := range []struct {
		c    SuggestionFor
		want []string
	}{
		{SuggestionFor{Name: "Alpha Sports", GuideID: "harbor.test", SharedIn: "g1"},
			[]string{"g1/alphasports.test:same_name", "g1/harbor.test:shared_guide_id"}},
		{SuggestionFor{Name: "Alpha Sports", GuideID: "harbor.test"},
			[]string{"g1/harbor.test:guide_id", "g1/alphasports.test:same_name"}},
		// Declared for unrelated channels: not offered by name, and its id
		// is shared.
		{SuggestionFor{Name: "Toon Town"}, nil},
		{SuggestionFor{Name: "Toon Town", GuideID: "stamped.test"}, []string{"g1/stamped.test:shared_guide_id"}},
	} {
		got := SuggestGuideChannels(tc.c, 10, guide)
		if !slices.Equal(suggestKeys(got), tc.want) {
			t.Errorf("%+v: %v, want %v", tc.c, suggestKeys(got), tc.want)
		}
	}
}

// TestSuggestionsAreRankedByTheNameThatResembles pins that how close a
// guide channel is counts only its names that resemble the channel's: a
// short name of another channel's does not lift it.
func TestSuggestionsAreRankedByTheNameThatResembles(t *testing.T) {
	guide := NewGuideNames("g1", []GuideChannel{
		{Key: "long.test", DisplayNames: []string{"Alpha Sports Prime Network Classic Gold", "Beta Sports"}},
		{Key: "close.test", DisplayNames: []string{"Alpha Sports Prime Network Gold"}},
	})
	got := suggestKeys(SuggestGuideChannels(SuggestionFor{Name: "Alpha Sports"}, 10, guide))
	if want := []string{"g1/close.test:similar", "g1/long.test:similar"}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

// TestAStrayNameIsNotOfferedByName pins that a stray declaration's name (a
// channel stamped onto a family's id) is no exact-name offer of the family's
// guide channel either: resemblance passes it over, and so does the name.
func TestAStrayNameIsNotOfferedByName(t *testing.T) {
	declared := []string{"Alpha Sports", "Alpha Sports HD", "Alpha Sports SD", "PokerZone"}
	guide := NewGuideNames("g1", []GuideChannel{{Key: "alpha.test", DisplayNames: declared, Declarations: 4, Declared: declared}})
	if got := suggestKeys(SuggestGuideChannels(SuggestionFor{Name: "PokerZone"}, 10, guide)); len(got) != 0 {
		t.Fatalf("a stray's name: %v, want nothing", got)
	}
	if got := suggestKeys(SuggestGuideChannels(SuggestionFor{Name: "Alpha Sports HD"}, 10, guide)); !slices.Equal(got, []string{"g1/alpha.test:same_name"}) {
		t.Fatalf("a family name: %v", got)
	}
}

// A guide id matching refused on one guide source (shared_id there) is
// shared only on that source: another source whose channel on the id
// carries the channel's name still offers it.
func TestASharedGuideIDIsSharedOnlyWhereMatchingRefusedIt(t *testing.T) {
	g1 := NewGuideNames("g1", []GuideChannel{{Key: "harbor.test", DisplayNames: []string{"Harbor City"}}})
	g2 := NewGuideNames("g2", []GuideChannel{{Key: "harbor.test", DisplayNames: []string{"Alpha Sports"}}})
	got := suggestKeys(SuggestGuideChannels(SuggestionFor{Name: "Alpha Sports", GuideID: "harbor.test", SharedIn: "g1"}, 10, g1, g2))
	if want := []string{"g2/harbor.test:guide_id", "g1/harbor.test:shared_guide_id"}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

// A channel alone on a guide id whose name resembles only the guide's stray
// declarations is refused by matching, so its id is shown as shared, not
// offered, whatever the channel's stored match says.
func TestAGuideIDOnlyAStrayResemblesIsShared(t *testing.T) {
	declared := []string{"Alpha Sports", "Alpha Sports HD", "Alpha Sports SD", "PokerZone"}
	guide := NewGuideNames("g1", []GuideChannel{{Key: "alpha.test", DisplayNames: declared, Declarations: 4, Declared: declared}})
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"PokerZone", []string{"g1/alpha.test:shared_guide_id"}},
		{"Alpha Sports HD", []string{"g1/alpha.test:guide_id"}},
	} {
		if got := suggestKeys(SuggestGuideChannels(SuggestionFor{Name: tc.name, GuideID: "alpha.test"}, 10, guide)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Looking up one channel should not build two temporary strings for every
// other channel in a guide. Use names with words and no channel numbers.
func TestGuideSuggestionAllocationBudget(t *testing.T) {
	channels := []GuideChannel{{Key: "harbor", DisplayNames: []string{"Harbor Music"}}}
	for i := range 256 {
		key := fmt.Sprintf("station%d", i)
		channels = append(channels, GuideChannel{Key: key, DisplayNames: []string{"River Valley " + key}})
	}
	guide := NewGuideNames("guide", channels)
	allocs := testing.AllocsPerRun(10, func() {
		got := SuggestGuideChannels(SuggestionFor{Name: "Harbor Music HD"}, 5, guide)
		if len(got) != 1 || got[0].ChannelKey != "harbor" || got[0].Reason != GuideSuggestedBySimilarName {
			t.Fatalf("unexpected guide suggestions %v", got)
		}
	})
	if allocs > 80 {
		t.Fatalf("one guide lookup allocated %.0f times, want at most 80", allocs)
	}
}
