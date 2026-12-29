package catalog

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A library's claim on a file another library owns ends only when the file is
// really gone. An empty root is what a dropped mount leaves, whatever protected
// roots the scan passes, and a row that moved meanwhile was judged at its old path.
func TestDropExcludedSharedFilesNeedsProofDB(t *testing.T) {
	ctx := t.Context()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("drop-shared-%d", time.Now().UnixNano())
	libraries, _ := seedLibrariesWithOneItemEach(t, pool, prefix)
	owner, sharing := libraries[0], libraries[1]
	root := t.TempDir()
	path := filepath.Join(root, "Gone.mkv")
	batchEquivExec(t, pool, `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, sharing, root)
	var id int
	if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, file_path, shared_library_ids) VALUES ($1, $2, ARRAY[$3::int]) RETURNING id`,
		owner, path, sharing).Scan(&id); err != nil {
		t.Fatal(err)
	}
	claimed := func() (claimed bool) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT shared_library_ids <> '{}' FROM media_files WHERE id = $1`, id).Scan(&claimed); err != nil {
			t.Fatal(err)
		}
		return claimed
	}

	if err := DropExcludedSharedFiles(ctx, pool, sharing, nil); err != nil {
		t.Fatal(err)
	}
	if !claimed() {
		t.Fatal("an empty root dropped the claim")
	}

	// The root is back, without the file, while another scan moves its row.
	if err := os.WriteFile(filepath.Join(root, "Other.mkv"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	move, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = move.Rollback(ctx) }()
	if _, err := move.Exec(ctx, `UPDATE media_files SET file_path = $2 WHERE id = $1`, id, filepath.Join(root, "Other.mkv")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- DropExcludedSharedFiles(ctx, pool, sharing, nil) }()
	waitForLockWaiter(t, pool, move.Conn().PgConn().PID())
	if err := move.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !claimed() {
		t.Fatal("the claim of a row that moved was dropped for its old path")
	}

	batchEquivExec(t, pool, `UPDATE media_files SET file_path = $2 WHERE id = $1`, id, path)
	if err := DropExcludedSharedFiles(ctx, pool, sharing, nil); err != nil {
		t.Fatal(err)
	}
	if claimed() {
		t.Fatal("a file gone from a healthy root kept its claim")
	}
}
