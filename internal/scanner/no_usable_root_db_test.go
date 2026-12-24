package scanner

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A library whose only path cleans to "." has no root a full scan can walk.
// The scan must refuse to run rather than treat every cataloged file as
// lying outside the library's roots and delete it.
func TestFullScanWithNoUsableRootKeepsCatalogDB(t *testing.T) {
	pool := newScannerTestPool(t)
	library := newBatchedScanLibrary(t, pool, "series", batchedScanFiles, 0)
	library.scan("initial scan")
	countFiles := func() int {
		return library.count("count files", `SELECT count(*) FROM media_files WHERE media_folder_id = $1`)
	}
	before := countFiles()
	if before == 0 {
		t.Fatal("initial scan cataloged no files")
	}

	for _, path := range []string{".", "./", "a/.."} {
		folder := &models.MediaFolder{ID: library.folder.ID, Type: library.folder.Type, Paths: []string{path}, Enabled: true}
		if _, err := library.scanner.ScanFolder(t.Context(), folder); err == nil {
			t.Errorf("scan with path %q: want an error, got none", path)
		}
		if after := countFiles(); after != before {
			t.Fatalf("scan with path %q: library has %d files, want %d", path, after, before)
		}
	}
}
