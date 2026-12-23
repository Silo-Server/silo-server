package markers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Silo-Server/silo-server/internal/models"
)

type populationSettings map[string]string

func (s populationSettings) Get(_ context.Context, key string) (string, error) { return s[key], nil }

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
	settled     bool
}

func (s *populationRecorder) Eligible(context.Context, int) (bool, error) { return true, nil }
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
func (s *populationRecorder) Settled(context.Context, int, string, map[string]string) (map[string]Result, bool, error) {
	return s.cached, s.settled, nil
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
	service.opts.Notify = func(context.Context, *models.MediaFile) { notified++ }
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
	if file.CreditsStart != nil || len(file.MarkerSegments) != 0 {
		t.Fatal("on-demand mutated input")
	}
	if notified != 2 {
		t.Fatalf("notifications=%d, want 2", notified)
	}
	for _, completion := range store.completions {
		if completion.Result != nil {
			t.Fatal("on-demand persisted a provider response")
		}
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

// A sync run before the setup wizard is finished says it was paused for that,
// not that it found nothing to do, and the scheduler leaves such runs out
// (#5479).
func TestPopulationSyncReportsPauseForSetup(t *testing.T) {
	provider := &populationProvider{id: "provider", fetch: func() (Result, error) { t.Fatal("request before setup completion"); return Result{}, nil }}
	service, _ := populationFixture(t, OnlineStorageStored, provider)
	service.opts.LoadFile = func(context.Context, int) (*models.MediaFile, error) { return &models.MediaFile{ID: 1}, nil }
	settings := service.opts.Settings.(populationSettings)
	settings["setup.completed"] = ""
	var message string
	summary, err := service.Sync(t.Context(), func(_ float64, m string) { message = m })
	if err != nil || !summary.Skipped || summary.SkipReason != SyncSkipSetupIncomplete {
		t.Fatalf("summary=%+v err=%v, want skipped for setup", summary, err)
	}
	if !strings.Contains(message, "paused until the setup wizard is finished") {
		t.Fatalf("progress = %q, want the setup pause", message)
	}
	if service.SyncCanRun(t.Context()) {
		t.Fatal("SyncCanRun before setup = true, want false")
	}
	settings[SettingMode] = "local"
	if summary, _ := service.Sync(t.Context(), nil); summary.SkipReason != SyncSkipDisabled {
		t.Fatalf("local mode reason = %q, want %q", summary.SkipReason, SyncSkipDisabled)
	}
	settings[SettingMode] = "online"
	settings["setup.completed"] = "true"
	if !service.SyncCanRun(t.Context()) {
		t.Fatal("SyncCanRun after setup = false, want true")
	}
	service.opts.RefreshProviders = func(context.Context) error {
		service.opts.Registry = NewRegistry(nil)
		return nil
	}
	if service.SyncCanRun(t.Context()) {
		t.Fatal("SyncCanRun without providers = true, want false")
	}
	if summary, _ := service.Sync(t.Context(), nil); summary.SkipReason != SyncSkipNoProviders {
		t.Fatalf("reason without providers = %q, want %q", summary.SkipReason, SyncSkipNoProviders)
	}
	// A run that can't load its providers must start, so its failure shows in
	// the task history.
	service.opts.RefreshProviders = func(context.Context) error { return errors.New("reload failed") }
	if !service.SyncCanRun(t.Context()) {
		t.Fatal("SyncCanRun with a failed reload = false, want true")
	}
	if _, err := service.Sync(t.Context(), nil); err == nil {
		t.Fatal("Sync with a failed reload succeeded, want its error")
	}
}
