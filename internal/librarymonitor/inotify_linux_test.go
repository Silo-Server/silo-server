//go:build linux

package librarymonitor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestInotify(t *testing.T, hooks inotifyHooks) *inotifyBackend {
	t.Helper()
	b, err := newInotifyBackend(BackendOptions{Logger: quietLogger()}, hooks)
	if err != nil {
		t.Fatalf("newInotifyBackend: %v", err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Errorf("closing the inotify backend: %v", err)
		}
	})
	return b.(*inotifyBackend)
}

// nextEvents collects events until one satisfies stop, and returns them all.
func nextEvents(t *testing.T, b Backend, stop func(Event) bool) []Event {
	t.Helper()
	var got []Event
	deadline := time.After(waitTimeout)
	for {
		select {
		case ev, ok := <-b.Events():
			if !ok {
				t.Fatalf("events closed; got %+v", got)
			}
			got = append(got, ev)
			if stop(ev) {
				return got
			}
		case <-deadline:
			t.Fatalf("timed out; got %+v", got)
		}
	}
}

func isEvent(kind EventKind, dir, name string) func(Event) bool {
	return func(ev Event) bool { return ev.Kind == kind && ev.Dir == dir && ev.Name == name }
}

func (b *inotifyBackend) watchCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.byWD)
}

func (b *inotifyBackend) pathsWithPrefix(prefix string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for p := range b.byPath {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			out = append(out, p)
		}
	}
	return out
}

func TestInotifyOverlappingRootsShareWatches(t *testing.T) {
	outer := t.TempDir()
	inner := filepath.Join(outer, "Shows")
	mkdirs(t, outer, "Movies/M", "Shows/S/Season 1")
	b := newTestInotify(t, inotifyHooks{})
	ctx := context.Background()
	if err := b.AddRoot(ctx, outer); err != nil {
		t.Fatal(err)
	}
	if err := b.AddRoot(ctx, inner); err != nil {
		t.Fatal(err)
	}
	if got := b.Directories(outer); got != 6 {
		t.Fatalf("outer directories = %d, want 6", got)
	}
	if got := b.Directories(inner); got != 3 {
		t.Fatalf("inner directories = %d, want 3", got)
	}
	if got := b.watchCount(); got != 6 {
		t.Fatalf("watches = %d, want 6 shared across both roots", got)
	}

	// One event per logical path, even though two roots cover it.
	writeFile(t, filepath.Join(inner, "S", "a.mkv"), "x")
	writeFile(t, filepath.Join(outer, "sentinel"), "x")
	events := nextEvents(t, b, isEvent(EventCloseWrite, outer, "sentinel"))
	count := 0
	for _, ev := range events {
		if ev.Kind == EventCloseWrite && ev.Name == "a.mkv" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("got %d close-writes for a.mkv, want 1: %+v", count, events)
	}

	// Removing the inner root keeps the watches the outer root needs.
	b.RemoveRoot(inner)
	if got := b.watchCount(); got != 6 {
		t.Fatalf("watches after removing the inner root = %d, want 6", got)
	}
	writeFile(t, filepath.Join(inner, "S", "b.mkv"), "x")
	nextEvents(t, b, isEvent(EventCloseWrite, filepath.Join(inner, "S"), "b.mkv"))

	b.RemoveRoot(outer)
	if got := b.watchCount(); got != 0 {
		t.Fatalf("watches after removing both roots = %d, want 0", got)
	}
}

func TestInotifyNestedRootLostThroughItsParent(t *testing.T) {
	outer := t.TempDir()
	inner := filepath.Join(outer, "Shows")
	mkdirs(t, outer, "Shows/S")
	b := newTestInotify(t, inotifyHooks{})
	for _, root := range []string{outer, inner} {
		if err := b.AddRoot(context.Background(), root); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(inner, filepath.Join(outer, "Renamed")); err != nil {
		t.Fatal(err)
	}
	nextEvents(t, b, func(ev Event) bool { return ev.Kind == EventRootLost && ev.Root == inner })
	if got := b.Directories(inner); got != 0 {
		t.Fatalf("lost root still records %d directories", got)
	}
	writeFile(t, filepath.Join(outer, "Renamed", "S", "x.mkv"), "x")
	nextEvents(t, b, isEvent(EventCloseWrite, filepath.Join(outer, "Renamed", "S"), "x.mkv"))
}

// A symlink to a directory is walked and recorded like one, but its events
// carry no IN_ISDIR. Renaming or deleting it must still move or drop the
// watches recorded under its name.
func TestInotifySymlinkedDirectoryRenamedAndDeleted(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	mkdirs(t, outside, "Target/Sub")
	if err := os.Symlink(filepath.Join(outside, "Target"), filepath.Join(root, "Link")); err != nil {
		t.Fatal(err)
	}
	b := newTestInotify(t, inotifyHooks{})
	if err := b.AddRoot(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if got := b.Directories(root); got != 3 {
		t.Fatalf("directories = %d, want the root plus the symlinked folder and its child", got)
	}

	mustRename(t, filepath.Join(root, "Link"), filepath.Join(root, "Link2"))
	events := nextEvents(t, b, func(ev Event) bool { return ev.Kind == EventRename })
	if rename := events[len(events)-1]; !rename.IsDir || rename.OldName != "Link" || rename.Name != "Link2" {
		t.Fatalf("rename event = %+v, want a directory rename", rename)
	}
	if stale := b.pathsWithPrefix(filepath.Join(root, "Link")); len(stale) != 0 {
		t.Fatalf("stale paths after renaming the symlink: %v", stale)
	}
	writeFile(t, filepath.Join(outside, "Target", "Sub", "x.mkv"), "x")
	nextEvents(t, b, isEvent(EventCloseWrite, filepath.Join(root, "Link2", "Sub"), "x.mkv"))

	if err := os.Remove(filepath.Join(root, "Link2")); err != nil {
		t.Fatal(err)
	}
	events = nextEvents(t, b, isEvent(EventDelete, root, "Link2"))
	if del := events[len(events)-1]; !del.IsDir {
		t.Fatalf("delete event = %+v, want a vanished directory", del)
	}
	if stale := b.pathsWithPrefix(filepath.Join(root, "Link2")); len(stale) != 0 {
		t.Fatalf("stale paths after deleting the symlink: %v", stale)
	}
	if got := b.watchCount(); got != 1 {
		t.Fatalf("watches = %d, want only the root's", got)
	}
}

// A folder with .nomedia keeps its own watch, so removing the marker is seen:
// the folder is then recorded below and reported for a scan. Adding the
// marker again drops what is below it.
func TestInotifyIgnoreMarkerKeepsItsFolderWatched(t *testing.T) {
	root := t.TempDir()
	movie := filepath.Join(root, "Movie")
	mkdirs(t, root, "Movie/Extras")
	writeFile(t, filepath.Join(movie, ".nomedia"), "")
	b := newTestInotify(t, inotifyHooks{})
	if err := b.AddRoot(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if got := b.pathsWithPrefix(movie); len(got) != 1 {
		t.Fatalf("recorded %v, want only the ignored folder itself", got)
	}

	writeFile(t, filepath.Join(movie, "a.mkv"), "x")
	if err := os.Remove(filepath.Join(movie, ".nomedia")); err != nil {
		t.Fatal(err)
	}
	events := nextEvents(t, b, isEvent(EventMovedTo, root, "Movie"))
	if got := eventStrings(events); len(got) != 1 || !events[0].IsDir {
		t.Fatalf("events = %v, want only the folder reported", got)
	}
	if got := b.pathsWithPrefix(movie); len(got) != 2 {
		t.Fatalf("recorded %v after the marker went, want the folder and Extras", got)
	}
	writeFile(t, filepath.Join(movie, "Extras", "x.mkv"), "x")
	nextEvents(t, b, isEvent(EventCloseWrite, filepath.Join(movie, "Extras"), "x.mkv"))

	writeFile(t, filepath.Join(movie, ".nomedia"), "")
	// The sentinel's event follows the marker's handling.
	writeFile(t, filepath.Join(root, "sentinel"), "x")
	nextEvents(t, b, isEvent(EventCloseWrite, root, "sentinel"))
	if got := b.pathsWithPrefix(movie); len(got) != 1 {
		t.Fatalf("recorded %v after the marker came back, want only the folder", got)
	}
}

func eventStrings(events []Event) []string {
	out := make([]string, 0, len(events))
	for _, ev := range events {
		s := fmt.Sprintf("%s %s", ev.Kind, filepath.Join(ev.Dir, ev.Name))
		if ev.Kind == EventRename {
			s = fmt.Sprintf("%s %s -> %s", ev.Kind, filepath.Join(ev.OldDir, ev.OldName), filepath.Join(ev.Dir, ev.Name))
		}
		if ev.Root != "" {
			s = fmt.Sprintf("%s %s", ev.Kind, ev.Root)
		}
		if ev.Kind == EventOverflow {
			s = ev.Kind.String()
		}
		out = append(out, s)
	}
	return out
}
