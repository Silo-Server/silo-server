package sourcestore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// channelIDs are a source's channels by number.
func (f *storeFixture) channelIDs(sourceID string) map[string]string {
	f.t.Helper()
	rows, err := f.pool.Query(f.t.Context(), `SELECT number, id FROM tv_channels WHERE source_id = $1`, sourceID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	ids := map[string]string{}
	for rows.Next() {
		var number, id string
		if err := rows.Scan(&number, &id); err != nil {
			f.t.Fatal(err)
		}
		ids[number] = id
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return ids
}

// performance is what is listed for the hour before now, by channel.
func (f *storeFixture) performance(p Performance, now time.Time) map[string]livetv.ChannelPerformance {
	f.t.Helper()
	channels, err := p.ChannelPerformance(f.t.Context(), now.Add(-time.Hour), 500)
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]livetv.ChannelPerformance{}
	for _, c := range channels {
		out[c.ChannelID] = c
	}
	return out
}

// What is kept of a channel: gaps by output, forgotten when they are due or
// when the channel turned out even, and the distance an administrator set. All
// of it is listed with how the channel played, and goes with the channel.
func TestChannelPerformanceDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	p := Performance{DB: f.pool}
	src := f.playlist("performance")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1", "2", "3")); err != nil {
		t.Fatal(err)
	}
	ids := f.channelIDs(src.ID)
	now := time.Now().UTC().Truncate(time.Millisecond)
	gap := livetv.ChannelGap{Output: livetv.OutputCommon, Gap: 11400 * time.Millisecond, At: now, CountedAt: now, Until: now.Add(96 * time.Hour), Times: 2}
	hevc := gap
	hevc.Output, hevc.Until = livetv.OutputHEVC, now.Add(-time.Minute)
	for _, keep := range []livetv.ChannelGap{gap, hevc} {
		if err := p.KeepChannelGap(ctx, ids["1"], keep); err != nil {
			t.Fatal(err)
		}
	}
	got, err := p.ChannelGaps(ctx, ids["1"])
	if err != nil || len(got) != 1 || got[0].Gap != gap.Gap || got[0].Times != 2 || !got[0].Until.Equal(gap.Until) || got[0].Output != gap.Output {
		t.Fatalf("kept %+v (%v), want %+v and none that is due", got, err, gap)
	}
	if err := p.KeepChannelGap(ctx, "no-such-channel", gap); err != nil {
		t.Errorf("a channel that is gone: %v", err)
	}

	if err := p.SetFixedDelay(ctx, ids["2"], 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := p.SetFixedDelay(ctx, ids["2"], 15*time.Second); err != nil {
		t.Fatal(err)
	}
	if fixed, err := p.FixedDelay(ctx, ids["2"]); err != nil || fixed != 15*time.Second {
		t.Errorf("fixed at %v (%v)", fixed, err)
	}
	if err := p.SetFixedDelay(ctx, "no-such-channel", 10*time.Second); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("a delay for a channel that is gone: %v", err)
	}

	all := f.performance(p, now)
	if c := all[ids["1"]]; c.Gap.Gap != gap.Gap || c.Fixed != 0 || c.SourceName != src.Name || c.Name != "Channel 1" {
		t.Errorf("the uneven channel is listed as %+v", c)
	}
	if c := all[ids["2"]]; c.Fixed != 15*time.Second || c.Gap.Gap != 0 {
		t.Errorf("the channel with a delay is listed as %+v", c)
	}
	if _, there := all[ids["3"]]; there {
		t.Error("a channel nothing is known of is listed")
	}

	if err := p.SetFixedDelay(ctx, ids["2"], 0); err != nil {
		t.Fatal(err)
	}
	if err := p.KeepChannelGap(ctx, ids["1"], livetv.ChannelGap{Output: livetv.OutputCommon, At: now}); err != nil {
		t.Fatal(err)
	}
	after := f.performance(p, now)
	if _, one := after[ids["1"]]; one || len(after[ids["2"]].ChannelID) != 0 {
		t.Errorf("still listed: %+v", after)
	}
}

// A write that was on its way while a newer one landed changes nothing: neither
// a gap measured before, nor the word that the channel was even.
func TestAnOlderGapDoesNotReplaceANewerDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := t.Context()
	p := Performance{DB: f.pool}
	src := f.playlist("late")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1")); err != nil {
		t.Fatal(err)
	}
	id := f.channelIDs(src.ID)["1"]
	now := time.Now().UTC().Truncate(time.Millisecond)
	gapAt := func(at time.Time, gap time.Duration) livetv.ChannelGap {
		return livetv.ChannelGap{Output: livetv.OutputCommon, Gap: gap, At: at, CountedAt: at, Until: now.Add(time.Hour), Times: 1}
	}
	for _, gap := range []livetv.ChannelGap{gapAt(now, 11*time.Second), gapAt(now.Add(-time.Minute), 5*time.Second), gapAt(now.Add(-time.Minute), 0)} {
		if err := p.KeepChannelGap(ctx, id, gap); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := p.ChannelGaps(ctx, id); err != nil || len(got) != 1 || got[0].Gap != 11*time.Second {
		t.Errorf("kept %+v (%v)", got, err)
	}
}
