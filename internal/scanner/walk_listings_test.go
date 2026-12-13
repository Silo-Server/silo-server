package scanner

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

type stubDirEntry struct {
	name string
}

func (e stubDirEntry) Name() string               { return e.name }
func (e stubDirEntry) IsDir() bool                { return false }
func (e stubDirEntry) Type() fs.FileMode          { return 0 }
func (e stubDirEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

func makeStubEntries(n int, nameLen int) []os.DirEntry {
	entries := make([]os.DirEntry, n)
	pad := strings.Repeat("a", max(nameLen-4, 0))
	for i := range n {
		entries[i] = stubDirEntry{name: fmt.Sprintf("%s%04d", pad, i)}
	}
	return entries
}

func TestWalkListingsEvictsByEntryAndByteCaps(t *testing.T) {
	t.Run("entry cap evicts oldest and counts empty dirs", func(t *testing.T) {
		cache := newBoundedWalkListings(8, 1<<20)
		cache.set("/a", makeStubEntries(2, 8))
		cache.set("/b", makeStubEntries(2, 8))
		cache.set("/c", nil) // empty dir still consumes 1 entry slot
		cache.set("/d", makeStubEntries(2, 8))

		// Promote /a so /b becomes the least-recently-used entry.
		if _, ok := cache.get("/a"); !ok {
			t.Fatal("expected /a in cache")
		}

		// Adding 2 more entries pushes total from 7 -> 9 > 8, evicting /b (2).
		cache.set("/e", makeStubEntries(2, 8))

		if _, ok := cache.get("/b"); ok {
			t.Fatal("expected /b to be evicted")
		}
		for _, kept := range []string{"/a", "/c", "/d", "/e"} {
			if _, ok := cache.get(kept); !ok {
				t.Fatalf("expected %s to remain cached", kept)
			}
		}
		if cache.totalEntries > cache.maxEntries {
			t.Fatalf("totalEntries = %d, exceeds max %d", cache.totalEntries, cache.maxEntries)
		}
	})

	t.Run("byte cap evicts oldest", func(t *testing.T) {
		_, singleBytes := walkListingCost("/dir1", "", makeStubEntries(1, 200))
		// Allow 4x a single directory so each fits under the 1/4 single-dir limit,
		// then insert 5 to force eviction.
		cache := newBoundedWalkListings(100, singleBytes*4)
		for i := range 5 {
			dir := fmt.Sprintf("/dir%d", i+1)
			cache.set(dir, makeStubEntries(1, 200))
		}
		if _, ok := cache.get("/dir1"); ok {
			t.Fatal("expected /dir1 to be evicted by byte cap")
		}
		if _, ok := cache.get("/dir5"); !ok {
			t.Fatal("expected /dir5 to remain cached")
		}
		if cache.totalBytes > cache.maxBytes {
			t.Fatalf("totalBytes = %d, exceeds max %d", cache.totalBytes, cache.maxBytes)
		}
	})

	t.Run("oversized directory is skipped without flushing cache and falls back to disk", func(t *testing.T) {
		dir := t.TempDir()
		for i := range 5 {
			p := filepath.Join(dir, fmt.Sprintf("junk-%d.txt", i))
			if err := os.WriteFile(p, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		// Max entries 12 => single-directory cap is 3.
		cache := newBoundedWalkListings(12, 1<<20)
		cache.set("/keep", makeStubEntries(2, 8))
		cache.set(dir, makeStubEntries(1, 8)) // cached initially

		// Reading the 5-entry directory exceeds single-dir cap (3): must not be
		// cached, must drop any stale cached entry for dir, and must keep /keep.
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		cache.set(dir, entries)

		if _, ok := cache.get(dir); ok {
			t.Fatal("expected oversized directory not to be retained")
		}
		if _, ok := cache.get("/keep"); !ok {
			t.Fatal("expected /keep not to be flushed by oversized directory")
		}
		got, err := cache.read(dir)
		if err != nil {
			t.Fatalf("cache.read fallback failed: %v", err)
		}
		if len(got) != 5 {
			t.Fatalf("fallback read returned %d entries, want 5", len(got))
		}
	})

	t.Run("retargeted physical path misses and replaces cached listing", func(t *testing.T) {
		cache := newBoundedWalkListings(64, 32<<10)
		oldEntries := makeStubEntries(1, 8)
		newEntries := makeStubEntries(2, 8)
		cache.setPhysical("/lib/link", "/target-a", oldEntries)

		got, ok := cache.getPhysical("/lib/link", "/target-a")
		if !ok || len(got) != 1 {
			t.Fatalf("matching physical path hit = (%v, %d), want (true, 1)", ok, len(got))
		}
		if _, ok := cache.getPhysical("/lib/link", "/target-b"); ok {
			t.Fatal("expected retargeted physical path to miss cache")
		}
		cache.setPhysical("/lib/link", "/target-b", newEntries)
		got, ok = cache.getPhysical("/lib/link", "/target-b")
		if !ok || len(got) != 2 {
			t.Fatalf("updated physical path hit = (%v, %d), want (true, 2)", ok, len(got))
		}
	})
}

func TestWalkListingsConcurrentAccess(t *testing.T) {
	cache := newBoundedWalkListings(64, 32<<10)
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for i := range 100 {
				dir := fmt.Sprintf("/w%d/d%d", worker, i%25)
				cache.set(dir, makeStubEntries(2, 16))
				_, _ = cache.get(dir)
			}
		})
	}
	wg.Wait()
	if cache.totalEntries > cache.maxEntries || cache.totalBytes > cache.maxBytes {
		t.Fatalf("bounds exceeded: entries=%d/%d bytes=%d/%d",
			cache.totalEntries, cache.maxEntries, cache.totalBytes, cache.maxBytes)
	}
}

func TestLogicalTreeWalkBoundsPendingQueue(t *testing.T) {
	root := t.TempDir()
	var want []string
	for i := range 24 {
		for j := range 6 {
			dir := filepath.Join(root, fmt.Sprintf("show-%02d", i), fmt.Sprintf("season-%02d", j))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, fmt.Sprintf("ep-%02d.mkv", j))
			if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			want = append(want, file)
		}
	}
	slices.Sort(want)

	// Force the root and its children to compete for a single slot. A
	// full queue must let the root descend inline with the slot it owns.
	read := func(path string, _ int, beforeMore func() error) ([]os.DirEntry, error) {
		return fspath.ReadDirBatched(path, 1, beforeMore)
	}
	walk := newLogicalTreeWalk(walkModeVideo, map[string]struct{}{}, false, read, newWalkListings(), false)
	walk.wideListings = make(chan struct{}, 1)
	walk.maxQueue = 4
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := walk.run(ctx, walkTask{logicalPath: root, physicalPath: root}); err != nil {
		t.Fatalf("walk.run: %v", err)
	}
	slices.Sort(walk.files)
	if !slices.Equal(walk.files, want) {
		t.Fatalf("discovered %d files, want %d", len(walk.files), len(want))
	}
	if walk.peakQueue > walk.maxQueue {
		t.Fatalf("peakQueue = %d, exceeds maxQueue %d", walk.peakQueue, walk.maxQueue)
	}
}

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
