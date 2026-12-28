package epg

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestAnAbsentChannelGetsNoGuideRowsDB pins that a channel its source no
// longer lists gets no programs, whatever its switch says: it is in no
// lineup until it is listed again.
func TestAnAbsentChannelGetsNoGuideRowsDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	source := f.guideSource("absent", "guide.xml")
	listed, gone := f.channel("Listed", ""), f.channel("Gone", "")
	f.mapTo(listed, source, "k")
	f.mapTo(gone, source, "k")
	f.exec(`UPDATE tv_channels SET present = false WHERE id = $1`, gone)
	if _, err := f.publisher.Publish(ctx, source.ID, source.ConfigGeneration, programsOf(keyed("k", "Show", f.now.Truncate(time.Hour), 60))); err != nil {
		t.Fatal(err)
	}
	if on, off := len(f.rows(listed, f.now)), len(f.rows(gone, f.now)); on != 1 || off != 0 {
		t.Fatalf("%d rows for the listed channel, %d for the absent one; want one, and none", on, off)
	}
	if got, err := f.store.ShownChannelsOf(ctx, nil, true); err != nil || slices.Contains(got, gone) || !slices.Contains(got, listed) {
		t.Fatalf("channels the guide writes for: %v, %v; want the listed one and not the absent one", got, err)
	}
}
