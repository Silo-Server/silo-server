package sourcestore

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// pass moves time d on for the source: the clock the store reads, and its
// last counted refresh, as if that ran d earlier. The removal window is
// counted on the database's clock, which a test cannot move.
func (r *removal) pass(d time.Duration) {
	r.f.t.Helper()
	r.now = r.now.Add(d)
	r.f.exec(`UPDATE tv_sources SET removal_clock_at = removal_clock_at - make_interval(secs => $2) WHERE id = $1`, r.src.ID, d.Seconds())
}

// days refreshes the source once a day for n days, listing keys: a gap
// counts a day at most.
func (r *removal) days(n int, keys ...string) {
	r.f.t.Helper()
	for range n {
		r.pass(24 * time.Hour)
		r.refresh(keys...)
	}
}

// TestRemovalQueuesOnlyUploadedLogosDB pins what a removal hands storage:
// the logo directory of a removed channel an administrator uploaded a logo
// to, queued for the collector in the removal's own transaction, so a crash
// or a slow store loses none and holds up nothing; a channel without one
// queues nothing.
func TestRemovalQueuesOnlyUploadedLogosDB(t *testing.T) {
	zero := 0
	r := newRemoval(t, "logos", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero, ChangesHeavily: new(true)})
	keys := keysOf(0, 60)
	r.refresh(keys...)
	prefixes := make([]string, 0, len(keys))
	for _, k := range keys {
		prefixes = append(prefixes, "tv-channel-images/"+r.f.idOf(r.src.ID, k)+"/")
	}
	t.Cleanup(func() {
		_, _ = r.f.pool.Exec(context.Background(), `DELETE FROM blob_gc_queue WHERE prefix = ANY($1)`, prefixes)
	})
	withLogo := prefixes[59]
	r.f.exec(`UPDATE tv_channels SET artwork_ref = $2 WHERE id = $1`, r.f.idOf(r.src.ID, keys[59]), withLogo+"logo/original.1.webp")

	if got := r.refresh(keys[:1]...); got.Removed != 59 {
		t.Fatalf("removed %d, want 59", got.Removed)
	}
	if n := r.f.count(`SELECT count(*) FROM blob_gc_queue WHERE prefix = ANY($1)`, prefixes); n != 1 {
		t.Fatalf("%d logo directories queued, want the one uploaded to", n)
	}
	if n := r.f.count(`SELECT count(*) FROM blob_gc_queue WHERE prefix = $1`, withLogo); n != 1 {
		t.Fatalf("the uploaded logo's directory is not queued")
	}
}

// TestViewersAreToldBeforeRemovalDB pins the order after a refresh: viewers
// hear what it changed before its removal runs, however long that takes.
func TestViewersAreToldBeforeRemovalDB(t *testing.T) {
	zero := 0
	r := newRemoval(t, "told-first", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero, NewChannels: new(livetv.NewChannelsOn)})
	r.refresh("1", "2", "3")
	id := r.f.idOf(r.src.ID, "2")
	told, existed := false, false
	r.f.store.ChannelsChanged = func(_ context.Context, ids []string) {
		if slices.Contains(ids, id) {
			told, existed = true, r.exists("2")
		}
	}
	if got := r.refresh("1", "3"); got.Removed != 1 {
		t.Fatalf("removed %d, want 1", got.Removed)
	}
	if !told || !existed {
		t.Fatalf("told %v, the channel still there when told %v; want viewers told before it is removed", told, existed)
	}
}

// TestRemovalStopsWhenTheSourceMovesOnDB pins the check each removal batch
// makes under the source's lock: the source is still on, its refreshes
// still ok, at the address and window of the refresh that started the
// removal, and no refresh has been counted since. Anything else stops it:
// the next counted refresh decides.
func TestRemovalStopsWhenTheSourceMovesOnDB(t *testing.T) {
	for name, change := range map[string]string{
		"held":            `UPDATE tv_sources SET status = 'held', status_code = 'shrank' WHERE id = $1`,
		"failed":          `UPDATE tv_sources SET status = 'failed', status_code = 'unavailable' WHERE id = $1`,
		"readdressed":     `UPDATE tv_sources SET config_generation = config_generation + 1 WHERE id = $1`,
		"turned off":      `UPDATE tv_sources SET enabled = false WHERE id = $1`,
		"window lowered":  `UPDATE tv_sources SET remove_unlisted_after_days = 0 WHERE id = $1`,
		"refreshed again": `UPDATE tv_sources SET removal_clock_at = removal_clock_at + interval '1 second' WHERE id = $1`,
		// Within the second: the clock keeps its time and its fraction.
		"counted again at once": `UPDATE tv_sources SET counted_refreshes = counted_refreshes + 1 WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			days := 0
			if name == "window lowered" {
				days = 1
			}
			r := newRemoval(t, "moves-on", livetv.SourceEdit{RemoveUnlistedAfterDays: &days, NewChannels: new(livetv.NewChannelsOn)})
			r.refresh("1", "2", "3")
			r.f.store.ChannelsChanged = func(context.Context, []string) { r.f.exec(change, r.src.ID) }
			if got := r.refresh("1", "3"); got.Removed != 0 || !r.exists("2") {
				t.Fatalf("removed %d, kept %v; want removal stopped", got.Removed, r.exists("2"))
			}
		})
	}
}

// TestTheWindowIsCountedOnTheDatabaseClockDB pins whose clock the window
// reads: a server whose own clock runs ahead removes nothing early.
func TestTheWindowIsCountedOnTheDatabaseClockDB(t *testing.T) {
	r := newRemoval(t, "db-clock", livetv.SourceEdit{})
	r.refresh("1", "2")
	r.refresh("1")
	r.now = r.now.Add(30 * 24 * time.Hour)
	if got := r.refresh("1"); got.Removed != 0 || !r.exists("2") {
		t.Fatalf("a server clock 30 days ahead: removed %d; want nothing removed", got.Removed)
	}
}

// TestRemovalReadsDueChannelsInIndexOrderDB pins the batch read: due
// channels come off the partial index in its own order, so a batch reads
// about as many rows as it removes, whatever else the table holds.
func TestRemovalReadsDueChannelsInIndexOrderDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off`); err != nil {
		t.Fatal(err)
	}
	text := explain(t, tx, dueForRemoval, "a-source", int64(0), removeChunk, int64(1))
	if !strings.Contains(text, "tv_channels_absent_idx") || strings.Contains(text, "Sort") {
		t.Fatalf("plan:\n%s\nwant an ordered scan of tv_channels_absent_idx and no sort", text)
	}
}

// TestCountingWhatAWindowMakesDueReadsOnlyAbsentChannelsDB pins the count
// a save that lowers the window asks for: on a large source with a few
// channels absent, it comes off the partial index of absent channels, not
// a read of every channel of the source.
func TestCountingWhatAWindowMakesDueReadsOnlyAbsentChannelsDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	source := f.prefix + "large"
	for _, stmt := range []string{
		`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`,
		`INSERT INTO tv_channels (id, source_id, source_channel_id, name, present)
			SELECT $1 || '-' || n, $1, 'id:' || n, 'Channel ' || n, n > 3 FROM generate_series(1, 20000) n`,
	} {
		if _, err := tx.Exec(ctx, stmt, source); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `ANALYZE tv_channels`); err != nil {
		t.Fatal(err)
	}
	text := explain(t, tx, removalDue, source, 7)
	if !strings.Contains(text, "tv_channels_absent_idx") {
		t.Fatalf("plan:\n%s\nwant a scan of tv_channels_absent_idx", text)
	}
}

// explain is the plan of query with args, one line a step.
func explain(t *testing.T, tx pgx.Tx, query string, args ...any) string {
	t.Helper()
	rows, err := tx.Query(context.Background(), `EXPLAIN `+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

// TestARefreshTheGateDidNotJudgeRemovesNothingDB pins the refresh the
// shrink gate cannot judge, because the channels were read under another
// address: the first after the address changes. Such a refresh marks what
// it does not list absent and removes nothing, whatever the window; the
// next refresh, judged, does.
func TestARefreshTheGateDidNotJudgeRemovesNothingDB(t *testing.T) {
	zero := 0
	keys := keysOf(0, 10)
	t.Run("readdressed", func(t *testing.T) {
		r := newRemoval(t, "readdressed", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero})
		r.refresh(keys...)
		config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("http://lists.example/other/list")},
			AllowPrivate: true}}
		r.src = r.f.edit(r.src, livetv.SourceEdit{Config: &config})
		if got := r.refresh(keys[:5]...); got.Removed != 0 || got.Absent != 5 {
			t.Fatalf("first refresh at a new address: removed %d, absent %d; want 0 and 5", got.Removed, got.Absent)
		}
		if got := r.refresh(keys[:5]...); got.Removed != 5 {
			t.Fatalf("the next refresh: removed %d, want 5", got.Removed)
		}
	})
}

// TestTimeOffDoesNotCountDB pins what the window counts: time the source is
// on and refreshing successfully. Thirty days off leave a channel's days
// where they were; the first refresh once it is on again starts the count
// again and removes nothing.
func TestTimeOffDoesNotCountDB(t *testing.T) {
	r := newRemoval(t, "time-off", livetv.SourceEdit{})
	r.refresh("1", "2", "3")
	r.refresh("1", "3")
	r.days(3, "1", "3")
	off, on := false, true
	r.src = r.f.edit(r.src, livetv.SourceEdit{Enabled: &off})
	r.pass(30 * 24 * time.Hour)
	r.src = r.f.edit(r.src, livetv.SourceEdit{Enabled: &on})
	if got := r.refresh("1", "3"); got.Removed != 0 {
		t.Fatalf("the first refresh after 30 days off: removed %d; want nothing", got.Removed)
	}
	r.days(3, "1", "3")
	r.pass(24*time.Hour - time.Minute)
	if got := r.refresh("1", "3"); got.Removed != 0 {
		t.Fatalf("a minute short of seven days counted: removed %d", got.Removed)
	}
	r.pass(time.Minute)
	if got := r.refresh("1", "3"); got.Removed != 1 || r.exists("2") {
		t.Fatalf("seven days counted: removed %d; want the channel removed", got.Removed)
	}
}

// TestTheFirstRefreshOnRemovesNothingDB pins that even a channel whose
// days are up, because the window was lowered while the source was off,
// survives the first refresh after turning it on: the one after removes it.
func TestTheFirstRefreshOnRemovesNothingDB(t *testing.T) {
	r := newRemoval(t, "first-on", livetv.SourceEdit{})
	r.refresh("1", "2")
	r.refresh("1")
	off, on, zero := false, true, 0
	r.src = r.f.edit(r.src, livetv.SourceEdit{Enabled: &off})
	r.src = r.f.edit(r.src, livetv.SourceEdit{RemoveUnlistedAfterDays: &zero})
	r.src = r.f.edit(r.src, livetv.SourceEdit{Enabled: &on})
	if got := r.refresh("1"); got.Removed != 0 || !r.exists("2") {
		t.Fatalf("first refresh on: removed %d; want nothing", got.Removed)
	}
	if got := r.refresh("1"); got.Removed != 1 {
		t.Fatalf("the next refresh: removed %d, want 1", got.Removed)
	}
}

// TestFailedRefreshesDoNotCountDB pins that time the source's refreshes
// fail does not count: the count stops at the failure and starts again at
// the next successful refresh, which removes nothing.
func TestFailedRefreshesDoNotCountDB(t *testing.T) {
	one := 1
	r := newRemoval(t, "failing", livetv.SourceEdit{RemoveUnlistedAfterDays: &one})
	r.refresh("1", "2")
	r.refresh("1")
	if err := r.f.store.RecordFailureAt(context.Background(), r.src.ID, r.src.ConfigGeneration, "unavailable"); err != nil {
		t.Fatal(err)
	}
	r.pass(5 * 24 * time.Hour)
	if got := r.refresh("1"); got.Removed != 0 {
		t.Fatalf("after five days of failing: removed %d; want nothing", got.Removed)
	}
	r.pass(24 * time.Hour)
	if got := r.refresh("1"); got.Removed != 1 {
		t.Fatalf("a day of successful refreshes on: removed %d, want 1", got.Removed)
	}
}

// TestDowntimeCountsAtMostTwoIntervalsDB pins the bound on one gap between
// two successful refreshes of a scheduled source: twice its interval, so
// days the server was down count little.
func TestDowntimeCountsAtMostTwoIntervalsDB(t *testing.T) {
	one, every := 1, 6*time.Hour
	r := newRemoval(t, "downtime", livetv.SourceEdit{RemoveUnlistedAfterDays: &one, RefreshInterval: &every})
	r.refresh("1", "2")
	r.refresh("1")
	r.pass(3 * 24 * time.Hour)
	if got := r.refresh("1"); got.Removed != 0 {
		t.Fatalf("three days down: removed %d; want twelve hours counted", got.Removed)
	}
	r.pass(6 * time.Hour)
	if got := r.refresh("1"); got.Removed != 0 {
		t.Fatalf("eighteen hours counted: removed %d", got.Removed)
	}
	r.pass(6 * time.Hour)
	if got := r.refresh("1"); got.Removed != 1 {
		t.Fatalf("a day counted: removed %d, want 1", got.Removed)
	}
}
