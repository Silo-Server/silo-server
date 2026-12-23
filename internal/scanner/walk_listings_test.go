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
