package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type bulkProgressStore struct {
	userstore.UserStore
	profiles  []string
	items     []string
	watched   map[string]bool // items whose stored progress is already watched
	stale     map[string]bool // dated writes the store rejects as older
	latched   []string
	unmarked  map[string]bool // items marked unwatched after a stale completion
	positions map[string]float64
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
	// The bridge retains its preexisting write semantics and wire fields.
	out, err = h.SyncProgress(ctx, 17, "child", []ProgressSyncUpdate{{MediaItemID: "legacy"}})
	if err != nil || out[0].Status != "ok" || len(store.items) != 2 {
		t.Fatalf("bridge=%+v %v", out, err)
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

type progressEpisodeLookupFunc func(context.Context, []string) ([]*models.Episode, error)

func (f progressEpisodeLookupFunc) GetByIDs(ctx context.Context, ids []string) ([]*models.Episode, error) {
	return f(ctx, ids)
}

// Progress events name an episode's series, so a client that hasn't cached the
// episode can still refresh its series and seasons (#796). The series come
// from one lookup for the batch; a failed lookup still publishes, without them.
// A series is named only for an episode the viewer may see.
func TestSyncProgressEventsNameTheEpisodeSeries(t *testing.T) {
	scoped := access.SetScope(t.Context(), access.Scope{AllowedLibraryIDs: []int{4}})
	episodes := func(ids ...string) progressEpisodeLookupFunc {
		return func(_ context.Context, asked []string) ([]*models.Episode, error) {
			var out []*models.Episode
			for _, id := range asked {
				if slices.Contains(ids, id) {
					out = append(out, &models.Episode{ContentID: id, SeriesID: "series-of-" + id})
				}
			}
			return out, nil
		}
	}
	sync := func(t *testing.T, ctx context.Context, lookup ProgressEpisodeLookup, accessible map[string]bool, updates []ProgressSyncUpdate) map[string]string {
		t.Helper()
		hub := evt.NewHub("test", nil)
		events, unsubscribe := hub.Subscribe()
		defer unsubscribe()
		h := NewProgressHandler(&bulkProgressProvider{store: &bulkProgressStore{}})
		h.EventsHub = hub
		h.EpisodeLookup = lookup
		h.LibraryLookup = &fakeProgressLookup{accessible: accessible}
		if _, err := h.SyncProgress(ctx, 17, "child", updates); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for range updates {
			select {
			case env := <-events:
				var p userStateEventPayload
				if err := json.Unmarshal(env.Data, &p); err != nil {
					t.Fatal(err)
				}
				if p.Change != "progress" {
					t.Fatalf("change = %q", p.Change)
				}
				got[p.ContentID] = p.SeriesID
			default:
				t.Fatalf("published %d events, want %d", len(got), len(updates))
			}
		}
		return got
	}

	// v2: the sync's own access check covers the series.
	lookups := 0
	counting := func(ctx context.Context, ids []string) ([]*models.Episode, error) {
		lookups++
		return episodes("episode-1")(ctx, ids)
	}
	got := sync(t, scoped, progressEpisodeLookupFunc(counting), map[string]bool{"episode-1": true, "movie-1": true},
		[]ProgressSyncUpdate{{MediaItemID: "episode-1", CheckAccess: true}, {MediaItemID: "movie-1", CheckAccess: true}})
	if lookups != 1 || got["episode-1"] != "series-of-episode-1" || got["movie-1"] != "" {
		t.Fatalf("checked sync: series=%v after %d lookups", got, lookups)
	}

	// v1 writes unchecked IDs; only those the viewer's scope allows get a series.
	got = sync(t, scoped, episodes("episode-in", "episode-out"), map[string]bool{"episode-in": true},
		[]ProgressSyncUpdate{{MediaItemID: "episode-in"}, {MediaItemID: "episode-out"}})
	if got["episode-in"] != "series-of-episode-in" || got["episode-out"] != "" {
		t.Fatalf("unchecked sync: series=%v, want only the in-scope episode's", got)
	}
	// Without a viewer scope there is nothing to check unchecked IDs against.
	got = sync(t, t.Context(), episodes("episode-in"), map[string]bool{"episode-in": true},
		[]ProgressSyncUpdate{{MediaItemID: "episode-in"}})
	if got["episode-in"] != "" {
		t.Fatalf("unscoped sync named series %q", got["episode-in"])
	}

	// A failed lookup still publishes, without series.
	got = sync(t, scoped, progressEpisodeLookupFunc(func(context.Context, []string) ([]*models.Episode, error) {
		return nil, errors.New("database down")
	}), map[string]bool{"episode-1": true}, []ProgressSyncUpdate{{MediaItemID: "episode-1", CheckAccess: true}})
	if got["episode-1"] != "" {
		t.Fatalf("failed lookup named series %q", got["episode-1"])
	}
}

func (s *bulkProgressStore) SetProgress(_ context.Context, profile, item string, _, _ float64, _ userstore.ProgressThresholds) error {
	s.profiles = append(s.profiles, profile)
	s.items = append(s.items, item)
	return nil
}

func (s *bulkProgressStore) GetProgress(_ context.Context, _, item string) (*userstore.WatchProgress, error) {
	if s.watched[item] || s.positions[item] > 0 {
		return &userstore.WatchProgress{MediaItemID: item, Completed: s.watched[item], PositionSeconds: s.positions[item]}, nil
	}
	return nil, nil
}

func (s *bulkProgressStore) SetProgressIfNewer(_ context.Context, _, item string, _, _ float64, _ bool, _ time.Time) (bool, error) {
	return !s.stale[item], nil
}

func (s *bulkProgressStore) LatchCompletion(_ context.Context, _, item string, _ time.Time) (bool, error) {
	s.latched = append(s.latched, item)
	return !s.unmarked[item], nil
}

// TestSyncProgressReportsWatchedItems covers a client's progress snapshot
// that finishes an item: like a stop, it reports the watch, which takes a
// finished movie off the watchlist. So does an offline completion older than
// the stored progress. A snapshot short of the threshold, one for an item
// already watched (a retried final snapshot), an older offline write short of
// the threshold, and a completion from before a mark unwatched do not. The
// items' realtime events say the same, so other clients show a finished item at
// once.
func TestSyncProgressReportsWatchedItems(t *testing.T) {
	store := &bulkProgressStore{watched: map[string]bool{"already-watched": true}, stale: map[string]bool{"older-offline": true, "older-partial": true, "unmarked-since": true},
		unmarked: map[string]bool{"unmarked-since": true}}
	h := NewProgressHandler(&bulkProgressProvider{store: store})
	observer := &recordingCompletionObserver{}
	h.CompletionObserver = observer
	h.EventsHub = evt.NewHub("test", nil)
	events, unsubscribe := h.EventsHub.Subscribe()
	defer unsubscribe()
	at := time.Now().Add(-time.Hour)
	out, err := h.SyncProgress(t.Context(), 17, "profile", []ProgressSyncUpdate{
		{MediaItemID: "finished", Position: 3500, Duration: 3600, ForceOverwrite: true},
		{MediaItemID: "halfway", Position: 1800, Duration: 3600, ForceOverwrite: true},
		{MediaItemID: "finished-bridge", Position: 3500, Duration: 3600},
		{MediaItemID: "already-watched", Position: 3500, Duration: 3600, ForceOverwrite: true},
		{MediaItemID: "newer-offline", Position: 3500, Duration: 3600, UpdatedAt: &at},
		{MediaItemID: "older-offline", Position: 3500, Duration: 3600, UpdatedAt: &at},
		{MediaItemID: "older-partial", Position: 1800, Duration: 3600, UpdatedAt: &at},
		{MediaItemID: "unmarked-since", Position: 3500, Duration: 3600, UpdatedAt: &at},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range out {
		if r.Status != "ok" {
			t.Fatalf("result = %+v", out)
		}
	}
	// One report for the batch, carrying only the items it newly finished.
	want := []string{"finished", "finished-bridge", "newer-offline", "older-offline"}
	if len(observer.calls) != 1 || !slices.Equal(observer.calls[0], want) {
		t.Fatalf("completion reports = %v, want one report %v", observer.calls, want)
	}
	var played []string
	for range out {
		select {
		case env := <-events:
			var p userStateEventPayload
			if err := json.Unmarshal(env.Data, &p); err != nil {
				t.Fatal(err)
			}
			if p.Played != nil {
				if !*p.Played {
					t.Fatalf("event for %s says played=false", p.ContentID)
				}
				played = append(played, p.ContentID)
			}
		default:
			t.Fatalf("published fewer than %d events", len(out))
		}
	}
	if !slices.Equal(played, want) {
		t.Fatalf("events with played = %v, want %v", played, want)
	}
	// Latching marks an item watched, so only a completion may ask for it.
	if want := []string{"older-offline", "unmarked-since"}; !slices.Equal(store.latched, want) {
		t.Fatalf("latched completions = %v, want %v", store.latched, want)
	}
}

// TestSyncProgressPeriodicEvents: other clients hold back their refresh for an
// event marked periodic, so a save that finishes the item or puts it in or out
// of In Progress must not carry the mark, whatever its client says.
func TestSyncProgressPeriodicEvents(t *testing.T) {
	store := &bulkProgressStore{
		watched:   map[string]bool{"credits": true, "rewatch-finished": true, "rewatch-started": true},
		positions: map[string]float64{"playing": 600, "seek": 600, "rewatch-finished": 3200, "finished": 3200},
	}
	h := NewProgressHandler(&bulkProgressProvider{store: store})
	h.EventsHub = evt.NewHub("test", nil)
	events, unsubscribe := h.EventsHub.Subscribe()
	defer unsubscribe()
	updates := []ProgressSyncUpdate{
		{MediaItemID: "playing", Position: 610, Periodic: true},
		{MediaItemID: "too-early", Position: 1, Periodic: true},
		{MediaItemID: "credits", Position: 3500, Periodic: true},
		{MediaItemID: "seek", Position: 300},
		{MediaItemID: "first-position", Position: 610, Periodic: true},
		{MediaItemID: "rewatch-started", Position: 610, Periodic: true},
		{MediaItemID: "rewatch-finished", Position: 3500, Periodic: true},
		{MediaItemID: "finished", Position: 3500, Periodic: true},
		{MediaItemID: "finished-before-resumable", Position: 3500, Periodic: true},
	}
	for i := range updates {
		updates[i].Duration, updates[i].ForceOverwrite = 3600, true
	}
	if _, err := h.SyncProgress(t.Context(), 17, "profile", updates); err != nil {
		t.Fatal(err)
	}
	var periodic []string
	for range updates {
		var p userStateEventPayload
		if err := json.Unmarshal((<-events).Data, &p); err != nil {
			t.Fatal(err)
		}
		if p.Periodic {
			periodic = append(periodic, p.ContentID)
		}
	}
	if want := []string{"playing", "too-early", "credits"}; !slices.Equal(periodic, want) {
		t.Fatalf("periodic events = %v, want %v", periodic, want)
	}
}
