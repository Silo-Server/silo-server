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
	// WouldWrite reports whether Write would change file, as loaded, by
	// storing result. A read whose providers all hold fresh answers that file
	// already reflects then returns without leasing the file. Without it,
	// such a read leases the file and writes.
	WouldWrite func(*models.MediaFile, Result) (bool, error)
	// Notify hands a pass's markers to players and marker images. Its error
	// says some did not get them, so the next on_demand read runs a pass.
	Notify func(context.Context, *models.MediaFile) error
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
	// shown maps an identity to the overlay the last on_demand pass for it
	// handed off to players and marker images. It is kept per replica, like
	// memory.
	shown map[string]shownOverlay
	// holds maps an identity and provider to the end of its short-read hold.
	// It is kept per replica, like memory.
	holds map[string]time.Time
	// setupWaitLogged keeps the "waiting for setup" notice to one line per
	// process instead of one per playback, read, or sync.
	setupWaitLogged atomic.Bool
}

func NewPopulationService(opts PopulationOptions) *PopulationService {
	return &PopulationService{
		opts: opts, slots: make(chan struct{}, 4), memory: make(map[string]cachedMarkerResult),
		shown: make(map[string]shownOverlay), holds: make(map[string]time.Time),
	}
}

func (s *PopulationService) OnlineStorage(ctx context.Context) (OnlineStorage, error) {
	if s == nil || s.opts.Settings == nil {
		return OnlineStorageStored, nil
	}
	raw, err := s.opts.Settings.Get(ctx, SettingOnlineStorage)
	if err != nil {
		return "", err
	}
	return ParseOnlineStorage(raw)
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

const settingSetupCompleted = "setup.completed"

// populationSettingKeys are the settings a pass reads, once per call.
var populationSettingKeys = []string{SettingMode, settingSetupCompleted, SettingOnlineStorage, SettingLazyPlayback}

// populationSettingValues is one read of populationSettingKeys.
type populationSettingValues struct {
	mode, setupCompleted, onlineStorage, lazyPlayback string
}

func (v populationSettingValues) storage() (OnlineStorage, error) {
	return ParseOnlineStorage(v.onlineStorage)
}

// readSettings reads the settings a pass needs in one query when the store
// can, so a pass does not read the same key several times. A pass that
// fetched reads them again before saving, to catch a change made meanwhile.
func (s *PopulationService) readSettings(ctx context.Context) (populationSettingValues, error) {
	if s == nil || s.opts.Settings == nil {
		return populationSettingValues{}, nil
	}
	var values map[string]string
	if many, ok := s.opts.Settings.(interface {
		GetMany(context.Context, ...string) (map[string]string, error)
	}); ok {
		read, err := many.GetMany(ctx, populationSettingKeys...)
		if err != nil {
			return populationSettingValues{}, err
		}
		values = read
	} else {
		values = make(map[string]string, len(populationSettingKeys))
		for _, key := range populationSettingKeys {
			value, err := s.opts.Settings.Get(ctx, key)
			if err != nil {
				return populationSettingValues{}, err
			}
			values[key] = value
		}
	}
	return populationSettingValues{
		mode: values[SettingMode], setupCompleted: values[settingSetupCompleted],
		onlineStorage: values[SettingOnlineStorage], lazyPlayback: values[SettingLazyPlayback],
	}, nil
}

func (s *PopulationService) enabled(ctx context.Context, settings populationSettingValues) bool {
	if s == nil || s.opts.Registry == nil || s.opts.Resolver == nil || s.opts.Store == nil || s.opts.Settings == nil {
		return false
	}
	if mode := NormalizeMode(settings.mode); mode != ModeOnline && mode != ModeBoth {
		return false
	}
	if strings.TrimSpace(settings.setupCompleted) != settingEnabled {
		// Online lookups wait for the setup wizard, which lets the admin turn
		// them off first. A server set up without finishing the wizard would
		// otherwise accept playback and refresh requests and fetch nothing,
		// with no trace of why.
		if s.setupWaitLogged.CompareAndSwap(false, true) {
			s.opts.Registry.log().WarnContext(ctx,
				"online markers: lookups are paused until the setup wizard is finished",
				"setting", settingSetupCompleted, "value", settings.setupCompleted)
		}
		return false
	}
	return true
}

// Populate returns an effective file even when one provider fails. Stored mode
// persists the selected result, and only with lazy playback on; on-demand mode
// overlays it on a copy only. The boolean reports a persisted change or an
// available on-demand overlay.
func (s *PopulationService) Populate(ctx context.Context, file *models.MediaFile) (*models.MediaFile, bool, error) {
	settings, err := s.readSettings(ctx)
	if err != nil {
		return file, false, err
	}
	return s.populate(ctx, file, settings, passRead)
}

// ShowsStoredMarkers reports whether a player is shown a file's stored markers
// and nothing else: online lookups are off, or their results are stored on
// the file. In on_demand mode a player is shown provider answers each replica
// caches in its own memory and drops, so no replica can tell later which
// provider marker a player was shown.
func (s *PopulationService) ShowsStoredMarkers(ctx context.Context) (bool, error) {
	settings, err := s.readSettings(ctx)
	if err != nil {
		return false, err
	}
	if !s.enabled(ctx, settings) {
		return true, nil
	}
	storage, err := settings.storage()
	return err == nil && storage == OnlineStorageStored, err
}

// Refresh bypasses successful cached results for an explicit refresh.
// Active leases, provider cooldowns and failed-request backoff still apply.
func (s *PopulationService) Refresh(ctx context.Context, file *models.MediaFile) (*models.MediaFile, bool, error) {
	settings, err := s.readSettings(ctx)
	if err != nil {
		return file, false, err
	}
	return s.populate(ctx, file, settings, passRefresh)
}

//nolint:funlen,gocyclo // the pass body predates this signature, which only adds the settings it reads and the kind of pass
func (s *PopulationService) populate(ctx context.Context, file *models.MediaFile, settings populationSettingValues, kind passKind) (*models.MediaFile, bool, error) {
	if file == nil || file.ID <= 0 {
		return file, false, nil
	}
	refresh := kind == passRefresh
	in, ok, err := s.prepare(ctx, settings, kind)
	if err != nil || !ok {
		return file, false, err
	}
	short := shortRead(ctx)
	// A pass must finish writing before its two-minute leases expire, which
	// leaves room for markerSaveGrace after this deadline. The file lease also
	// prevents different replicas from projecting competing provider results
	// onto the same file from independently read cache snapshots.
	ctx, cancelPass := context.WithTimeout(ctx, 90*time.Second)
	defer cancelPass()
	fileClaim, in, answer, err := s.claimFile(ctx, file, in, kind)
	if err != nil || answer.done {
		return answer.file, answer.changed, err
	}
	storage, entries := in.storage, in.entries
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
	eligible, markerImages, err := s.opts.Store.Eligible(ctx, file.ID)
	if err != nil || !eligible {
		return file, false, err
	}
	ids, err := s.opts.Resolver.ResolveForFile(ctx, file)
	if err != nil {
		return file, false, err
	}
	if !ids.HasAnyID() || (ids.Kind == ItemKindEpisode && (ids.SeasonNumber < 0 || ids.EpisodeNumber <= 0)) {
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
	// fresh holds on_demand answers until the pass has checked them.
	fresh := make(map[string]Result)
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
			fresh[key] = result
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
	latest, settingsErr := s.readSettings(saveCtx)
	stillEnabled := settingsErr == nil && s.enabled(saveCtx, latest)
	currentStorage, storageErr := latest.storage()
	if settingsErr != nil || storageErr != nil || !stillEnabled || currentStorage != storage {
		for _, fetch := range pending {
			if err := s.complete(saveCtx, fetch.claim, FetchCompletion{Outcome: markerFetchError, RetryAt: time.Now().Add(time.Minute), Error: "marker settings changed"}); err != nil {
				failures = append(failures, err)
			}
		}
		return file, false, errors.Join(append(failures, settingsErr, storageErr)...)
	}
	current, checkErr := s.checkIdentity(saveCtx, file, identity)
	file = current
	if storage == OnlineStorageOnDemand {
		if checkErr != nil {
			return file, false, errors.Join(append(failures, checkErr)...)
		}
		effective := s.overlay(file, results)
		handedOff := effective
		if s.opts.Notify != nil && s.opts.Notify(saveCtx, effective) != nil {
			handedOff = nil
		}
		// Only now may a read answer from memory without a pass, and only
		// while it would show the overlay this pass handed off. The file lease
		// keeps reads waiting until then.
		s.remember(identity, fresh, handedOff, markerImages)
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
			// Reads return the stored markers, so a failed handoff holds
			// nothing back from them.
			_ = s.opts.Notify(saveCtx, file)
		}
	}
	return file, wrote, errors.Join(failures...)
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
	answers, ok := s.memoryAnswers([]string{key})
	if !ok {
		return Result{}, false
	}
	return answers[0], true
}

// memoryAnswers returns the answer memory holds for each key, or false when
// any key has none. The caller holds s.mu.
func (s *PopulationService) memoryAnswers(keys []string) ([]Result, bool) {
	now := time.Now()
	answers := make([]Result, len(keys))
	for i, key := range keys {
		entry, ok := s.memory[key]
		if !ok {
			return nil, false
		}
		if !now.Before(entry.expires) {
			delete(s.memory, key)
			return nil, false
		}
		answers[i] = entry.result
	}
	return answers, true
}

// remember adds a checked pass's on_demand answers to memory, with the
// overlay the pass handed off for identity, at once, so a read never finds
// some of a pass's answers without the rest or without that overlay. A nil
// handedOff, from a pass whose handoff failed, leaves no overlay, so the next
// read runs a pass. markerImages is whether the file's library prepared
// marker images when the pass read it.
func (s *PopulationService) remember(identity string, results map[string]Result, handedOff *models.MediaFile, markerImages bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	expires := time.Now().Add(markerMemoryTTL)
	for key, result := range results {
		if _, ok := s.memory[key]; !ok && len(s.memory) >= markerMemoryLimit {
			delete(s.memory, firstToExpire(s.memory, func(entry cachedMarkerResult) time.Time { return entry.expires }))
		}
		s.memory[key] = cachedMarkerResult{result: result, expires: expires}
	}
	if handedOff == nil {
		delete(s.shown, identity)
		return
	}
	if _, ok := s.shown[identity]; !ok && len(s.shown) >= markerMemoryLimit {
		delete(s.shown, firstToExpire(s.shown, func(entry shownOverlay) time.Time { return entry.expires }))
	}
	s.shown[identity] = newShownOverlay(handedOff, markerImages, expires)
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
	// Read the settings for each file, so a run stops asking providers as
	// soon as an admin turns lookups off.
	settings, err := s.readSettings(ctx)
	if err != nil {
		return false, err
	}
	_, changed, err := s.populate(ctx, file, settings, passSync)
	return changed, err
}

func (s *PopulationService) Sync(ctx context.Context, progress func(float64, string)) (SyncSummary, error) {
	summary := SyncSummary{}
	settings, err := s.readSettings(ctx)
	if err != nil {
		return summary, err
	}
	enabled := s.enabled(ctx, settings)
	storage, err := settings.storage()
	if err != nil {
		return summary, err
	}
	if !enabled || storage != OnlineStorageStored || s.opts.LoadFile == nil {
		summary.Skipped = true
		if progress != nil {
			progress(100, "Online marker sync is disabled")
		}
		return summary, nil
	}
	if s.opts.RefreshProviders != nil {
		if err := s.opts.RefreshProviders(ctx); err != nil {
			return summary, err
		}
	}
	entries := s.opts.Registry.fetchEntries()
	providers := make(map[string]string, len(entries))
	for _, entry := range entries {
		providers[entry.provider.ID()] = providerRevision(entry.provider)
	}
	if len(providers) == 0 {
		summary.Skipped = true
		if progress != nil {
			progress(100, "No online marker providers are enabled")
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
