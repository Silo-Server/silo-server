package handlers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
)

// flakyScanQueue fails the first scan it is asked to queue.
type flakyScanQueue struct {
	libraryScanQueuer
	calls  int
	queued []int
}

func (q *flakyScanQueue) EnqueueLibraryScan(_ context.Context, folderID int, _ string) (bool, error) {
	q.calls++
	if q.calls == 1 {
		return false, errors.New("scan queue unavailable")
	}
	q.queued = append(q.queued, folderID)
	return true, nil
}

func (q *flakyScanQueue) CancelByLibrary(context.Context, int) (int, error) { return 0, nil }

// TestLibraryRestoredReportsFailedSetupDB: a restore deletes its follow-up
// only when the library's setup succeeded, so a step that fails must be
// returned, not just logged. The other steps still run, and running it again
// completes the failed one without seeding sections twice.
func TestLibraryRestoredReportsFailedSetupDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	path := filepath.Join(t.TempDir(), "restored")
	folders := catalog.NewFolderRepository(pool)
	folder, err := folders.Create(ctx, catalog.CreateFolderInput{Paths: []string{path}, Type: "movies", Name: "Restored " + filepath.Base(t.TempDir())})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID) })
	queue := &flakyScanQueue{}
	h := &LibraryHandler{folderRepo: folders, SectionRepo: sections.NewRepository(pool), ScanQueue: queue}
	countSections := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM page_sections WHERE library_id = $1`, folder.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if err := h.LibraryRestored(ctx, folder.ID); err == nil {
		t.Fatal("a failed first scan was reported as success")
	}
	// Sections wait for the restore's own (LibrarySectionsRestored).
	if n := countSections(); n != 0 {
		t.Fatalf("the library's set-up seeded %d sections before the restore wrote its own", n)
	}
	if err := h.LibraryRestored(ctx, folder.ID); err != nil {
		t.Fatalf("retry = %v", err)
	}
	if len(queue.queued) != 1 || queue.queued[0] != folder.ID {
		t.Fatalf("queued scans = %v", queue.queued)
	}
	if err := h.LibrarySectionsRestored(ctx, folder.ID); err != nil {
		t.Fatal(err)
	}
	seeded := countSections()
	if seeded == 0 {
		t.Fatal("no default sections were seeded")
	}
	if err := h.LibrarySectionsRestored(ctx, folder.ID); err != nil {
		t.Fatal(err)
	}
	if n := countSections(); n != seeded {
		t.Fatalf("seeding again added sections: %d, then %d", seeded, n)
	}
}

// insertMetadataProvider adds an enabled plugin installation with one
// metadata provider capability, removed when the test ends.
func insertMetadataProvider(t *testing.T, pool *pgxpool.Pool, pluginID string) int {
	t.Helper()
	ctx := t.Context()
	var id int
	if err := pool.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled) VALUES ($1, '1.0.0', '/nonexistent', true) RETURNING id`, pluginID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE id = $1`, id) })
	if _, err := pool.Exec(ctx, `INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata) VALUES ($1, 'metadata_provider.v1', 'meta', '{}')`, id); err != nil {
		t.Fatal(err)
	}
	return id
}
