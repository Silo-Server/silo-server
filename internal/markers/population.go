package markers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	markerFetchHit      = "hit"
	markerFetchMiss     = "miss"
	markerFetchError    = "error"
	markerFetchLimited  = "limited"
	markerFetchOnDemand = "on_demand"
	markerFetchPending  = "pending"

	// TheIntroDB asks clients to keep found markers for a month and retry
	// missing ones after two weeks, so a daily quota can fill a library. These
	// durations apply to every provider. Releases from the last month are
	// still gaining crowd-sourced markers and keep shorter retries.
	markerPositiveTTL       = 30 * 24 * time.Hour
	markerMissTTL           = 14 * 24 * time.Hour
	markerRecentWindow      = 30 * 24 * time.Hour
	markerRecentPositiveTTL = 7 * 24 * time.Hour
	markerRecentMissTTL     = 24 * time.Hour
	markerMemoryTTL         = 15 * time.Minute
	markerFetchTimeout      = 45 * time.Second
	markerMemoryLimit       = 512
	// markerSaveGrace is how long a pass whose caller has gone, or whose own
	// deadline has passed, still has to save answers it already fetched.
	markerSaveGrace = 5 * time.Second
	// markerReadHold is how long short reads leave a provider alone after
	// one of them ran out of time waiting for it. A provider slower than a
	// read's budget would otherwise be asked and cut off on every read.
	// Lookups that can wait for a provider, such as playback, still ask it.
	markerReadHold = time.Minute

	// Files can arrive a few days before their listed date, through time
	// zones or early releases; titles dated further ahead are not recent.
	markerUpcomingWindow = 7 * 24 * time.Hour

	// A sync run waits out a short cooldown on every provider, such as a
	// rate limit, and ends at a longer one, such as a daily quota.
	syncCooldownWait = time.Minute

	// populationLease is the fetch-state row that leases a whole file. Its
	// fetched_at records the last pass that confirmed the file's lookup
	// identity against every provider.
	populationLease = "@population"
)

type PopulationSettings interface {
	Get(context.Context, string) (string, error)
}

type PopulationOptions struct {
	Registry *Registry
	Resolver ExternalIDResolver
	Settings PopulationSettings
	Store    PopulationStore
	LoadFile func(context.Context, int) (*models.MediaFile, error)
	// RefreshProviders reconciles persisted provider settings and runtime
	// revisions before a lookup and before its result is applied.
	RefreshProviders func(context.Context) error
	// Write must guard the expected file identity and preserve manual segments.
	Write func(context.Context, *models.MediaFile, Result) (bool, error)
	// Current reports, without writing, whether Write would leave the loaded
	// file as it is. Without it every stored-mode read runs a full pass.
	Current func(*models.MediaFile, Result) bool
	Notify  func(context.Context, *models.MediaFile)
}

type cachedMarkerResult struct {
	result  Result
	expires time.Time
}

// PopulationService owns the online lookup path used by playback, catalog
// reads, and scheduled synchronization. Local detection remains independent.
type PopulationService struct {
	opts   PopulationOptions
	slots  chan struct{}
	mu     sync.Mutex
	memory map[string]cachedMarkerResult
	// holds maps an identity and provider to the end of its short-read hold.
	// It is kept per replica, like memory.
	holds map[string]time.Time
	// setupWaitLogged keeps the "waiting for setup" notice to one line per
	// process instead of one per playback, read, or sync.
	setupWaitLogged atomic.Bool
}

func NewPopulationService(opts PopulationOptions) *PopulationService {
	return &PopulationService{opts: opts, slots: make(chan struct{}, 4), memory: make(map[string]cachedMarkerResult), holds: make(map[string]time.Time)}
}

// ParseOnlineStorage reads a stored markers.online_storage value. An unset
// value means stored.
func ParseOnlineStorage(raw string) (OnlineStorage, error) {
	if strings.TrimSpace(raw) == "" {
		return OnlineStorageStored, nil
	}
	normalized, err := NormalizeSetting(SettingOnlineStorage, raw)
	return OnlineStorage(normalized), err
}

// Reasons a sync run is skipped, reported in its summary.
const (
	SyncSkipUnavailable     = "unavailable"
	SyncSkipDisabled        = "disabled"
	SyncSkipSetupIncomplete = "setup_incomplete"
	SyncSkipNotStored       = "not_stored"
	SyncSkipNoProviders     = "no_providers"
)

// populationPolicy is what the marker settings allow a lookup to do.
type populationPolicy struct {
	enabled bool
	// offReason is why lookups are off, or "" when enabled.
	offReason string
	storage   OnlineStorage
	// lazy allows a viewer's read, not only a sync or an explicit refresh, to
	// look a file up in stored mode.
	lazy bool
}

const settingSetupCompleted = "setup.completed"

var populationSettingKeys = []string{SettingMode, settingSetupCompleted, SettingOnlineStorage, SettingLazyPlayback}

// settings reads the population settings, in one query when the reader can.
func (s *PopulationService) settings(ctx context.Context) (map[string]string, error) {
	if batch, ok := s.opts.Settings.(interface {
		GetMany(context.Context, ...string) (map[string]string, error)
	}); ok {
		return batch.GetMany(ctx, populationSettingKeys...)
	}
	values := make(map[string]string, len(populationSettingKeys))
	for _, key := range populationSettingKeys {
		value, err := s.opts.Settings.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		values[key] = value
	}
	return values, nil
}

func (s *PopulationService) policy(ctx context.Context) (populationPolicy, error) {
	if s == nil || s.opts.Registry == nil || s.opts.Resolver == nil || s.opts.Store == nil || s.opts.Settings == nil {
		return populationPolicy{offReason: SyncSkipUnavailable, storage: OnlineStorageStored}, nil
	}
	values, err := s.settings(ctx)
	if err != nil {
		return populationPolicy{}, err
	}
	offReason := s.lookupsOffReason(ctx, values[SettingMode], values[settingSetupCompleted])
	enabled := offReason == ""
	storage, err := ParseOnlineStorage(values[SettingOnlineStorage])
	if err != nil && enabled {
		return populationPolicy{}, err
	}
	return populationPolicy{
		enabled: enabled, offReason: offReason, storage: storage,
		lazy: strings.TrimSpace(values[SettingLazyPlayback]) == settingEnabled,
	}, nil
}

// lookupsOffReason is why the mode and setup settings turn online lookups off,
// or "" when they allow them.
func (s *PopulationService) lookupsOffReason(ctx context.Context, rawMode, complete string) string {
	if mode := NormalizeMode(rawMode); mode != ModeOnline && mode != ModeBoth {
		return SyncSkipDisabled
	}
	if strings.TrimSpace(complete) != settingEnabled {
		// Online lookups wait for the setup wizard, which lets the admin turn
		// them off first. A server set up without finishing the wizard would
		// otherwise accept playback and refresh requests and fetch nothing,
		// with no trace of why.
		if s.setupWaitLogged.CompareAndSwap(false, true) {
			s.opts.Registry.log().WarnContext(ctx,
				"online markers: lookups are paused until the setup wizard is finished",
				"setting", settingSetupCompleted, "value", complete)
		}
		return SyncSkipSetupIncomplete
	}
	return ""
}

// syncSkipReason is why a sync run would do nothing, or "" when it can run.
func (s *PopulationService) syncSkipReason(ctx context.Context) (string, error) {
	policy, err := s.policy(ctx)
	switch {
	case err != nil:
		return "", err
	case !policy.enabled:
		return policy.offReason, nil
	case policy.storage != OnlineStorageStored:
		return SyncSkipNotStored, nil
	case s.opts.LoadFile == nil:
		return SyncSkipUnavailable, nil
	}
	return "", nil
}

// SyncSkipMessage says why a sync run was skipped, for administrators.
func SyncSkipMessage(reason string) string {
	switch reason {
	case SyncSkipSetupIncomplete:
		return "Online marker lookups are paused until the setup wizard is finished"
	case SyncSkipNoProviders:
		return "No online marker providers are enabled"
	}
	return "Online marker sync is disabled"
}

// syncProviders returns the revision of each provider a sync run fetches from.
func (s *PopulationService) syncProviders(ctx context.Context) (map[string]string, error) {
	if s.opts.RefreshProviders != nil {
		if err := s.opts.RefreshProviders(ctx); err != nil {
			return nil, err
		}
	}
	entries := s.opts.Registry.fetchEntries()
	providers := make(map[string]string, len(entries))
	for _, entry := range entries {
		providers[entry.provider.ID()] = providerRevision(entry.provider)
	}
	return providers, nil
}

// SyncCanRun reports whether a sync run would look anything up, so the
// scheduler can leave out runs that would only record a skip. When it can't
// tell, the run starts and records the failure in the task history.
func (s *PopulationService) SyncCanRun(ctx context.Context) bool {
	reason, err := s.syncSkipReason(ctx)
	if err != nil || reason != "" {
		return err != nil
	}
	providers, err := s.syncProviders(ctx)
	return err != nil || len(providers) > 0
}

// Populate returns an effective file even when one provider fails. Stored mode
// persists the selected result; on-demand mode overlays it on a copy only. The
// boolean reports a persisted change or an available on-demand overlay.
func (s *PopulationService) Populate(ctx context.Context, file *models.MediaFile) (*models.MediaFile, bool, error) {
	policy, err := s.policy(ctx)
	if err != nil {
		return file, false, err
	}
	if policy.storage == OnlineStorageStored && !policy.lazy {
		return file, false, nil
	}
	if policy.enabled && policy.storage == OnlineStorageStored && s.settled(ctx, file) {
		return file, false, nil
	}
	return s.populate(ctx, file, false, true)
}

// ShowsStoredMarkers reports whether a player is shown a file's stored markers
// and nothing else: online lookups are off, or their results are stored on
// the file. In on_demand mode a player is shown provider answers each replica
// caches in its own memory and drops, so no replica can tell later which
// provider marker a player was shown.
func (s *PopulationService) ShowsStoredMarkers(ctx context.Context) (bool, error) {
	policy, err := s.policy(ctx)
	if err != nil || !policy.enabled {
		return err == nil, err
	}
	return policy.storage == OnlineStorageStored, nil
}

// Refresh bypasses successful cached results for an explicit refresh.
// Active leases, provider cooldowns and failed-request backoff still apply.
func (s *PopulationService) Refresh(ctx context.Context, file *models.MediaFile) (*models.MediaFile, bool, error) {
	return s.populate(ctx, file, true, true)
}

func (s *PopulationService) populate(ctx context.Context, file *models.MediaFile, refresh, waitForLease bool) (*models.MediaFile, bool, error) {
	if file == nil || file.ID <= 0 {
		return file, false, nil
	}
	policy, err := s.policy(ctx)
	if err != nil || !policy.enabled {
		return file, false, err
	}
	storage := policy.storage
	if s.opts.RefreshProviders != nil {
		if err := s.opts.RefreshProviders(ctx); err != nil {
			return file, false, err
		}
	}
	entries := s.opts.Registry.fetchEntries()
	if len(entries) == 0 {
		return file, false, nil
	}
	short := shortRead(ctx)
	// A pass must finish writing before its two-minute leases expire, which
	// leaves room for markerSaveGrace after this deadline. The file lease also
	// prevents different replicas from projecting competing provider results
	// onto the same file from independently read cache snapshots.
	ctx, cancelPass := context.WithTimeout(ctx, 90*time.Second)
	defer cancelPass()
	fileClaim, claimed, err := s.claimFile(ctx, file, waitForLease)
	if err != nil || !claimed {
		return file, false, err
	}
	verified := false
	defer func() {
		// Only a verified pass stamps fetched_at, which hides older metadata
		// edits from sync. Any other pass leaves the stamp and the lease free.
		release := FetchCompletion{Outcome: markerFetchPending}
		if verified {
			release = FetchCompletion{Outcome: markerFetchOnDemand, RetryAt: time.Now(), FetchedAt: fileClaim.ClaimedAt}
		}
		_ = s.complete(ctx, fileClaim, release)
	}()
	if s.opts.LoadFile != nil {
		loaded, err := s.opts.LoadFile(ctx, file.ID)
		if err != nil {
			return file, false, err
		}
		if loaded == nil {
			return file, false, nil
		}
		file = loaded
	}
	eligible, err := s.opts.Store.Eligible(ctx, file.ID)
	if err != nil || !eligible {
		return file, false, err
	}
	ids, err := s.opts.Resolver.ResolveForFile(ctx, file)
	if err != nil {
		return file, false, err
	}
	if !lookupPossible(ids) {
		return file, false, nil
	}
	identity := populationIdentity(file, ids, entries)
	request := Request{
		Kind:               ids.Kind,
		ExternalIDs:        ids.AsRequestMap(),
		SeasonNumber:       ids.SeasonNumber,
		EpisodeNumber:      ids.EpisodeNumber,
		EpisodeExternalIDs: ids.Episode.AsRequestMap(),
		EpisodeNumbering:   ids.EpisodeNumbering,
		EpisodeTitle:       ids.EpisodeTitle,
		Duration:           time.Duration(file.Duration) * time.Second,
		FileHash:           file.FileHash,
		FileSize:           file.FileSize,
	}
	cached := make(map[string]Result)
	if storage == OnlineStorageStored {
		cached, err = s.opts.Store.Cached(ctx, file.ID, identity)
		if err != nil {
			return file, false, err
		}
	}
	results := make([]providerResult, 0, len(entries))
	type completedFetch struct {
		claim      FetchClaim
		completion FetchCompletion
	}
	var pending []completedFetch
	var failures []error
	fetched := false
	for _, entry := range entries {
		providerID := entry.provider.ID()
		key := identity + ":" + providerID
		if storage == OnlineStorageOnDemand && !refresh {
			if result, ok := s.cachedMemory(key); ok {
				results = append(results, providerResult{entry: entry, result: result, refreshed: true})
				continue
			}
		}
		// Reserve network capacity before taking a database lease, so requests
		// waiting behind other viewers cannot outlive their leases in the queue.
		reserved := false
		if ctx.Err() == nil && (!short || !s.held(key)) {
			select {
			case s.slots <- struct{}{}:
				reserved = true
			case <-ctx.Done():
			}
		}
		if !reserved {
			// Once the caller has gone or the pass is out of time, ask no more
			// providers, and a short read skips a held provider. Keep their
			// cached answers, so saving what was already fetched does not
			// drop them.
			if result, ok := cached[providerID]; ok {
				results = append(results, providerResult{entry: entry, result: result})
			}
			continue
		}
		claim, claimed, claimErr := s.opts.Store.Claim(ctx, file.ID, providerID, identity, providerRevision(entry.provider), storage == OnlineStorageOnDemand || refresh)
		if claimErr != nil || !claimed {
			<-s.slots
			if claimErr != nil {
				failures = append(failures, claimErr)
			}
			if result, ok := cached[providerID]; ok {
				results = append(results, providerResult{entry: entry, result: result})
			}
			continue
		}
		fetchCtx, cancel := context.WithTimeout(ctx, markerFetchTimeout)
		result, fetchErr := entry.provider.FetchMarkers(fetchCtx, request)
		cancel()
		<-s.slots
		if fetchErr != nil {
			if _, limited := RetryAfter(fetchErr); !limited && ctx.Err() != nil {
				// The caller left or the pass ran out of time, which says
				// nothing about the provider. Plugin providers report that as
				// a gRPC status, so check the pass context, not the error.
				if err := s.release(ctx, claim); err != nil {
					failures = append(failures, err)
				}
				// A short read that ran out of time waiting for this provider
				// holds it off from other short reads, without counting a
				// failure. A viewer who left says nothing about its speed.
				if short && errors.Is(ctx.Err(), context.DeadlineExceeded) {
					s.hold(key)
				}
			} else {
				failures = append(failures, s.recordFetchFailure(ctx, entry.provider, request, claim, fetchErr)...)
			}
			if result, ok := cached[providerID]; ok {
				results = append(results, providerResult{entry: entry, result: result})
			}
			continue
		}
		fetched = true
		result.ProviderID = providerID
		results = append(results, providerResult{entry: entry, result: result, refreshed: true})
		found := len(result.Markers) > 0
		outcome := markerFetchMiss
		if found {
			outcome = markerFetchHit
		}
		completion := FetchCompletion{Outcome: outcome, RetryAt: time.Now().Add(markerTTL(found, ids.Released)), Result: &result, FetchedAt: fileClaim.ClaimedAt}
		if storage == OnlineStorageOnDemand {
			s.remember(key, result)
			completion = FetchCompletion{Outcome: markerFetchOnDemand, RetryAt: time.Now()}
			if err := s.complete(ctx, claim, completion); err != nil {
				failures = append(failures, err)
			}
		} else {
			pending = append(pending, completedFetch{claim: claim, completion: completion})
		}
	}
	if err := ctx.Err(); err != nil {
		failures = append(failures, err)
		if !fetched {
			// Nothing new to save for a caller that has gone.
			return file, false, errors.Join(failures...)
		}
	}
	if len(results) == 0 {
		return file, false, errors.Join(failures...)
	}
	// Save answers already fetched even when the caller has gone: each one
	// cost provider quota, and dropping it would leave the file looking
	// failed. The save keeps the pass deadline, or gets markerSaveGrace once
	// the caller has gone.
	saveCtx, cancelSave := context.WithDeadline(context.WithoutCancel(ctx), saveDeadline(ctx))
	defer cancelSave()
	currentPolicy, settingsErr := s.policy(saveCtx)
	if settingsErr != nil || !currentPolicy.enabled || currentPolicy.storage != storage {
		for _, fetch := range pending {
			if err := s.complete(saveCtx, fetch.claim, FetchCompletion{Outcome: markerFetchError, RetryAt: time.Now().Add(time.Minute), Error: "marker settings changed"}); err != nil {
				failures = append(failures, err)
			}
		}
		return file, false, errors.Join(append(failures, settingsErr)...)
	}
	current, checkErr := s.checkIdentity(saveCtx, file, identity)
	file = current
	if storage == OnlineStorageOnDemand {
		if checkErr != nil {
			return file, false, errors.Join(append(failures, checkErr)...)
		}
		effective := ApplyResult(file, s.selectResults(file, results))
		effective.MarkerThumbnailBaseSegments = models.EffectiveMarkerSegments(file)
		if s.opts.Notify != nil {
			s.opts.Notify(saveCtx, effective)
		}
		return effective, true, errors.Join(failures...)
	}
	var wrote bool
	merged := s.selectResults(file, results)
	if checkErr != nil {
		err = checkErr
	} else if s.opts.Write == nil {
		err = errors.New("marker writer unavailable")
	} else {
		wrote, err = s.opts.Write(saveCtx, file, merged)
	}
	if err != nil {
		failures = append(failures, err)
	}
	// Every provider either answered or has a cached result for this exact
	// identity, so the file's current metadata has been checked.
	verified = err == nil && len(results) == len(entries)
	for _, fetch := range pending {
		completion := fetch.completion
		if err != nil {
			completion = FetchCompletion{Outcome: markerFetchError, RetryAt: time.Now().Add(time.Minute), Error: "marker storage failed"}
		}
		if completeErr := s.complete(saveCtx, fetch.claim, completion); completeErr != nil {
			failures = append(failures, completeErr)
		}
	}
	if wrote {
		file = ApplyResult(file, merged)
		if s.opts.LoadFile != nil {
			if refreshed, loadErr := s.opts.LoadFile(saveCtx, file.ID); loadErr == nil && refreshed != nil {
				file = refreshed
			} else if loadErr != nil {
				failures = append(failures, loadErr)
			}
		}
		if s.opts.Notify != nil {
			s.opts.Notify(saveCtx, file)
		}
	}
	return file, wrote, errors.Join(failures...)
}

// settled reports whether a full pass would leave a stored-mode file exactly
// as loaded: no provider is due, no other pass holds the file, and the stored
// markers are already what the cached answers merge to under the current
// provider settings. Most reads of a file find it settled, and need neither
// the file's lease nor a second look at everything the pass checks. Any doubt,
// a failed read included, answers false and leaves the file to the pass. A
// sync always runs the pass, which records that it checked the file.
func (s *PopulationService) settled(ctx context.Context, file *models.MediaFile) bool {
	if s.opts.Current == nil || file == nil || file.ID <= 0 {
		return false
	}
	if s.opts.RefreshProviders != nil && s.opts.RefreshProviders(ctx) != nil {
		return false
	}
	entries := s.opts.Registry.fetchEntries()
	if len(entries) == 0 {
		return true
	}
	ids, err := s.opts.Resolver.ResolveForFile(ctx, file)
	if err != nil {
		return false
	}
	if !lookupPossible(ids) {
		return true
	}
	providers := make(map[string]string, len(entries))
	for _, entry := range entries {
		providers[entry.provider.ID()] = providerRevision(entry.provider)
	}
	cached, settled, err := s.opts.Store.Settled(ctx, file.ID, populationIdentity(file, ids, entries), providers)
	if err != nil || !settled {
		return false
	}
	results := make([]providerResult, 0, len(entries))
	for _, entry := range entries {
		if result, ok := cached[entry.provider.ID()]; ok {
			results = append(results, providerResult{entry: entry, result: result})
		}
	}
	return len(results) == 0 || s.opts.Current(file, s.selectResults(file, results))
}

// lookupPossible reports whether ids name a title a marker provider can find.
func lookupPossible(ids ExternalIDs) bool {
	return ids.HasAnyID() && (ids.Kind != ItemKindEpisode || (ids.SeasonNumber >= 0 && ids.EpisodeNumber > 0))
}

func (s *PopulationService) recordFetchFailure(ctx context.Context, provider Provider, request Request, claim FetchClaim, fetchErr error) []error {
	providerID := provider.ID()
	after, limited := RetryAfter(fetchErr)
	if !limited {
		s.opts.Registry.logProviderError(providerID, request, fetchErr)
	}
	failures := []error{fmt.Errorf("marker provider %s: %w", providerID, fetchErr)}
	retry := fetchRetry(claim.Failures)
	outcome := markerFetchError
	if limited {
		if after > 0 {
			retry = after
		}
		outcome = markerFetchLimited
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := s.opts.Store.Cooldown(cleanupCtx, providerID, providerRevision(provider), time.Now().Add(retry)); err != nil {
			failures = append(failures, err)
		}
		cancel()
	}
	if err := s.complete(ctx, claim, FetchCompletion{Outcome: outcome, RetryAt: time.Now().Add(retry), Error: fetchErr.Error()}); err != nil {
		failures = append(failures, err)
	}
	return failures
}

// Selection settings can change while a request is in flight. Apply current
// priorities to the fetched/cached responses without invalidating those caches.
// Credits that cannot belong to file are dropped before providers compete, so
// one provider's misplaced credits never hide another's; the intro check waits
// for the merged intro, in ApplyResult and the repository write.
func (s *PopulationService) selectResults(file *models.MediaFile, results []providerResult) Result {
	entries := make(map[string]fetchEntry)
	for _, entry := range s.opts.Registry.fetchEntries() {
		entries[entry.provider.ID()] = entry
	}
	current := make([]providerResult, 0, len(results))
	for _, result := range results {
		if entry, ok := entries[result.entry.provider.ID()]; ok {
			result.entry = entry
			result.result.Markers = withoutMisplacedCredits(file, result.result.Markers)
			current = append(current, result)
		}
	}
	return mergeProviderResults(current)
}

func withoutMisplacedCredits(file *models.MediaFile, found []Marker) []Marker {
	limits := CreditsLimitsForFile(file)
	duration := 0.0
	if file != nil {
		duration = float64(file.Duration)
	}
	return slices.DeleteFunc(slices.Clone(found), func(m Marker) bool {
		return m.Kind == MarkerKindCredits && !m.Absent && limits.CheckCreditsPlacement(m.Start.Seconds(), m.End.Seconds(), duration, nil) != nil
	})
}

func (s *PopulationService) claimFile(ctx context.Context, file *models.MediaFile, wait bool) (FetchClaim, bool, error) {
	delay := 50 * time.Millisecond
	for {
		claim, claimed, err := s.opts.Store.Claim(ctx, file.ID, populationLease, models.MarkerFileIdentity(file), "", true)
		if err != nil || claimed || !wait {
			return claim, claimed, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return FetchClaim{}, false, ctx.Err()
		case <-timer.C:
		}
		delay = min(2*delay, 500*time.Millisecond)
	}
}

func (s *PopulationService) checkIdentity(ctx context.Context, file *models.MediaFile, identity string) (*models.MediaFile, error) {
	if err := ctx.Err(); err != nil {
		return file, err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return file, context.DeadlineExceeded
	}
	if s.opts.RefreshProviders != nil {
		if err := s.opts.RefreshProviders(ctx); err != nil {
			return file, err
		}
	}
	current := file
	if s.opts.LoadFile != nil {
		loaded, err := s.opts.LoadFile(ctx, file.ID)
		if err != nil {
			return file, err
		}
		if loaded == nil {
			return file, errors.New("marker file no longer exists")
		}
		current = loaded
	}
	ids, err := s.opts.Resolver.ResolveForFile(ctx, current)
	if err != nil {
		return current, err
	}
	if populationIdentity(current, ids, s.opts.Registry.fetchEntries()) != identity {
		return current, errors.New("marker file identity changed during lookup")
	}
	return current, nil
}

func (s *PopulationService) complete(ctx context.Context, claim FetchClaim, result FetchCompletion) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.opts.Store.Complete(cleanup, claim, result)
}

func (s *PopulationService) release(ctx context.Context, claim FetchClaim) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.opts.Store.Release(cleanup, claim)
}

// shortRead reports whether the caller cannot wait as long as a provider may
// take, as with catalog reads that give the lookup a few seconds.
func shortRead(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) < markerFetchTimeout
}

// saveDeadline is the pass deadline while the caller is still there, and
// markerSaveGrace from now once it has gone or less than that remains.
func saveDeadline(ctx context.Context) time.Time {
	grace := time.Now().Add(markerSaveGrace)
	if deadline, ok := ctx.Deadline(); ok && ctx.Err() == nil && deadline.After(grace) {
		return deadline
	}
	return grace
}

func populationIdentity(file *models.MediaFile, ids ExternalIDs, entries []fetchEntry) string {
	revisions := make([][2]string, 0, len(entries))
	for _, entry := range entries {
		revisions = append(revisions, [2]string{entry.provider.ID(), providerRevision(entry.provider)})
	}
	sort.Slice(revisions, func(i, j int) bool { return revisions[i][0] < revisions[j][0] })
	payload, _ := json.Marshal(struct {
		File      string
		IDs       ExternalIDs
		Providers [][2]string
	}{models.MarkerFileIdentity(file), ids, revisions})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func providerRevision(provider Provider) string {
	if versioned, ok := provider.(interface{ CacheRevision() string }); ok {
		return versioned.CacheRevision()
	}
	return ""
}

// markerTTL is how long a stored response stays fresh.
func markerTTL(found bool, released time.Time) time.Duration {
	age := time.Since(released)
	recent := !released.IsZero() && age > -markerUpcomingWindow && age < markerRecentWindow
	switch {
	case found && recent:
		return markerRecentPositiveTTL
	case found:
		return markerPositiveTTL
	case recent:
		return markerRecentMissTTL
	default:
		return markerMissTTL
	}
}

func fetchRetry(failures int) time.Duration {
	if failures > 6 {
		failures = 6
	}
	if failures < 0 {
		failures = 0
	}
	retry := time.Minute * time.Duration(1<<failures)
	if retry > time.Hour {
		return time.Hour
	}
	return retry
}

func (s *PopulationService) cachedMemory(key string) (Result, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.memory[key]
	if !ok {
		return Result{}, false
	}
	if !time.Now().Before(entry.expires) {
		delete(s.memory, key)
		return Result{}, false
	}
	return entry.result, true
}

func (s *PopulationService) remember(key string, result Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.memory) >= markerMemoryLimit {
		delete(s.memory, firstToExpire(s.memory, func(entry cachedMarkerResult) time.Time { return entry.expires }))
	}
	s.memory[key] = cachedMarkerResult{result: result, expires: time.Now().Add(markerMemoryTTL)}
}

// held reports whether short reads are holding off a provider for key.
func (s *PopulationService) held(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.holds[key]
	if ok && !time.Now().Before(until) {
		delete(s.holds, key)
		return false
	}
	return ok
}

// hold keeps short reads off a provider for key for markerReadHold.
func (s *PopulationService) hold(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.holds[key]; !ok && len(s.holds) >= markerMemoryLimit {
		delete(s.holds, firstToExpire(s.holds, func(until time.Time) time.Time { return until }))
	}
	s.holds[key] = time.Now().Add(markerReadHold)
}

// firstToExpire returns the key of the entry that expires first.
func firstToExpire[V any](entries map[string]V, expires func(V) time.Time) string {
	var first string
	var at time.Time
	for key, entry := range entries {
		if t := expires(entry); first == "" || t.Before(at) {
			first, at = key, t
		}
	}
	return first
}

type SyncSummary struct {
	Considered int  `json:"considered"`
	Updated    int  `json:"updated"`
	Failed     int  `json:"failed"`
	Skipped    bool `json:"skipped,omitempty"`
	// SkipReason says why a skipped run did nothing: one of the SyncSkip
	// constants.
	SkipReason string `json:"skip_reason,omitempty"`
}

// waitForProviders reports whether a sync run should continue after a rate
// limit. It waits out a short cooldown that covers every provider.
func (s *PopulationService) waitForProviders(ctx context.Context, providers map[string]string) (bool, error) {
	end, err := s.opts.Store.CooldownEnd(ctx, providers)
	if err != nil {
		return false, err
	}
	if end.IsZero() {
		return true, nil
	}
	delay := time.Until(end)
	if delay > syncCooldownWait {
		return false, nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		return true, nil
	}
}

func (s *PopulationService) syncFile(ctx context.Context, id int) (bool, error) {
	file, err := s.opts.LoadFile(ctx, id)
	if err != nil {
		return false, err
	}
	_, changed, err := s.populate(ctx, file, false, false)
	return changed, err
}

func (s *PopulationService) Sync(ctx context.Context, progress func(float64, string)) (SyncSummary, error) {
	summary := SyncSummary{}
	reason, err := s.syncSkipReason(ctx)
	if err != nil {
		return summary, err
	}
	if reason != "" {
		summary.Skipped, summary.SkipReason = true, reason
		if progress != nil {
			progress(100, SyncSkipMessage(reason))
		}
		return summary, nil
	}
	providers, err := s.syncProviders(ctx)
	if err != nil {
		return summary, err
	}
	if len(providers) == 0 {
		summary.Skipped, summary.SkipReason = true, SyncSkipNoProviders
		if progress != nil {
			progress(100, SyncSkipMessage(SyncSkipNoProviders))
		}
		return summary, nil
	}
	limited := func(err error) (SyncSummary, error) {
		if progress != nil {
			progress(100, fmt.Sprintf("Online marker providers are rate limited; updated %d files", summary.Updated))
		}
		return summary, err
	}
	// A cooldown left by a lookup elsewhere hides every file from Candidates.
	if wait, err := s.waitForProviders(ctx, providers); err != nil || !wait {
		return limited(err)
	}
	ids, err := s.opts.Store.Candidates(ctx, providers)
	if err != nil {
		return summary, err
	}
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		summary.Considered++
		changed, err := s.syncFile(ctx, id)
		if changed {
			summary.Updated++
		}
		if err != nil {
			summary.Failed++
		}
		if progress != nil {
			progress(float64(i+1)*100/float64(len(ids)), fmt.Sprintf("Checked %d files; updated %d", summary.Considered, summary.Updated))
		}
		if _, rateLimited := RetryAfter(err); !rateLimited {
			continue
		}
		if wait, err := s.waitForProviders(ctx, providers); err != nil || !wait {
			return limited(err)
		}
	}
	if progress != nil {
		progress(100, fmt.Sprintf("Updated %d files; %d failed", summary.Updated, summary.Failed))
	}
	return summary, nil
}
