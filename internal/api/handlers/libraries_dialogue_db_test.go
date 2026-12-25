package handlers

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// TestLibraryDialogueProcessingPersistsDB: the Watch Companion opt-in is off
// for a new library, create and update save it, and an update that leaves it
// out keeps what the library had.
func TestLibraryDialogueProcessingPersistsDB(t *testing.T) {
	pool := matchTestPool(t)
	ctx := t.Context()
	h := &LibraryHandler{folderRepo: catalog.NewFolderRepository(pool), ScanQueue: &flakyScanQueue{calls: 1}}

	create := func(name string, on bool) LibraryView {
		t.Helper()
		view, err := h.CreateLibrary(ctx, LibraryCreateRequest{
			Name: name, Type: "movies", Paths: []string{t.TempDir()}, DialogueProcessingEnabled: on,
		})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_folders WHERE id = $1`, view.ID)
		})
		return view
	}
	// check compares the view the handler answered, the library's entry in the
	// admin list and the stored column.
	check := func(step string, view LibraryView, want bool) {
		t.Helper()
		var stored bool
		if err := pool.QueryRow(ctx, `SELECT dialogue_processing_enabled FROM media_folders WHERE id = $1`, view.ID).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		all, err := h.ListLibraries(ctx)
		if err != nil {
			t.Fatal(err)
		}
		listed := !want
		for _, lib := range all {
			if lib.ID == view.ID {
				listed = lib.DialogueProcessingEnabled
			}
		}
		if view.DialogueProcessingEnabled != want || listed != want || stored != want {
			t.Errorf("%s: view %v, listed %v, stored %v, want %v", step, view.DialogueProcessingEnabled, listed, stored, want)
		}
	}
	update := func(id int, req LibraryUpdateRequest) LibraryView {
		t.Helper()
		view, err := h.UpdateLibrary(ctx, id, 0, req)
		if err != nil {
			t.Fatalf("update %d: %v", id, err)
		}
		return view
	}

	check("a new library without the field", create("Dialogue default", false), false)

	lib := create("Dialogue on", true)
	check("create with true", lib, true)
	check("an update without the field", update(lib.ID, LibraryUpdateRequest{Name: new("Dialogue renamed")}), true)
	check("an update to false", update(lib.ID, LibraryUpdateRequest{DialogueProcessingEnabled: new(false)}), false)
	check("an update to true", update(lib.ID, LibraryUpdateRequest{DialogueProcessingEnabled: new(true)}), true)
}
