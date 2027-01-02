package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
)

// TestCreateLibraryDisabledDB: a library created disabled is stored that way.
// While it is off, nothing scans it, not even a folder change; turning it on
// queues one scan, also when it was scanned before.
func TestCreateLibraryDisabledDB(t *testing.T) {
	pool := matchTestPool(t)
	ctx := t.Context()
	queue := &flakyScanQueue{calls: 1}
	h := &LibraryHandler{folderRepo: catalog.NewFolderRepository(pool), ScanQueue: queue}

	view, err := h.CreateLibrary(ctx, LibraryCreateRequest{
		Name: "Created disabled", Type: "movies", Paths: []string{t.TempDir()},
		Enabled: new(false), AutoTranslateMetadata: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_folders WHERE id = $1`, view.ID)
	})
	if view.Enabled || !view.AutoTranslateMetadata {
		t.Fatalf("enabled %v, auto-translate %v; want false, true", view.Enabled, view.AutoTranslateMetadata)
	}
	if len(queue.queued) != 0 {
		t.Fatalf("a disabled library queued scans %v", queue.queued)
	}

	update := func(req LibraryUpdateRequest) {
		t.Helper()
		if _, err := h.UpdateLibrary(ctx, view.ID, 0, req); err != nil {
			t.Fatal(err)
		}
	}
	for round := 1; round <= 2; round++ {
		update(LibraryUpdateRequest{Paths: &[]string{t.TempDir()}})
		if len(queue.queued) != round-1 {
			t.Fatalf("round %d: changing folders while off queued scans %v", round, queue.queued)
		}
		update(LibraryUpdateRequest{Enabled: new(true)})
		update(LibraryUpdateRequest{Enabled: new(true)}) // changes nothing
		if len(queue.queued) != round || queue.queued[round-1] != view.ID {
			t.Fatalf("round %d: scans after turning on = %v, want %d of library %d", round, queue.queued, round, view.ID)
		}
		if _, err := pool.Exec(ctx, `UPDATE media_folders SET last_scanned_at = now() WHERE id = $1`, view.ID); err != nil {
			t.Fatal(err)
		}
		update(LibraryUpdateRequest{Enabled: new(false)})
	}
}

// TestLibraryTurnedOnWhileOldScanStopsDB: a library turned off and on again
// gets its scan even if the scan that turning it off stopped has not returned
// yet. That scan drops any follow-up it owes when it ends as canceled.
func TestLibraryTurnedOnWhileOldScanStopsDB(t *testing.T) {
	pool := matchTestPool(t)
	ctx := t.Context()
	folders := catalog.NewFolderRepository(pool)
	runs := scanqueue.NewRepository(pool)
	h := &LibraryHandler{folderRepo: folders, ScanQueue: scanqueue.NewService(runs, folders, nil, nil, ctx, 1, 1)}

	view, err := h.CreateLibrary(ctx, LibraryCreateRequest{Name: "Off and on", Type: "movies", Paths: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_folders WHERE id = $1`, view.ID)
	})
	old, err := runs.ClaimNextAccepted(ctx, 1, 1)
	if err != nil || old.MediaFolderID != view.ID {
		t.Fatalf("claim the first scan: %+v, %v", old, err)
	}

	for _, enabled := range []bool{false, true} {
		if _, err := h.UpdateLibrary(ctx, view.ID, 0, LibraryUpdateRequest{Enabled: &enabled}); err != nil {
			t.Fatal(err)
		}
	}
	// The old scan's worker returns now. Its claim may already be gone.
	if _, err := runs.CancelClaim(ctx, old.ID, old.StartedAt); err != nil && !errors.Is(err, scanqueue.ErrScanRunNotFound) {
		t.Fatal(err)
	}
	var queued int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM scan_runs WHERE media_folder_id = $1 AND status = 'accepted'`, view.ID).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Fatalf("%d scans queued after turning the library on, want 1", queued)
	}
}

// TestLibraryRelativePathsDB: a relative folder is refused, except one a
// library already has, so that library can still be edited.
func TestLibraryRelativePathsDB(t *testing.T) {
	pool := matchTestPool(t)
	ctx := t.Context()
	folders := catalog.NewFolderRepository(pool)
	h := &LibraryHandler{folderRepo: folders, ScanQueue: &flakyScanQueue{calls: 1}}
	refused := func(step string, err error) {
		t.Helper()
		if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Field != "paths" {
			t.Errorf("%s = %v, want a paths field error", step, err)
		}
	}

	view, err := h.CreateLibrary(ctx, LibraryCreateRequest{Name: "Relative", Type: "movies", Paths: []string{"relative/new"}})
	refused("create", err)
	if err == nil {
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, view.ID)
	}

	saved, err := folders.Create(ctx, catalog.CreateFolderInput{Name: "Relative saved", Type: "movies", Paths: []string{"relative/saved"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_folders WHERE id = $1`, saved.ID)
	})
	if _, err := h.UpdateLibrary(ctx, saved.ID, 0, LibraryUpdateRequest{Name: new("Renamed"), Paths: &[]string{"relative/saved"}}); err != nil {
		t.Errorf("saving the folder the library already has: %v", err)
	}
	_, err = h.UpdateLibrary(ctx, saved.ID, 0, LibraryUpdateRequest{Paths: &[]string{"relative/saved", "relative/other"}})
	refused("adding a relative folder", err)
}
