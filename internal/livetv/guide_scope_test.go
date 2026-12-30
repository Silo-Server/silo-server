package livetv

import (
	"slices"
	"testing"
)

// The guides of these tests: "wide" serves every live source, "own" and
// "own2" are limited to s1, "off" is limited to s1 and turned off, "other" is
// limited to s2, "none" to live sources that are gone. Each lists the guide id one.example, called One.
var testScopes = GuideScopes{
	"own":   {Enabled: true, SourceIDs: []string{"s1"}},
	"own2":  {Enabled: true, SourceIDs: []string{"s1"}},
	"off":   {SourceIDs: []string{"s1"}},
	"other": {Enabled: true, SourceIDs: []string{"s2"}},
	"none":  {Enabled: true},
}

func TestMatchGuideScopes(t *testing.T) {
	held := func(by string, match GuideMatch) GuideMapping {
		return GuideMapping{GuideSourceID: by, ChannelKey: "one.example", Match: match}
	}
	listed := GuideChannel{Key: "one.example", DisplayNames: []string{"One"}}
	past := listed
	past.NothingAhead = true
	unlisted := GuideChannel{Key: "else.example", DisplayNames: []string{"Else"}}
	const id, name, none = GuideMatchID, GuideMatchName, GuideMatchNone
	for _, tt := range []struct {
		what    string
		refresh string
		channel MappableChannel
		guide   GuideChannel
		want    GuideMapping
		missing bool
	}{
		{"a guide of another live source matches nothing", "other", MappableChannel{GuideID: "one.example"}, listed, GuideMapping{Match: none}, false},
		{"nor does one whose live sources are gone", "none", MappableChannel{GuideID: "one.example"}, listed, GuideMapping{Match: none}, false},
		{"its own guide does", "own", MappableChannel{GuideID: "one.example"}, listed, held("own", id), false},
		{"a channel held outside the scope is let go", "other", MappableChannel{GuideID: "one.example", Current: held("other", id)}, listed, GuideMapping{Match: none}, false},
		{"also when it would be kept", "other", MappableChannel{GuideID: "one.example", Current: held("other", id)}, unlisted, GuideMapping{Match: none}, false},
		{"also a refused id", "other", MappableChannel{GuideID: "one.example", Current: held("other", GuideMatchSharedID)}, listed, GuideMapping{Match: none}, false},
		{"an override outside the scope stays", "other", MappableChannel{Current: held("other", GuideMatchOverride)}, listed, held("other", GuideMatchOverride), false},
		{"and is missing as any other", "other", MappableChannel{Current: held("other", GuideMatchOverride)}, past, held("other", GuideMatchOverride), true},
		{"off stays off", "own", MappableChannel{GuideID: "one.example", Current: GuideMapping{Match: GuideMatchOff}}, listed, GuideMapping{Match: GuideMatchOff}, false},

		{"the limited guide takes a channel by id", "own", MappableChannel{GuideID: "one.example", Current: held("wide", id)}, listed, held("own", id), false},
		{"and by name", "own", MappableChannel{Current: held("wide", id)}, listed, held("own", name), false},
		{"not one it does not list", "own", MappableChannel{GuideID: "one.example", Current: held("wide", id)}, unlisted, held("wide", id), false},
		{"nor with nothing ahead", "own", MappableChannel{GuideID: "one.example", Current: held("wide", id)}, past, held("wide", id), false},
		{"nor an override", "own", MappableChannel{GuideID: "one.example", Current: held("wide", GuideMatchOverride)}, listed, held("wide", GuideMatchOverride), false},
		{"nor while it is turned off", "off", MappableChannel{GuideID: "one.example", Current: held("wide", id)}, listed, held("wide", id), false},
		{"turned off it takes what no guide has", "off", MappableChannel{GuideID: "one.example"}, listed, held("off", id), false},
		{"nor from another limited guide", "own2", MappableChannel{GuideID: "one.example", Current: held("own", id)}, listed, held("own", id), false},
		{"but one that only keeps it", "own2", MappableChannel{GuideID: "one.example", Current: held("own", id), Kept: true}, listed, held("own2", id), false},

		{"the wide guide does not take it back", "wide", MappableChannel{GuideID: "one.example", Current: held("own", id)}, listed, held("own", id), false},
		{"not while it is kept", "wide", MappableChannel{GuideID: "one.example", Current: held("own", id), Kept: true}, listed, held("own", id), false},
		{"not one taken from it", "wide", MappableChannel{GuideID: "one.example", Current: held("own", name), TakenFrom: "wide"}, listed, held("own", name), false},
		{"but once the limited guide's misses are over", "wide", MappableChannel{GuideID: "one.example", Current: held("own", id), Kept: true, LastMiss: true, GivenUp: true}, listed, held("wide", id), false},
		{"not one miss before", "wide", MappableChannel{GuideID: "one.example", Current: held("own", id), Kept: true, LastMiss: true}, listed, held("own", id), false},
		{"or while its holder is off", "wide", MappableChannel{GuideID: "one.example", Current: held("off", id)}, listed, held("wide", id), false},
		{"by name too", "wide", MappableChannel{Current: held("off", id)}, listed, held("wide", name), false},
		{"but not with nothing ahead", "wide", MappableChannel{GuideID: "one.example", Current: held("off", id)}, past, held("off", id), false},
		{"nor an override of one that is off", "wide", MappableChannel{GuideID: "one.example", Current: held("off", GuideMatchOverride)}, listed, held("off", GuideMatchOverride), false},
		{"another limited guide takes it from one that is off", "own", MappableChannel{GuideID: "one.example", Current: held("off", id)}, listed, held("own", id), false},
		{"which refreshed by hand does not take it back", "off", MappableChannel{GuideID: "one.example", Current: held("wide", id), Kept: true, TakenFrom: "off"}, listed, held("wide", id), false},
		{"or when the limited guide refused its id", "wide", MappableChannel{GuideID: "one.example", Current: held("own", GuideMatchSharedID)}, listed, held("wide", id), false},
	} {
		c := tt.channel
		c.ID, c.SourceID, c.Name, c.Scopes = "c", "s1", "One", testScopes
		if c.Current.Match == "" {
			c.Current.Match = none
		}
		if tt.guide.Key == "else.example" {
			c.Name = "Unlisted"
		}
		tt.want.Missing = tt.missing
		if got := MatchGuide(tt.refresh, []MappableChannel{c}, []GuideChannel{tt.guide})["c"]; got != tt.want {
			t.Errorf("%s: %s made %+v, want %+v", tt.what, tt.refresh, got, tt.want)
		}
	}
}

// Whichever guide is read first, and however often each is read after, a
// channel ends with the guide limited to its live source.
func TestMatchGuideScopesDoNotDependOnTheOrder(t *testing.T) {
	guides := map[string][]GuideChannel{
		"wide":  {{Key: "one.example", DisplayNames: []string{"One"}}, {Key: "two.example", DisplayNames: []string{"Two"}}, {Key: "three.example", DisplayNames: []string{"Three"}}},
		"own":   {{Key: "one.example", DisplayNames: []string{"One"}}, {Key: "zwei.example", DisplayNames: []string{"Two"}}},
		"other": {{Key: "one.example", DisplayNames: []string{"One"}}},
	}
	want := map[string]string{"s1/one": "own", "s1/two": "own", "s1/three": "wide", "s2/one": "other", "s2/two": "wide", "s3/one": "wide"}
	for _, order := range [][]string{{"wide", "own", "other"}, {"own", "other", "wide"}, {"other", "wide", "own"}} {
		var lineup []MappableChannel
		for _, id := range []string{"s1/one", "s1/two", "s1/three", "s2/one", "s2/two", "s3/one"} {
			lineup = append(lineup, MappableChannel{ID: id, SourceID: id[:2], GuideID: id[3:] + ".example", Name: id[3:], Scopes: testScopes})
		}
		for _, guide := range slices.Concat(order, order) {
			got := MatchGuide(guide, lineup, guides[guide])
			for i := range lineup {
				lineup[i].Current = got[lineup[i].ID]
			}
		}
		for _, c := range lineup {
			if c.Current.GuideSourceID != want[c.ID] {
				t.Errorf("read in the order %v, %s has the guide %q, want %q", order, c.ID, c.Current.GuideSourceID, want[c.ID])
			}
		}
	}
}

// A channel reserved for its limited guide still counts among those that share
// a guide id in a wide one: its unrelated neighbor is not left alone on the id.
func TestAReservedChannelIsAWitnessOfASharedID(t *testing.T) {
	channels := []MappableChannel{
		{ID: "reserved", SourceID: "s1", GuideID: "one.example", Name: "One", Scopes: testScopes,
			Current: GuideMapping{GuideSourceID: "own", ChannelKey: "one.example", Match: GuideMatchID}},
		{ID: "neighbor", SourceID: "s1", GuideID: "one.example", Name: "Harbor Weather", Scopes: testScopes},
	}
	got := MatchGuide("wide", channels, []GuideChannel{{Key: "one.example", DisplayNames: []string{"One"}}})
	if got["neighbor"].Match != GuideMatchSharedID || got["reserved"] != channels[0].Current {
		t.Errorf("the wide guide made %+v", got)
	}
}
