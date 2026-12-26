package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvTunesCounted sums silo_tv_tunes_total over its labels.
func tvTunesCounted(t *testing.T) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	total := 0.0
	for _, family := range families {
		if family.GetName() != "silo_tv_tunes_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			total += metric.GetCounter().GetValue()
		}
	}
	return total
}

// TestTVOnNowOfOneChannelIsNotATuneDB pins that reading what is on one
// channel is a read and nothing else: through the real handler and store it
// answers the program on air and those after it, each with its summary,
// leaves the tune counter where it was, and changes no row of the channel
// or its timeline, where a tune of the same channel counts one.
func TestTVOnNowOfOneChannelIsNotATuneDB(t *testing.T) {
	f := newTVSummaryFixture(t, nil)
	ctx := context.Background()
	adult := f.profile(f.account(), "adult", false)
	at := f.start.Add(10 * time.Minute)
	state := func() string {
		t.Helper()
		var out string
		if err := f.pool.QueryRow(ctx, `SELECT (SELECT revision::text || updated_at::text FROM tv_channels WHERE id = $1) || '/' ||
			(SELECT count(*)::text || coalesce(max(end_at)::text, '') FROM tv_epg_programs WHERE channel_id = $1)`, f.channel).Scan(&out); err != nil {
			t.Fatalf("read the channel's state: %v", err)
		}
		return out
	}
	before, tunes := state(), tvTunesCounted(t)
	page, err := f.viewer.TVOnNow(ctx, adult, tv.OnNowQuery{ChannelID: f.channel, Limit: 1, At: at, Upcoming: tv.MaxOnNowUpcoming})
	if err != nil || len(page.Rows) != 1 {
		t.Fatalf("on now of one channel: %d rows, %v", len(page.Rows), err)
	}
	row := page.Rows[0]
	if row.Now.MediaItemID != f.open || len(row.Upcoming) != 5 || row.Upcoming[0].MediaItemID != f.elsewhere || row.Upcoming[4].MediaItemID != f.far {
		t.Fatalf("row: on air %q and %d after; want the first film and the five slots after it", row.Now.MediaItemID, len(row.Upcoming))
	}
	ids := []string{row.Now.MediaItemID}
	for _, cell := range row.Upcoming {
		ids = append(ids, cell.MediaItemID)
	}
	if summaries, err := f.viewer.TVProgramSummaries(ctx, adult, ids, imagesize.Request{}); err != nil || len(summaries) != len(ids) {
		t.Errorf("summaries of the row's programs: %d of %d, %v", len(summaries), len(ids), err)
	}
	if got := tvTunesCounted(t); got != tunes {
		t.Errorf("the tune counter moved from %v to %v on a read", tunes, got)
	}
	if after := state(); after != before {
		t.Errorf("the read changed the channel or its timeline: %s, was %s", after, before)
	}
	if _, err := f.viewer.TVTune(ctx, adult, f.channel, at); err != nil || tvTunesCounted(t) != tunes+1 {
		t.Errorf("a tune of the channel: %v, counter %v; want it counted once", err, tvTunesCounted(t))
	}
}
