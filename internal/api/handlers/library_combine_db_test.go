package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
)

// While two libraries are being combined, no request changes what the preview
// showed of them. Deleting one that was switched off would take its books, the
// ones that moved included.
func TestCombiningLibraryRefusesChangesDB(t *testing.T) {
	h, pool, _ := newBookLibraryHandler(t)
	ctx := t.Context()
	h.JobRepo, h.ChainRepo = adminjob.NewRepository(pool), metadata.NewChainRepository(pool)
	library, err := createTestLibrary(t, h, pool, "books", nil)
	if err != nil {
		t.Fatal(err)
	}
	var user, combine int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1::text, $1::text || '@example.com', '', 'admin') RETURNING id`,
		fmt.Sprintf("combining-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO library_combines (target_library_id, source_library_id, revision, plan) VALUES ($1, 0, '', '{}') RETURNING id`, library.ID).Scan(&combine); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM library_combines WHERE id = $1`, combine)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user)
	})
	off, name := false, "Another name"
	for _, enabled := range []bool{true, false} {
		if _, err := pool.Exec(ctx, `UPDATE library_combines SET finished_at = now() WHERE id = $1`, combine); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE media_folders SET enabled = $2 WHERE id = $1`, library.ID, enabled); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE library_combines SET finished_at = NULL WHERE id = $1`, combine); err != nil {
			t.Fatal(err)
		}
		for request, do := range map[string]func() error{
			"rename": func() error {
				_, err := h.UpdateLibrary(ctx, library.ID, user, LibraryUpdateRequest{Name: &name, Enabled: &off})
				return err
			},
			"other folders": func() error {
				_, err := h.UpdateLibrary(ctx, library.ID, user, LibraryUpdateRequest{Paths: &[]string{t.TempDir()}})
				return err
			},
			"providers": func() error {
				return h.SetLibraryProviders(ctx, library.ID, map[string][]ProviderChainEntryInput{"ebook": {}})
			},
			"refresh": func() error {
				_, err := h.RefreshLibraryMetadata(ctx, library.ID, user, adminjob.LibraryRefreshModeQuick)
				return err
			},
			"delete": func() error { _, err := h.DeleteLibrary(ctx, library.ID, user); return err },
		} {
			if apiErr, ok := errors.AsType[*APIError](do()); !ok || apiErr.Status != http.StatusConflict {
				t.Errorf("%s of a library that is being combined (switched on: %v) = %v, want a conflict", request, enabled, apiErr)
			}
		}
	}
	// What a scan notes stays possible.
	if err := h.folderRepo.UpdateLastScanned(ctx, library.ID, time.Now()); err != nil {
		t.Error(err)
	}
	if _, err := h.folderRepo.Update(ctx, library.ID, catalog.UpdateFolderInput{Name: &name}); !catalog.IsLibraryCombining(err) {
		t.Errorf("a rename that no handler checked = %v, want a refusal", err)
	}
}
