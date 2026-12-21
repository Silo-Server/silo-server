package scanqueue

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestPruneFinishedKeepsActiveRecentAndEventLinkedRunsDB(t *testing.T) {
	ctx, pool, repo, folderID := openDirectRunTestRepository(t)

	// The prune is table-wide, so the test passes cutoffs far in the past:
	// rows other tests write at the same time are all newer than them.
	other := time.Date(2001, time.June, 1, 0, 0, 0, 0, time.UTC)
	autoscanCutoff := other.AddDate(0, 0, -60)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM autoscan_events WHERE capability_id = 'scan-run-prune-test'`)
	})

	var eventID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO autoscan_events (plugin_id, capability_id, started_at, completed_at, status)
		VALUES ('silo.autoscan.test', 'scan-run-prune-test', $1, $1, 'success')
		RETURNING id`, autoscanCutoff.AddDate(0, 0, -10),
	).Scan(&eventID); err != nil {
		t.Fatalf("seed autoscan event: %v", err)
	}

	seq := 0
	seed := func(trigger, status string, requested time.Time, event *int64) string {
		t.Helper()
		seq++
		id := fmt.Sprintf("prune-test-%d-%d", folderID, seq)
		var completed *time.Time
		if status != StatusAccepted && status != StatusRunning {
			completed = &requested
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO scan_runs (id, media_folder_id, mode, path, trigger, status, requested_at, completed_at, autoscan_event_id)
			VALUES ($1, $2, 'subtree', $3, $4, $5, $6, $7, $8)`,
			id, folderID, fmt.Sprintf("/media/%d", seq), trigger, status, requested, completed, event,
		); err != nil {
			t.Fatalf("seed scan run: %v", err)
		}
		return id
	}

	oldMonitor := seed("realtime_monitor", StatusCompleted, other.AddDate(0, 0, -1), nil)
	oldFailed := seed("admin_library_refresh", StatusFailed, other.AddDate(0, 0, -2), nil)
	oldCancelled := seed("library_scan", StatusCancelled, other.AddDate(0, 0, -3), nil)
	recentMonitor := seed("realtime_monitor", StatusCompleted, other.AddDate(0, 0, 1), nil)
	oldAccepted := seed("realtime_monitor", StatusAccepted, other.AddDate(0, 0, -4), nil)
	oldRunning := seed("library_scan", StatusRunning, other.AddDate(0, 0, -5), nil)
	// An autoscan run between the two cutoffs is inside the autoscan window.
	autoscanInWindow := seed(TriggerAutoscan, StatusCompleted, autoscanCutoff.AddDate(0, 0, 1), nil)
	autoscanOld := seed(TriggerAutoscan, StatusCompleted, autoscanCutoff.AddDate(0, 0, -1), nil)
	autoscanLinked := seed(TriggerAutoscan, StatusCompleted, autoscanCutoff.AddDate(0, 0, -10), &eventID)

	// One row per batch, so the run also covers the budget and its report.
	result, err := repo.PruneFinished(ctx, PruneCutoffs{Autoscan: autoscanCutoff, Other: other}, 1, 3)
	if err != nil {
		t.Fatalf("PruneFinished: %v", err)
	}
	if result.Deleted != 3 || !result.LimitReached {
		t.Fatalf("first run = %+v, want 3 deleted with the limit reached", result)
	}
	result, err = repo.PruneFinished(ctx, PruneCutoffs{Autoscan: autoscanCutoff, Other: other}, 10, 10)
	if err != nil {
		t.Fatalf("PruneFinished: %v", err)
	}
	if result.Deleted != 1 || result.LimitReached {
		t.Fatalf("second run = %+v, want the last 1 deleted", result)
	}

	remaining := func() []string {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT id FROM scan_runs WHERE media_folder_id = $1 ORDER BY id`, folderID)
		if err != nil {
			t.Fatalf("list scan runs: %v", err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("scan id: %v", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("list scan runs: %v", err)
		}
		return ids
	}
	got := remaining()
	want := []string{recentMonitor, oldAccepted, oldRunning, autoscanInWindow, autoscanLinked}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("kept %v, want %v (deleted %v)", got, want, []string{oldMonitor, oldFailed, oldCancelled, autoscanOld})
	}

	// Once its event is pruned, the linked run goes on the next cleanup.
	if _, err := pool.Exec(ctx, `DELETE FROM autoscan_events WHERE id = $1`, eventID); err != nil {
		t.Fatalf("delete event: %v", err)
	}
	if _, err := repo.PruneFinished(ctx, PruneCutoffs{Autoscan: autoscanCutoff, Other: other}, 10, 10); err != nil {
		t.Fatalf("PruneFinished: %v", err)
	}
	if got := remaining(); slices.Contains(got, autoscanLinked) {
		t.Fatalf("kept %v, want the run of the pruned event deleted", got)
	}
}

// An event whose change joined a run another event started names the run in
// its change log, with no link. The run outlives the event that started it
// until the event naming it is pruned.
func TestPruneFinishedKeepsRunsNamedInARetainedChangeLogDB(t *testing.T) {
	ctx, pool, repo, folderID := openDirectRunTestRepository(t)
	other := time.Date(2001, time.June, 1, 0, 0, 0, 0, time.UTC)
	autoscanCutoff := other.AddDate(0, 0, -60)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM autoscan_events WHERE capability_id = 'scan-run-prune-named-test'`)
	})

	id := fmt.Sprintf("prune-named-test-%d", folderID)
	requested := autoscanCutoff.AddDate(0, 0, -1)
	if _, err := pool.Exec(ctx, `
		INSERT INTO scan_runs (id, media_folder_id, mode, path, trigger, status, requested_at, completed_at)
		VALUES ($1, $2, 'subtree', '/media/joined', $3, $4, $5, $5)`,
		id, folderID, TriggerAutoscan, StatusCompleted, requested,
	); err != nil {
		t.Fatalf("seed scan run: %v", err)
	}
	var eventID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO autoscan_events (plugin_id, capability_id, started_at, completed_at, status, change_log)
		VALUES ('silo.autoscan.test', 'scan-run-prune-named-test', $1, $1, 'success',
		        jsonb_build_array(jsonb_build_object('source_path', '/media/joined', 'outcome', 'reused', 'scan_run_id', $2::text)))
		RETURNING id`, requested, id,
	).Scan(&eventID); err != nil {
		t.Fatalf("seed autoscan event: %v", err)
	}
	kept := func() bool {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM scan_runs WHERE id = $1`, id).Scan(&n); err != nil {
			t.Fatalf("count scan run: %v", err)
		}
		return n == 1
	}

	if _, err := repo.PruneFinished(ctx, PruneCutoffs{Autoscan: autoscanCutoff, Other: other}, 10, 10); err != nil {
		t.Fatalf("PruneFinished: %v", err)
	}
	if !kept() {
		t.Fatal("deleted a run a retained event's change log names")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM autoscan_events WHERE id = $1`, eventID); err != nil {
		t.Fatalf("delete event: %v", err)
	}
	if _, err := repo.PruneFinished(ctx, PruneCutoffs{Autoscan: autoscanCutoff, Other: other}, 10, 10); err != nil {
		t.Fatalf("PruneFinished: %v", err)
	}
	if kept() {
		t.Fatal("kept the run after the event naming it was pruned")
	}
}
