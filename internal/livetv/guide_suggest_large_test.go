package livetv_test

import (
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/tunerfixture"
)

func largeGuideNames(n int) *livetv.GuideNames {
	shape := tunerfixture.Large{GuideChannels: n, Start: time.Now()}
	var guide []livetv.GuideChannel
	for _, c := range shape.Guide() {
		guide = append(guide, livetv.GuideChannel{Key: c.Key, DisplayNames: c.Names})
	}
	return livetv.NewGuideNames("g1", guide)
}

// TestGuideSuggestionsOnALargeLineup pins, over the made-up large lineup,
// that the guide channel a channel's guide id names or its name is comes
// first among its suggestions, and that a channel whose name is no guide
// channel's and whose id names none ("Unlisted Channel 7") is offered
// nothing.
func TestGuideSuggestionsOnALargeLineup(t *testing.T) {
	shape := tunerfixture.Large{Channels: 3000, GuideChannels: 400, Start: time.Now()}
	guide := largeGuideNames(shape.GuideChannels)
	kinds := map[tunerfixture.LargeKind]int{}
	for n := 1; n <= shape.Entries(); n++ {
		e := shape.LargeEntry(n)
		got := livetv.SuggestGuideChannels(livetv.SuggestionFor{Name: e.Name, GuideID: e.GuideID}, 5, guide)
		switch e.Kind {
		case tunerfixture.LargeExactID, tunerfixture.LargeCaseID, tunerfixture.LargeSpacedID, tunerfixture.LargeNameOnly:
			if e.Want == "" {
				continue
			}
			kinds[e.Kind]++
			if len(got) == 0 || got[0].ChannelKey != e.Want {
				t.Fatalf("kind %d %q (id %q): %+v, want %s first", e.Kind, e.Name, e.GuideID, got, e.Want)
			}
		case tunerfixture.LargeMissingID:
			kinds[e.Kind]++
			if len(got) != 0 {
				t.Fatalf("%q (id %q): %+v, want nothing", e.Name, e.GuideID, got)
			}
		}
	}
	for _, kind := range []tunerfixture.LargeKind{tunerfixture.LargeExactID, tunerfixture.LargeCaseID, tunerfixture.LargeSpacedID,
		tunerfixture.LargeNameOnly, tunerfixture.LargeMissingID} {
		if kinds[kind] == 0 {
			t.Fatalf("no entry of kind %d was checked: %v", kind, kinds)
		}
	}
}

// BenchmarkGuideNames measures parsing a guide of 100,000 channels once, as
// the server does once a refresh.
func BenchmarkGuideNames(b *testing.B) {
	shape := tunerfixture.Large{GuideChannels: 100_000, Start: time.Now()}
	var guide []livetv.GuideChannel
	for _, c := range shape.Guide() {
		guide = append(guide, livetv.GuideChannel{Key: c.Key, DisplayNames: c.Names})
	}
	b.ResetTimer()
	for b.Loop() {
		livetv.NewGuideNames("g1", guide)
	}
}

// BenchmarkSuggestGuideChannels measures one channel's suggestions over a
// guide of 100,000 channels, the channels of a 16,000-channel lineup in
// turn.
func BenchmarkSuggestGuideChannels(b *testing.B) {
	guide := largeGuideNames(100_000)
	shape := tunerfixture.Large{Channels: 16_000, GuideChannels: 100_000, Start: time.Now()}
	entries := make([]livetv.SuggestionFor, 0, shape.Entries())
	for n := 1; n <= shape.Entries(); n++ {
		e := shape.LargeEntry(n)
		entries = append(entries, livetv.SuggestionFor{Name: e.Name, GuideID: strings.TrimSpace(e.GuideID)})
	}
	b.ResetTimer()
	i := 0
	for b.Loop() {
		livetv.SuggestGuideChannels(entries[i%len(entries)], livetv.MaxGuideSuggestions, guide)
		i += 7
	}
}
