package livetv

import (
	"fmt"
	"strings"
	"testing"
)

func splitWords(s string) []string { return strings.Fields(s) }

// sharedGuide is one guide channel, "kids.example" named "Toon Town", that
// the lineups below stamp onto their channels.
var sharedGuide = []GuideChannel{
	{Key: "kids.example", DisplayNames: []string{"Toon Town"}},
	{Key: "alone.example", DisplayNames: []string{"Alone"}},
}

func matchesOf(t *testing.T, channels []MappableChannel, guide []GuideChannel) map[string]GuideMapping {
	t.Helper()
	return MatchGuide("g1", channels, guide)
}

// Five copies of one channel (quality, backup, a feed an hour later, a
// region) sharing its guide id all keep their match by id.
func TestVariantsOfOneChannelKeepASharedGuideID(t *testing.T) {
	var channels []MappableChannel
	for i, name := range []string{"Toon Town", "UK: Toon Town HD", "Toon Town FHD (backup)", "|US| TOON TOWN +1", "Toon-Town [East] 2"} {
		channels = append(channels, MappableChannel{ID: fmt.Sprint("c", i), SourceID: "s1", GuideID: "kids.example", Name: name})
	}
	for id, m := range matchesOf(t, channels, sharedGuide) {
		if m.Match != GuideMatchID || m.ChannelKey != "kids.example" {
			t.Errorf("%s: %s %q, want its guide id kept", id, m.Match, m.ChannelKey)
		}
	}
}

// Twenty unrelated channels stamped with one guide id all lose it: none is
// matched to anything else, and each says why.
func TestUnrelatedChannelsLoseASharedGuideID(t *testing.T) {
	var channels []MappableChannel
	for i := range 20 {
		channels = append(channels, MappableChannel{ID: fmt.Sprint("c", i), SourceID: "s1", GuideID: "kids.example",
			Name: fmt.Sprintf("Metro News %d", i)})
	}
	// Names that would match a guide channel by name are not matched by
	// name instead.
	channels[3].Name = "Alone"
	for id, m := range matchesOf(t, channels, sharedGuide) {
		if m.Match != GuideMatchSharedID {
			t.Errorf("%s: %s %q, want shared_id", id, m.Match, m.ChannelKey)
		}
	}
}

// A mixed set keeps only the channels that resemble the guide channel.
func TestAMixedSetKeepsOnlyTheResemblingChannels(t *testing.T) {
	channels := []MappableChannel{
		{ID: "a", SourceID: "s1", GuideID: "kids.example", Name: "Toon Town HD"},
		{ID: "b", SourceID: "s1", GuideID: "kids.example", Name: "FR: Toon Town"},
		{ID: "c", SourceID: "s1", GuideID: "kids.example", Name: "Harbor City Evening News"},
		{ID: "d", SourceID: "s1", GuideID: "kids.example", Name: "Valley Sports 2"},
	}
	got := matchesOf(t, channels, sharedGuide)
	for id, want := range map[string]GuideMatch{"a": GuideMatchID, "b": GuideMatchID, "c": GuideMatchSharedID, "d": GuideMatchSharedID} {
		if got[id].Match != want {
			t.Errorf("%s (%q): %s, want %s", id, channels[map[string]int{"a": 0, "b": 1, "c": 2, "d": 3}[id]].Name, got[id].Match, want)
		}
	}
}

// A guide id one channel of a source uses is trusted as before, whatever
// its name; so is the same id on one channel of each of two sources.
func TestAGuideIDOneChannelUsesIsTrusted(t *testing.T) {
	channels := []MappableChannel{
		{ID: "a", SourceID: "s1", GuideID: "kids.example", Name: "Harbor City Evening News"},
		{ID: "b", SourceID: "s2", GuideID: "kids.example", Name: "Valley Sports"},
	}
	for id, m := range matchesOf(t, channels, sharedGuide) {
		if m.Match != GuideMatchID {
			t.Errorf("%s: %s, want its guide id trusted", id, m.Match)
		}
	}
}

// An administrator's mapping is never touched, and does not count towards
// a shared id: one automatic channel beside an override is trusted.
func TestAHandMappingIsNeverTouchedByTheSharedRule(t *testing.T) {
	override := GuideMapping{GuideSourceID: "g1", ChannelKey: "kids.example", Match: GuideMatchOverride}
	channels := []MappableChannel{
		{ID: "hand", SourceID: "s1", GuideID: "kids.example", Name: "Harbor City Evening News", Current: override},
		{ID: "off", SourceID: "s1", GuideID: "kids.example", Name: "Valley Sports", Current: GuideMapping{Match: GuideMatchOff}},
		{ID: "auto", SourceID: "s1", GuideID: "kids.example", Name: "Metro Weather"},
	}
	got := matchesOf(t, channels, sharedGuide)
	if got["hand"] != override || got["off"].Match != GuideMatchOff || got["auto"].Match != GuideMatchID {
		t.Errorf("mappings: %+v", got)
	}
}

// A guide channel with no display name is judged by its id ("Toon.Town.us"
// reads as the words toon and town); with neither name nor a readable id,
// the channels sharing it keep it only where most of them are copies of
// one channel.
func TestAGuideChannelWithNoDisplayName(t *testing.T) {
	guide := []GuideChannel{{Key: "ToonTown.us"}, {Key: "48213"}}
	channels := []MappableChannel{
		{ID: "id-a", SourceID: "s1", GuideID: "ToonTown.us", Name: "Toon Town HD"},
		{ID: "id-b", SourceID: "s1", GuideID: "ToonTown.us", Name: "Harbor City News"},
		{ID: "num-a", SourceID: "s1", GuideID: "48213", Name: "Valley Sports"},
		{ID: "num-b", SourceID: "s1", GuideID: "48213", Name: "Valley Sports HD"},
		{ID: "num-c", SourceID: "s1", GuideID: "48213", Name: "Valley Sports backup"},
		{ID: "num-d", SourceID: "s1", GuideID: "48213", Name: "Metro Weather"},
	}
	got := matchesOf(t, channels, guide)
	for id, want := range map[string]GuideMatch{
		"id-a": GuideMatchID, "id-b": GuideMatchSharedID,
		"num-a": GuideMatchID, "num-b": GuideMatchID, "num-c": GuideMatchID, "num-d": GuideMatchSharedID,
	} {
		if got[id].Match != want {
			t.Errorf("%s: %s, want %s", id, got[id].Match, want)
		}
	}
}

// Names in a script the guide does not write in cannot be compared by
// their words: they keep the id. Names in the same script are compared, accents
// and case aside.
func TestNamesInOtherScripts(t *testing.T) {
	guide := []GuideChannel{
		{Key: "latin.example", DisplayNames: []string{"Ciné Étoile"}},
		{Key: "cyr.example", DisplayNames: []string{"Новости Города"}},
	}
	channels := []MappableChannel{
		{ID: "han-a", SourceID: "s1", GuideID: "latin.example", Name: "星光电影"},
		{ID: "han-b", SourceID: "s1", GuideID: "latin.example", Name: "星光电影 HD"},
		{ID: "accents", SourceID: "s1", GuideID: "latin.example", Name: "CINE ETOILE"},
		{ID: "cyr-a", SourceID: "s1", GuideID: "cyr.example", Name: "Новости города HD"},
		{ID: "cyr-b", SourceID: "s1", GuideID: "cyr.example", Name: "Спорт Плюс"},
	}
	got := matchesOf(t, channels, guide)
	for id, want := range map[string]GuideMatch{
		"han-a": GuideMatchID, "han-b": GuideMatchID, "accents": GuideMatchID,
		"cyr-a": GuideMatchID, "cyr-b": GuideMatchSharedID,
	} {
		if got[id].Match != want {
			t.Errorf("%s: %s, want %s", id, got[id].Match, want)
		}
	}
}

// The same inputs give the same mappings, whatever order the lineup and
// the guide come in.
func TestTheSharedRuleIsStable(t *testing.T) {
	channels := []MappableChannel{
		{ID: "a", SourceID: "s1", GuideID: "kids.example", Name: "Toon Town HD"},
		{ID: "b", SourceID: "s1", GuideID: "kids.example", Name: "Harbor City News"},
		{ID: "c", SourceID: "s1", GuideID: "kids.example", Name: "Toon Town"},
	}
	first := matchesOf(t, channels, sharedGuide)
	if first["a"].Match != GuideMatchID || first["b"].Match != GuideMatchSharedID || first["c"].Match != GuideMatchID {
		t.Fatalf("mappings: %+v", first)
	}
	reversed := []MappableChannel{channels[2], channels[1], channels[0]}
	second := matchesOf(t, reversed, []GuideChannel{sharedGuide[1], sharedGuide[0]})
	for id := range first {
		if first[id] != second[id] {
			t.Errorf("%s: %+v then %+v", id, first[id], second[id])
		}
	}
}

// What resemblance reads of a name.
func TestGuideNameWords(t *testing.T) {
	for name, want := range map[string]string{
		"UK: Toon Town HD":            "toon town",
		"|US| TOON TOWN +1":           "toon town",
		"Toon-Town [East] (backup) 2": "toon town",
		"Ciné Étoile FHD":             "cine etoile",
		"Channel 4":                   "",
		"ToonTown.us":                 "toontown us",
		"FX HD":                       "fx",
		"The Toon Town Channel HEVC":  "toon town",
	} {
		if got := parseName(name).words; fmt.Sprint(got) != fmt.Sprint(splitWords(want)) {
			t.Errorf("%q: %v, want %v", name, got, splitWords(want))
		}
	}
}

// A channel the last refresh of its source no longer listed does not make
// an id shared: a provider that drops the channels it stamped the id onto
// gives the channel left back its guide.
func TestAnAbsentChannelDoesNotMakeAnIDShared(t *testing.T) {
	channels := []MappableChannel{
		{ID: "listed", SourceID: "s1", GuideID: "kids.example", Name: "Harbor City News"},
		{ID: "gone", SourceID: "s1", GuideID: "kids.example", Name: "Valley Sports", Absent: true},
	}
	got := matchesOf(t, channels, sharedGuide)
	if got["listed"].Match != GuideMatchID {
		t.Errorf("the listed channel: %s, want its guide id trusted", got["listed"].Match)
	}
}

// A short name is a name: copies of a two-letter channel sharing its
// guide id keep it, and an unrelated name beside them does not.
func TestShortNamesKeepASharedGuideID(t *testing.T) {
	guide := []GuideChannel{{Key: "zx.us", DisplayNames: []string{"ZX"}}, {Key: "q7.uk"}}
	channels := []MappableChannel{
		{ID: "fx", SourceID: "s1", GuideID: "zx.us", Name: "ZX"},
		{ID: "fx-hd", SourceID: "s1", GuideID: "zx.us", Name: "US: ZX HD"},
		{ID: "other", SourceID: "s1", GuideID: "zx.us", Name: "Harbor City News"},
		{ID: "e4", SourceID: "s1", GuideID: "q7.uk", Name: "Q7"},
		{ID: "e4-plus", SourceID: "s1", GuideID: "q7.uk", Name: "Q7 +1"},
	}
	got := matchesOf(t, channels, guide)
	for id, want := range map[string]GuideMatch{
		"fx": GuideMatchID, "fx-hd": GuideMatchID, "other": GuideMatchSharedID, "e4": GuideMatchID, "e4-plus": GuideMatchID,
	} {
		if got[id].Match != want {
			t.Errorf("%s: %s, want %s", id, got[id].Match, want)
		}
	}
}

// A channel its source has not listed for a week, left shared_id by an
// earlier refresh, stays shared_id while it is absent: it is not given the
// id back because the others no longer count.
func TestALongAbsentSharedChannelStaysShared(t *testing.T) {
	was := GuideMapping{GuideSourceID: "g1", ChannelKey: "kids.example", Match: GuideMatchSharedID, Placeholder: 3600e9}
	channels := []MappableChannel{
		{ID: "gone", SourceID: "s1", GuideID: "kids.example", Name: "Valley Sports", Absent: true, Current: was},
		{ID: "listed", SourceID: "s1", GuideID: "kids.example", Name: "Harbor City News"},
	}
	got := matchesOf(t, channels, sharedGuide)
	if got["gone"] != was || got["listed"].Match != GuideMatchID {
		t.Errorf("mappings: %+v", got)
	}
}

// A channel absent for less than a week (Absent false) and a channel turned
// off both count towards a shared id: a list that drops a channel for a
// refresh does not make another flap.
func TestRecentlyAbsentAndTurnedOffChannelsCount(t *testing.T) {
	channels := []MappableChannel{
		{ID: "listed", SourceID: "s1", GuideID: "kids.example", Name: "Harbor City News", Enabled: true},
		{ID: "dropped", SourceID: "s1", GuideID: "kids.example", Name: "Valley Sports", Enabled: true},
		{ID: "off", SourceID: "s1", GuideID: "kids.example", Name: "Metro Weather"},
	}
	for id, m := range matchesOf(t, channels, sharedGuide) {
		if m.Match != GuideMatchSharedID {
			t.Errorf("%s: %s, want shared_id", id, m.Match)
		}
	}
}

// A guide channel whose names are those of unrelated channels (a guide
// that declares one id again and again, one name each) is ambiguous: even
// one playlist channel alone on its id does not keep it, whatever its
// name. One whose names are variants of one station's keeps the rule as
// before: a channel alone on its id keeps it.
func TestAnAmbiguousGuideChannelTrustsNoChannel(t *testing.T) {
	guide := []GuideChannel{
		declaredOnceEach("stamped.example", "Toon Town", "Valley Sports", "Cine Norte", "Harbor City News"),
		{Key: "station.example", DisplayNames: []string{"WXYZ", "WXYZ-DT", "7"}, Declarations: 1, Declared: []string{"WXYZ"}},
	}
	got := matchesOf(t, []MappableChannel{
		{ID: "alone", SourceID: "s1", GuideID: "stamped.example", Name: "Toon Town"},
		{ID: "station", SourceID: "s1", GuideID: "station.example", Name: "Anything At All"},
	}, guide)
	if got["alone"].Match != GuideMatchSharedID || got["station"].Match != GuideMatchID {
		t.Errorf("mappings: %+v", got)
	}
}

// A guide channel the document gives no program at all takes no new
// channel, by its id or its name; a channel mapped to it before keeps its
// mapping while it is empty, so a refresh that finds it dark makes nothing
// flap.
func TestAGuideChannelWithNoProgramsTakesNoNewChannel(t *testing.T) {
	guide := []GuideChannel{{Key: "empty.example", DisplayNames: []string{"Empty"}, NoPrograms: true}}
	before := GuideMapping{GuideSourceID: "g1", ChannelKey: "empty.example", Match: GuideMatchID}
	got := matchesOf(t, []MappableChannel{
		{ID: "by-id", SourceID: "s1", GuideID: "empty.example", Name: "Something"},
		{ID: "by-name", SourceID: "s1", Name: "Empty"},
		{ID: "mapped", SourceID: "s2", GuideID: "empty.example", Name: "Something Else", Current: before},
	}, guide)
	for _, id := range []string{"by-id", "by-name"} {
		if m := got[id]; m.Match != GuideMatchNone || m.ChannelKey != "" {
			t.Errorf("%s: %+v, want none", id, m)
		}
	}
	before.Missing = true
	if got["mapped"] != before {
		t.Errorf("mapped before: %+v, want kept, and marked missing", got["mapped"])
	}
}

// declaredOnceEach is a guide channel declared once for each name.
func declaredOnceEach(key string, names ...string) GuideChannel {
	return GuideChannel{Key: key, DisplayNames: names, Declarations: len(names), Declared: names}
}

// An ambiguous guide channel maps no channel by name either, and does not
// keep a clean guide channel of the same name from doing so.
func TestAnAmbiguousGuideChannelIsNotMatchedByName(t *testing.T) {
	guide := []GuideChannel{
		declaredOnceEach("stamped.example", "Toon Town", "Valley Sports", "Cine Norte"),
		{Key: "toon.example", DisplayNames: []string{"Toon Town"}, Declarations: 1, Declared: []string{"Toon Town"}},
	}
	got := matchesOf(t, []MappableChannel{
		{ID: "valley", SourceID: "s1", Name: "Valley Sports"},
		{ID: "toon", SourceID: "s1", Name: "Toon Town"},
	}, guide)
	if got["valley"].Match != GuideMatchNone || got["toon"].Match != GuideMatchName || got["toon"].ChannelKey != "toon.example" {
		t.Errorf("mappings: %+v", got)
	}
}

// A channel its source has not listed for a week, alone on an ambiguous
// guide channel's id, is shared_id as a listed one would be.
func TestAnAbsentChannelOnAnAmbiguousIDIsShared(t *testing.T) {
	guide := []GuideChannel{declaredOnceEach("stamped.example", "Toon Town", "Valley Sports", "Cine Norte")}
	got := matchesOf(t, []MappableChannel{
		{ID: "gone", SourceID: "s1", GuideID: "stamped.example", Name: "Toon Town", Absent: true,
			Current: GuideMapping{GuideSourceID: "g1", ChannelKey: "stamped.example", Match: GuideMatchID}},
	}, guide)
	if got["gone"].Match != GuideMatchSharedID {
		t.Errorf("absent: %+v, want shared_id", got["gone"])
	}
}

// A channel shared_id on one guide source is matched by another that names
// its id cleanly, and stays as it was where the other has nothing for it.
func TestASharedChannelIsMatchedByAnotherGuideSource(t *testing.T) {
	shared := GuideMapping{GuideSourceID: "g1", ChannelKey: "stamped.example", Match: GuideMatchSharedID}
	clean := []GuideChannel{{Key: "toon.example", DisplayNames: []string{"Toon Town"}, Declarations: 1, Declared: []string{"Toon Town"}}}
	got := MatchGuide("g2", []MappableChannel{
		{ID: "matched", SourceID: "s1", GuideID: "toon.example", Name: "Toon Town", Current: shared},
		{ID: "unmatched", SourceID: "s1", GuideID: "stamped.example", Name: "Harbor City News", Current: shared},
	}, clean)
	if m := got["matched"]; m.Match != GuideMatchID || m.GuideSourceID != "g2" {
		t.Errorf("matched by the second guide: %+v", m)
	}
	if got["unmatched"] != shared {
		t.Errorf("nothing on the second guide: %+v, want it kept", got["unmatched"])
	}
}

// The copies that keep an ambiguous id are the same whatever order the
// channels come in.
func TestAmbiguousCopiesDoNotDependOnOrder(t *testing.T) {
	guide := []GuideChannel{declaredOnceEach("stamped.example", "WXYZ 1", "WXYZ 1 HD", "WXYZ 1 FHD", "Springfield Beta", "Harbor News")}
	a := MappableChannel{ID: "a", SourceID: "s1", GuideID: "stamped.example", Name: "WXYZ"}
	b := MappableChannel{ID: "b", SourceID: "s1", GuideID: "stamped.example", Name: "WXYZ 2"}
	first, second := matchesOf(t, []MappableChannel{a, b}, guide), matchesOf(t, []MappableChannel{b, a}, guide)
	for _, id := range []string{"a", "b"} {
		if first[id] != second[id] {
			t.Errorf("%s: %+v in one order, %+v in the other", id, first[id], second[id])
		}
	}
}

// Declarations past the names kept count as unlike the rest: nine alike
// among the first sixteen of seventy-four declarations do not make the
// guide channel one channel's.
func TestDeclarationsPastTheBoundCount(t *testing.T) {
	declared := []string{"Alpha One", "Alpha Two", "Alpha Three", "Alpha Four", "Alpha Five", "Alpha Six", "Alpha Seven", "Alpha Eight",
		"Alpha Nine", "Toon Town", "Valley Sports", "Cine Norte", "Harbor News", "Metro Weather", "Orbit Music", "Kiddo Land"}
	g := GuideChannel{Key: "stamped.example", DisplayNames: declared, Declarations: 74, Declared: declared}
	if !readDeclarations(g).ambiguous {
		t.Error("not ambiguous")
	}
	got := matchesOf(t, []MappableChannel{{ID: "toon", SourceID: "s1", GuideID: "stamped.example", Name: "Toon Town"}}, []GuideChannel{g})
	if got["toon"].Match != GuideMatchSharedID {
		t.Errorf("a lone channel: %+v, want shared_id", got["toon"])
	}
}

func TestCopiesHaveFewSetsOfNumbers(t *testing.T) {
	parse := func(n int) ([]parsedName, []int) {
		parsed := make([]parsedName, n)
		members := make([]int, n)
		for i := range n {
			parsed[i] = parseName(fmt.Sprintf("Valley Sports 1 %d", 100+i))
			members[i] = i
		}
		return parsed, members
	}
	if parsed, members := parse(maxCopyNames); !numbersAgree(parsed, members) {
		t.Errorf("%d sets of numbers sharing one do not agree", maxCopyNames)
	}
	if parsed, members := parse(maxCopyNames + 1); numbersAgree(parsed, members) {
		t.Errorf("%d sets of numbers agree", maxCopyNames+1)
	}
}
