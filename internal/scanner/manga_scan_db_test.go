package scanner

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"testing"
)

// A manga scan reads the state of many chapters at once. After that an
// overlapping scan can mark one missing, cut it off from its series, or index a
// version of it that is gone again. The scan must index such a chapter instead
// of skipping it as unchanged.
func TestMangaScanIndexesChaptersDroppedMeanwhileDB(t *testing.T) {
	l := newBookInfoLibrary(t, "manga")
	chapter := func(n, pages int) string {
		rel := fmt.Sprintf("Shared Manga/Shared Manga c%03d.cbz", n)
		var archive bytes.Buffer
		w := zip.NewWriter(&archive)
		for page := range pages {
			if _, err := w.Create(fmt.Sprintf("%03d.jpg", page)); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		l.write(rel, archive.String())
		return rel
	}
	changed, dropped, unlinked, replaced := chapter(1, 1), chapter(2, 1), chapter(3, 1), chapter(4, 1)
	l.scan()

	// A lock on the changed chapter's row holds the scan while the others change.
	chapter(1, 2)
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
	l.exec(`UPDATE media_files SET missing_since = NOW() WHERE file_path = $1`, l.path(dropped))
	l.exec(`DELETE FROM manga_chapters WHERE chapter_content_id = (SELECT content_id FROM media_files WHERE file_path = $1)`, l.path(unlinked))
	l.exec(`UPDATE media_files SET file_size = file_size + 100 WHERE file_path = $1`, l.path(replaced))
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{changed, dropped, unlinked, replaced} {
		info, err := os.Stat(l.path(rel))
		if err != nil {
			t.Fatal(err)
		}
		var listed bool
		if err := l.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files mf JOIN manga_chapters mc ON mc.chapter_content_id = mf.content_id
			WHERE mf.file_path = $1 AND mf.missing_since IS NULL AND mf.file_size = $2)`, l.path(rel), info.Size()).Scan(&listed); err != nil {
			t.Fatal(err)
		}
		if !listed {
			t.Errorf("%s is missing, has no series, or has another file's size after the scan", rel)
		}
	}
}
