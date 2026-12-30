package scanner

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

type stubDirEntry struct {
	name string
}

func (e stubDirEntry) Name() string               { return e.name }
func (e stubDirEntry) IsDir() bool                { return false }
func (e stubDirEntry) Type() fs.FileMode          { return 0 }
func (e stubDirEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

// Pause the workers admitted past the first batch. Any further wide reads
// must wait while they hold their listings.
func TestWalkBoundsConcurrentWideDirectories(t *testing.T) {
	root := t.TempDir()
	for i := range 8 {
		if err := os.Mkdir(filepath.Join(root, strconv.Itoa(i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		admitted := make(chan struct{}, 8)
		read := func(path string, batch int, beforeMore func() error) ([]os.DirEntry, error) {
			if path == root {
				return fspath.ReadDirBatched(path, batch, beforeMore)
			}
			if err := beforeMore(); err != nil {
				return nil, err
			}
			admitted <- struct{}{}
			<-release
			return []os.DirEntry{stubDirEntry{name: "show.mkv"}}, nil
		}
		walk := newLogicalTreeWalk(walkModeVideo, map[string]struct{}{}, false, read, nil, false)
		done := make(chan error, 1)
		go func() { done <- walk.run(t.Context(), walkTask{logicalPath: root, physicalPath: root, knownDir: true}) }()
		synctest.Wait()
		got := len(admitted)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got != wideListingWorkers || len(walk.files) != 8 {
			t.Fatalf("%d concurrent wide reads, %d files; want %d and 8", got, len(walk.files), wideListingWorkers)
		}
	})
}

// Only the ignore files of a large folder are read for a scan below it. That
// must not pass for the folder's listing, or its theme songs would vanish.
func TestAncestorReadIsNotRememberedAsAListing(t *testing.T) {
	root := t.TempDir()
	const folders = 1000
	for i := range folders {
		if err := os.Mkdir(filepath.Join(root, strconv.Itoa(i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	listings := newWalkListings()
	if entries, err := listings.readAncestor(root); err != nil || len(entries) != 0 {
		t.Fatalf("readAncestor = %d entries, %v; want none", len(entries), err)
	}
	if entries, err := listings.readAndRemember(root); err != nil || len(entries) != folders {
		t.Fatalf("listing after it = %d entries, %v; want %d", len(entries), err, folders)
	}
	if entries, err := listings.readAncestor(root); err != nil || len(entries) != folders {
		t.Fatalf("readAncestor of a remembered folder = %d entries, %v; want %d", len(entries), err, folders)
	}
}
