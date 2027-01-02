package autoscan

import (
	"context"
	"testing"
	"time"
)

// A cancel that lands while an event's insert commits must not lose the event's
// ID: the row would stay running with nothing left to finish it.
func TestCreateEventKeepsIDWhenCanceledDuringCommitDB(t *testing.T) {
	ctx, repo, src, _ := newSourceMarkerDBTest(t)

	// A deferred trigger waits on an advisory lock, which holds the commit open.
	const lockKey = 747500173
	exec := func(sql string) {
		t.Helper()
		if _, err := repo.pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() { _, _ = repo.pool.Exec(ctx, `DROP FUNCTION IF EXISTS test_hold_event_commit() CASCADE`) })
	exec(`CREATE OR REPLACE FUNCTION test_hold_event_commit() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN PERFORM pg_advisory_xact_lock_shared(747500173); RETURN NULL; END $$`)
	exec(`CREATE CONSTRAINT TRIGGER test_hold_event_commit AFTER INSERT ON autoscan_events
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION test_hold_event_commit()`)

	for name, in := range map[string]EventCreate{
		"poll":    {DeliveryMode: DeliveryModePoll},
		"webhook": {DeliveryMode: DeliveryModeWebhook, SkipRunningCheck: true},
	} {
		t.Run(name, func(t *testing.T) {
			in.SourceID, in.PluginID, in.CapabilityID, in.StartedAt = src.ID, src.PluginID, src.CapabilityID, time.Now()
			holder, err := repo.pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin lock holder: %v", err)
			}
			defer func() { _ = holder.Rollback(ctx) }()
			if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
				t.Fatalf("hold commit: %v", err)
			}

			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			type result struct {
				id  int64
				err error
			}
			done := make(chan result, 1)
			go func() {
				id, err := repo.CreateEvent(callCtx, in)
				done <- result{id, err}
			}()
			for waiting, deadline := false, time.Now().Add(10*time.Second); !waiting; {
				if time.Now().After(deadline) {
					t.Fatal("the commit never waited on the lock")
				}
				if err := repo.pool.QueryRow(ctx, `SELECT EXISTS (
					SELECT 1 FROM pg_locks
					WHERE locktype = 'advisory' AND NOT granted AND objid = $1
					  AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`, lockKey).Scan(&waiting); err != nil {
					t.Fatalf("read locks: %v", err)
				}
			}
			cancel()
			if err := holder.Rollback(ctx); err != nil {
				t.Fatalf("release commit: %v", err)
			}

			got := <-done
			if got.err != nil || got.id == 0 {
				t.Fatalf("CreateEvent = %d, %v, want the stored event's ID", got.id, got.err)
			}
			if err := repo.FinishEvent(ctx, EventFinish{ID: got.id, Status: EventStatusError}); err != nil {
				t.Fatalf("finish event: %v", err)
			}
		})
	}
}
