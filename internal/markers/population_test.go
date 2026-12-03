package markers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Silo-Server/silo-server/internal/models"
)

type populationSettings map[string]string

func (s populationSettings) Get(_ context.Context, key string) (string, error) { return s[key], nil }

// contextSettings reads settings the way the database does: not at all once
// the request context is done.
type contextSettings struct{ populationSettings }

func (s contextSettings) Get(ctx context.Context, key string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.populationSettings.Get(ctx, key)
}

type populationResolver struct{ ids ExternalIDs }

func (r populationResolver) ResolveForFile(context.Context, *models.MediaFile) (ExternalIDs, error) {
	return r.ids, nil
}

type populationProvider struct {
	id       string
	revision string
	fetch    func() (Result, error)
	// fetchContext, when set, replaces fetch for tests that need the
	// request context.
	fetchContext func(context.Context) (Result, error)
	calls        int
}

func (p *populationProvider) ID() string            { return p.id }
func (p *populationProvider) CacheRevision() string { return p.revision }
func (p *populationProvider) FetchMarkers(ctx context.Context, _ Request) (Result, error) {
	p.calls++
	if p.fetchContext != nil {
		return p.fetchContext(ctx)
	}
	return p.fetch()
}

type populationRecorder struct {
	completions map[string]FetchCompletion
	cooldowns   map[string]time.Time
	cached      map[string]Result
	released    []string
	claimed     int
	// state is what State reports, with cached as its answers. Unset, the
	// file is not settled, so every read runs a pass.
	state PopulationState
	// busy is how many reads of the file lease, by State or Busy, find it
	// held. The pass holding it ends just before the first read that finds
	// it free, which runs release once to play that pass.
	busy    int
	release func()
	// stateReads counts State calls.
	stateReads int
	// markerImages is whether the file's library prepares marker images.
	markerImages bool
}

// leaseHeld is one read of the file lease.
func (s *populationRecorder) leaseHeld() bool {
	if s.busy > 0 {
		s.busy--
		return true
	}
	if release := s.release; release != nil {
		s.release = nil
		release()
	}
	return false
}

func (s *populationRecorder) Eligible(context.Context, int) (bool, bool, error) {
	return true, s.markerImages, nil
}
func (s *populationRecorder) State(context.Context, int, string, string, map[string]string) (PopulationState, error) {
	s.stateReads++
	state := s.state
	state.Busy = s.leaseHeld()
	state.Cached = s.cached
	return state, nil
}
func (s *populationRecorder) Busy(context.Context, int) (bool, error) { return s.leaseHeld(), nil }
func (s *populationRecorder) Claim(_ context.Context, id int, provider, identity, _ string, _ bool) (FetchClaim, bool, error) {
	s.claimed++
	return FetchClaim{FileID: id, Provider: provider, Identity: identity, Token: "test-token"}, true, nil
}
func (s *populationRecorder) Complete(_ context.Context, claim FetchClaim, result FetchCompletion) error {
	if s.completions == nil {
		s.completions = make(map[string]FetchCompletion)
	}
	s.completions[claim.Provider] = result
	return nil
}
func (s *populationRecorder) Release(_ context.Context, claim FetchClaim) error {
	s.released = append(s.released, claim.Provider)
	return nil
}
func (s *populationRecorder) Cooldown(_ context.Context, provider, _ string, until time.Time) error {
	if s.cooldowns == nil {
		s.cooldowns = make(map[string]time.Time)
	}
	s.cooldowns[provider] = until
	return nil
}
func (s *populationRecorder) Cached(context.Context, int, string) (map[string]Result, error) {
	return s.cached, nil
}
func (s *populationRecorder) CooldownEnd(context.Context, map[string]string) (time.Time, error) {
	return time.Time{}, nil
}
func (s *populationRecorder) Candidates(context.Context, map[string]string) ([]int, error) {
	return nil, nil
}

func populationFixture(t *testing.T, storage OnlineStorage, provider *populationProvider) (*PopulationService, *populationRecorder) {
	t.Helper()
	registry := NewRegistry(nil)
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	store := &populationRecorder{}
	service := NewPopulationService(PopulationOptions{
		Registry: registry, Store: store,
		Settings: populationSettings{"setup.completed": "true", SettingMode: "online", SettingOnlineStorage: string(storage), SettingLazyPlayback: "true"},
		Resolver: populationResolver{ExternalIDs{Kind: ItemKindEpisode, TmdbID: "42", SeasonNumber: 1, EpisodeNumber: 2}},
	})
	return service, store
}

func TestPopulationOnDemandKeepsManualAndRepeatedRangesWithoutPersisting(t *testing.T) {
	provider := &populationProvider{id: "provider", fetch: func() (Result, error) {
		return Result{Markers: []Marker{
			{Kind: MarkerKindIntro, Start: 0, End: 40 * time.Second},
			{Kind: MarkerKindCredits, Start: 800 * time.Second, End: 850 * time.Second},
			{Kind: MarkerKindCredits, Start: 900 * time.Second, End: 950 * time.Second},
		}}, nil
	}}
	service, store := populationFixture(t, OnlineStorageOnDemand, provider)
	start, end, source := 10.0, 30.0, models.MarkerSourceManual
	file := &models.MediaFile{ID: 1, Duration: 1000, IntroStart: &start, IntroEnd: &end, IntroMarkersSource: &source}
	service.opts.Write = func(context.Context, *models.MediaFile, Result) (bool, error) {
		t.Fatal("on-demand wrote markers")
		return false, nil
	}
	notified := 0
	service.opts.Notify = func(context.Context, *models.MediaFile) error { notified++; return nil }
	for range 2 {
		effective, changed, err := service.Populate(t.Context(), file)
		if err != nil || !changed {
			t.Fatalf("Populate: changed=%v err=%v", changed, err)
		}
		if effective.MarkerThumbnailBaseSegments == nil || len(effective.MarkerThumbnailBaseSegments) != 1 || effective.MarkerThumbnailBaseSegments[0].StartSeconds != 10 {
			t.Fatal("missing canonical edit fence")
		}
		if *effective.IntroStart != 10 || *effective.IntroEnd != 30 || len(effective.MarkerSegments) != 3 {
			t.Fatalf("effective marker projection: %+v", effective.MarkerSegments)
		}
	}
	if provider.calls != 1 {
		t.Fatalf("cached provider requests=%d, want 1", provider.calls)
	}
	// The second read answers from memory without leasing the file or
	// notifying players: the first read's pass notified them of those
	// answers, and a later notice could follow a newer pass's.
	if store.claimed != 2 {
		t.Fatalf("leases=%d, want the first read's file and provider leases only", store.claimed)
	}
	if file.CreditsStart != nil || len(file.MarkerSegments) != 0 {
		t.Fatal("on-demand mutated input")
	}
	if notified != 1 {
		t.Fatalf("notifications=%d, want the first read's only", notified)
	}
	for _, completion := range store.completions {
		if completion.Result != nil {
			t.Fatal("on-demand persisted a provider response")
		}
	}
}

func TestPopulationRequiresCompletedSetup(t *testing.T) {
	provider := &populationProvider{id: "provider", fetch: func() (Result, error) { t.Fatal("request before setup completion"); return Result{}, nil }}
	service, store := populationFixture(t, OnlineStorageStored, provider)
	service.opts.Settings.(populationSettings)["setup.completed"] = "false"
	var logs bytes.Buffer
	service.opts.Registry.logger = slog.New(slog.NewTextHandler(&logs, nil))
	// With online lookups switched off, finishing the wizard would not start
	// them, so the notice must not suggest it.
	service.opts.Settings.(populationSettings)[SettingMode] = "local"
	if _, _, err := service.Refresh(t.Context(), &models.MediaFile{ID: 1}); err != nil || logs.Len() != 0 {
		t.Fatalf("local mode before setup: err=%v logs=%q", err, logs.String())
	}
	service.opts.Settings.(populationSettings)[SettingMode] = "online"
	for range 2 {
		_, changed, err := service.Populate(t.Context(), &models.MediaFile{ID: 1})
		if err != nil || changed || store.claimed != 0 {
			t.Fatalf("before setup: changed=%v err=%v claims=%d", changed, err, store.claimed)
		}
		if _, changed, err := service.Refresh(t.Context(), &models.MediaFile{ID: 1}); err != nil || changed || store.claimed != 0 {
			t.Fatalf("refresh before setup: changed=%v err=%v claims=%d", changed, err, store.claimed)
		}
	}
	// The skip is otherwise silent: playback and admin refresh report a
	// queued lookup that never reaches a provider.
	if got := strings.Count(logs.String(), "paused until the setup wizard is finished"); got != 1 {
		t.Fatalf("setup wait logged %d times, want once:\n%s", got, logs.String())
	}
}

func TestPopulationRejectsFileReplacementDuringLookup(t *testing.T) {
	for _, storage := range []OnlineStorage{OnlineStorageStored, OnlineStorageOnDemand} {
		t.Run(string(storage), func(t *testing.T) {
			file := &models.MediaFile{ID: 1, Duration: 1000, FileHash: "old"}
			provider := &populationProvider{id: "provider", fetch: func() (Result, error) {
				replacement := *file
				replacement.FileHash = "new"
				file = &replacement
				return Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 30 * time.Second}}}, nil
			}}
			service, _ := populationFixture(t, storage, provider)
			service.opts.LoadFile = func(context.Context, int) (*models.MediaFile, error) { copy := *file; return &copy, nil }
			service.opts.Write = func(context.Context, *models.MediaFile, Result) (bool, error) {
				t.Fatal("wrote result for old file")
				return false, nil
			}
			result, changed, err := service.Populate(t.Context(), file)
			if err == nil || changed || result.FileHash != "new" || result.IntroStart != nil {
				t.Fatalf("stale result applied: changed=%v err=%v hash=%q", changed, err, result.FileHash)
			}
		})
	}
}

func TestPopulationQuotaPreservesCachedPreferredProvider(t *testing.T) {
	limited := &populationProvider{id: "preferred", fetch: func() (Result, error) { return Result{}, &RetryAfterError{RetryAfter: 2 * time.Hour} }}
	service, store := populationFixture(t, OnlineStorageStored, limited)
	fallback := &populationProvider{id: "fallback", fetch: func() (Result, error) {
		return Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 40 * time.Second}}}, nil
	}}
	if err := service.opts.Registry.Register(fallback); err != nil {
		t.Fatal(err)
	}
	store.cached = map[string]Result{"preferred": {Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 30 * time.Second}}}}
	var written Result
	service.opts.Write = func(_ context.Context, _ *models.MediaFile, result Result) (bool, error) {
		written = result
		return true, nil
	}
	_, changed, err := service.Populate(t.Context(), &models.MediaFile{ID: 1, Duration: 1000})
	if err == nil || !changed {
		t.Fatalf("partial success: changed=%v err=%v", changed, err)
	}
	if len(written.Markers) != 1 || written.Markers[0].ProviderID != "preferred" || written.Markers[0].End != 30*time.Second {
		t.Fatalf("discarded cached preferred markers: %+v", written)
	}
	if time.Until(store.cooldowns["preferred"]) < 119*time.Minute {
		t.Fatal("provider cooldown was not recorded")
	}
	if store.completions["preferred"].Outcome != "limited" || store.completions["fallback"].Result == nil {
		t.Fatalf("incorrect request states: %+v", store.completions)
	}
}

// Recent releases keep short retries while crowd-sourced markers arrive;
// older ones follow the long durations a quota-limited sync needs.
func TestPopulationStoredFreshnessFollowsReleaseDate(t *testing.T) {
	day := 24 * time.Hour
	for _, tc := range []struct {
		name     string
		markers  []Marker
		released time.Duration
		want     time.Duration
	}{
		{"recent miss", nil, -2 * day, markerRecentMissTTL},
		{"recent hit", []Marker{{Kind: MarkerKindIntro, End: 30 * time.Second}}, -2 * day, markerRecentPositiveTTL},
		{"old miss", nil, -365 * day, markerMissTTL},
		{"old hit", []Marker{{Kind: MarkerKindIntro, End: 30 * time.Second}}, -365 * day, markerPositiveTTL},
		{"upcoming miss", nil, 2 * day, markerRecentMissTTL},
		{"far future miss", nil, 90 * day, markerMissTTL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &populationProvider{id: "provider", fetch: func() (Result, error) { return Result{Markers: tc.markers}, nil }}
			service, store := populationFixture(t, OnlineStorageStored, provider)
			service.opts.Resolver = populationResolver{ExternalIDs{Kind: ItemKindMovie, TmdbID: "42", Released: time.Now().Add(tc.released)}}
			service.opts.Write = func(context.Context, *models.MediaFile, Result) (bool, error) { return true, nil }
			if _, _, err := service.Populate(t.Context(), &models.MediaFile{ID: 1, Duration: 1000}); err != nil {
				t.Fatal(err)
			}
			if got := time.Until(store.completions["provider"].RetryAt); got < tc.want-time.Minute || got > tc.want {
				t.Fatalf("result fresh for %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPopulationDoesNotMarkFailedStorageFresh(t *testing.T) {
	provider := &populationProvider{id: "provider", fetch: func() (Result, error) {
		return Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 30 * time.Second}}}, nil
	}}
	service, store := populationFixture(t, OnlineStorageStored, provider)
	service.opts.Write = func(context.Context, *models.MediaFile, Result) (bool, error) {
		return false, errors.New("write unavailable")
	}
	_, changed, err := service.Populate(t.Context(), &models.MediaFile{ID: 1, Duration: 1000})
	if err == nil || changed {
		t.Fatalf("failed write: changed=%v err=%v", changed, err)
	}
	if completion := store.completions["provider"]; completion.Outcome != "error" || completion.Result != nil {
		t.Fatalf("failed write marked fresh: %+v", completion)
	}
}

func populateRegistryForTest(ctx context.Context, registry *Registry) (Result, bool, error) {
	var result Result
	service := NewPopulationService(PopulationOptions{
		Registry: registry, Store: &populationRecorder{},
		Settings: populationSettings{"setup.completed": "true", SettingMode: "online", SettingOnlineStorage: "stored"},
		Resolver: populationResolver{ids: ExternalIDs{Kind: ItemKindEpisode, TmdbID: "42", SeasonNumber: 1, EpisodeNumber: 1}},
		Write: func(_ context.Context, _ *models.MediaFile, selected Result) (bool, error) {
			result = selected
			return true, nil
		},
	})
	_, _, err := service.Refresh(ctx, &models.MediaFile{ID: 1, Duration: 2000})
	return result, len(result.Markers) > 0, err
}

func TestRegistryPreservesEveryRangeFromWinningProvider(t *testing.T) {
	registry := NewRegistry(nil)
	_ = registry.Register(&fakeProvider{id: "preferred", result: Result{Markers: []Marker{
		{Kind: MarkerKindCredits, Start: 1900 * time.Second, End: 1950 * time.Second},
		{Kind: MarkerKindCredits, Start: 1800 * time.Second, End: 1850 * time.Second},
	}}})
	_ = registry.Register(&fakeProvider{id: "fallback", result: Result{Markers: []Marker{{Kind: MarkerKindCredits, Start: 1600 * time.Second, End: 1999 * time.Second}}}})
	result, ok, err := populateRegistryForTest(t.Context(), registry)
	if err != nil || !ok || len(result.Markers) != 2 {
		t.Fatalf("multi-range merge: %+v, %v", result, err)
	}
	if result.Markers[0].Start != 1800*time.Second || result.Markers[1].Start != 1900*time.Second || result.Markers[0].ProviderID != "preferred" {
		t.Fatalf("merged ranges: %+v", result.Markers)
	}
}

func TestPopulationStoredPlaybackToggleDoesNotBlockExplicitRefresh(t *testing.T) {
	provider := &populationProvider{id: "provider", fetch: func() (Result, error) { return Result{}, nil }}
	service, _ := populationFixture(t, OnlineStorageStored, provider)
	service.opts.Settings.(populationSettings)[SettingLazyPlayback] = "false"
	service.opts.Write = func(context.Context, *models.MediaFile, Result) (bool, error) { return false, nil }
	file := &models.MediaFile{ID: 1, Duration: 1000}
	if _, _, err := service.Populate(t.Context(), file); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 0 {
		t.Fatal("stored playback bypassed disabled lazy lookup")
	}
	if _, _, err := service.Refresh(t.Context(), file); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 1 {
		t.Fatal("explicit refresh did not fetch")
	}
}

func TestPopulationOnDemandRefreshBypassesMemoryCache(t *testing.T) {
	result := Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 10 * time.Second, End: 30 * time.Second}}}
	provider := &populationProvider{id: "provider", fetch: func() (Result, error) { return result, nil }}
	service, store := populationFixture(t, OnlineStorageOnDemand, provider)
	file := &models.MediaFile{ID: 1, Duration: 1000}
	if _, _, err := service.Populate(t.Context(), file); err != nil {
		t.Fatal(err)
	}
	result = Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 10 * time.Second, End: 40 * time.Second}}}
	effective, _, err := service.Refresh(t.Context(), file)
	if err != nil || provider.calls != 2 || effective.IntroEnd == nil || *effective.IntroEnd != 40 {
		t.Fatalf("refresh did not fetch corrected markers: calls=%d markers=%+v err=%v", provider.calls, effective.MarkerSegments, err)
	}
	result = Result{}
	effective, _, err = service.Refresh(t.Context(), file)
	if err != nil || provider.calls != 3 || len(effective.MarkerSegments) != 0 {
		t.Fatalf("refresh did not fetch withdrawn markers: calls=%d markers=%+v err=%v", provider.calls, effective.MarkerSegments, err)
	}
	if _, _, err := service.Populate(t.Context(), file); err != nil || provider.calls != 3 {
		t.Fatalf("ordinary lookup did not reuse refreshed cache: calls=%d err=%v", provider.calls, err)
	}
	for _, completion := range store.completions {
		if completion.Result != nil {
			t.Fatal("on-demand refresh persisted a provider response")
		}
	}
}

func TestPopulationRejectsChangedSettingsAndCredentials(t *testing.T) {
	for _, change := range []string{"mode", "storage", "credentials"} {
		t.Run(change, func(t *testing.T) {
			provider := &populationProvider{id: "provider", revision: "old"}
			service, store := populationFixture(t, OnlineStorageStored, provider)
			provider.fetch = func() (Result, error) {
				switch change {
				case "mode":
					service.opts.Settings.(populationSettings)[SettingMode] = "off"
				case "storage":
					service.opts.Settings.(populationSettings)[SettingOnlineStorage] = "on_demand"
				case "credentials":
					provider.revision = "new"
				}
				return Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 30 * time.Second}}}, nil
			}
			service.opts.Write = func(context.Context, *models.MediaFile, Result) (bool, error) {
				t.Fatal("applied stale settings or credentials")
				return false, nil
			}
			_, changed, _ := service.Populate(t.Context(), &models.MediaFile{ID: 1, Duration: 1000})
			if changed {
				t.Fatal("returned stale overlay")
			}
			if completion := store.completions[provider.id]; completion.Outcome != "error" || completion.Result != nil {
				t.Fatalf("stored stale lookup result: %+v", completion)
			}
		})
	}
}

func TestPopulationReturnsConcurrentManualEditAfterStoredNoOp(t *testing.T) {
	file := &models.MediaFile{ID: 1, Duration: 1000}
	provider := &populationProvider{id: "provider", fetch: func() (Result, error) {
		start, end, source := 15.0, 45.0, models.MarkerSourceManual
		latest := *file
		latest.IntroStart = &start
		latest.IntroEnd = &end
		latest.IntroMarkersSource = &source
		file = &latest
		return Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 30 * time.Second}}}, nil
	}}
	service, _ := populationFixture(t, OnlineStorageStored, provider)
	service.opts.LoadFile = func(context.Context, int) (*models.MediaFile, error) { copy := *file; return &copy, nil }
	service.opts.Write = func(context.Context, *models.MediaFile, Result) (bool, error) { return false, nil }
	result, changed, err := service.Populate(t.Context(), file)
	if err != nil || changed || result.IntroStart == nil || *result.IntroStart != 15 || *result.IntroEnd != 45 {
		t.Fatalf("lost concurrent manual edit: changed=%v err=%v file=%+v", changed, err, result)
	}
}

func TestPopulationUsesPriorityChangedDuringFetch(t *testing.T) {
	first := &populationProvider{id: "first"}
	service, _ := populationFixture(t, OnlineStorageStored, first)
	config := &ProviderConfigStore{cache: map[string]ProviderConfig{
		"first":  {Provider: "first", FetchEnabled: true, FetchPriority: 1},
		"second": {Provider: "second", FetchEnabled: true, FetchPriority: 2},
	}}
	service.opts.Registry.UseConfigStore(config)
	first.fetch = func() (Result, error) {
		config.mu.Lock()
		config.cache["first"] = ProviderConfig{Provider: "first", FetchEnabled: true, FetchPriority: 3}
		config.mu.Unlock()
		return Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 30 * time.Second}}}, nil
	}
	second := &populationProvider{id: "second", fetch: func() (Result, error) {
		return Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 40 * time.Second}}}, nil
	}}
	if err := service.opts.Registry.Register(second); err != nil {
		t.Fatal(err)
	}
	var written Result
	service.opts.Write = func(_ context.Context, _ *models.MediaFile, result Result) (bool, error) {
		written = result
		return true, nil
	}
	if _, _, err := service.Populate(t.Context(), &models.MediaFile{ID: 1, Duration: 1000}); err != nil {
		t.Fatal(err)
	}
	if len(written.Markers) != 1 || written.Markers[0].ProviderID != "second" || first.calls != 1 || second.calls != 1 {
		t.Fatalf("stale priority or repeated fetch: %+v; calls=%d/%d", written.Markers, first.calls, second.calls)
	}
}

// expiringContext is a caller context with a read's short deadline, which
// passes when expire is called, so a test can run it out mid-request without
// racing a timer.
type expiringContext struct {
	context.Context
	expired chan struct{}
}

func newExpiringContext(parent context.Context) *expiringContext {
	return &expiringContext{Context: parent, expired: make(chan struct{})}
}

func (c *expiringContext) expire()                     { close(c.expired) }
func (c *expiringContext) Done() <-chan struct{}       { return c.expired }
func (c *expiringContext) Deadline() (time.Time, bool) { return time.Now().Add(5 * time.Second), true }
func (c *expiringContext) Err() error {
	select {
	case <-c.expired:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A viewer leaving, or a read running out its own short deadline, says
// nothing about the provider. The request must not be stored as a provider
// failure, which would hold the title in failure backoff with no markers.
func TestPopulationCanceledLookupIsNotAProviderFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		code codes.Code
		want error
		// start returns the caller context and a function that ends it.
		start func(context.Context) (context.Context, func())
	}{
		{"viewer left", codes.Canceled, context.Canceled, func(parent context.Context) (context.Context, func()) {
			ctx, cancel := context.WithCancel(parent)
			return ctx, cancel
		}},
		{"read deadline", codes.DeadlineExceeded, context.DeadlineExceeded, func(parent context.Context) (context.Context, func()) {
			ctx := newExpiringContext(parent)
			return ctx, ctx.expire
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, end := tc.start(t.Context())
			provider := &populationProvider{id: "provider", fetchContext: func(ctx context.Context) (Result, error) {
				end()
				<-ctx.Done()
				// Plugin providers answer through gRPC, which reports the
				// caller's cancellation as a status error.
				return Result{}, status.Error(tc.code, ctx.Err().Error())
			}}
			service, store := populationFixture(t, OnlineStorageStored, provider)
			store.cached = map[string]Result{"provider": {Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 30 * time.Second}}}}
			var logs bytes.Buffer
			service.opts.Registry.logger = slog.New(slog.NewTextHandler(&logs, nil))
			service.opts.Write = func(context.Context, *models.MediaFile, Result) (bool, error) {
				t.Error("wrote markers for a lookup that fetched nothing new")
				return false, nil
			}
			_, changed, err := service.Populate(ctx, &models.MediaFile{ID: 1, Duration: 1000})
			if changed || !errors.Is(err, tc.want) {
				t.Fatalf("Populate: changed=%v err=%v, want %v", changed, err, tc.want)
			}
			if completion, ok := store.completions["provider"]; ok {
				t.Fatalf("abandoned request stored as %+v", completion)
			}
			if len(store.released) != 1 || store.released[0] != "provider" {
				t.Fatalf("released claims=%v, want the provider's", store.released)
			}
			if strings.Contains(logs.String(), "marker provider fetch failed") {
				t.Fatalf("abandoned request logged as a provider failure:\n%s", logs.String())
			}
		})
	}
}

// Only the caller going away is exempt. A provider that times out on its
// own, or answers with a rate limit as the viewer leaves, is still recorded.
func TestPopulationStillRecordsProviderTimeoutsAndLimits(t *testing.T) {
	t.Run("provider timeout", func(t *testing.T) {
		provider := &populationProvider{id: "provider", fetch: func() (Result, error) {
			return Result{}, status.Error(codes.DeadlineExceeded, "context deadline exceeded")
		}}
		service, store := populationFixture(t, OnlineStorageStored, provider)
		service.opts.Registry.logger = slog.New(slog.DiscardHandler)
		if _, _, err := service.Populate(t.Context(), &models.MediaFile{ID: 1, Duration: 1000}); err == nil {
			t.Fatal("provider timeout returned no error")
		}
		if completion := store.completions["provider"]; completion.Outcome != markerFetchError {
			t.Fatalf("provider timeout stored as %+v", completion)
		}
		if len(store.released) != 0 {
			t.Fatalf("provider timeout released as abandoned: %v", store.released)
		}
	})
	t.Run("rate limit as the viewer leaves", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		provider := &populationProvider{id: "provider", fetchContext: func(context.Context) (Result, error) {
			cancel()
			return Result{}, &RetryAfterError{RetryAfter: time.Hour}
		}}
		service, store := populationFixture(t, OnlineStorageStored, provider)
		_, _, _ = service.Populate(ctx, &models.MediaFile{ID: 1, Duration: 1000})
		if completion := store.completions["provider"]; completion.Outcome != markerFetchLimited {
			t.Fatalf("rate limit stored as %+v", completion)
		}
		if time.Until(store.cooldowns["provider"]) < 59*time.Minute {
			t.Fatal("provider cooldown was not recorded")
		}
	})
}

// A save keeps the pass deadline while the caller waits, but a caller that
// has gone, or a pass with little time left, gets only the short grace.
func TestPopulationSaveDeadline(t *testing.T) {
	live, cancelLive := context.WithTimeout(t.Context(), time.Minute)
	defer cancelLive()
	gone, cancelGone := context.WithTimeout(t.Context(), time.Minute)
	cancelGone()
	nearlyDone, cancelNearlyDone := context.WithTimeout(t.Context(), time.Second)
	defer cancelNearlyDone()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want time.Duration
	}{
		{"caller waiting", live, time.Minute},
		{"caller gone", gone, markerSaveGrace},
		{"pass nearly over", nearlyDone, markerSaveGrace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := time.Until(saveDeadline(tc.ctx)); got > tc.want || got < tc.want-time.Second {
				t.Fatalf("save deadline in %v, want %v", got, tc.want)
			}
		})
	}
}

// manySettings serves GetMany as the server settings repository does,
// leaving out keys that have no value. A pass must not read keys one by one.
type manySettings struct {
	t      *testing.T
	values populationSettings
	reads  int
}

func (s *manySettings) Get(_ context.Context, key string) (string, error) {
	s.t.Errorf("read setting %q on its own", key)
	return s.values[key], nil
}

func (s *manySettings) GetMany(_ context.Context, keys ...string) (map[string]string, error) {
	s.reads++
	values := make(map[string]string)
	for _, key := range keys {
		if value, ok := s.values[key]; ok {
			values[key] = value
		}
	}
	return values, nil
}

// A pass reads its settings in one batch on entry and again before it saves.
// A key the batch leaves out reads as unset: online_storage then means stored.
func TestPopulationReadsSettingsInOneBatch(t *testing.T) {
	provider := &populationProvider{id: "provider", fetch: func() (Result, error) {
		return Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 30 * time.Second}}}, nil
	}}
	service, _ := populationFixture(t, OnlineStorageStored, provider)
	settings := &manySettings{t: t, values: populationSettings{"setup.completed": "true", SettingMode: "online", SettingLazyPlayback: "true"}}
	service.opts.Settings = settings
	wrote := 0
	service.opts.Write = func(context.Context, *models.MediaFile, Result) (bool, error) { wrote++; return true, nil }
	if _, changed, err := service.Populate(t.Context(), &models.MediaFile{ID: 1, Duration: 1000}); err != nil || !changed {
		t.Fatalf("Populate: changed=%v err=%v", changed, err)
	}
	if provider.calls != 1 || wrote != 1 || settings.reads != 2 {
		t.Fatalf("provider calls=%d writes=%d settings reads=%d, want 1, 1 and 2", provider.calls, wrote, settings.reads)
	}
	settings.values[SettingMode] = "local"
	if _, changed, err := service.Populate(t.Context(), &models.MediaFile{ID: 1, Duration: 1000}); err != nil || changed || provider.calls != 1 {
		t.Fatalf("local mode: changed=%v err=%v provider calls=%d", changed, err, provider.calls)
	}
}

// A read that finds another pass holding the file waits without trying to
// lease it, reading only the lease while the file stays held, then returns
// the answers that pass stored, as the file now shows them, without asking a
// provider or leasing the file itself. It returns them as stored even when
// lazy playback was turned off while it waited, so it runs no pass.
func TestPopulationReadReturnsWhatThePassItWaitedForStored(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lazyOff bool
		// How often the read reads the settings, refreshes the providers and
		// reads the fetch state: on entry, and again once the file is free
		// only as far as the settings still call for a pass.
		settingsReads, refreshes, stateReads int
	}{
		{name: "settled once the file is free", settingsReads: 2, refreshes: 2, stateReads: 2},
		{name: "lazy playback turned off meanwhile", lazyOff: true, settingsReads: 2, refreshes: 1, stateReads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider := &populationProvider{id: "provider", fetch: func() (Result, error) {
					t.Error("asked the provider after the other pass had answered")
					return Result{}, nil
				}}
				service, store := populationFixture(t, OnlineStorageStored, provider)
				current := &models.MediaFile{ID: 1, Duration: 1000}
				service.opts.LoadFile = func(context.Context, int) (*models.MediaFile, error) { loaded := *current; return &loaded, nil }
				service.opts.WouldWrite = func(file *models.MediaFile, _ Result) (bool, error) { return file.IntroEnd == nil, nil }
				settings := &manySettings{t: t, values: service.opts.Settings.(populationSettings)}
				service.opts.Settings = settings
				refreshes := 0
				service.opts.RefreshProviders = func(context.Context) error { refreshes++; return nil }
				answer := Result{Markers: []Marker{{Kind: MarkerKindIntro, Start: 0, End: 30 * time.Second, ProviderID: "provider"}}}
				// The other pass holds the file through the read's first lease
				// read and its next two.
				store.busy = 3
				store.release = func() {
					// The pass holding the file stores the provider's first
					// answer and writes it to the file.
					store.state.Idle = true
					store.cached = map[string]Result{"provider": answer}
					current = ApplyResult(current, answer)
					if tc.lazyOff {
						settings.values[SettingLazyPlayback] = "false"
					}
				}
				got, changed, err := service.Populate(t.Context(), &models.MediaFile{ID: 1, Duration: 1000})
				if err != nil || changed || got.IntroEnd == nil || *got.IntroEnd != 30 {
					t.Fatalf("Populate: changed=%v err=%v file=%+v, want the stored intro", changed, err, got)
				}
				if store.claimed != 0 {
					t.Fatalf("leases=%d, want none", store.claimed)
				}
				if settings.reads != tc.settingsReads || refreshes != tc.refreshes || store.stateReads != tc.stateReads {
					t.Fatalf("settings reads=%d provider refreshes=%d state reads=%d, want %d, %d and %d",
						settings.reads, refreshes, store.stateReads, tc.settingsReads, tc.refreshes, tc.stateReads)
				}
			})
		})
	}
}

func introEndingAt(end time.Duration) []Marker {
	return []Marker{{Kind: MarkerKindIntro, Start: 0, End: end}}
}

// An on_demand read waits for a pass that holds the file, such as an admin
// refresh, and shows that pass's answers rather than the older ones in memory.
func TestPopulationOnDemandReadWaitsForPassHoldingFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		end := 30 * time.Second
		provider := &populationProvider{id: "provider", fetch: func() (Result, error) { return Result{Markers: introEndingAt(end)}, nil }}
		service, store := populationFixture(t, OnlineStorageOnDemand, provider)
		file := &models.MediaFile{ID: 1, Duration: 1000}
		if _, _, err := service.Populate(t.Context(), file); err != nil {
			t.Fatal(err)
		}
		claims := store.claimed
		store.busy = 1
		store.release = func() {
			end = 40 * time.Second
			if _, _, err := service.Refresh(t.Context(), file); err != nil {
				t.Error(err)
			}
		}
		got, changed, err := service.Populate(t.Context(), file)
		if err != nil || !changed || got.IntroEnd == nil || *got.IntroEnd != 40 {
			t.Fatalf("Populate: changed=%v err=%v intro end=%v, want the refreshed intro", changed, err, got.IntroEnd)
		}
		if store.claimed != claims+2 {
			t.Fatalf("leases=%d, want the refresh's two only", store.claimed-claims)
		}
	})
}

// After waiting for another pass, an on_demand read reads the settings again:
// lookups turned off meanwhile, or a switch to stored mode without lazy
// playback, show no overlay and ask no provider.
func TestPopulationOnDemandReadRereadsSettingsAfterWaiting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change populationSettings
	}{
		{name: "online lookups turned off", change: populationSettings{SettingMode: "local"}},
		{name: "stored mode without lazy playback", change: populationSettings{SettingOnlineStorage: string(OnlineStorageStored), SettingLazyPlayback: "false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider := &populationProvider{id: "provider"}
				service, store := populationFixture(t, OnlineStorageOnDemand, provider)
				provider.fetch = func() (Result, error) {
					// An admin changes the settings while the pass the read
					// waits for asks the provider.
					maps.Copy(service.opts.Settings.(populationSettings), tc.change)
					return Result{Markers: introEndingAt(30 * time.Second)}, nil
				}
				file := &models.MediaFile{ID: 1, Duration: 1000}
				store.busy = 1
				store.release = func() {
					if _, changed, err := service.Populate(t.Context(), file); err != nil || changed {
						t.Errorf("pass holding the file: changed=%v err=%v", changed, err)
					}
				}
				notified := 0
				service.opts.Notify = func(context.Context, *models.MediaFile) error { notified++; return nil }
				got, changed, err := service.Populate(t.Context(), file)
				if err != nil || changed || got.IntroEnd != nil || notified != 0 || provider.calls != 1 {
					t.Fatalf("Populate: changed=%v err=%v intro=%v notified=%d provider calls=%d", changed, err, got.IntroEnd, notified, provider.calls)
				}
			})
		})
	}
}

// After waiting for another pass, an on_demand read rebuilds its providers:
// one turned off meanwhile is not asked, and the overlay comes from the rest.
func TestPopulationOnDemandReadRereadsProvidersAfterWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := &populationProvider{id: "first", fetch: func() (Result, error) { return Result{Markers: introEndingAt(30 * time.Second)}, nil }}
		service, store := populationFixture(t, OnlineStorageOnDemand, first)
		second := &populationProvider{id: "second", fetch: func() (Result, error) {
			t.Error("asked a provider turned off while the read waited")
			return Result{}, nil
		}}
		if err := service.opts.Registry.Register(second); err != nil {
			t.Fatal(err)
		}
		config := &ProviderConfigStore{cache: map[string]ProviderConfig{
			"first":  {Provider: "first", FetchEnabled: true, FetchPriority: 1},
			"second": {Provider: "second", FetchEnabled: true, FetchPriority: 2},
		}}
		service.opts.Registry.UseConfigStore(config)
		file := &models.MediaFile{ID: 1, Duration: 1000}
		store.busy = 1
		store.release = func() {
			// The admin turns the second provider off, and the pass the read
			// waits for asks only the first.
			config.mu.Lock()
			config.cache["second"] = ProviderConfig{Provider: "second"}
			config.mu.Unlock()
			if _, _, err := service.Populate(t.Context(), file); err != nil {
				t.Error(err)
			}
		}
		got, changed, err := service.Populate(t.Context(), file)
		if err != nil || !changed || got.IntroEnd == nil || *got.IntroEnd != 30 || first.calls != 1 {
			t.Fatalf("Populate: changed=%v err=%v intro end=%v first provider calls=%d", changed, err, got.IntroEnd, first.calls)
		}
	})
}

// An on_demand read whose overlay from memory is not the one this replica's
// last pass published runs a pass, because only a pass notifies players and
// prepares marker images. The selection and the stored markers can change
// without changing the lookup identity, and a worker can lose the ranges a
// marker image needs. The pass takes its answers from memory and publishes
// the new overlay, which later reads answer from memory.
func TestPopulationOnDemandReadPublishesChangedOverlay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(map[string]ProviderConfig, *models.MediaFile, *populationRecorder)
		// images says the library prepares marker images from the start, and
		// the file holds the image the first pass prepared.
		images   bool
		introEnd float64
	}{
		{name: "provider priority", introEnd: 40, change: func(configs map[string]ProviderConfig, _ *models.MediaFile, _ *populationRecorder) {
			configs["first"] = ProviderConfig{Provider: "first", FetchEnabled: true, FetchPriority: 3}
		}},
		{name: "minimum confidence", introEnd: 40, change: func(configs map[string]ProviderConfig, _ *models.MediaFile, _ *populationRecorder) {
			configs["first"] = ProviderConfig{Provider: "first", FetchEnabled: true, FetchPriority: 1, FetchMinConfidence: 0.6}
		}},
		{name: "manual edit", introEnd: 12, change: func(_ map[string]ProviderConfig, file *models.MediaFile, _ *populationRecorder) {
			start, end, source := 0.0, 12.0, models.MarkerSourceManual
			file.IntroStart, file.IntroEnd, file.IntroMarkersSource = &start, &end, &source
		}},
		// Another replica prepared its own overlay's images, replacing the
		// file's shared inventory; the ranges here are unchanged.
		{name: "image inventory replaced", introEnd: 30, change: func(_ map[string]ProviderConfig, file *models.MediaFile, _ *populationRecorder) {
			file.MarkerThumbnails = []models.MarkerThumbnail{{Kind: models.MarkerSegmentIntro, Identity: "another-replica"}}
		}},
		// The first pass prepared no images, with the library's marker images
		// off; the ranges and the empty inventory are unchanged.
		{name: "marker images turned on", introEnd: 30, change: func(_ map[string]ProviderConfig, _ *models.MediaFile, store *populationRecorder) {
			store.markerImages = true
		}},
		// A worker deferred the first pass's marker image because its replica
		// no longer had that pass's ranges; the ranges and the inventory's
		// identities are unchanged.
		{name: "marker image range lost", images: true, introEnd: 30, change: func(_ map[string]ProviderConfig, file *models.MediaFile, _ *populationRecorder) {
			file.MarkerThumbnails[0].ThumbnailLastError = models.MarkerSnapshotExpired
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			intro := func(end time.Duration) []Marker {
				return []Marker{{Kind: MarkerKindIntro, Start: 0, End: end, Confidence: 0.5}}
			}
			first := &populationProvider{id: "first", fetch: func() (Result, error) { return Result{Markers: intro(30 * time.Second)}, nil }}
			service, store := populationFixture(t, OnlineStorageOnDemand, first)
			second := &populationProvider{id: "second", fetch: func() (Result, error) { return Result{Markers: intro(40 * time.Second)}, nil }}
			if err := service.opts.Registry.Register(second); err != nil {
				t.Fatal(err)
			}
			config := &ProviderConfigStore{cache: map[string]ProviderConfig{
				"first":  {Provider: "first", FetchEnabled: true, FetchPriority: 1},
				"second": {Provider: "second", FetchEnabled: true, FetchPriority: 2},
			}}
			service.opts.Registry.UseConfigStore(config)
			file := &models.MediaFile{ID: 1, Duration: 1000}
			if tc.images {
				store.markerImages = true
				file.MarkerThumbnails = []models.MarkerThumbnail{{Kind: models.MarkerSegmentIntro, Identity: "intro"}}
			}
			var notified []float64
			service.opts.Notify = func(_ context.Context, handed *models.MediaFile) error {
				notified = append(notified, *handed.IntroEnd)
				// Preparing the images lifts a deferral for a lost range.
				for i := range file.MarkerThumbnails {
					file.MarkerThumbnails[i].ThumbnailLastError = ""
				}
				return nil
			}
			read := func(want float64) {
				t.Helper()
				got, changed, err := service.Populate(t.Context(), file)
				if err != nil || !changed || got.IntroEnd == nil || *got.IntroEnd != want {
					t.Fatalf("Populate: changed=%v err=%v intro end=%v, want %v", changed, err, got.IntroEnd, want)
				}
			}
			read(30)
			config.mu.Lock()
			tc.change(config.cache, file, store)
			config.mu.Unlock()
			claims := store.claimed
			read(tc.introEnd)
			if store.claimed != claims+1 {
				t.Fatalf("leases=%d, want a pass's file lease only", store.claimed-claims)
			}
			read(tc.introEnd)
			if store.claimed != claims+1 {
				t.Fatalf("leases=%d after the new overlay was published, want none", store.claimed-claims-1)
			}
			if len(notified) != 2 || notified[0] != 30 || notified[1] != tc.introEnd {
				t.Fatalf("notified intro ends %v, want 30 then %v", notified, tc.introEnd)
			}
			if first.calls != 1 || second.calls != 1 {
				t.Fatalf("provider calls=%d/%d, want the first read's only", first.calls, second.calls)
			}
		})
	}
}

// A refresh that gets only some providers' answers hands off an overlay
// without the others, while memory keeps their older answers. The next
// on_demand read shows all of them, so it runs a pass, which hands that
// overlay off from memory.
func TestPopulationOnDemandReadAfterPartialRefreshRunsPass(t *testing.T) {
	first := &populationProvider{id: "first", fetch: func() (Result, error) { return Result{Markers: introEndingAt(30 * time.Second)}, nil }}
	service, store := populationFixture(t, OnlineStorageOnDemand, first)
	second := &populationProvider{id: "second", fetch: func() (Result, error) {
		return Result{Markers: []Marker{{Kind: MarkerKindCredits, Start: 800 * time.Second, End: 900 * time.Second}}}, nil
	}}
	if err := service.opts.Registry.Register(second); err != nil {
		t.Fatal(err)
	}
	type overlay struct {
		introEnd float64
		credits  bool
	}
	var notified []overlay
	service.opts.Notify = func(_ context.Context, file *models.MediaFile) error {
		notified = append(notified, overlay{*file.IntroEnd, file.CreditsStart != nil})
		return nil
	}
	file := &models.MediaFile{ID: 1, Duration: 1000}
	if _, _, err := service.Populate(t.Context(), file); err != nil {
		t.Fatal(err)
	}
	first.fetch = func() (Result, error) { return Result{Markers: introEndingAt(40 * time.Second)}, nil }
	second.fetch = func() (Result, error) { return Result{}, errors.New("provider unavailable") }
	if _, _, err := service.Refresh(t.Context(), file); err == nil {
		t.Fatal("Refresh: want the second provider's error")
	}
	claims := store.claimed
	for range 2 {
		got, changed, err := service.Populate(t.Context(), file)
		if err != nil || !changed || got.IntroEnd == nil || *got.IntroEnd != 40 || got.CreditsStart == nil {
			t.Fatalf("Populate: changed=%v err=%v intro end=%v credits start=%v, want the new intro and the old credits", changed, err, got.IntroEnd, got.CreditsStart)
		}
	}
	if store.claimed != claims+1 {
		t.Fatalf("leases=%d, want one pass's file lease", store.claimed-claims)
	}
	if want := []overlay{{30, true}, {40, false}, {40, true}}; !slices.Equal(notified, want) {
		t.Fatalf("notified %v, want %v", notified, want)
	}
	if first.calls != 2 || second.calls != 2 {
		t.Fatalf("provider calls=%d/%d, want the read's and the refresh's only", first.calls, second.calls)
	}
}

// A pass whose handoff to players or marker images fails leaves the next
// on_demand read to a pass, which hands the overlay off again from memory.
func TestPopulationOnDemandReadRedoesFailedHandoff(t *testing.T) {
	provider := &populationProvider{id: "provider", fetch: func() (Result, error) { return Result{Markers: introEndingAt(30 * time.Second)}, nil }}
	service, store := populationFixture(t, OnlineStorageOnDemand, provider)
	notified := 0
	service.opts.Notify = func(context.Context, *models.MediaFile) error {
		notified++
		if notified == 1 {
			return errors.New("marker images not prepared")
		}
		return nil
	}
	file := &models.MediaFile{ID: 1, Duration: 1000}
	read := func() {
		t.Helper()
		got, changed, err := service.Populate(t.Context(), file)
		if err != nil || !changed || got.IntroEnd == nil || *got.IntroEnd != 30 {
			t.Fatalf("Populate: changed=%v err=%v intro end=%v", changed, err, got.IntroEnd)
		}
	}
	read()
	claims := store.claimed
	read()
	read()
	if store.claimed != claims+1 || notified != 2 || provider.calls != 1 {
		t.Fatalf("leases=%d notified=%d provider calls=%d, want one pass from memory that hands off again", store.claimed-claims, notified, provider.calls)
	}
}

// An on_demand read never sees part of a pass's answers: a pass adds them to
// memory together, once it has checked them. This holds even for a read that
// checked the lease just before a refresh took it.
func TestPopulationOnDemandReadSeesNoUncheckedAnswer(t *testing.T) {
	first := &populationProvider{id: "first", fetch: func() (Result, error) { return Result{Markers: introEndingAt(30 * time.Second)}, nil }}
	service, _ := populationFixture(t, OnlineStorageOnDemand, first)
	credits := func(start time.Duration) []Marker {
		return []Marker{{Kind: MarkerKindCredits, Start: start, End: 900 * time.Second}}
	}
	second := &populationProvider{id: "second", fetch: func() (Result, error) { return Result{Markers: credits(800 * time.Second)}, nil }}
	if err := service.opts.Registry.Register(second); err != nil {
		t.Fatal(err)
	}
	file := &models.MediaFile{ID: 1, Duration: 1000}
	if _, _, err := service.Populate(t.Context(), file); err != nil {
		t.Fatal(err)
	}
	// The refresh has the first provider's new answer and waits for the
	// second's.
	asked, answer := make(chan struct{}), make(chan struct{})
	first.fetch = func() (Result, error) { return Result{Markers: introEndingAt(40 * time.Second)}, nil }
	second.fetch = func() (Result, error) {
		close(asked)
		<-answer
		return Result{Markers: credits(810 * time.Second)}, nil
	}
	refreshed := make(chan error)
	go func() {
		_, _, err := service.Refresh(t.Context(), file)
		refreshed <- err
	}()
	<-asked
	got, _, err := service.Populate(t.Context(), file)
	if err != nil || got.IntroEnd == nil || *got.IntroEnd != 30 || got.CreditsStart == nil || *got.CreditsStart != 800 {
		t.Fatalf("read during refresh: err=%v intro end=%v credits start=%v, want both old answers", err, got.IntroEnd, got.CreditsStart)
	}
	close(answer)
	if err := <-refreshed; err != nil {
		t.Fatal(err)
	}
	got, _, err = service.Populate(t.Context(), file)
	if err != nil || got.IntroEnd == nil || *got.IntroEnd != 40 || got.CreditsStart == nil || *got.CreditsStart != 810 {
		t.Fatalf("read after refresh: err=%v intro end=%v credits start=%v, want both new answers", err, got.IntroEnd, got.CreditsStart)
	}
}

// An on_demand read takes every provider's answer from memory at once, so a
// pass publishing its answers meanwhile never leaves one provider's old
// answer beside another's new one. The race is timing-dependent, so the test
// reads many times while answers change.
func TestPopulationOnDemandOverlayIsNeverTorn(t *testing.T) {
	service, _ := populationFixture(t, OnlineStorageOnDemand, &populationProvider{id: "first"})
	if err := service.opts.Registry.Register(&populationProvider{id: "second"}); err != nil {
		t.Fatal(err)
	}
	entries := service.opts.Registry.fetchEntries()
	file := &models.MediaFile{ID: 1, Duration: 1000}
	publish := func(n int) {
		answers := map[string]Result{
			"identity:first":  {Markers: introEndingAt(time.Duration(30+n) * time.Second)},
			"identity:second": {Markers: []Marker{{Kind: MarkerKindCredits, Start: time.Duration(800+n) * time.Second, End: 900 * time.Second}}},
		}
		results := make([]providerResult, len(entries))
		for i, entry := range entries {
			results[i] = providerResult{entry: entry, result: answers["identity:"+entry.provider.ID()], refreshed: true}
		}
		service.remember("identity", answers, service.overlay(file, results), false)
	}
	publish(0)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for n := 1; ; n++ {
			select {
			case <-stop:
				return
			default:
				publish(n % 20)
			}
		}
	})
	defer func() {
		close(stop)
		wg.Wait()
	}()
	for range 5000 {
		answer, err := service.settledOverlay(t.Context(), file, "identity", entries, false)
		if err != nil || !answer.done {
			t.Fatalf("settledOverlay: done=%v err=%v", answer.done, err)
		}
		got := answer.file
		if got.IntroEnd == nil || got.CreditsStart == nil || *got.IntroEnd-30 != *got.CreditsStart-800 {
			t.Fatalf("intro end=%v credits start=%v, want answers from one pass", got.IntroEnd, got.CreditsStart)
		}
	}
}
