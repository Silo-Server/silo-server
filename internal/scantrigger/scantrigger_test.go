package scantrigger

import (
	"context"
	"errors"

	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeFolderRepo struct {
	folders []*models.MediaFolder
}

func (r *fakeFolderRepo) GetByID(_ context.Context, id int) (*models.MediaFolder, error) {
	for _, folder := range r.folders {
		if folder.ID == id {
			return folder, nil
		}
	}
	return nil, catalog.ErrFolderNotFound
}

func (r *fakeFolderRepo) List(context.Context) ([]*models.MediaFolder, error) {
	return r.folders, nil
}

func TestResolverResolvesVanishedMediaFile(t *testing.T) {
	for _, tc := range []struct {
		name        string
		libraryType string
		wantMode    string
		wantDir     bool
	}{
		// A replaced video reconciles through its directory so the upgrade's
		// other changes (deleted version, rewritten sidecars) land too.
		{name: "Movie.mkv", libraryType: "movies", wantMode: ModeSubtree, wantDir: true},
		{name: "Episode.mkv", libraryType: "tv", wantMode: ModeSubtree, wantDir: true},
		{name: "Book.epub", libraryType: "ebooks", wantMode: ModeFile},
		{name: "Audiobook.m4b", libraryType: "audiobooks", wantMode: ModeFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			mediaDir := filepath.Join(root, "Title")
			if err := os.Mkdir(mediaDir, 0o755); err != nil {
				t.Fatal(err)
			}
			vanished := filepath.Join(mediaDir, tc.name)
			repo := &fakeFolderRepo{folders: []*models.MediaFolder{{
				ID:      20,
				Name:    "Media",
				Type:    tc.libraryType,
				Enabled: true,
				Paths:   []string{root},
			}}}

			target, err := NewResolver(repo).ResolveVanishedPath(context.Background(), vanished, "autoscan")
			if err != nil {
				t.Fatalf("ResolveVanishedPath returned error: %v", err)
			}
			wantPath := vanished
			if tc.wantDir {
				wantPath = mediaDir
			}
			if target.Folder == nil || target.Folder.ID != 20 || target.Mode != tc.wantMode || target.Path != wantPath {
				t.Fatalf("unexpected target: %#v", target)
			}
		})
	}
}

func TestResolverRejectsVideoFileWhoseDirectoryCannotBeInspected(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "Locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	movieDir := filepath.Join(locked, "Movie (2026)")
	if err := os.Mkdir(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	vanished := filepath.Join(movieDir, "Movie (2026).mkv")
	// Removing search permission on the parent makes stat of the movie
	// directory fail with EACCES rather than ENOENT.
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	repo := &fakeFolderRepo{folders: []*models.MediaFolder{{
		ID:      24,
		Name:    "Movies",
		Type:    "movies",
		Enabled: true,
		Paths:   []string{root},
	}}}

	_, err := NewResolver(repo).ResolveVanishedPath(context.Background(), vanished, "autoscan")
	var reqErr *RequestError
	if !errors.As(err, &reqErr) {
		t.Fatalf("expected RequestError, got %T: %v", err, err)
	}
	if reqErr.Reason != ReasonPathPermissionDenied && reqErr.Reason != ReasonPathNotInspectable {
		t.Fatalf("unexpected reason: %#v", reqErr)
	}
}
