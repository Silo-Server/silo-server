package catalog

import (
	"fmt"
	"testing"
	"time"
)

// A missing move source can outlive its membership. Keep the item and its
// metadata until the same full inventory can retire the file as abandoned.
func TestFolderMembershipPreservesPendingMovesDB(t *testing.T) {
	ctx := t.Context()
	pool := newTestPool(t)
	folders, items := seedLibrariesWithOneItemEach(t, pool, fmt.Sprintf("move-hold-%d", time.Now().UnixNano()))
	folder, item := folders[0], items[0]
	var heldAt time.Time
	err := pool.QueryRow(ctx, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, missing_since, updated_at, identity_json)
		VALUES ($1, $2, $3, 1024, NOW() - INTERVAL '3 days', NOW() - INTERVAL '2 days', '{"pending_move":true}')
		RETURNING updated_at`, item, folder, "/"+item+".mkv").Scan(&heldAt)
	if err != nil {
		t.Fatal(err)
	}
	repo := NewLibraryItemRepository(pool).WithRemovalGrace(time.Hour)
	removed, deleted, _, err := repo.ReconcileItemMemberships(ctx, folder, []string{item}, nil)
	if err != nil || removed != 1 || deleted != 0 {
		t.Fatalf("partial scan removed %d memberships and %d items, want 1 and 0: %v", removed, deleted, err)
	}

	check := func(at time.Time, protected []string, want int) {
		t.Helper()
		_, deleted, _, err := repo.WithScanInventory(at, nil).ReconcileFolderMembership(ctx, folder, protected)
		if err != nil || deleted != want {
			t.Fatalf("inventory %v protected %v deleted %d items, want %d: %v", at, protected, deleted, want, err)
		}
	}
	check(heldAt, nil, 0)
	check(heldAt.Add(time.Second), []string{"/other-root"}, 0)
	// A renewal in flight at deletion time must settle before the purge
	// can decide that this old hold has been abandoned.
	renew, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = renew.Rollback(ctx) }()
	var renewedAt time.Time
	err = renew.QueryRow(ctx, `
		UPDATE media_files SET updated_at = clock_timestamp()
		WHERE content_id = $1 RETURNING updated_at`, item).Scan(&renewedAt)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, n, _, err := repo.WithScanInventory(heldAt.Add(time.Second), nil).ReconcileFolderMembership(ctx, folder, nil)
		if err == nil && n != 0 {
			err = fmt.Errorf("deleted %d items during renewal", n)
		}
		done <- err
	}()
	waitForLockWaiter(t, pool, renew.Conn().PgConn().PID())
	if err := renew.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	check(renewedAt.Add(time.Second), nil, 1)
}
