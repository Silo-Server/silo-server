package scanner

import "testing"

// A full ebook scan reads the state of many books at once. A book that is away
// for a moment after that can be marked missing by an overlapping scan of its
// folder. The full scan finds the file on disk and must bring the book back
// instead of skipping it as unchanged.
func TestEbookFullScanRestoresBookDroppedMeanwhileDB(t *testing.T) {
	l := newBookInfoLibrary(t, "ebooks")
	const changed, away = "First/Changed.fb2", "Second/Away.fb2"
	l.fb2(changed, "Changed Book", "Author")
	l.fb2(away, "Away Book", "Author")
	l.fb2("Second/Stays.fb2", "Staying Book", "Author")
	l.scan()
	id := l.id(away)

	// A lock on the changed book's row holds the full scan.
	l.fb2(changed, "Changed Book Again", "Author")
	ctx := t.Context()
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM media_files WHERE file_path = $1 FOR UPDATE`, l.path(changed)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- l.scanWith(l.scanner) }()
	awaitBlockedBy(t, l.pool, backendPID(t, tx), done)

	l.rename(away, "../away.fb2")
	if result, err := l.scanner.ScanSubtree(ctx, l.folder, l.path("Second")); err != nil || result.Missing != 1 {
		t.Fatalf("the overlapping scan returned %+v, %v, want one missing book", result, err)
	}
	l.rename("../away.fb2", away)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	var present bool
	if err := l.pool.QueryRow(ctx, `SELECT missing_since IS NULL AND content_id = $3 AND EXISTS (
			SELECT 1 FROM media_item_libraries m WHERE m.content_id = mf.content_id AND m.media_folder_id = $1)
		FROM media_files mf WHERE media_folder_id = $1 AND file_path = $2`, l.folder.ID, l.path(away), id).Scan(&present); err != nil {
		t.Fatal(err)
	}
	if !present {
		t.Error("the book is still missing after the full scan")
	}
}
