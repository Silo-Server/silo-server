package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
)

func TestABSWatcherSkipsArchiveFolderDB(t *testing.T) {
	pool := multinodeTestPool(t)
	root := t.TempDir()
	path := filepath.Join(root, "__MACOSX", "Book", "part.mp3")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	repo := catalog.NewFolderRepository(pool)
	folder, err := repo.Create(t.Context(), catalog.CreateFolderInput{Name: "Watcher", Type: "audiobooks", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Delete(context.WithoutCancel(t.Context()), folder.ID) })

	// A file may already be back when the watcher reports its removal.
	admin := absLibraryAdmin{h: handlers.NewLibraryHandler(repo, nil, nil, pool, nil)}
	for _, scan := range []func(context.Context, int64, string) error{admin.ScanLibrary, admin.ScanVanishedPath} {
		err := scan(t.Context(), int64(folder.ID), path)
		if refusal, ok := errors.AsType[*abs.AdminError](err); !ok || !refusal.Ignored {
			t.Errorf("watcher returned %v, want an ignored path before dispatch", err)
		}
	}
}

func TestABSAdminErrorMarksIgnoredScanPaths(t *testing.T) {
	refusal := func(reason scantrigger.Reason) error {
		return (&handlers.APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: "refused"}).
			WithCause(&scantrigger.RequestError{Status: http.StatusBadRequest, Reason: reason})
	}
	var ae *abs.AdminError
	if !errors.As(absAdminError(refusal(scantrigger.ReasonPathIgnored)), &ae) || !ae.Ignored || ae.Status != http.StatusBadRequest {
		t.Fatalf("path_ignored: got %+v, want an ignored 400", ae)
	}
	if !errors.As(absAdminError(refusal(scantrigger.ReasonUnsupportedExtension)), &ae) || ae.Ignored {
		t.Fatalf("unsupported_extension: got %+v, want a refusal that is not ignored", ae)
	}
}
