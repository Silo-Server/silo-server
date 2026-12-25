package handlers

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type bulkProgressStore struct {
	userstore.UserStore
	profiles []string
	items    []string
	watched  map[string]bool // items whose stored progress is already watched
	stale    map[string]bool // dated writes the store rejects as older
	latched  []string
	unmarked map[string]bool // items marked unwatched after a stale completion
}

func (s *bulkProgressStore) UpdateProgress(_ context.Context, profile, item string, _, _ float64, _ userstore.ProgressThresholds) error {
	s.profiles = append(s.profiles, profile)
	s.items = append(s.items, item)
	return nil
}

type bulkProgressProvider struct {
	userstore.UserStoreProvider
	store *bulkProgressStore
	user  int
}

func (p *bulkProgressProvider) ForUser(_ context.Context, user int) (userstore.UserStore, error) {
	p.user = user
	return p.store, nil
}

func TestSyncProgressNativeVisibilityAndSelectedStore(t *testing.T) {
	store := &bulkProgressStore{}
	provider := &bulkProgressProvider{store: store}
	lookup := &fakeProgressLookup{accessible: map[string]bool{"visible": true}}
	h := NewProgressHandler(provider)
	h.LibraryLookup = lookup
	ctx := access.SetScope(t.Context(), access.Scope{AllowedLibraryIDs: []int{4}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}})
	out, err := h.SyncProgress(ctx, 17, "child", []ProgressSyncUpdate{{MediaItemID: "hidden", CheckAccess: true}, {MediaItemID: "visible", CheckAccess: true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].FailureStatus != 404 || out[1].Status != "ok" || provider.user != 17 || len(store.items) != 1 || store.items[0] != "visible" || store.profiles[0] != "child" {
		t.Fatalf("result=%+v user=%d items=%v profiles=%v", out, provider.user, store.items, store.profiles)
	}
	if len(lookup.gotAllowed) != 1 || lookup.gotAllowed[0] != 4 || lookup.gotRating != "PG" {
		t.Fatalf("scope not forwarded: %+v", lookup)
	}
}

func TestSyncProgressNativeMissingScopeHasNoWrites(t *testing.T) {
	store := &bulkProgressStore{}
	h := NewProgressHandler(&bulkProgressProvider{store: store})
	h.LibraryLookup = &fakeProgressLookup{accessible: map[string]bool{"item": true}}
	if _, err := h.SyncProgress(t.Context(), 17, "child", []ProgressSyncUpdate{{MediaItemID: "item", CheckAccess: true}}); err == nil {
		t.Fatal("missing viewer scope accepted")
	}
	if len(store.items) != 0 {
		t.Fatalf("unscoped writes=%v", store.items)
	}
}

// A batch asks for one recommendation rebuild when any of its writes changes
// what they are built from, and none for positions, skipped writes and writes
// another device has overtaken. It reports an item as watched only for the
// write that finished it: a retry must not take a re-added movie off the
// watchlist again.
func TestSyncProgressReportsOnlySignalChanges(t *testing.T) {
	now := time.Now()
	save := func(item string, position float64) ProgressSyncUpdate {
		return ProgressSyncUpdate{MediaItemID: item, Position: position, Duration: 100}
	}
	dated := func(item string, position float64) ProgressSyncUpdate {
		update := save(item, position)
		update.UpdatedAt = &now
		return update
	}
	forced := save("book", 30)
	forced.ForceOverwrite = true

	for _, tc := range []struct {
		name     string
		updates  []ProgressSyncUpdate
		rebuilds int
		watched  []string // items reported as just watched
	}{
		{"positions", []ProgressSyncUpdate{forced, save("film", 1), dated("film", 40)}, 0, nil},
		{"an overtaken position", []ProgressSyncUpdate{dated("overtaken", 60)}, 0, nil},
		{"an overtaken finish", []ProgressSyncUpdate{dated("overtaken", 100)}, 1, []string{"overtaken"}},
		{"a finished item sent again", []ProgressSyncUpdate{save("seen", 100)}, 0, nil},
		{"a finished item played again", []ProgressSyncUpdate{save("seen", 30)}, 0, nil},
		{"a finish sent twice in one batch", []ProgressSyncUpdate{dated("film", 100), dated("film", 100)}, 1, []string{"film"}},
		{"a finish whose earlier progress can't be read", []ProgressSyncUpdate{save("unreadable", 100)}, 1, []string{"unreadable"}},
		{"a mixed batch", []ProgressSyncUpdate{forced, dated("film", 60), dated("episode", 100)}, 1, []string{"episode"}},
	} {
		store := &bulkProgressStore{
			stale:   map[string]bool{"overtaken": true},
			watched: map[string]bool{"seen": true},
		}
		notifier := &countingSignalsNotifier{}
		h := NewProgressHandler(&bulkProgressProvider{store: store})
		h.SetSignalsChangedNotifier(notifier)
		observer := &watchedRecorder{}
		h.CompletionObserver = observer
		if _, err := h.SyncProgress(t.Context(), 17, "profile", tc.updates); err != nil {
			t.Fatal(err)
		}
		if notifier.calls != tc.rebuilds {
			t.Errorf("%s: %d rebuilds asked for, want %d", tc.name, notifier.calls, tc.rebuilds)
		}
		if !slices.Equal(observer.items, tc.watched) {
			t.Errorf("%s: reported %v as just watched, want %v", tc.name, observer.items, tc.watched)
		}
	}
}

type watchedRecorder struct{ items []string }

func (r *watchedRecorder) HandleWatchedCompleted(_ context.Context, _ int, _ string, items []string) {
	r.items = append(r.items, items...)
}

func (s *bulkProgressStore) SetProgress(_ context.Context, profile, item string, _, _ float64, _ userstore.ProgressThresholds) error {
	s.profiles = append(s.profiles, profile)
	s.items = append(s.items, item)
	return nil
}

func (s *bulkProgressStore) ListProgressByMediaItems(_ context.Context, _ string, items []string) (map[string]userstore.WatchProgress, error) {
	if slices.Contains(items, "unreadable") {
		return nil, errors.New("read failed")
	}
	stored := make(map[string]userstore.WatchProgress)
	for _, item := range items {
		if s.watched[item] {
			stored[item] = userstore.WatchProgress{MediaItemID: item, Completed: true, UpdatedAt: time.Now().UTC().Format(time.RFC3339)}
		}
	}
	return stored, nil
}

func (s *bulkProgressStore) SetProgressIfNewer(_ context.Context, _, item string, _, _ float64, _ bool, _ time.Time) (bool, error) {
	return !s.stale[item], nil
}

func (s *bulkProgressStore) LatchCompletion(_ context.Context, _, item string, _ time.Time) (bool, error) {
	s.latched = append(s.latched, item)
	return !s.unmarked[item], nil
}
