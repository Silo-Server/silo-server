package scanqueue

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestPruneFinishedDeletesOnlyExpiredUnreferencedRunsDB(t *testing.T) {
	ctx, pool, repo, folderID := openDirectRunTestRepository(t)

	// The prune is table-wide, so the cutoffs lie far in the past: rows other
	// tests write at the same time are all newer.
	other := time.Date(2001, time.June, 1, 0, 0, 0, 0, time.UTC)
	cutoffs := PruneCutoffs{Autoscan: other.AddDate(0, 0, -60), Other: other}
	old := cutoffs.Autoscan.AddDate(0, 0, -1)

	runID := func(name string) string { return fmt.Sprintf("prune-%d-%s", folderID, name) }
	var eventID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO autoscan_events (plugin_id, capability_id, started_at, completed_at, status, change_log)
		VALUES ('silo.autoscan.test', 'scan-run-prune-test', $1, $1, 'success',
		        jsonb_build_array(jsonb_build_object('scan_run_id', $2::text), jsonb_build_object('scan_run_id', NULL)))
		RETURNING id`, old, runID("named"),
	).Scan(&eventID); err != nil {
		t.Fatalf("seed autoscan event: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM autoscan_events WHERE id = $1`, eventID)
	})

	for _, run := range []struct {
		name, trigger, status string
		finished              time.Time
		event                 *int64
	}{
		{"completed", "realtime_monitor", StatusCompleted, other.AddDate(0, 0, -1), nil},
		{"failed", "admin_library_refresh", StatusFailed, other.AddDate(0, 0, -1), nil},
		{"cancelled", "library_scan", StatusCancelled, other.AddDate(0, 0, -1), nil},
		{"autoscan-old", TriggerAutoscan, StatusCompleted, old, nil},
		{"recent", "realtime_monitor", StatusCompleted, other.AddDate(0, 0, 1), nil},
		{"autoscan-recent", TriggerAutoscan, StatusCompleted, cutoffs.Autoscan.AddDate(0, 0, 1), nil},
		{"accepted", "realtime_monitor", StatusAccepted, old, nil},
		{"running", "library_scan", StatusRunning, old, nil},
		{"linked", TriggerAutoscan, StatusCompleted, old, &eventID},
		{"named", TriggerAutoscan, StatusCompleted, old, nil},
	} {
		// Every run was requested long ago, so only its finish time can keep it.
		if _, err := pool.Exec(ctx, `
			INSERT INTO scan_runs (id, media_folder_id, mode, path, trigger, status, requested_at, completed_at, autoscan_event_id)
			VALUES ($1, $2, 'subtree', $1, $3, $4, $5, CASE WHEN $4 IN ('accepted', 'running') THEN NULL ELSE $6::timestamptz END, $7)`,
			runID(run.name), folderID, run.trigger, run.status, old, run.finished, run.event,
		); err != nil {
			t.Fatalf("seed %s run: %v", run.name, err)
		}
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, first_seen_scan_run_id) VALUES ($1, $2, $2)`,
		folderID, runID("completed"),
	); err != nil {
		t.Fatalf("seed media file: %v", err)
	}

	prune := func(batchSize, maxBatches int, want PruneResult) {
		t.Helper()
		if got, err := repo.PruneFinished(ctx, cutoffs, batchSize, maxBatches); err != nil || got != want {
			t.Fatalf("PruneFinished = %+v, %v; want %+v", got, err, want)
		}
	}
	prune(1, 3, PruneResult{Deleted: 3, LimitReached: true})
	prune(10, 10, PruneResult{Deleted: 1})

	var kept []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(id) FROM scan_runs WHERE media_folder_id = $1`, folderID).Scan(&kept); err != nil {
		t.Fatalf("list scan runs: %v", err)
	}
	want := []string{runID("recent"), runID("autoscan-recent"), runID("accepted"), runID("running"), runID("linked"), runID("named")}
	slices.Sort(kept)
	slices.Sort(want)
	if !slices.Equal(kept, want) {
		t.Fatalf("kept %v, want %v", kept, want)
	}

	// Deleting a run must not write the files it first saw: a library's first
	// scan saw them all.
	var firstSeen *string
	if err := pool.QueryRow(ctx, `SELECT first_seen_scan_run_id FROM media_files WHERE file_path = $1`, runID("completed")).Scan(&firstSeen); err != nil {
		t.Fatalf("read media file: %v", err)
	}
	if firstSeen == nil {
		t.Fatal("pruning a run rewrote a file it first saw")
	}

	// Once the event is gone, the runs it held go too.
	if _, err := pool.Exec(ctx, `DELETE FROM autoscan_events WHERE id = $1`, eventID); err != nil {
		t.Fatalf("delete event: %v", err)
	}
	prune(10, 10, PruneResult{Deleted: 2})
}
