package config

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/demomode"
	"github.com/Silo-Server/silo-server/internal/userstore"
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

// Playback progress threshold keys are cached in the same AdminDefaults
// snapshot, read once across repeated ThresholdsFromSettings calls, and
// refreshed immediately when Changed reports an admin write. Demo mode stays
// outside AdminDefaults so it keeps its own fail-closed read semantics.
func TestAdminDefaultsCachesPlaybackProgressThresholds(t *testing.T) {
	ctx := t.Context()
	reader := newFakeManyReader(map[string]string{
		userstore.WatchedThresholdSettingKey:   "80",
		userstore.MinResumeThresholdSettingKey: "10",
		userstore.MinResumeUnitSettingKey:      userstore.MinResumeUnitPercent,
		userstore.MinResumeMinutesSettingKey:   "3",
		demomode.SettingKey:                    demomode.OnValue,
	})
	a, _ := newTestAdminDefaults(t, reader)

	// Unknown-only GetMany must not query the backing store or expose demo mode.
	if got, err := a.GetMany(ctx, demomode.SettingKey, "defaults.ui.theme"); err != nil || len(got) != 0 {
		t.Fatalf("GetMany(unknown) = %v, %v; want empty map", got, err)
	}
	if n := reader.calls.Load(); n != 0 {
		t.Fatalf("reads after unknown-only GetMany = %d, want 0", n)
	}

	for range 3 {
		got := userstore.ThresholdsFromSettings(ctx, a)
		if got.WatchedPct != 80 || got.MinResumePct != 10 || got.MinResumeSeconds != 0 {
			t.Fatalf("thresholds = %+v, want watched=80 minResumePct=10 minResumeSeconds=0", got)
		}
	}
	if n := reader.calls.Load(); n != 1 {
		t.Fatalf("reads after repeated ThresholdsFromSettings = %d, want 1", n)
	}
	for _, want := range []string{
		userstore.WatchedThresholdSettingKey,
		userstore.MinResumeThresholdSettingKey,
		userstore.MinResumeUnitSettingKey,
		userstore.MinResumeMinutesSettingKey,
	} {
		found := false
		for _, key := range reader.keys {
			found = found || key == want
		}
		if !found {
			t.Fatalf("query keys %v miss %s", reader.keys, want)
		}
	}
	for _, key := range reader.keys {
		if key == demomode.SettingKey {
			t.Fatalf("query keys must not include %s", demomode.SettingKey)
		}
	}

	// Changing each threshold key refreshes the snapshot immediately.
	reader.set(userstore.WatchedThresholdSettingKey, "85")
	a.Changed(ctx, userstore.WatchedThresholdSettingKey)
	if got := userstore.ThresholdsFromSettings(ctx, a); got.WatchedPct != 85 || reader.calls.Load() != 2 {
		t.Fatalf("after watched_threshold change: thresholds=%+v calls=%d", got, reader.calls.Load())
	}

	reader.set(userstore.MinResumeThresholdSettingKey, "12")
	a.Changed(ctx, userstore.MinResumeThresholdSettingKey)
	if got := userstore.ThresholdsFromSettings(ctx, a); got.MinResumePct != 12 || reader.calls.Load() != 3 {
		t.Fatalf("after min_resume_threshold change: thresholds=%+v calls=%d", got, reader.calls.Load())
	}

	reader.set(userstore.MinResumeUnitSettingKey, userstore.MinResumeUnitMinutes)
	a.Changed(ctx, userstore.MinResumeUnitSettingKey)
	if got := userstore.ThresholdsFromSettings(ctx, a); got.MinResumeSeconds != 180 || reader.calls.Load() != 4 {
		t.Fatalf("after min_resume_unit change: thresholds=%+v calls=%d", got, reader.calls.Load())
	}

	reader.set(userstore.MinResumeMinutesSettingKey, "5")
	a.Changed(ctx, userstore.MinResumeMinutesSettingKey)
	if got := userstore.ThresholdsFromSettings(ctx, a); got.MinResumeSeconds != 300 || reader.calls.Load() != 5 {
		t.Fatalf("after min_resume_minutes change: thresholds=%+v calls=%d", got, reader.calls.Load())
	}

	// Uncached keys do not trigger a reload.
	a.Changed(ctx, demomode.SettingKey)
	if n := reader.calls.Load(); n != 5 {
		t.Fatalf("reads after unrelated Changed = %d, want 5", n)
	}

	// Nil receiver and nil backing store fall back safely to zero defaults.
	var nilDefaults *AdminDefaults
	if got := userstore.ThresholdsFromSettings(ctx, nilDefaults); got != (userstore.ProgressThresholds{}) {
		t.Fatalf("nil *AdminDefaults thresholds = %+v, want zero", got)
	}
	if got := userstore.ThresholdsFromSettings(ctx, NewAdminDefaults(nil)); got != (userstore.ProgressThresholds{}) {
		t.Fatalf("nil-reader AdminDefaults thresholds = %+v, want zero", got)
	}
}

type gatedManyReader struct {
	calls     atomic.Int32
	started1  chan struct{}
	release1  chan struct{}
	started2  chan struct{}
	release2  chan struct{}
	firstVal  map[string]string
	secondVal map[string]string
}

func (g *gatedManyReader) GetMany(_ context.Context, _ ...string) (map[string]string, error) {
	switch g.calls.Add(1) {
	case 1:
		close(g.started1)
		<-g.release1
		return g.firstVal, nil
	default:
		close(g.started2)
		<-g.release2
		return g.secondVal, nil
	}
}

// When a cold GetMany read is fenced off by a concurrent Changed call and the
// older read returns first, GetMany waits for the superseding refresh rather
// than returning empty defaults while the database is healthy.
func TestAdminDefaultsColdReadWaitsForSupersedingChanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := &gatedManyReader{
			started1: make(chan struct{}),
			release1: make(chan struct{}),
			started2: make(chan struct{}),
			release2: make(chan struct{}),
			firstVal: map[string]string{
				userstore.WatchedThresholdSettingKey: "75",
			},
			secondVal: map[string]string{
				userstore.WatchedThresholdSettingKey: "82",
			},
		}
		a := NewAdminDefaults(reader)

		gotCh := make(chan userstore.ProgressThresholds, 1)
		go func() {
			gotCh <- userstore.ThresholdsFromSettings(t.Context(), a)
		}()
		<-reader.started1

		changedDone := make(chan struct{})
		go func() {
			a.Changed(t.Context(), userstore.WatchedThresholdSettingKey)
			close(changedDone)
		}()
		<-reader.started2

		// Let the older cold read finish first; the fence must discard it
		// while the caller stays blocked waiting for the superseding refresh.
		close(reader.release1)
		synctest.Wait()
		select {
		case got := <-gotCh:
			t.Fatalf("cold GetMany returned early while Changed was in flight: %+v", got)
		default:
		}

		close(reader.release2)
		<-changedDone
		got := <-gotCh
		if got.WatchedPct != 82 {
			t.Fatalf("cold GetMany after superseding Changed = %+v, want watched=82", got)
		}
	})
}

// failFirstReader fails its first read and answers every later one.
type failFirstReader struct {
	calls  atomic.Int32
	values map[string]string
}

func (r *failFirstReader) GetMany(context.Context, ...string) (map[string]string, error) {
	if r.calls.Add(1) == 1 {
		return nil, errors.New("settings unavailable")
	}
	return r.values, nil
}

// When a node's first settings read fails, progress reports during the retry
// delay must still see the stored thresholds: the built-in 90% would mark a
// title watched below the administrator's 95%, and that is never undone.
func TestAdminDefaultsFailedFirstReadKeepsStoredThresholds(t *testing.T) {
	a := NewAdminDefaults(&failFirstReader{values: map[string]string{userstore.WatchedThresholdSettingKey: "95"}})
	if got := userstore.ThresholdsFromSettings(t.Context(), a); got.WatchedPct != 95 {
		t.Fatalf("thresholds after a failed first read = %+v, want watched=95", got)
	}
}

// An admin write reaches Changed twice: directly and as the settings-changed
// event. When the event's read supersedes the write's own, Changed must still
// not return before the new value is served, or the next progress report uses
// the old threshold.
func TestAdminDefaultsSupersededChangedWaitsForNewValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stored := map[string]string{userstore.WatchedThresholdSettingKey: "90"}
		reader := &gatedManyReader{
			started1: make(chan struct{}), release1: make(chan struct{}),
			started2: make(chan struct{}), release2: make(chan struct{}),
			firstVal:  map[string]string{userstore.WatchedThresholdSettingKey: "70"},
			secondVal: map[string]string{userstore.WatchedThresholdSettingKey: "70"},
		}
		a := NewAdminDefaults(reader)
		a.snapshot.Store(&adminDefaultsSnapshot{values: stored, expires: time.Now().Add(time.Hour)})

		gotCh := make(chan int, 1)
		go func() {
			a.Changed(t.Context(), userstore.WatchedThresholdSettingKey)
			gotCh <- userstore.ThresholdsFromSettings(t.Context(), a).WatchedPct
		}()
		<-reader.started1
		go a.Changed(t.Context(), userstore.WatchedThresholdSettingKey)
		<-reader.started2

		close(reader.release1)
		synctest.Wait()
		close(reader.release2)
		if got := <-gotCh; got != 70 {
			t.Fatalf("watched threshold after Changed returned = %d, want 70", got)
		}
	})
}
