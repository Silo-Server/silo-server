package config

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeManyReader answers GetMany from values and reports each read's call
// number on done when it returns.
type fakeManyReader struct {
	mu     sync.Mutex
	values map[string]string
	keys   []string
	calls  atomic.Int32
	done   chan int32
}

func newFakeManyReader(values map[string]string) *fakeManyReader {
	return &fakeManyReader{values: values, done: make(chan int32, 64)}
}

func (f *fakeManyReader) GetMany(_ context.Context, keys ...string) (map[string]string, error) {
	call := f.calls.Add(1)
	defer func() { f.done <- call }()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = keys
	out := map[string]string{}
	for _, key := range keys {
		if value, ok := f.values[key]; ok {
			out[key] = value
		}
	}
	return out, nil
}

func (f *fakeManyReader) set(key, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[key] = value
}

func (f *fakeManyReader) waitDone(t *testing.T, call int32) {
	t.Helper()
	for got := range f.done {
		if got == call {
			return
		}
	}
}

// waitPublished waits for read number call to return and then for the refresh
// in flight to finish. The fake reports a read done before AdminDefaults
// stores its result, so a test that asserts on the snapshot right after
// waitDone would race the publish.
func waitPublished(t *testing.T, a *AdminDefaults, reader *fakeManyReader, call int32) {
	t.Helper()
	reader.waitDone(t, call)
	a.mu.Lock()
	wait := a.inflight
	a.mu.Unlock()
	if wait != nil {
		<-wait
	}
}

const (
	nextUpModeDefault  = "defaults.ui.next_up_mode"
	newReleasesDefault = "defaults.ui.next_up_new_releases_first"
)

func newTestAdminDefaults(t *testing.T, reader *fakeManyReader) (*AdminDefaults, *atomic.Int64) {
	t.Helper()
	a := NewAdminDefaults(reader)
	var clock atomic.Int64
	clock.Store(time.Unix(1_000_000, 0).UnixNano())
	a.now = func() time.Time { return time.Unix(0, clock.Load()) }
	return a, &clock
}

func advance(clock *atomic.Int64, d time.Duration) { clock.Add(int64(d)) }

func get(t *testing.T, a *AdminDefaults, key string) string {
	t.Helper()
	value, err := a.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("Get(%s): %v", key, err)
	}
	return value
}

// Every administrator default comes from one query, and the snapshot answers
// later reads of any key until it expires; an expired snapshot keeps answering
// while one background read replaces it.
func TestAdminDefaultsReadsEveryKeyInOneQueryPerTTL(t *testing.T) {
	reader := newFakeManyReader(map[string]string{nextUpModeDefault: `"separate"`, newReleasesDefault: "true"})
	a, clock := newTestAdminDefaults(t, reader)

	for range 3 {
		if got := get(t, a, nextUpModeDefault); got != `"separate"` {
			t.Fatalf("next up default = %q", got)
		}
		if got := get(t, a, newReleasesDefault); got != "true" {
			t.Fatalf("new releases default = %q", got)
		}
	}
	if n := reader.calls.Load(); n != 1 {
		t.Fatalf("reads = %d, want 1", n)
	}
	for _, want := range []string{nextUpModeDefault, newReleasesDefault, "defaults.ui.title_art"} {
		found := false
		for _, key := range reader.keys {
			found = found || key == want
		}
		if !found {
			t.Fatalf("query keys %v miss %s", reader.keys, want)
		}
	}

	reader.set(nextUpModeDefault, `"combined"`)
	advance(clock, AdminDefaultsCacheTTL)
	if got := get(t, a, nextUpModeDefault); got != `"separate"` {
		t.Fatalf("expired read = %q, want the previous snapshot while refreshing", got)
	}
	waitPublished(t, a, reader, 2)
	if got := get(t, a, nextUpModeDefault); got != `"combined"` {
		t.Fatalf("after the refresh = %q, want the new value", got)
	}

	// A key that holds no administrator default is never read.
	if got := get(t, a, "defaults.ui.theme"); got != "" {
		t.Fatalf("non-admin-default key = %q", got)
	}
	if n := reader.calls.Load(); n != 2 {
		t.Fatalf("reads = %d, want 2", n)
	}
}
