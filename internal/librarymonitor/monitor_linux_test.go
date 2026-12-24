//go:build linux

package librarymonitor

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fakeMonitor starts a monitor whose roots all use one fake backend.
func fakeMonitor(t *testing.T, folders *fakeFolders, mutate func(*Config)) (*Monitor, *fakeBackend, *fakeQueue, *fakeStatus) {
	t.Helper()
	b := newFakeBackend("inotify")
	queue := newFakeQueue()
	status := newFakeStatus()
	cfg := testConfig(folders, queue, status)
	cfg.hooks.primary = func(BackendOptions) (Backend, error) { return b, nil }
	if mutate != nil {
		mutate(&cfg)
	}
	return startMonitor(t, cfg), b, queue, status
}

func rowIDs(rows []LibraryStatus) []int {
	ids := make([]int, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.LibraryID)
	}
	return ids
}

func onlyMonitoring(ids ...int) func([]LibraryStatus) bool {
	return func(rows []LibraryStatus) bool {
		if !slices.Equal(rowIDs(rows), ids) {
			return false
		}
		for _, row := range rows {
			if row.State != StateMonitoring {
				return false
			}
		}
		return true
	}
}

func TestOverflowRewalksAndQueuesOneLibraryScanPerLibrary(t *testing.T) {
	rootA, rootB := t.TempDir(), t.TempDir()
	folders := &fakeFolders{}
	folders.set(library(1, rootA), library(2, rootB))
	_, b, queue, status := fakeMonitor(t, folders, nil)
	waitStatus(t, status, "monitoring", onlyMonitoring(1, 2))
	drain(b.calls)

	b.events <- Event{Kind: EventOverflow}
	waitCall(t, b, "add "+rootA, "add "+rootB)
	if b.addCount(rootA) != 2 || b.addCount(rootB) != 2 {
		t.Fatalf("add counts = %d, %d, want a re-walk of each root", b.addCount(rootA), b.addCount(rootB))
	}
	got := waitTargets(t, queue, "1 library  realtime_monitor", "2 library  realtime_monitor")
	if len(got) != 2 {
		t.Fatalf("enqueued %v, want exactly the two library scans", got)
	}
}

// RemoveRoot can hang on a dead mount. It must not run under the monitor's
// lock, which the status loop and Stop take.
func TestHungRemoveRootDoesNotHoldTheMonitorLock(t *testing.T) {
	rootA, rootB := t.TempDir(), t.TempDir()
	folders := &fakeFolders{}
	folders.set(library(1, rootA), library(2, rootB))
	m, b, _, status := fakeMonitor(t, folders, func(cfg *Config) {
		cfg.hooks.stopWait = 20 * time.Millisecond
	})
	waitStatus(t, status, "monitoring", onlyMonitoring(1, 2))
	hung := make(chan struct{})
	t.Cleanup(func() { close(hung) })
	b.mu.Lock()
	b.removeBlock[rootA] = hung
	b.mu.Unlock()

	folders.set(library(2, rootB))
	m.Poke()
	waitCall(t, b, "removing "+rootA)
	waitStatus(t, status, "library 1 gone while its release hangs", onlyMonitoring(2))
	stopped := make(chan struct{})
	go func() {
		m.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(waitTimeout):
		t.Fatal("Stop waited for a hung RemoveRoot")
	}
}

func TestRootLostReportsUnavailableAndQueuesNothing(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "media")
	mkdirs(t, parent, "media/Movie")
	folders := &fakeFolders{}
	folders.set(library(1, root))
	attempts := make(chan State, 16)
	m, b, queue, status := fakeMonitor(t, folders, func(cfg *Config) {
		cfg.hooks.afterAttempt = func(_ string, state State) { attempts <- state }
	})
	waitStatus(t, status, "monitoring", onlyMonitoring(1))
	<-attempts

	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	b.events <- Event{Kind: EventDelete, Dir: root, Name: "Movie", IsDir: true}
	b.events <- Event{Kind: EventRootLost, Root: root}
	waitStatus(t, status, "root unavailable", hasState(1, StateRootUnavailable))

	// Still missing: stays unavailable instead of disappearing.
	m.Poke()
	if state := <-attempts; state != StateRootUnavailable {
		t.Fatalf("retry of a missing root ended %q, want root_unavailable", state)
	}
	m.mu.Lock()
	rows := m.statusRowsLocked()
	m.mu.Unlock()
	if !hasState(1, StateRootUnavailable)(rows) {
		t.Fatalf("rows after retry = %+v", rows)
	}
	select {
	case batch := <-queue.receipts:
		t.Fatalf("queued %v for a lost root", batchKeys(batch))
	default:
	}

	mkdirs(t, parent, "media")
	m.Poke()
	waitStatus(t, status, "monitoring again", onlyMonitoring(1))
}

func TestWatchLimitReleasesOnlyThatLibrary(t *testing.T) {
	tight, roomy := t.TempDir(), t.TempDir()
	mkdirs(t, tight, "A/1", "A/2", "B/1", "B/2")
	mkdirs(t, roomy, "X/1")
	folders := &fakeFolders{}
	folders.set(library(1, tight), library(2, roomy))

	var limit atomic.Int64
	limit.Store(1234)
	var watchCalls atomic.Int64
	var mu sync.Mutex
	failTight := true
	queue, status := newFakeQueue(), newFakeStatus()
	reconciled := make(chan struct{}, 16)
	cfg := testConfig(folders, queue, status)
	cfg.hooks.afterReconcile = func() { reconciled <- struct{}{} }
	cfg.hooks.inotify = inotifyHooks{
		addWatch: func(fd int, path string, mask uint32) (int, error) {
			watchCalls.Add(1)
			mu.Lock()
			fail := failTight && strings.HasPrefix(path, filepath.Join(tight, "B"))
			mu.Unlock()
			if fail {
				return -1, unix.ENOSPC
			}
			return unix.InotifyAddWatch(fd, path, mask)
		},
		maxUserWatches: func() int { return int(limit.Load()) },
	}
	m := startMonitor(t, cfg)

	rows := waitStatus(t, status, "limit reached", func(rows []LibraryStatus) bool {
		return hasState(1, StateLimitReached)(rows) && hasState(2, StateMonitoring)(rows)
	})
	row, _ := statusOf(rows, 1)
	if row.Directories != 7 || row.Backend != "inotify" {
		t.Fatalf("limit row = %+v, want all 7 directories counted and inotify", row)
	}
	for _, part := range []string{"max_user_watches (1234)", "7 watches", "on the host"} {
		if !strings.Contains(row.Detail, part) {
			t.Errorf("limit detail %q does not contain %q", row.Detail, part)
		}
	}
	if n := m.primary.Directories(tight); n != 0 {
		t.Fatalf("%d watches kept for a library over the limit, want 0", n)
	}

	// Unchanged limit: no retry.
	drain(reconciled)
	adds := watchCalls.Load()
	m.Poke()
	<-reconciled
	m.mu.Lock()
	rows = m.statusRowsLocked()
	m.mu.Unlock()
	if !hasState(1, StateLimitReached)(rows) || watchCalls.Load() != adds {
		t.Fatalf("an unchanged limit was retried: rows %+v", rows)
	}

	mu.Lock()
	failTight = false
	mu.Unlock()
	limit.Store(100_000)
	m.Poke()
	rows = waitStatus(t, status, "recovered after the limit was raised", onlyMonitoring(1, 2))
	if row, _ := statusOf(rows, 1); row.Directories != 7 {
		t.Fatalf("recovered row = %+v", row)
	}
}

// waitTargets waits until every wanted target key has been enqueued and
// returns all keys received.
func waitTargets(t *testing.T, q *fakeQueue, want ...string) []string {
	t.Helper()
	missing := make(map[string]bool, len(want))
	for _, key := range want {
		missing[key] = true
	}
	var got []string
	deadline := time.After(waitTimeout)
	for len(missing) > 0 {
		select {
		case batch := <-q.receipts:
			for _, target := range batch {
				key := targetKey(target)
				got = append(got, key)
				delete(missing, key)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for targets %v; got %v", keys(missing), got)
		}
	}
	return got
}

func keys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func drain[T any](ch chan T) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// fakeMountTable is a mutable mount table for the mounts hook.
type fakeMountTable struct {
	mu      sync.Mutex
	entries []mountEntry
}

func (f *fakeMountTable) set(entries ...mountEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = entries
}

func (f *fakeMountTable) read() ([]mountEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mountEntry(nil), f.entries...), nil
}

func TestMountChangesBelowARootWalkItAgain(t *testing.T) {
	root := t.TempDir()
	folders := &fakeFolders{}
	folders.set(library(1, root))
	table := &fakeMountTable{}
	base := mountEntry{id: 1, dev: "8:1", point: "/", fsType: "ext4"}
	table.set(base)
	walks := make(chan string, 16)
	attempts := make(chan State, 16)
	m, b, _, status := fakeMonitor(t, folders, func(cfg *Config) {
		cfg.hooks.mounts = table.read
		cfg.hooks.afterWalk = func(_, mounts string) { walks <- mounts }
		cfg.hooks.afterAttempt = func(_ string, state State) { attempts <- state }
	})
	waitStatus(t, status, "monitoring", onlyMonitoring(1))
	if got := <-walks; got != base.key() {
		t.Fatalf("recorded mounts = %q, want the covering mount", got)
	}

	// A disk mounted inside the root: walked again.
	disk := mountEntry{id: 2, dev: "7:0", point: filepath.Join(root, "disk1"), fsType: "xfs"}
	table.set(base, disk)
	m.Poke()
	if got := <-walks; !strings.Contains(got, disk.key()) {
		t.Fatalf("re-walk recorded %q, want the new mount", got)
	}

	// Nothing changed: the next check keeps the root without a walk.
	drain(attempts)
	m.Poke()
	<-attempts
	if n := b.addCount(root); n != 2 {
		t.Fatalf("AddRoot called %d times, want no walk for an unchanged mount table", n)
	}

	// A network filesystem mounted inside the root is walked around and
	// named in the detail.
	nas := mountEntry{id: 3, dev: "0:50", point: filepath.Join(root, "nas"), fsType: mountTypeNFS4}
	table.set(base, disk, nas)
	m.Poke()
	rows := waitStatus(t, status, "network mount noted", func(rows []LibraryStatus) bool {
		row, ok := statusOf(rows, 1)
		return ok && strings.Contains(row.Detail, "aren't monitored")
	})
	if row, _ := statusOf(rows, 1); !strings.Contains(row.Detail, filepath.Join(root, "nas")+" (NFS)") {
		t.Fatalf("detail = %q, want the NFS mount named", row.Detail)
	}
}

// A backend whose event stream ends while the monitor runs (its reader
// failed) watches nothing. Its roots must be recorded again with a new
// backend instead of reporting monitoring over a dead stream.
func TestFailedBackendIsReplaced(t *testing.T) {
	root := t.TempDir()
	folders := &fakeFolders{}
	folders.set(library(1, root))
	var (
		mu      sync.Mutex
		created []*fakeBackend
	)
	attempts := make(chan State, 16)
	m, _, _, status := fakeMonitor(t, folders, func(cfg *Config) {
		cfg.hooks.primary = func(BackendOptions) (Backend, error) {
			b := newFakeBackend("inotify")
			mu.Lock()
			created = append(created, b)
			mu.Unlock()
			return b, nil
		}
		cfg.hooks.afterAttempt = func(_ string, state State) { attempts <- state }
	})
	waitStatus(t, status, "monitoring", onlyMonitoring(1))
	if state := <-attempts; state != StateMonitoring {
		t.Fatalf("first attempt ended %q, want monitoring", state)
	}
	mu.Lock()
	first := created[0]
	mu.Unlock()
	waitCall(t, first, "add "+root)

	// The status loop reports only rows that changed, and a replacement fast
	// enough to coalesce "starting" away leaves nothing new to report. Wait
	// for the attempt that records the root again instead.
	_ = first.Close() // the reader fails
	deadline := time.After(waitTimeout)
	for state := StateStarting; state != StateMonitoring; {
		select {
		case state = <-attempts:
		case <-deadline:
			t.Fatal("timed out waiting for the root to be recorded again")
		}
	}
	mu.Lock()
	backends := len(created)
	replaced := backends == 2 && created[1].addCount(root) == 1
	mu.Unlock()
	m.mu.Lock()
	rows := m.statusRowsLocked()
	m.mu.Unlock()
	if !replaced || !onlyMonitoring(1)(rows) {
		t.Fatalf("after the backend failed: %d backends, rows %+v; want monitoring on a second backend", backends, rows)
	}
}
