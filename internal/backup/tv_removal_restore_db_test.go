package backup

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/migrations"
)

// TestARestoreStartsLiveSourcesRemovalCountsAgainDB pins what a restore
// does to the removal of channels a live source stopped listing: no time
// between the backup and the restore counts. Each source's removal clock stops, so the first refresh after the restore
// removes nothing, and each absent channel's count starts again from the
// source's clock with no refresh yet missing it.
func TestARestoreStartsLiveSourcesRemovalCountsAgainDB(t *testing.T) {
	pool, dsn := testDB(t)
	ctx := t.Context()
	into := createDatabase(t, pool, dsn)
	restored, err := pgxpool.New(ctx, into)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	if err := database.MigrateOnly(ctx, restored, migrations.FS, "sql"); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := restored.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO tv_sources (id, kind, name, enabled, config_ciphertext, config_generation, removal_clock, removal_clock_at,
			counted_refreshes) VALUES ('src', 'playlist', 'src', true, 'c', 1, 500000, now() - interval '1 hour', 9)`)
	exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, present, absent_clock, absent_from_refresh)
		VALUES ('1', 'src', 'id:1', 'one', true, NULL, NULL), ('2', 'src', 'id:2', 'two', false, 100, 3), ('3', 'src', 'id:3', 'three', false, NULL, NULL)`)

	if _, err := (PGLoader{}).InterruptWork(ctx, into, ""); err != nil {
		t.Fatal(err)
	}
	var stopped bool
	if err := restored.QueryRow(ctx, `SELECT removal_clock_at IS NULL FROM tv_sources WHERE id = 'src'`).Scan(&stopped); err != nil || !stopped {
		t.Fatalf("the source's removal clock after the restore: stopped %v (%v); want it stopped", stopped, err)
	}
	rows, err := restored.Query(ctx, `SELECT id, absent_clock, absent_from_refresh FROM tv_channels WHERE source_id = 'src' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	// Missed from the next counted refresh, the first after the restore
	// does not count: 10.
	want := map[string][2]*int64{"1": {nil, nil}, "2": {new(int64(500000)), new(int64(10))}, "3": {new(int64(500000)), new(int64(10))}}
	same := func(a, b *int64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	for rows.Next() {
		var id string
		var clock, from *int64
		if err := rows.Scan(&id, &clock, &from); err != nil {
			t.Fatal(err)
		}
		if w := want[id]; !same(clock, w[0]) || !same(from, w[1]) {
			t.Errorf("channel %s after the restore: absent at %v, missed from refresh %v; want %v and %v", id, clock, from, w[0], w[1])
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// TestARestoredGuideIsReadAgainSoonDB pins what follows a full restore for the
// live guide, whose programs are not in the dump: every guide source that had
// published is due at once, whatever its schedule says and also when it
// refreshes only by hand, and is tried again after a failure. One that was
// never read, or that is off, is not read.
func TestARestoredGuideIsReadAgainSoonDB(t *testing.T) {
	pool, dsn := testDB(t)
	ctx := t.Context()
	into := createDatabase(t, pool, dsn)
	restored, err := pgxpool.New(ctx, into)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	if err := database.MigrateOnly(ctx, restored, migrations.FS, "sql"); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := restored.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO tv_epg_sources (id, name, enabled, config_ciphertext, config_generation, published_generation, refresh_interval_seconds,
			status, last_refresh_at, last_success_at, channel_count, program_count)
		VALUES ('scheduled', 'scheduled', true, 'c', 1, 1, 43200, 'ok', now() - interval '1 hour', now() - interval '1 hour', 900, 90000),
			('by hand', 'by hand', true, 'c', 3, 2, 0, 'ok', now() - interval '1 hour', now() - interval '1 hour', 900, 90000),
			('off', 'off', false, 'c', 1, 1, 0, 'ok', now() - interval '1 hour', now() - interval '1 hour', 9, 9),
			('never read', 'never read', true, 'c', 1, 0, 0, 'never_refreshed', NULL, NULL, 0, 0)`)

	refreshes := &refusedGuides{}
	guide := &handlers.TVLiveGuide{Store: epg.NewStore(restored, nil), Refresher: refreshes, Jobs: livetv.NewMemoryJobs(ctx)}
	now := time.Now()
	task := &handlers.TVGuideRefreshTask{Guide: guide, Enabled: func(context.Context) (bool, error) { return true, nil }, Now: func() time.Time { return now }}
	if run, err := task.ShouldRun(ctx); err != nil || run {
		t.Fatalf("a guide is due before the restore: %t, %v", run, err)
	}
	if _, err := (PGLoader{}).InterruptWork(ctx, into, ""); err != nil {
		t.Fatal(err)
	}
	read := func(when string, want ...string) {
		t.Helper()
		refreshes.ids = nil
		if err := task.Execute(ctx, discardProgress{}); err != nil {
			t.Fatal(err)
		}
		slices.Sort(refreshes.ids)
		if !slices.Equal(refreshes.ids, want) {
			t.Errorf("%s: read %q, want %q", when, refreshes.ids, want)
		}
	}
	read("after the restore", "by hand", "scheduled")
	// Both attempts failed.
	exec(`UPDATE tv_epg_sources SET status = 'failed', last_refresh_at = $1, failing_since = $1, consecutive_failures = 1 WHERE id IN ('by hand', 'scheduled')`, now)
	read("just after a failure")
	now = now.Add(livetv.RefreshRetry(1))
	read("once a retry is due", "by hand", "scheduled")
	exec(`UPDATE tv_epg_sources SET status = 'ok', last_refresh_at = $1, last_success_at = $1, failing_since = NULL, consecutive_failures = 0 WHERE id = 'by hand'`, now)
	now = now.Add(24 * time.Hour)
	read("a day after one worked", "scheduled")
}

// refusedGuides is a guide refresher that keeps which sources it was asked
// for and reads none.
type refusedGuides struct{ ids []string }

func (r *refusedGuides) Refresh(_ context.Context, id string, _ bool) (livetv.PublishResult, error) {
	r.ids = append(r.ids, id)
	return livetv.PublishResult{}, &livetv.RefreshError{Code: livetv.FailureUnreachable}
}

type discardProgress struct{}

func (discardProgress) Report(float64, string)        {}
func (discardProgress) SetResultData(json.RawMessage) {}
