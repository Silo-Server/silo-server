package scantrigger

import (
	"context"
	"errors"

	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarykind"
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
		{name: "Book.epub", libraryType: "books", wantMode: ModeFile},
		{name: "Audiobook.m4b", libraryType: "books", wantMode: ModeFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			mediaDir := filepath.Join(root, "Title")
			if err := os.Mkdir(mediaDir, 0o755); err != nil {
				t.Fatal(err)
			}
			vanished := filepath.Join(mediaDir, tc.name)
			repo := &fakeFolderRepo{folders: []*models.MediaFolder{{
				ID:          20,
				Name:        "Media",
				Type:        tc.libraryType,
				Enabled:     true,
				Paths:       []string{root},
				BookFormats: librarykind.AllFormats(),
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

// A file of a format the books library does not hold is no scan target, so a
// monitored change of one queues nothing.
func TestResolverRejectsSwitchedOffBookFormat(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"Title.epub", "part.m4b"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("book"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ format, accepted, refused string }{
		{librarykind.FormatEbook, "Title.epub", "part.m4b"},
		{librarykind.FormatAudiobook, "part.m4b", "Title.epub"},
	} {
		resolver := NewResolver(&fakeFolderRepo{folders: []*models.MediaFolder{{
			ID: 20, Type: librarykind.TypeBooks, BookFormats: []string{tc.format}, Enabled: true, Paths: []string{root},
		}}})
		if target, err := resolver.Resolve(t.Context(), Request{Path: filepath.Join(root, tc.accepted), Trigger: "monitor"}); err != nil || target.Mode != ModeFile {
			t.Errorf("%s library, %s: target %+v, error %v; want a file scan", tc.format, tc.accepted, target, err)
		}
		_, err := resolver.Resolve(t.Context(), Request{Path: filepath.Join(root, tc.refused), Trigger: "monitor"})
		if reqErr, ok := errors.AsType[*RequestError](err); !ok || reqErr.Reason != ReasonUnsupportedExtension {
			t.Errorf("%s library, %s: error %v, want an unsupported extension", tc.format, tc.refused, err)
		}
	}
}

// Every info file of a book's folder maps to the one scan of that folder,
// whether it was written or deleted, so a burst of them collapses. Other files,
// and info files directly in the library root, start no scan.
func TestResolverMapsBookInfoFilesToTheirFolder(t *testing.T) {
	root := t.TempDir()
	book := filepath.Join(root, "Author", "Title")
	if err := os.MkdirAll(book, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		libraryType string
		path        string
		want        bool
	}{
		{librarykind.TypeBooks, filepath.Join(book, "metadata.json"), true},
		{librarykind.TypeBooks, filepath.Join(book, "metadata.opf"), true},
		{librarykind.TypeBooks, filepath.Join(book, "Title.OPF"), true},
		{librarykind.TypeBooks, filepath.Join(book, "progress.json"), false},
		{librarykind.TypeBooks, filepath.Join(book, "cover.jpg"), false},
		{librarykind.TypeBooks, filepath.Join(root, "metadata.json"), false},
		{"movies", filepath.Join(book, "metadata.json"), false},
	} {
		resolver := NewResolver(&fakeFolderRepo{folders: []*models.MediaFolder{{
			ID: 20, Type: tc.libraryType, BookFormats: []string{librarykind.FormatAudiobook}, Enabled: true, Paths: []string{root},
		}}})
		check := func(event string, target *Target, err error) {
			t.Helper()
			if tc.want && (err != nil || target.Mode != ModeSubtree || target.Path != book) {
				t.Errorf("%s %s in %s: target %+v, error %v; want a scan of %s", event, filepath.Base(tc.path), tc.libraryType, target, err, book)
			}
			if !tc.want && err == nil {
				t.Errorf("%s %s in %s: target %+v, want none", event, filepath.Base(tc.path), tc.libraryType, target)
			}
		}
		target, err := resolver.ResolveVanishedFile(t.Context(), tc.path, "monitor")
		check("deleted", target, err)
		if err := os.WriteFile(tc.path, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		target, err = resolver.Resolve(t.Context(), Request{Path: tc.path, Trigger: "monitor", SidecarFolder: true})
		check("changed", target, err)
		if err := os.Remove(tc.path); err != nil {
			t.Fatal(err)
		}
	}
}
