package scanner

import "testing"

// The match task runs only when a queue or HasUnmatchedMixed says so. Files of
// mixed libraries have no queue row, so nothing else would get them matched.
func TestHasUnmatchedMixedDB(t *testing.T) {
	pool := newScannerTestPool(t)
	repo := NewFileRepository(pool)
	// Files other tests left in this package's database would count too.
	if _, err := pool.Exec(t.Context(), `UPDATE media_files SET match_suppressed_at = now() WHERE match_suppressed_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	expect := func(step string, want bool) {
		t.Helper()
		if got, err := repo.HasUnmatchedMixed(t.Context()); err != nil || got != want {
			t.Fatalf("%s: HasUnmatchedMixed = %v, %v; want %v", step, got, err, want)
		}
	}
	add := func(folderType string) {
		t.Helper()
		folder := seedDeadRootTestFolder(t, pool, folderType, "Unmatched "+folderType)
		if _, err := pool.Exec(t.Context(), `INSERT INTO media_files (media_folder_id, file_path, file_size) VALUES ($1, $2, 1024)`,
			folder, "/unmatched-"+folderType+"/file.mkv"); err != nil {
			t.Fatal(err)
		}
	}
	add("movies")
	expect("a film, which has its own queue", false)
	add("mixed")
	expect("a file in a mixed library", true)
	if claimed, err := repo.ClaimUnmatchedMixed(t.Context(), 10); err != nil || len(claimed) != 1 {
		t.Fatalf("claimed %d files (%v), want 1", len(claimed), err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE media_files SET match_suppressed_at = now() WHERE match_suppressed_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	expect("matching given up", false)
}
