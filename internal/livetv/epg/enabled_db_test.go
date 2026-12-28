package epg

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// TestTheGuideWritesOnlyChannelsThatAreOnDB pins what a source of many
// channels, most of them off, costs the guide: every channel is matched,
// so an administrator sees each one's mapping, but programs are written for
// the channels that are on alone. A channel turned on gets its programs from
// the next refresh of the guide source it is mapped to (GuideSourcesFor
// names it).
func TestTheGuideWritesOnlyChannelsThatAreOnDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", guideDoc(hour, "+0000", map[string][]string{"on.example": {"On"}, "off.example": {"Off"}}))
	source := f.guideSource("enabled", "guide.xml")
	on, off := f.channel("On", "on.example"), f.channel("Off", "off.example")
	f.exec(`UPDATE tv_channels SET enabled = false WHERE id = $1`, off)
	refresher := f.refresher()
	if _, err := refresher.RefreshReport(ctx, source.ID, false); err != nil {
		t.Fatal(err)
	}
	if m := mapped(f, off); m.Match != livetv.GuideMatchID || m.ChannelKey != "off.example" {
		t.Errorf("a channel that is off is matched all the same: %+v", m)
	}
	if rows := f.rows(on, hour.Add(-time.Hour)); len(rows) != 2 {
		t.Errorf("the channel that is on: %d rows, want its two programs", len(rows))
	}
	if rows := f.rows(off, hour.Add(-48*time.Hour)); len(rows) != 0 {
		t.Fatalf("the channel that is off: %d rows, want none", len(rows))
	}

	f.exec(`UPDATE tv_channels SET enabled = true WHERE id = $1`, off)
	f.exec(`UPDATE tv_epg_sources SET enabled = true WHERE id = $1`, source.ID)
	if sources, err := f.store.GuideSourcesFor(ctx, []string{off, "no-such-channel"}, false); err != nil || !slices.Equal(sources, []string{source.ID}) {
		t.Errorf("mapped sources %v, %v", sources, err)
	}
	if _, err := refresher.RefreshReport(ctx, source.ID, false); err != nil {
		t.Fatal(err)
	}
	rows := f.rows(off, hour.Add(-time.Hour))
	if len(rows) != 2 || rows[0].Title != "off.example now" {
		t.Errorf("after the refresh it asked for: %d rows from %v", len(rows), rows)
	}
}

// TestAChannelTurnedOffIsNotClearedEachRefreshDB pins what a refresh looks
// at to clear: a channel still mapped to the source and only turned off
// keeps its rows and is not taken up, while one mapped away is.
func TestAChannelTurnedOffIsNotClearedEachRefreshDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", guideDoc(hour, "+0000", map[string][]string{"off.example": {"Off"}, "away.example": {"Away"}}))
	source := f.guideSource("cleared", "guide.xml")
	off, away := f.channel("Off", "off.example"), f.channel("Away", "away.example")
	if _, err := f.refresher().RefreshReport(ctx, source.ID, false); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE tv_channels SET enabled = false WHERE id = $1`, off)
	f.exec(`UPDATE tv_channels SET guide_match = 'off', guide_source_id = NULL, guide_channel_key = '' WHERE id = $1`, away)
	candidates, err := f.publisher.unmappedWithRows(ctx, source.ID, nil, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(candidates, []string{away}) {
		t.Errorf("channels taken up to clear: %v; want the one mapped away alone, not the one turned off", candidates)
	}
}
