package epg

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A guide id that unrelated channels of one source share feeds only the
// channels whose names resemble its guide channel: the others are stored as
// shared_id, keeping the guide channel the id named for an administrator to
// see, and get none of its programs.
func TestASharedGuideIDFeedsOnlyItsLookAlikesDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", guideDoc(hour, "+0000", map[string][]string{"kids.example": {"Toon Town"}}))
	source := f.guideSource("shared", "guide.xml")
	look := f.channel("Toon Town HD", "kids.example")
	news := f.channel("Harbor City News", "kids.example")
	sports := f.channel("Valley Sports", "kids.example")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := mapped(f, look); got.Match != livetv.GuideMatchID || got.ChannelKey != "kids.example" {
		t.Errorf("the look-alike: %+v", got)
	}
	if titles(f.rows(look, hour))["kids.example now"].ID == "" {
		t.Error("the look-alike did not get its guide channel's programs")
	}
	for name, id := range map[string]string{"news": news, "sports": sports} {
		got := mapped(f, id)
		if got.Match != livetv.GuideMatchSharedID || got.GuideSourceID != source.ID || got.ChannelKey != "kids.example" {
			t.Errorf("%s: %+v; want shared_id naming the guide channel", name, got)
		}
		if rows := f.rows(id, f.now); len(rows) != 0 {
			t.Errorf("%s: rows %v; want none", name, rows)
		}
	}
}

// A channel matched by a guide id that another, unrelated channel of its
// source takes up later loses it at the next refresh: its programs from the
// guide go.
func TestAChannelWhoseGuideIDBecomesSharedLosesItsProgramsDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", guideDoc(hour, "+0000", map[string][]string{"kids.example": {"Toon Town"}}))
	source := f.guideSource("becomes", "guide.xml")
	news := f.channel("Harbor City News", "kids.example")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := mapped(f, news); got.Match != livetv.GuideMatchID || titles(f.rows(news, hour))["kids.example next"].ID == "" {
		t.Fatalf("alone on the id: %+v; want it trusted, with programs", got)
	}
	f.channel("Valley Sports", "kids.example")
	f.changed = nil
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := mapped(f, news); got.Match != livetv.GuideMatchSharedID {
		t.Errorf("once shared: %+v", got)
	}
	// Viewers are told once, of the channel among those changed.
	if len(f.changed) != 1 || !slices.Contains(f.changed[0], news) {
		t.Errorf("cues %v; want one naming the channel", f.changed)
	}
	// The program on air ends now: the guide channel was never this one's.
	if rows := f.rows(news, f.now); len(rows) != 0 {
		t.Errorf("rows %v still run past now", rows)
	}
	if on := titles(f.rows(news, f.now.Add(-time.Hour)))["kids.example now"]; on.ID == "" || !on.End.Equal(f.now) {
		t.Errorf("the program on air: %+v; want it kept as aired, ending now", on)
	}
}

// A channel left alone on a guide id again (the other channel's id went)
// gets its guide back at the next refresh.
func TestAChannelAloneOnItsGuideIDAgainGetsItBackDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", guideDoc(hour, "+0000", map[string][]string{"kids.example": {"Toon Town"}}))
	source := f.guideSource("back", "guide.xml")
	news := f.channel("Harbor City News", "kids.example")
	sports := f.channel("Valley Sports", "kids.example")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := mapped(f, news); got.Match != livetv.GuideMatchSharedID {
		t.Fatalf("shared: %+v", got)
	}
	f.exec(`UPDATE tv_channels SET guide_id = '' WHERE id = $1`, sports)
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := mapped(f, news); got.Match != livetv.GuideMatchID || titles(f.rows(news, hour))["kids.example next"].ID == "" {
		t.Errorf("alone again: %+v; want its guide id, with programs", got)
	}
}

// Matching reads a channel its source stopped listing a week ago or more
// as absent, and one it stopped listing since as still counting.
func TestMatchingReadsLongAbsenceDB(t *testing.T) {
	f := newGuideFixture(t)
	listed := f.channel("Listed", "kids.example")
	recent := f.channel("Recent", "kids.example")
	long := f.channel("Long", "kids.example")
	f.exec(`UPDATE tv_channels SET present = false, last_seen_at = $2 WHERE id = $1`, recent, f.now.Add(-2*24*time.Hour))
	f.exec(`UPDATE tv_channels SET present = false, last_seen_at = $2 WHERE id = $1`, long, f.now.Add(-8*24*time.Hour))
	mappable, err := f.store.Mappable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	absent := map[string]bool{}
	for _, c := range mappable {
		absent[c.ID] = c.Absent
		if c.ID == listed && c.SourceID != f.sourceID {
			t.Errorf("source %q, want %q", c.SourceID, f.sourceID)
		}
	}
	if absent[listed] || absent[recent] || !absent[long] {
		t.Errorf("absent: listed %v, recent %v, long %v; want only the long one", absent[listed], absent[recent], absent[long])
	}
}

// Turning on a shared_id channel asks no guide refresh: its guide source
// decided it while it was off, and publishes nothing from a guide for it.
func TestASharedChannelTurnedOnAsksNoRefreshDB(t *testing.T) {
	f := newGuideFixture(t)
	f.writeDoc("guide.xml", guideDoc(f.now.Truncate(time.Hour), "+0000", map[string][]string{"kids.example": {"Toon Town"}}))
	source := f.guideSource("asks", "guide.xml")
	f.exec(`UPDATE tv_epg_sources SET enabled = true WHERE id = $1`, source.ID)
	news := f.channel("Harbor City News", "kids.example")
	f.channel("Valley Sports", "kids.example")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE tv_epg_sources SET published_generation = 0 WHERE id = $1`, source.ID)
	f.exec(`UPDATE tv_channels SET enabled = true WHERE id = $1`, news)
	if got, err := f.store.GuideSourcesFor(context.Background(), []string{news}, false); err != nil || len(got) != 0 {
		t.Errorf("guide sources for a shared_id channel: %v, %v; want none", got, err)
	}
}
