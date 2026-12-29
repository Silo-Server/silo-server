package epg

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// beforeOpen runs first before it opens a document: a refresh of another
// source that finishes while this one is still reading.
type beforeOpen struct {
	inner GuideReader
	first func()
}

func (b beforeOpen) Open(ctx context.Context, cfg livetv.GuideSourceConfig) (io.ReadCloser, error) {
	b.first()
	return b.inner.Open(ctx, cfg)
}

// TestARefreshKeepsAMappingAnotherSourceMadeDB runs two guide sources that
// both know a channel's guide id: B maps the channel and publishes while A
// is still reading its document. A's refresh then keeps B's mapping, which
// it did not see, and B's programs stay.
func TestARefreshKeepsAMappingAnotherSourceMadeDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	hour := f.now.Truncate(time.Hour)
	channel := f.channel("Both", "both.example")
	f.writeDoc("a.xml", guideDoc(hour, "+0000", map[string][]string{"both.example": {"Both"}}))
	f.writeDoc("b.xml", guideDoc(hour.Add(30*time.Minute), "+0000", map[string][]string{"both.example": {"Both"}}))
	a, b := f.guideSource("a", "a.xml"), f.guideSource("b", "b.xml")
	refreshA := f.refresher()
	refreshA.Reader = beforeOpen{inner: refreshA.Reader, first: func() {
		if _, err := f.refresher().Refresh(ctx, b.ID, false); err != nil {
			t.Errorf("refresh b: %v", err)
		}
	}}
	if _, err := refreshA.Refresh(ctx, a.ID, false); err != nil {
		t.Fatalf("refresh a: %v", err)
	}
	if got := mapped(f, channel); got.GuideSourceID != b.ID {
		t.Errorf("the channel is mapped to %q; want b, which mapped it first", got.GuideSourceID)
	}
	if n := f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND epg_source_id = $2`, channel, b.ID); n == 0 {
		t.Error("b's programs are gone")
	}
	if n := f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND epg_source_id = $2`, channel, a.ID); n != 0 {
		t.Errorf("a published %d programs on a channel mapped to b", n)
	}
	f.noOverlaps(channel)
}
