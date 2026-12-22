package adminjob

import (
	"errors"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A worker can die after committing the deletion but before publishing it.
// A retry finds the folder gone and must still notify surviving nodes.
func TestLibraryDeleteRetryPublishesAfterCommitDB(t *testing.T) {
	pool := lifecycleRepo(t).pool
	var id int
	if err := pool.QueryRow(t.Context(), "SELECT nextval(pg_get_serial_sequence('media_folders', 'id'))").Scan(&id); err != nil {
		t.Fatal(err)
	}
	bus := &libraryRefreshTestEventBus{}
	executor := NewLibraryDeleteExecutor(catalog.NewFolderRepository(pool), nil, nil, bus)
	if _, err := executor.Execute(t.Context(), DeleteLibraryRequest{LibraryID: id}, nil); !errors.Is(err, catalog.ErrFolderNotFound) {
		t.Fatalf("retry = %v, want missing folder", err)
	}
	if len(bus.events) != 1 || bus.events[0].Type != cache.EventScanComplete || bus.events[0].Payload != strconv.Itoa(id) {
		t.Fatalf("retry published %v, want scan_complete for %d", bus.events, id)
	}
}
