package livetv_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
	"github.com/Silo-Server/silo-server/internal/livetv/tunerfixture"
)

// TestMatchGuideOnALargeLineup matches a playlist shaped like a large
// provider's against its guide and compares every channel's mapping with
// what the generator built it to be: an id the guide has as written, in
// another case or with spaces around it maps to that guide channel by id; a
// name only one guide channel has maps by name; an id the guide lacks, an
// id two guide channels share once case is ignored, and an event feed map
// to nothing; an id stamped onto unrelated names is shared_id while the
// station's own channels keep it; a stream listed twice is one channel. The scale measurement
// (internal/livetv/livetvscale) runs the same check through the database at
// tens of thousands of channels.
func TestMatchGuideOnALargeLineup(t *testing.T) {
	shape := tunerfixture.Large{Channels: 3000, GuideChannels: 400, Start: time.Now()}
	var doc bytes.Buffer
	if err := shape.WritePlaylist(&doc); err != nil {
		t.Fatal(err)
	}
	parsed, err := ingest.ParseDocument(&doc)
	if err != nil {
		t.Fatal(err)
	}
	channels, rejected := livetv.ChannelKeys(parsed.Entries)
	want := map[string]tunerfixture.LargeEntryInfo{}
	duplicates := 0
	for n := 1; n <= shape.Entries(); n++ {
		e := shape.LargeEntry(n)
		if _, seen := want[e.Address]; seen {
			duplicates++
			continue
		}
		want[e.Address] = e
	}
	if len(channels) != len(want) || rejected[livetv.RejectDuplicate] != duplicates {
		t.Fatalf("%d channels and %v rejected; want %d channels and %d duplicates", len(channels), rejected, len(want), duplicates)
	}
	var guide []livetv.GuideChannel
	for _, c := range shape.Guide() {
		guide = append(guide, livetv.GuideChannel{Key: c.Key, DisplayNames: c.Names})
	}
	mappable := make([]livetv.MappableChannel, len(channels))
	byID := map[string]tunerfixture.LargeEntryInfo{}
	for i, c := range channels {
		mappable[i] = livetv.MappableChannel{ID: c.Key, GuideID: c.GuideID, Name: c.Name}
		byID[c.Key] = want[c.Locator.Reveal()]
	}
	kinds := map[tunerfixture.LargeKind]int{}
	for id, m := range livetv.MatchGuide("guide", mappable, guide) {
		e := byID[id]
		kinds[e.Kind]++
		wantMatch := livetv.GuideMatchID
		switch {
		case e.Want == "":
			wantMatch = livetv.GuideMatchNone
		case e.Kind == tunerfixture.LargeNameOnly:
			wantMatch = livetv.GuideMatchName
		case e.Kind == tunerfixture.LargeStamped:
			wantMatch = livetv.GuideMatchSharedID
		}
		if m.Match != wantMatch || m.ChannelKey != e.Want {
			t.Errorf("channel %q (kind %d, guide id %q, name %q): %s %q, want %s %q", id, e.Kind, e.GuideID, e.Name, m.Match, m.ChannelKey, wantMatch, e.Want)
		}
	}
	// Every kind of entry is in the document, so each rule was tried.
	for kind := tunerfixture.LargeExactID; kind <= tunerfixture.LargeStamped; kind++ {
		if kinds[kind] == 0 {
			t.Errorf("no channel of kind %d in the document", kind)
		}
	}
	if duplicates == 0 {
		t.Error("no stream listed twice in the document")
	}
}
