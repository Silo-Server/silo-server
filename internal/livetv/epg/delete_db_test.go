package epg

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// TestDeletingAGuideSourceTakesChannelsInOrderDB deletes a guide source
// while another writer holds two of its channels in id order, the order
// every writer of several channels takes them in: the delete waits its
// turn instead of deadlocking.
func TestDeletingAGuideSourceTakesChannelsInOrderDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	source := f.guideSource("ordered", "guide.xml")
	// Inserted last-id first, so a scan meets them in the other order.
	second, first := f.channel("Z second", "z.example"), f.channel("A first", "a.example")
	f.mapTo(second, source, "z.example")
	f.mapTo(first, source, "a.example")
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tv_channels WHERE id = $1 FOR UPDATE`, first); err != nil {
		t.Fatal(err)
	}
	current, _ := f.store.GetGuideSource(ctx, source.ID)
	deleted := make(chan error, 1)
	go func() {
		_, err := f.store.DeleteGuideSourceChannels(ctx, source.ID, current.Revision)
		deleted <- err
	}()
	if !f.waitBlockedBy(pid, deleted) {
		t.Fatal("the delete did not wait for the channel held")
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tv_channels WHERE id = $1 FOR UPDATE`, second); err != nil {
		t.Fatalf("the other writer, taking its second channel: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Errorf("delete: %v", err)
	}
}

// TestDeletingAGuideSourceNamesEveryChannelItFedDB deletes a guide source
// whose program is still on air on a channel an administrator mapped away
// from it: that channel is among the channels the delete answers, so its
// viewers are told.
func TestDeletingAGuideSourceNamesEveryChannelItFedDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", guideDoc(hour, "+0000", map[string][]string{"away.example": {"Away"}}))
	channel := f.channel("Away", "away.example")
	source := f.guideSource("away", "guide.xml")
	if _, err := f.refresher().Refresh(ctx, source.ID, false); err != nil {
		t.Fatal(err)
	}
	mappedNow, _ := f.store.sourceChannel(ctx, f.pool, channel, "")
	if _, err := f.store.SetChannelMapping(ctx, channel, mappedNow.Revision, livetv.GuideMapping{Match: livetv.GuideMatchOff, Placeholder: -1}, nil); err != nil {
		t.Fatal(err)
	}
	onAir := `SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND start_at <= $2 AND end_at > $2`
	if n := f.count(onAir+` AND epg_source_id = $3`, channel, f.now, source.ID); n != 1 {
		t.Fatalf("%d of the source's programs on air after the channel was turned off; want the one airing kept", n)
	}
	current, _ := f.store.GetGuideSource(ctx, source.ID)
	fed, err := f.store.DeleteGuideSourceChannels(ctx, source.ID, current.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fed, channel) {
		t.Errorf("the delete answers %v; want the channel that still aired the source's program", fed)
	}
	if n := f.count(onAir, channel, f.now); n != 0 {
		t.Errorf("%d rows of the deleted source are on air", n)
	}
}
