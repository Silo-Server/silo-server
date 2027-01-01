package recommendations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/cronspec"
	"github.com/Silo-Server/silo-server/internal/recommendations/embeddings"
	"github.com/Silo-Server/silo-server/internal/telemetry"
	"github.com/Silo-Server/silo-server/internal/workmetrics"

	"github.com/robfig/cron/v3"
)

// JobName identifies a recommendation background job.
type JobName string

const (
	JobEmbeddings      JobName = "embeddings"
	JobTasteProfiles   JobName = "taste_profiles"
	JobCowatch         JobName = "cowatch"
	JobRecommendations JobName = "recommendations"
	// JobExternal fetches, embeds and ranks outside titles.
	JobExternal JobName = "external"
)

const (
	tasteProfilesJobTimeout = 20 * time.Minute
	cowatchJobTimeout       = 30 * time.Minute
	cacheJobTimeout         = 45 * time.Minute
	globalRowsJobTimeout    = 10 * time.Minute

	// staleSweepInterval spaces each server's stale sweep attempts. A sweep
	// drains every mark older than its start, so the interval is about the
	// most a mark that no server queued (an access change, stored
	// embeddings, a deferred or failed refresh) waits for a sweep to start.
	// Two minutes keeps that wait short while an idle attempt, one advisory
	// lock and one index probe, stays cheap. Each server times it from the
	// end of its own last attempt, so one server's long sweeps leave gaps,
	// but in a cluster another server's attempt can follow at once. An
	// embeddings reset that a running sweep refuses answers the admin with a
	// conflict to try again.
	staleSweepInterval = 2 * time.Minute
	// staleSweepBatch is how many stale profiles the sweep reads at a time.
	staleSweepBatch = 50
	// staleSweepBudget bounds how long one sweep starts new refreshes. The
	// sweep holds staleSweepLock throughout, and an embeddings reset is
	// refused while it does, so a large backlog is drained over several
	// sweeps instead of one long one. The refresh running when the budget
	// runs out finishes, but is not run again for changes made during it:
	// their marks wait for the next sweep.
	staleSweepBudget = time.Minute

	// embedMissingInterval spaces the catch-up passes that embed newly
	// matched items between nightly embedding runs.
	embedMissingInterval = 15 * time.Minute

	// profileRefreshTimeout bounds one profile's refresh.
	profileRefreshTimeout = 2 * time.Minute
	// staleMarkTimeout bounds marking a profile stale after its refresh
	// failed, which may happen after the refresh's own deadline passed.
	staleMarkTimeout = 10 * time.Second
	// readRefreshInterval spaces the refreshes that reads request for one
	// profile on one server. A read cannot tell a row that was never built
	// from one that came out empty, so without it every page load of such a
	// profile would queue another rebuild.
	readRefreshInterval = 15 * time.Minute

	// refreshNowWait bounds how long RefreshProfileNow waits for the refresh
	// it started; the refresh itself keeps profileRefreshTimeout.
	refreshNowWait = 5 * time.Second
	// maxRefreshesNow bounds the refreshes RefreshProfileNow runs at once on
	// one server, beside the queue's one at a time. Past it, requests go to
	// the queue.
	maxRefreshesNow = 4
)

// profileStaleMarker marks a profile's taste profile stale. *Repo implements
// it.
type profileStaleMarker interface {
	MarkProfileStale(ctx context.Context, userID int, profileID string) error
}

// accountsStaleMarker marks stale every taste profile on some accounts.
// *Repo implements it.
type accountsStaleMarker interface {
	MarkAccountsStale(ctx context.Context, userIDs []int) (int64, error)
	MarkAllProfilesStale(ctx context.Context) (int64, error)
	MarkAllProfilesStaleForPolicy(ctx context.Context, generation int64) (int64, error)
}

// Worker runs scheduled recommendation jobs.
type Worker struct {
	engine                *Engine
	cron                  *cron.Cron
	locker                jobLocker
	history               JobHistory
	staleMarker           profileStaleMarker
	accountsMarker        accountsStaleMarker
	savedConfig           SavedConfig
	policyCurrent         PolicyCheck
	mu                    sync.Mutex
	running               map[JobName]bool
	profileRefreshCh      chan profileRefreshRequest
	profileRefreshPending map[string]struct{}
	// profileRefreshAgain holds pending profiles whose signals changed while
	// their refresh ran; see runProfileRefresh.
	profileRefreshAgain map[string]struct{}
	refreshesNow        atomic.Int32 // RefreshProfileNow refreshes running
	// embedMissingAgain records a catch-up pass EmbedMissingNow asked for
	// while an embeddings job ran here; the job runs it before it ends.
	embedMissingAgain bool
	// embedPassFailed records that the last embedding pass here failed, so
	// a catch-up asked for during it waits for the next catch-up tick.
	embedPassFailed      bool
	readRefreshes        refreshThrottle
	cancelFunc           context.CancelFunc
	embeddingsJobTimeout time.Duration
	// liveConfig reads the settings outside titles follow; nil keeps the
	// engine's.
	liveConfig        LiveConfig
	cancelExternal    context.CancelCauseFunc // guarded by mu
	externalProgress  ExternalProgress        // guarded by mu
	externalBootstrap refreshThrottle
	// scheduled is set once Start runs the cron jobs. Without it, as in a
	// quiet sandbox, outside titles are fetched only when an admin asks.
	scheduled atomic.Bool
}

const tasteProfileRefreshSubjectsQuery = `
	SELECT DISTINCT user_id, profile_id FROM user_ratings
	UNION
	SELECT DISTINCT user_id, profile_id FROM user_taste_profiles
	UNION
	SELECT DISTINCT user_id, profile_id FROM user_watch_progress
	UNION
	SELECT DISTINCT user_id, profile_id FROM ebook_reader_progress
	UNION
	SELECT DISTINCT user_id, profile_id FROM user_favorites
	UNION
	SELECT DISTINCT user_id, profile_id FROM user_watchlist`

// postgresStoreTasteProfileSubjectsQuery is tasteProfileRefreshSubjectsQuery
// on the Postgres user store, where user_profiles lists every profile. Like
// the purge migration, it leaves out a profile missing from an account that
// lists others, so rows its deletion left behind (ebook reading progress, a
// taste row written while it was being deleted) are not rebuilt every night.
// An account that lists no profile at all is kept.
const postgresStoreTasteProfileSubjectsQuery = `
	SELECT s.user_id, s.profile_id
	FROM   (` + tasteProfileRefreshSubjectsQuery + `) s
	WHERE  EXISTS (SELECT 1 FROM user_profiles p WHERE p.user_id = s.user_id AND p.id = s.profile_id)
	   OR  NOT EXISTS (SELECT 1 FROM user_profiles p WHERE p.user_id = s.user_id)`

// NewWorker creates a new recommendation Worker.
func NewWorker(engine *Engine, embeddingsCron, tasteProfilesCron, cowatchCron, recommendationsCron, externalCron string, embeddingsJobTimeout time.Duration) (*Worker, error) {
	if embeddingsJobTimeout <= 0 {
		embeddingsJobTimeout = 24 * time.Hour
	}
	w := &Worker{
		engine:                engine,
		cron:                  cron.New(cron.WithParser(cronspec.Standard)),
		locker:                pgJobLocker{pool: engine.pool},
		staleMarker:           engine.repo,
		accountsMarker:        engine.repo,
		running:               make(map[JobName]bool),
		profileRefreshCh:      make(chan profileRefreshRequest, 256),
		profileRefreshPending: make(map[string]struct{}),
		embeddingsJobTimeout:  embeddingsJobTimeout,
	}

	for _, schedule := range []struct {
		spec string
		name JobName
	}{
		{embeddingsCron, JobEmbeddings},
		{tasteProfilesCron, JobTasteProfiles},
		{cowatchCron, JobCowatch},
		{recommendationsCron, JobRecommendations},
		{externalCron, JobExternal},
	} {
		if _, err := w.cron.AddFunc(schedule.spec, func() { w.runScheduled(schedule.name) }); err != nil {
			return nil, err
		}
	}

	return w, nil
}

// Start begins the scheduled cron jobs and the staleness refresh goroutine.
func (w *Worker) Start() {
	w.scheduled.Store(true)
	w.cron.Start()

	ctx, cancel := context.WithCancel(context.Background())
	w.cancelFunc = cancel
	w.StartProfileMaintenance(ctx)
	go w.embedMissingLoop(ctx)
	go w.ensureExternalRows(ctx, false)

	slog.Info("recommendation worker started")
}

// Stop halts the scheduled cron jobs and the staleness refresh goroutine.
func (w *Worker) Stop() {
	if w.cancelFunc != nil {
		w.cancelFunc()
	}
	w.cron.Stop()
	slog.Info("recommendation worker stopped")
}

// IsRunning reports whether the named job is currently executing.
func (w *Worker) IsRunning(name JobName) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.running[name]
}

// setRunning marks a job as running or not.
func (w *Worker) setRunning(name JobName, v bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running[name] = v
}

// finishJob marks a job as no longer running. Its cluster lock is already
// released, so when an embeddings job ends with a catch-up pass still asked
// for, which EmbedMissingNow can do after the job last checked, finishJob
// starts that pass (see releaseJob).
func (w *Worker) finishJob(name JobName) {
	if w.releaseJob(name) {
		go w.EmbedMissingNow()
	}
}

// releaseJob marks a job as no longer running and reports whether a
// catch-up pass asked for during it should start now: only for an embeddings
// job whose last pass did not fail. A failed pass (a provider error, a quota,
// the job's timeout) drops the request instead of retrying at once; the
// catch-up tick tries again later.
func (w *Worker) releaseJob(name JobName) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running[name] = false
	if name != JobEmbeddings || !w.embedMissingAgain {
		return false
	}
	w.embedMissingAgain = false
	return !w.embedPassFailed
}

// tryStart attempts to mark a job as running. Returns false if already running.
func (w *Worker) tryStart(name JobName) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running[name] {
		return false
	}
	w.running[name] = true
	return true
}

// jobFor returns the scheduled body of the named job.
func (w *Worker) jobFor(name JobName) job {
	switch name {
	case JobEmbeddings:
		return job{name: name, timeout: w.embeddingsJobTimeout, run: func(ctx context.Context, held clusterLock) (jobResult, error) { return w.doEmbeddings(ctx, held) }}
	case JobTasteProfiles:
		return job{name: name, timeout: tasteProfilesJobTimeout, run: func(ctx context.Context, held clusterLock) (jobResult, error) { return w.doTasteProfiles(ctx, held) }}
	case JobCowatch:
		return job{name: name, timeout: cowatchJobTimeout, run: func(ctx context.Context, held clusterLock) (jobResult, error) { return w.doCowatch(ctx, held) }}
	case JobExternal:
		return job{name: name, timeout: externalJobTimeout, run: func(ctx context.Context, held clusterLock) (jobResult, error) { return w.doExternal(ctx, held) }}
	default:
		return job{name: JobRecommendations, timeout: cacheJobTimeout, run: func(ctx context.Context, held clusterLock) (jobResult, error) { return w.doRecommendations(ctx, held) }}
	}
}

// TriggerEmbeddings starts an embedding job unless one is already running on
// this server or another.
func (w *Worker) TriggerEmbeddings() error {
	return w.runJob(w.jobFor(JobEmbeddings), true)
}

// TriggerTasteProfiles starts a taste profile refresh unless one is already
// running on this server or another.
func (w *Worker) TriggerTasteProfiles() error {
	return w.runJob(w.jobFor(JobTasteProfiles), true)
}

// TriggerCowatch starts a co-watch matrix computation unless one is already
// running on this server or another.
func (w *Worker) TriggerCowatch() error {
	return w.runJob(w.jobFor(JobCowatch), true)
}

// TriggerRecommendations starts a recommendation cache refresh unless one is
// already running on this server or another.
func (w *Worker) TriggerRecommendations() error {
	return w.runJob(w.jobFor(JobRecommendations), true)
}

// embedMissingJob is the catch-up pass: Pass 1 of the embeddings job only. It
// takes the embeddings job's claim, so it never overlaps an embedding run on
// any server. It is recorded as a partial run, and a run that found nothing
// to do is not recorded.
func (w *Worker) embedMissingJob() job {
	return job{
		name:          JobEmbeddings,
		timeout:       w.embeddingsJobTimeout,
		partial:       true,
		quietWhenIdle: true,
		run:           func(ctx context.Context, held clusterLock) (jobResult, error) { return w.doEmbedMissing(ctx, held) },
	}
}

// EmbedMissingNow starts the catch-up pass in the background. Startup calls
// it when items need embeddings, so an interrupted backfill resumes at once.
// When an embeddings job is already running on this server, it asks that job
// to run the catch-up pass again before it ends: content IDs are not ordered
// by age, so the running pass can have walked past items added since it
// started. Requests made during one run come to one more pass. When the job
// runs on another server, the request is dropped; that run and the next
// catch-up tick cover the items. A request that lands as a run here
// finishes, after it last checked, starts a pass once the run lets go of
// the job (see finishJob).
func (w *Worker) EmbedMissingNow() {
	for {
		err := w.runJob(w.embedMissingJob(), true)
		if errors.Is(err, ErrJobRunning) {
			if w.askEmbedMissingAgain() {
				slog.Info("embedding run in progress; catch-up pass queued after it", "component", "recommendations")
				return
			}
			continue // the run ended in between: start one
		}
		if err != nil {
			slog.Info("embedding catch-up not started", "component", "recommendations", "reason", err)
		}
		return
	}
}

// askEmbedMissingAgain asks the embeddings job running on this server to run
// the catch-up pass again before it ends. It reports false when none is
// running.
func (w *Worker) askEmbedMissingAgain() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.running[JobEmbeddings] {
		return false
	}
	w.embedMissingAgain = true
	return true
}

// takeEmbedMissingAgain reports whether a catch-up pass was asked for since
// the last call, and clears the request.
func (w *Worker) takeEmbedMissingAgain() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	again := w.embedMissingAgain
	w.embedMissingAgain = false
	return again
}

// embedMissingLoop runs the catch-up pass every embedMissingInterval.
func (w *Worker) embedMissingLoop(ctx context.Context) {
	ticker := time.NewTicker(embedMissingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.runEmbedMissing()
		}
	}
}

// runEmbedMissing runs the catch-up pass in the caller's goroutine, skipping
// it while an embedding run holds the job here or on another server.
func (w *Worker) runEmbedMissing() {
	err := w.runJob(w.embedMissingJob(), false)
	switch {
	case err == nil:
	case errors.Is(err, ErrJobRunning), errors.Is(err, ErrJobRunningElsewhere):
		slog.Debug("embedding job is running; skipping the catch-up pass", "component", "recommendations", "reason", err)
	default:
		slog.Warn("embedding catch-up pass could not start", "component", "recommendations", "error", err)
	}
}

type profileRefreshRequest struct {
	userID    int
	profileID string
}

// RequestProfileRefresh queues a profile-scoped recommendation refresh without blocking the caller.
func (w *Worker) RequestProfileRefresh(ctx context.Context, userID int, profileID string) {
	w.queueProfileRefresh(ctx, userID, profileID)
}

// queueProfileRefresh is RequestProfileRefresh. It reports false when the
// request was dropped: the queue stayed full, or ctx ended first.
func (w *Worker) queueProfileRefresh(ctx context.Context, userID int, profileID string) bool {
	if w == nil || w.engine == nil || userID <= 0 || profileID == "" {
		return false
	}

	req := profileRefreshRequest{userID: userID, profileID: profileID}
	key := profileRefreshKey(userID, profileID)
	if !w.claimProfileRefreshOrAskAgain(key) {
		return true // one is queued or running, and runs again after
	}

	select {
	case w.profileRefreshCh <- req:
		return true
	case <-ctx.Done():
		w.clearProfileRefreshPending(key)
	case <-time.After(10 * time.Millisecond):
		w.clearProfileRefreshPending(key)
		slog.WarnContext(ctx, "profile refresh queue full; dropping request", "component", "recommendations", "user_id", userID, "profile_id", profileID)
	}
	return false
}

// NotifySignalsChanged records that a profile's recommendation signals
// changed: a rating, favorite, watchlist entry, watch progress or history. It
// marks the taste profile stale, which the stale sweep on any server picks up,
// then queues a refresh on this server. Call it once per change event or
// import run, not once per record. It does nothing on a nil Worker, which is
// what callers hold when recommendations are disabled.
func (w *Worker) NotifySignalsChanged(ctx context.Context, userID int, profileID string) {
	if w == nil || userID <= 0 || profileID == "" {
		return
	}
	// The change is already committed, so the request that made it ending
	// must not cancel recording it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), staleMarkTimeout)
	defer cancel()
	w.markProfileStale(ctx, userID, profileID)
	w.RequestProfileRefresh(ctx, userID, profileID)
}

// RefreshProfileNow is NotifySignalsChanged for a caller whose next read
// depends on the change, such as a taste-seed submission. It marks the profile
// stale, then refreshes it on this server at once instead of queueing it, and
// waits up to refreshNowWait. It reports whether the refresh finished in that
// time.
//
// The refresh runs detached from ctx under the usual profileRefreshTimeout:
// a caller that gives up or disconnects, or a wait that runs out, leaves it
// running to completion, and it is not queued again. It holds the profile's
// pending key, so the queue and the stale sweep on this server do not start a
// duplicate; when a refresh is already queued or running here it returns at
// once and leaves the work to that one, which runs again if it already
// started. When maxRefreshesNow are already running it queues the refresh
// instead.
func (w *Worker) RefreshProfileNow(ctx context.Context, userID int, profileID string) bool {
	if w == nil || w.engine == nil || userID <= 0 || profileID == "" {
		return false
	}
	// The picks are already committed, so neither the stale mark nor a queued
	// refresh may depend on the caller still waiting; see NotifySignalsChanged.
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), staleMarkTimeout)
	w.markProfileStale(markCtx, userID, profileID)
	cancel()
	return w.refreshNow(ctx, userID, profileID, refreshNowWait, w.refreshProfile)
}

// refreshNow runs refresh for the profile as RefreshProfileNow describes,
// waiting up to wait.
func (w *Worker) refreshNow(ctx context.Context, userID int, profileID string, wait time.Duration, refresh profileRefresh) bool {
	if w.refreshesNow.Add(1) > maxRefreshesNow {
		w.refreshesNow.Add(-1)
		w.RequestProfileRefresh(context.WithoutCancel(ctx), userID, profileID)
		return false
	}
	key := profileRefreshKey(userID, profileID)
	if !w.claimProfileRefreshOrAskAgain(key) {
		w.refreshesNow.Add(-1)
		return false
	}

	done := make(chan struct{})
	refreshCtx := context.WithoutCancel(ctx)
	go func() {
		defer close(done)
		defer w.refreshesNow.Add(-1)
		_ = w.runProfileRefresh(refreshCtx, nil, userID, profileID, refresh)
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
	case <-ctx.Done():
	}
	slog.InfoContext(ctx, "profile refresh still running; answering without it", "component", "recommendations", "user_id", userID, "profile_id", profileID)
	return false
}

// NotifyAccountsScopeChanged records that the access scope of every profile
// on the accounts changed: an account's libraries or access group, or its
// access group's libraries. Their cached rows were built under the old scope,
// so their taste profiles are marked stale in one statement and the stale
// sweep rebuilds them. Nothing is refreshed here: one access group can hold
// many accounts.
func (w *Worker) NotifyAccountsScopeChanged(ctx context.Context, userIDs []int) {
	if w == nil || w.accountsMarker == nil || len(userIDs) == 0 {
		return
	}
	// The change is already committed; see NotifySignalsChanged.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), staleMarkTimeout)
	defer cancel()
	marked, err := w.accountsMarker.MarkAccountsStale(ctx, userIDs)
	if err != nil {
		slog.WarnContext(ctx, "marking accounts' taste profiles stale after an access change failed", "component", "recommendations", "accounts", len(userIDs), "error", err)
		return
	}
	slog.InfoContext(ctx, "access change: taste profiles marked stale", "component", "recommendations", "accounts", len(userIDs), "profiles", marked)
}

// PolicyCheck reports whether this server serves the access policy
// generation stored now. policy.System.Current implements it.
type PolicyCheck func(ctx context.Context) (bool, error)

// WithPolicyCheck makes refreshes wait until this server has loaded the
// stored access policy, and returns the worker. A refresh that finds the
// server behind leaves its profile marked stale for a later sweep. Profile
// scope comes from the policy, and a refresh is what clears stale marks, so
// with the check one mark per policy generation (NotifyPolicyChanged) covers
// every server.
func (w *Worker) WithPolicyCheck(check PolicyCheck) *Worker {
	if w != nil {
		w.policyCurrent = check
	}
	return w
}

// NotifyPolicyChanged records that this server loaded access policy
// generation, which may have changed the scope of every profile: a custom
// scope policy can widen or narrow any account's libraries or maturity
// limits. Every taste profile is marked stale, once per generation across the
// cluster, and the stale sweep rebuilds them; reads already filter out titles
// the new scope forbids, but only a rebuild adds the titles it allows.
func (w *Worker) NotifyPolicyChanged(ctx context.Context, generation int64) {
	if w == nil || w.accountsMarker == nil {
		return
	}
	// The change is already committed; see NotifySignalsChanged.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), staleMarkTimeout)
	defer cancel()
	marked, err := w.accountsMarker.MarkAllProfilesStaleForPolicy(ctx, generation)
	if err != nil {
		slog.WarnContext(ctx, "marking taste profiles stale after a policy change failed", "component", "recommendations", "generation", generation, "error", err)
		return
	}
	if marked > 0 {
		slog.InfoContext(ctx, "policy change: taste profiles marked stale", "component", "recommendations", "generation", generation, "profiles", marked)
	}
}

// NotifyUnratedContentChanged records that the server setting
// access.unrated_content changed. It is part of the maturity limits every
// profile with a content-rating ceiling builds its rows under, so every taste
// profile is marked stale. Servers cache the setting for up to settle, and a
// refresh on one that still serves the old value would clear the mark, so the
// profiles are marked again once settle has passed. Rows built under the old
// value are filtered by the new one when read until then.
func (w *Worker) NotifyUnratedContentChanged(ctx context.Context, settle time.Duration) {
	if w == nil || w.accountsMarker == nil {
		return
	}
	mark := func() {
		// The change is already committed; see NotifySignalsChanged.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), staleMarkTimeout)
		defer cancel()
		marked, err := w.accountsMarker.MarkAllProfilesStale(ctx)
		if err != nil {
			slog.WarnContext(ctx, "marking taste profiles stale after an unrated content change failed", "component", "recommendations", "error", err)
			return
		}
		slog.InfoContext(ctx, "unrated content change: taste profiles marked stale", "component", "recommendations", "profiles", marked)
	}
	mark()
	time.AfterFunc(settle, mark)
}

// ReadRefreshDue reports whether RequestReadRefresh would queue a refresh for
// the profile now, so a read can skip checking whether one is worth asking
// for.
func (w *Worker) ReadRefreshDue(userID int, profileID string) bool {
	if w == nil || w.engine == nil || userID <= 0 || profileID == "" {
		return false
	}
	return w.readRefreshes.due(profileRefreshKey(userID, profileID), readRefreshInterval)
}

// RequestReadRefresh queues a refresh for a profile whose cached rows a read
// found missing, at most once per readRefreshInterval per profile on this
// server. Signal changes go through NotifySignalsChanged, which is not
// throttled.
func (w *Worker) RequestReadRefresh(ctx context.Context, userID int, profileID string) {
	if w == nil || w.engine == nil || userID <= 0 || profileID == "" {
		return
	}
	key := profileRefreshKey(userID, profileID)
	if !w.readRefreshes.allow(key, readRefreshInterval) {
		return
	}
	// A dropped request leaves no stale mark, so the next read may ask again.
	if !w.queueProfileRefresh(ctx, userID, profileID) {
		w.readRefreshes.forget(key)
	}
}

func (w *Worker) markProfileStale(ctx context.Context, userID int, profileID string) {
	if w.staleMarker == nil {
		return
	}
	if err := w.staleMarker.MarkProfileStale(ctx, userID, profileID); err != nil {
		slog.WarnContext(ctx, "marking taste profile stale failed", "component", "recommendations", "user_id", userID, "profile_id", profileID, "error", err)
	}
}

// StatusCounts returns counts used by the admin status endpoint.
func (w *Worker) StatusCounts(ctx context.Context) (embedded, totalItems, tasteProfiles, cacheEntries, cowatchPairs int, err error) {
	repo := w.engine.repo

	embedded, err = repo.EmbeddingCount(ctx)
	if err != nil {
		return
	}
	totalItems, err = repo.TotalMediaItemCount(ctx)
	if err != nil {
		return
	}
	tasteProfiles, err = repo.TasteProfileCount(ctx)
	if err != nil {
		return
	}
	cacheEntries, err = repo.CacheEntryCount(ctx)
	if err != nil {
		return
	}
	cowatchPairs, err = repo.CowatchPairCount(ctx)
	return
}

type embeddingsResult struct {
	// MissingOnly marks a catch-up pass, which skips the text-staleness
	// pass.
	MissingOnly bool `json:"missing_only,omitempty"`
	EmbedCounts
	// QuotaLimited marks a run a provider limit stopped; RetryDeferred
	// marks one stopped because the provider asked to wait longer than a
	// run waits.
	QuotaLimited  bool `json:"quota_limited"`
	RetryDeferred bool `json:"retry_deferred"`
}

func (r embeddingsResult) failures() int { return r.Failed + r.Skipped }

func (r embeddingsResult) idle() bool { return r.Embedded == 0 && r.failures() == 0 }

func newEmbeddingsResult(counts EmbedCounts, err error, missingOnly bool) embeddingsResult {
	res := embeddingsResult{MissingOnly: missingOnly, EmbedCounts: counts}
	if err != nil && isQuotaError(err) {
		res.QuotaLimited = true
		var limitErr *embeddings.RateLimitError
		res.RetryDeferred = errors.As(err, &limitErr) && limitErr.RetryDeferred
	}
	return res
}

func (w *Worker) doEmbeddings(ctx context.Context, held clusterLock) (embeddingsResult, error) {
	counts, err := w.embedAsked(ctx, held, true)
	return newEmbeddingsResult(counts, err, false), err
}

func (w *Worker) doEmbedMissing(ctx context.Context, held clusterLock) (embeddingsResult, error) {
	counts, err := w.embedAsked(ctx, held, false)
	return newEmbeddingsResult(counts, err, true), err
}

// embedAsked runs one embedding run, then the catch-up pass again for as long
// as EmbedMissingNow asked for one during the last pass, and adds up their
// counts. A pass that fails ends it, and a request made during it waits for
// the next catch-up tick (see releaseJob). A request made before the run
// started is served by it.
func (w *Worker) embedAsked(ctx context.Context, held clusterLock, includeTextStale bool) (EmbedCounts, error) {
	w.takeEmbedMissingAgain()
	counts, err := w.engine.embed(ctx, held, includeTextStale)
	for err == nil && w.takeEmbedMissingAgain() {
		var more EmbedCounts
		more, err = w.engine.embed(ctx, held, false)
		counts.Embedded += more.Embedded
		counts.Truncated += more.Truncated
		counts.Failed += more.Failed
		counts.Skipped += more.Skipped
	}
	w.mu.Lock()
	w.embedPassFailed = err != nil
	w.mu.Unlock()
	return counts, err
}

type tasteProfilesResult struct {
	Profiles  int `json:"profiles"`
	Refreshed int `json:"refreshed"`
	// NoOp counts profiles whose refresh stored no taste vector: no positive
	// signal, none of their positively signaled titles has an embedding yet,
	// or the profile was deleted after the job listed it. Their previous
	// vector, clusters and personal rows are cleared.
	NoOp int `json:"no_op"`
	// Busy counts profiles another server held when the job reached them;
	// they are marked stale for a full refresh.
	Busy      int `json:"busy"`
	Failed    int `json:"failed"`
	Remaining int `json:"remaining"`
}

func (r tasteProfilesResult) failures() int { return r.Failed }

func (w *Worker) doTasteProfiles(ctx context.Context, held clusterLock) (tasteProfilesResult, error) {
	var res tasteProfilesResult
	subjects, failed, err := w.tasteProfileSubjects(ctx)
	res.Failed += failed
	if err != nil {
		return res, err
	}

	res.Profiles = len(subjects)
	for i, s := range subjects {
		if err := ctx.Err(); err != nil {
			res.Remaining = len(subjects) - i
			slog.WarnContext(ctx, "taste profile job ran out of time", "component", "recommendations", "processed", i, "remaining", res.Remaining)
			return res, fmt.Errorf("taste profile refresh stopped after %d of %d profiles: %w", i, len(subjects), err)
		}
		// A refresh that started reading after this job could otherwise be
		// overwritten by it with older signals.
		_, unlock, acquired, err := w.tryProfileLock(ctx, held, s.UserID, s.ProfileID)
		if errors.Is(err, errJobLockLost) {
			res.Remaining = len(subjects) - i
			return res, err
		}
		if err == nil && !acquired {
			res.Busy++
			w.markBusyProfileStale(ctx, s.UserID, s.ProfileID)
			continue
		}
		var written bool
		if err == nil {
			written, err = w.engine.refreshTasteProfile(ctx, s.UserID, s.ProfileID)
			unlock()
		}
		switch {
		case err != nil:
			res.Failed++
			slog.WarnContext(ctx, "taste profile refresh failed", "component", "recommendations", "user_id", s.UserID, "profile_id", s.ProfileID, "error", err)
		case written:
			res.Refreshed++
		default:
			res.NoOp++
		}
	}
	if res.Refreshed == 0 && res.NoOp > 0 {
		slog.WarnContext(ctx, "taste profile job stored no taste vectors; their titles may have no embeddings yet", "component", "recommendations", "profiles", res.Profiles, "no_op", res.NoOp)
	}
	if res.Refreshed > 0 {
		w.maybeBootstrapExternal()
	}
	return res, nil
}

// tasteProfileSubjects lists the profiles the taste job refreshes: those with
// a taste profile or any signal. failed counts subjects that could not be
// read.
func (w *Worker) tasteProfileSubjects(ctx context.Context) (subjects []StaleProfile, failed int, err error) {
	signals := w.engine.signalReader()
	query := postgresStoreTasteProfileSubjectsQuery
	if signals.storeIsSeparate() {
		query = tasteProfileRefreshSubjectsQuery
	}
	// Read every subject before refreshing, so the query's connection is not
	// held for the whole job.
	rows, err := w.engine.pool.Query(ctx, query)
	if err != nil {
		return nil, 0, fmt.Errorf("list taste profile subjects: %w", err)
	}
	seen := make(map[StaleProfile]struct{})
	for rows.Next() {
		var s StaleProfile
		if err := rows.Scan(&s.UserID, &s.ProfileID); err != nil {
			failed++
			slog.WarnContext(ctx, "reading a taste profile subject failed", "component", "recommendations", "error", err)
			continue
		}
		seen[s] = struct{}{}
		subjects = append(subjects, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, failed, fmt.Errorf("list taste profile subjects: %w", err)
	}
	if !signals.storeIsSeparate() {
		return subjects, failed, nil
	}

	// The query above sees ratings and taste profiles, but a user store
	// outside Postgres holds the progress, favorites and watchlist. Ask it
	// for every account's profiles that have signals.
	userIDs, err := w.engine.repo.ListUserIDs(ctx)
	if err != nil {
		return nil, failed, fmt.Errorf("list taste profile subjects: %w", err)
	}
	for _, userID := range userIDs {
		if err := ctx.Err(); err != nil {
			return nil, failed, fmt.Errorf("list taste profile subjects: %w", err)
		}
		profiles, err := w.engine.storeProfiles(ctx, userID)
		if err != nil {
			failed++
			slog.WarnContext(ctx, "listing an account's profiles for the taste job failed", "component", "recommendations", "user_id", userID, "error", err)
			continue
		}
		for _, profileID := range profiles {
			s := StaleProfile{UserID: userID, ProfileID: profileID}
			if _, ok := seen[s]; ok {
				continue
			}
			has, err := signals.HasSignals(ctx, userID, profileID)
			if err != nil {
				failed++
				slog.WarnContext(ctx, "checking a profile's signals for the taste job failed", "component", "recommendations", "user_id", userID, "profile_id", profileID, "error", err)
				continue
			}
			if has {
				seen[s] = struct{}{}
				subjects = append(subjects, s)
			}
		}
	}
	return subjects, failed, nil
}

type cowatchResult struct {
	Items  int   `json:"items"`
	Pairs  int   `json:"pairs"`
	Pruned int64 `json:"pruned"`
}

func (cowatchResult) failures() int { return 0 }

// doCowatch rebuilds item_cowatch from current watch history. Once every
// batch is stored it deletes the pairs this run did not write: pairs of items
// deleted since the last run, pairs that fell below the shared-watcher floor,
// and pairs pushed out of an item's top neighbors. The table then holds only
// this run's pairs.
func (w *Worker) doCowatch(ctx context.Context, held clusterLock) (cowatchResult, error) {
	var res cowatchResult
	repo := w.engine.repo
	// The database clock stamps updated_at, so the cutoff comes from it too.
	runStart, err := repo.Now(ctx)
	if err != nil {
		return res, fmt.Errorf("read run start: %w", err)
	}
	watchers, err := repo.GetItemWatchers(ctx, DefaultMinWatchers, DefaultMaxWatchesPerUser)
	if err != nil {
		return res, fmt.Errorf("get item watchers: %w", err)
	}
	res.Items = len(watchers)

	pairs, err := computeCowatchMatrix(ctx, watchers, DefaultMinWatchers, DefaultMinShared, DefaultTopN)
	if err != nil {
		return res, fmt.Errorf("compute co-watch matrix: %w", err)
	}

	// Batch insert in chunks of 1000.
	const batchSize = 1000
	for i := 0; i < len(pairs); i += batchSize {
		end := min(i+batchSize, len(pairs))
		if err := held.Check(ctx); err != nil {
			return res, err
		}
		if err := repo.UpsertCowatchPairs(ctx, pairs[i:end]); err != nil {
			return res, fmt.Errorf("upsert co-watch pairs from %d: %w", i, err)
		}
		res.Pairs = end
	}

	// Another server may hold the lock once this one's session closes, and
	// its run's pairs would be deleted with this run's leftovers.
	if err := held.Check(ctx); err != nil {
		return res, err
	}
	res.Pruned, err = repo.DeleteCowatchPairsBefore(ctx, runStart)
	if err != nil {
		return res, fmt.Errorf("delete stale co-watch pairs: %w", err)
	}
	return res, nil
}

type cacheResult struct {
	// GlobalOnly marks the startup run that builds only the global rows.
	GlobalOnly     bool  `json:"global_only,omitempty"`
	Cleaned        int64 `json:"cleaned"`
	CleanFailed    bool  `json:"clean_failed,omitempty"`
	GlobalRows     int   `json:"global_rows"`
	GlobalFailures int   `json:"global_failures"`
	Profiles       int   `json:"profiles"`
	Processed      int   `json:"processed"`
	Remaining      int   `json:"remaining"`
	CachedRows     int   `json:"cached_rows"`
	FailedProfiles int   `json:"failed_profiles"`
	BuildErrors    int   `json:"build_errors"`
	// Busy counts profiles another server held; they are marked stale for a
	// full refresh.
	Busy int `json:"busy"`
}

func (r cacheResult) failures() int {
	n := r.GlobalFailures + r.BuildErrors
	if r.CleanFailed {
		n++
	}
	return n
}

func (w *Worker) doRecommendations(ctx context.Context, held clusterLock) (cacheResult, error) {
	var res cacheResult
	expires := cacheExpiry(time.Now())
	repo := w.engine.repo

	cleaned, err := repo.CleanExpiredCache(ctx)
	if err != nil {
		res.CleanFailed = true
		slog.WarnContext(ctx, "cleaning expired recommendation cache failed", "component", "recommendations", "error", err)
	}
	res.Cleaned = cleaned

	res.GlobalRows, res.GlobalFailures = w.cacheGlobalRows(ctx, repo, expires)

	// Least recently cached first, so a run that runs out of time leaves the
	// profiles refreshed most recently for last.
	profiles, err := repo.ListCacheRefreshCandidates(ctx)
	if err != nil {
		return res, fmt.Errorf("list profiles to cache: %w", err)
	}
	res.Profiles = len(profiles)

	for i, p := range profiles {
		if err := ctx.Err(); err != nil {
			res.Remaining = len(profiles) - i
			slog.WarnContext(ctx, "recommendation cache job ran out of time", "component", "recommendations", "processed", i, "remaining", res.Remaining)
			return res, fmt.Errorf("cache refresh stopped after %d of %d profiles: %w", i, len(profiles), err)
		}
		_, unlock, acquired, err := w.tryProfileLock(ctx, held, p.UserID, p.ProfileID)
		if errors.Is(err, errJobLockLost) {
			res.Remaining = len(profiles) - i
			return res, err
		}
		if err != nil {
			res.Processed++
			res.FailedProfiles++
			res.BuildErrors++
			slog.WarnContext(ctx, "recommendation cache could not lock a profile", "component", "recommendations", "user_id", p.UserID, "profile_id", p.ProfileID, "error", err)
			continue
		}
		if !acquired {
			res.Busy++
			w.markBusyProfileStale(ctx, p.UserID, p.ProfileID)
			continue
		}
		built := w.cacheProfileRows(ctx, repo, p.UserID, p.ProfileID, expires)
		unlock()
		res.Processed++
		res.CachedRows += built.cached
		res.BuildErrors += built.failed
		if built.failed > 0 {
			res.FailedProfiles++
		}
	}
	return res, nil
}

// globalRowStore is the part of Repo that builds and caches the global rows.
type globalRowStore interface {
	GetPopularItems(ctx context.Context, days, minAccounts, limit int) ([]ScoredItem, error)
	GetRecentlyAddedItems(ctx context.Context, days, limit int) ([]ScoredItem, error)
	GetTopGenres(ctx context.Context, limit int) ([]string, error)
	GetGenreSamplerItems(ctx context.Context, genre string, limit int) ([]ScoredItem, error)
	UpsertRecommendationCache(ctx context.Context, userID int, profileID, recType, sourceItemID string, items []ScoredItem, expiresAt string) error
	ExtendGlobalRecommendationCache(ctx context.Context, recType string, prefix bool, expiresAt string) (int64, error)
	DeleteGlobalRecommendationCache(ctx context.Context, recType string, prefix bool, keep []string) (int64, error)
}

// Global row sizes. Popular keeps a deeper pool than other rows because
// reads filter it for each viewer's access and watch history afterwards.
const (
	popularWindowDays = 90
	popularPoolSize   = 200
	// genreMenuSize is how many genre rows are cached; Discover draws
	// four of them a day for each profile.
	genreMenuSize = 16
)

// cacheGlobalRows generates and caches non-personalized rows. A row whose
// query or write fails keeps its previously cached version until the new
// rows' expiry, so one failed run does not empty it. A row whose query finds
// nothing, and a genre row whose genre left the menu, is deleted. Highly Rated
// in Your Library is not cached: reads query it live for each viewer.
func (w *Worker) cacheGlobalRows(ctx context.Context, store globalRowStore, expires string) (written, failed int) {
	// keep extends the cached rows of recType (every type starting with it
	// when prefix is set) after their rebuild failed with cause.
	keep := func(recType string, prefix bool, cause error) {
		failed++
		slog.WarnContext(ctx, "building global recommendation row failed; keeping the cached row", "component", "recommendations", "rec_type", recType, "prefix", prefix, "error", cause)
		if _, err := store.ExtendGlobalRecommendationCache(ctx, recType, prefix, expires); err != nil {
			slog.WarnContext(ctx, "extending the cached global recommendation row failed", "component", "recommendations", "rec_type", recType, "prefix", prefix, "error", err)
		}
	}
	// drop deletes the cached rows of recType (every type starting with it
	// when prefix is set, except keep) when the rebuild found nothing to
	// show, so an empty row does not keep serving its old items.
	drop := func(recType string, prefix bool, keep []string) {
		if _, err := store.DeleteGlobalRecommendationCache(ctx, recType, prefix, keep); err != nil {
			failed++
			slog.WarnContext(ctx, "deleting an empty global recommendation row failed", "component", "recommendations", "rec_type", recType, "prefix", prefix, "error", err)
		}
	}
	put := func(recType string, items []ScoredItem, buildErr error) {
		switch {
		case buildErr != nil:
			keep(recType, false, buildErr)
		case len(items) == 0:
			drop(recType, false, nil)
		default:
			if err := store.UpsertRecommendationCache(ctx, GlobalCacheUserID, GlobalCacheProfileID, recType, "", items, expires); err != nil {
				keep(recType, false, err)
				return
			}
			written++
		}
	}

	popular, err := store.GetPopularItems(ctx, popularWindowDays, crowdMinAccounts, popularPoolSize)
	put(RecTypePopular, popular, err)
	// No window: a quiet library's newest titles still make a row for a new
	// profile when no Popular row is cached.
	recentlyAdded, err := store.GetRecentlyAddedItems(ctx, 0, CacheCandidateLimit)
	put(RecTypeRecentlyAdded, recentlyAdded, err)

	topGenres, err := store.GetTopGenres(ctx, genreMenuSize)
	if err != nil {
		keep(RecTypeGenreSamplerPrefix, true, err)
		return written, failed
	}
	menu := make([]string, 0, len(topGenres))
	for _, genre := range topGenres {
		items, err := store.GetGenreSamplerItems(ctx, genre, CacheCandidateLimit)
		put(RecTypeGenreSamplerPrefix+genre, items, err)
		menu = append(menu, RecTypeGenreSamplerPrefix+genre)
	}
	// A genre that left the menu would otherwise keep serving its row.
	drop(RecTypeGenreSamplerPrefix, true, menu)
	return written, failed
}

// globalRowCache is a globalRowStore that can tell whether any global row is
// cached.
type globalRowCache interface {
	globalRowStore
	HasGlobalRecommendationCache(ctx context.Context) (bool, error)
}

// ensureGlobalRows builds the global rows when none is cached, so cold-start
// rows exist before the first nightly cache job. It runs under the cache job's
// claim, so it never overlaps that job on any server.
func (w *Worker) ensureGlobalRows(ctx context.Context, store globalRowCache) {
	cached, err := store.HasGlobalRecommendationCache(ctx)
	if err != nil {
		slog.WarnContext(ctx, "checking for global recommendation rows failed", "component", "recommendations", "error", err)
		return
	}
	if cached {
		return
	}
	slog.InfoContext(ctx, "no global recommendation rows cached; building them now", "component", "recommendations")
	err = w.runJob(job{name: JobRecommendations, timeout: globalRowsJobTimeout, partial: true, run: func(ctx context.Context, _ clusterLock) (jobResult, error) {
		res := cacheResult{GlobalOnly: true}
		res.GlobalRows, res.GlobalFailures = w.cacheGlobalRows(ctx, store, cacheExpiry(time.Now()))
		return res, nil
	}}, false)
	switch {
	case err == nil:
	case errors.Is(err, ErrJobRunning), errors.Is(err, ErrJobRunningElsewhere):
		slog.InfoContext(ctx, "global recommendation rows not built at startup", "component", "recommendations", "reason", err)
	default:
		slog.WarnContext(ctx, "global recommendation rows could not be built at startup", "component", "recommendations", "error", err)
	}
}

// cacheProfileRows is cacheUserRows for the cache job. A profile deleted
// after the build checked it exists, and purged before the build wrote, would
// keep the rows written; like a refresh, it checks again after the last write
// and purges them.
func (w *Worker) cacheProfileRows(ctx context.Context, repo *Repo, userID int, profileID, expires string) userRowsResult {
	built := w.cacheUserRows(ctx, repo, userID, profileID, expires)
	if err := w.engine.purgeIfProfileDeleted(ctx, userID, profileID); err != nil {
		built.failed++
		slog.WarnContext(ctx, "checking that a cached profile still exists failed", "component", "recommendations", "user_id", userID, "profile_id", profileID, "error", err)
	}
	return built
}

// userRowsResult counts one profile's cache build.
type userRowsResult struct {
	cached int
	// failed counts the build steps and cache writes that failed.
	failed int
}

// cacheUserRows generates and caches personalized rows for a single user. A
// main, cluster or Because You Watched row whose rebuild finds nothing is
// deleted; a row whose build or write fails keeps its cached version.
func (w *Worker) cacheUserRows(ctx context.Context, repo *Repo, userID int, profileID, expires string) userRowsResult {
	var res userRowsResult
	fail := func(step string, err error, attrs ...any) {
		res.failed++
		slog.WarnContext(ctx, "recommendation cache build step failed", append([]any{
			"component", "recommendations", "step", step, "user_id", userID, "profile_id", profileID, "error", err,
		}, attrs...)...)
	}
	put := func(recType, sourceItemID string, items []ScoredItem) {
		if err := repo.UpsertRecommendationCache(ctx, userID, profileID, recType, sourceItemID, items, expires); err != nil {
			fail("write_cache", err, "rec_type", recType, "source_item_id", sourceItemID)
			return
		}
		res.cached++
	}
	// putOrDrop caches a rebuilt row, or deletes the cached one when the
	// rebuild found nothing, so it does not keep serving its old items until
	// it expires. A row whose build failed never gets here.
	putOrDrop := func(recType, sourceItemID string, items []ScoredItem) {
		if len(items) > 0 {
			put(recType, sourceItemID, items)
			return
		}
		if err := repo.DeleteProfileRecommendationCache(ctx, userID, profileID, recType, sourceItemID); err != nil {
			fail("delete_cache", err, "rec_type", recType, "source_item_id", sourceItemID)
		}
	}

	// Rows are built under the scope the profile's reads are filtered by. A
	// read only removes titles, so rows built under a wider scope would come
	// back thin; a profile whose scope cannot be resolved keeps its cached
	// rows, and one that no longer exists gets none.
	accessFilter, err := w.engine.profileAccessFilter(ctx, userID, profileID)
	if errors.Is(err, access.ErrProfileNotFound) {
		slog.InfoContext(ctx, "profile no longer exists; recommendation rows not built", "component", "recommendations", "user_id", userID, "profile_id", profileID)
		return res
	}
	if err != nil {
		fail("access_scope", err)
		return res
	}

	// Watched and favorited titles (taste-seed picks are favorites) never
	// enter any row's candidates. Rows built without the set would carry
	// them, so a profile whose set cannot be read keeps its cached rows.
	excluded, err := w.engine.recommendationExclusionSet(ctx, userID, profileID)
	if err != nil {
		fail("excluded_items", err)
		return res
	}
	excludeIDs := scoredItemIDsFromSet(excluded)

	// The rows rank against the titles the profile turned away. Rows built
	// without them would bring those titles' neighbors back, so a profile
	// whose turned-away titles cannot be read keeps its cached rows.
	builder := w.engine.rowBuilder()
	av, err := w.engine.loadAversion(ctx, userID, profileID, builder.now)
	if err != nil {
		fail("aversion", err)
		return res
	}
	builder.aversion = av
	if builder.terms, err = repo.getTasteTerms(ctx, userID, profileID); err != nil {
		fail("taste_terms", err)
		return res
	}
	var penalized int
	builder.penalized = &penalized
	if !av.empty() {
		defer func() {
			slog.DebugContext(ctx, "recommendation rows ranked against turned-away titles", "component", "recommendations",
				"user_id", userID, "profile_id", profileID, "turned_away_titles", av.size(), "candidates_pushed_down", penalized)
		}()
	}
	aggregatedRow, err := builder.mainRow(ctx, userID, profileID, CacheCandidateLimit, excludeIDs, accessFilter)
	if err != nil {
		// The cluster rows leave out the main row's titles, so they keep
		// their cached versions too: rebuilt against no main row, they would
		// repeat the cached one's titles.
		fail("main_row", err)
	} else {
		var mainItems []ScoredItem
		if aggregatedRow != nil {
			mainItems = aggregatedRow.Items
		}
		if aggregatedRow != nil && len(mainItems) == 0 {
			// Every interest was turned away: cache the row empty, so
			// reads know it was built rather than ask for it again.
			put(RecTypeForYouMain, "", []ScoredItem{})
		} else {
			putOrDrop(RecTypeForYouMain, "", mainItems)
		}

		// Cache per-cluster ForYou rows. clusterRows logs each cluster whose
		// candidates failed and returns no row for it, so its cached row
		// stays. A row that rebuilds empty, or that the main row's titles
		// empty, is cached empty: it replaces the old row, and reads know it
		// was built.
		clusterRows, failedClusters, err := builder.clusterRows(ctx, userID, profileID, CacheCandidateLimit, excludeIDs, accessFilter)
		res.failed += failedClusters
		if err != nil {
			fail("cluster_rows", err)
		}
		for _, row := range withoutMainRowItems(clusterRows, mainItems) {
			items := row.Items
			if items == nil {
				items = []ScoredItem{}
			}
			put(fmt.Sprintf("%s%d", RecTypeForYouClusterPrefix, row.ClusterIndex), "", items)
		}
	}

	// An empty Similar Users row is cached too: it records that the row was
	// built and came out empty (below the account floors), so reads do not
	// keep asking for a rebuild that cannot fill it.
	items, err := w.engine.similarUsersLiked(ctx, builder, userID, profileID, CacheCandidateLimit, excluded, accessFilter)
	if err != nil {
		fail("similar_users", err)
	} else {
		if items == nil {
			items = []ScoredItem{}
		}
		put(RecTypeSimilarUsersLiked, "", items)
	}

	// Rows are built for the latest anchors overall and for each library's
	// latest, so a library's sections keep a row while the profile watches
	// another library.
	candidates, err := anchorCandidates(ctx, w.engine.signalReader(), ratingReader(w.engine.ratingsRepo), userID, profileID, anchorCandidateLimit)
	if err != nil {
		fail("recent_completed", err)
		return res
	}
	libraries, err := repo.ItemLibraryIDs(ctx, candidates)
	if err != nil {
		fail("anchor_libraries", err)
		return res
	}
	anchors := libraryAnchorItemIDs(candidates, libraries, accessFilter.DisabledLibraryIDs, BecauseYouWatchedAnchors)
	for _, sourceItemID := range anchors {
		items, err := w.engine.becauseYouWatched(ctx, builder, sourceItemID, CacheCandidateLimit, excluded, accessFilter)
		if err != nil {
			fail("because_you_watched", err, "source_item_id", sourceItemID)
			continue
		}
		putOrDrop(RecTypeBecauseWatched, sourceItemID, items)
	}

	return res
}

// stalenessLoop refreshes stale taste profiles every few minutes.
func (w *Worker) stalenessLoop(ctx context.Context) {
	// This server's next attempt is timed from the end of its last one, so a
	// sweep that overran its budget is not followed at once by another here.
	timer := time.NewTimer(staleSweepInterval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			w.refreshStaleProfiles(ctx)
			timer.Reset(staleSweepInterval)
		}
	}
}

// staleSweepResult counts one stale sweep's profiles.
type staleSweepResult struct {
	// Stale counts the marked profiles the sweep took.
	Stale     int `json:"stale"`
	Refreshed int `json:"refreshed"`
	// Failed counts refreshes that failed; their profiles are marked stale
	// again for the next sweep.
	Failed int `json:"failed"`
	// Deferred counts profiles left marked for a later sweep: another
	// server was refreshing them, or this server had not loaded a policy
	// change yet. Queued counts those already queued or refreshing on this
	// server.
	Deferred int `json:"deferred"`
	Queued   int `json:"queued"`
	// OutOfTime marks a sweep that stopped at staleSweepBudget with
	// profiles left for the next one.
	OutOfTime bool `json:"out_of_time,omitempty"`
}

// refreshStaleProfiles refreshes the profiles marked stale. One server sweeps
// at a time: the sweep holds its cluster lock until its refreshes finish, so a
// server whose tick lands meanwhile skips instead of rebuilding the same
// profiles. A sweep that refreshed or failed a profile is recorded in job
// history under staleSweepTaskKey.
func (w *Worker) refreshStaleProfiles(ctx context.Context) {
	lockCtx, cancel := context.WithTimeout(ctx, jobLockTimeout)
	held, acquired, err := w.locker.TryLock(lockCtx, staleSweepLock)
	cancel()
	if err != nil {
		slog.WarnContext(ctx, "stale profile sweep could not take its lock", "component", "recommendations", "error", err)
		return
	}
	if !acquired {
		return
	}
	defer held.Release()

	started := time.Now()
	res, err := w.sweepStaleProfiles(ctx, held, started.Add(staleSweepBudget))
	if err == nil && res.Refreshed == 0 && res.Failed == 0 {
		return
	}
	switch {
	case err != nil:
		slog.ErrorContext(ctx, "stale profile sweep failed", "component", "recommendations", "error", err)
	case res.Failed > 0:
		slog.WarnContext(ctx, "stale profile sweep completed with errors", "component", "recommendations", "stale", res.Stale, "refreshed", res.Refreshed, "failed", res.Failed)
	}
	data, _ := json.Marshal(res) // ints and a bool: it cannot fail
	w.recordRun(staleSweepTaskKey, started, time.Now(), data, err)
}

// sweepStaleProfiles refreshes, one at a time on held's connection, the
// profiles marked stale when it starts, in mark order, until none is left or
// deadline passes. It takes each profile at most once: it pages past the ones
// it took, including those already queued here, which keep their mark until
// the queue clears it, and leaves out marks newer than its start, which a
// deferred or failed refresh, or a change during a refresh, sets. Those wait
// for the next sweep.
func (w *Worker) sweepStaleProfiles(ctx context.Context, held clusterLock, deadline time.Time) (staleSweepResult, error) {
	var res staleSweepResult
	markedBy, err := w.engine.repo.Now(ctx)
	if err != nil {
		return res, fmt.Errorf("read the sweep's start: %w", err)
	}
	page := StaleProfilesPage{MarkedBy: markedBy, Limit: staleSweepBatch}
	// A sweep cut short by shutdown leaves the rest marked for the next one.
	for ctx.Err() == nil {
		stale, err := w.engine.repo.GetStaleProfiles(ctx, page)
		if err != nil {
			return res, fmt.Errorf("list stale profiles: %w", err)
		}
		if len(stale) == 0 {
			return res, nil
		}
		page.After = &stale[len(stale)-1]
		slog.InfoContext(ctx, "refreshing stale taste profiles", "component", "recommendations", "count", len(stale))
		for i := 0; i < len(stale) && ctx.Err() == nil; i++ {
			p := stale[i]
			if !time.Now().Before(deadline) {
				res.OutOfTime = true
				return res, nil
			}
			res.Stale++
			if err := w.sweepStaleProfile(ctx, held, p, deadline, &res); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

// sweepStaleProfile refreshes one stale profile for the sweep and counts the
// outcome in res. It returns an error only when the sweep must stop.
func (w *Worker) sweepStaleProfile(ctx context.Context, held clusterLock, p StaleProfile, deadline time.Time, res *staleSweepResult) error {
	key := profileRefreshKey(p.UserID, p.ProfileID)
	if !w.claimProfileRefresh(key) {
		res.Queued++ // already queued or refreshing on this server
		return nil
	}
	switch err := w.runProfileRefreshUntil(ctx, held, p.UserID, p.ProfileID, w.refreshProfile, deadline); {
	case err == nil:
		res.Refreshed++
	case errors.Is(err, errProfileRefreshElsewhere), errors.Is(err, errPolicyNotLoaded):
		res.Deferred++
	case errors.Is(err, errJobLockLost):
		res.Failed++
		return err
	default:
		res.Failed++
	}
	return nil
}

// StartProfileMaintenance services queued requests, retries stale profiles
// and fills missing global rows without starting cron or embedding backfills.
// Start includes this work. Callers that start it separately cancel ctx to stop it.
func (w *Worker) StartProfileMaintenance(ctx context.Context) {
	go w.profileRefreshLoop(ctx)
	go w.stalenessLoop(ctx)
	go w.ensureGlobalRows(ctx, w.engine.repo)
}

func (w *Worker) profileRefreshLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-w.profileRefreshCh:
			_ = w.runProfileRefresh(ctx, nil, req.userID, req.profileID, w.refreshProfile)
		}
	}
}

// profileRefresh refreshes a profile; refreshProfile is the one the worker
// runs. held is the caller's cluster lock, or nil.
type profileRefresh func(ctx context.Context, held clusterLock, userID int, profileID string) error

// profileRefreshMaxRuns is the most times runProfileRefresh runs a refresh
// back to back for requests made while it ran.
const profileRefreshMaxRuns = 3

// runProfileRefresh runs refresh for a profile whose pending key the caller
// claimed, then releases the key, and returns the last run's error after
// logging it. held is the caller's cluster lock, or nil. A refresh request
// made while it runs makes it run once more as soon as it ends, so a burst of
// changes is fully applied in seconds rather than at the next stale sweep. A
// failed run, one another server is already doing, or one this server cannot
// run under the latest access policy stops: the profile stays marked stale,
// and the sweep retries it. So does a profile still changing after
// profileRefreshMaxRuns runs, so a stream of changes to one profile cannot
// hold the refresh queue, or the sweep's lock, for as long as it lasts: each
// signal change marked the profile stale before asking.
func (w *Worker) runProfileRefresh(ctx context.Context, held clusterLock, userID int, profileID string, refresh profileRefresh) error {
	return w.runProfileRefreshUntil(ctx, held, userID, profileID, refresh, time.Time{})
}

// runProfileRefreshUntil is runProfileRefresh that, once deadline has passed
// (a zero deadline never does), does not run the refresh again for changes
// made during it. Those changes marked the profile stale, so the stale sweep
// takes it later.
func (w *Worker) runProfileRefreshUntil(ctx context.Context, held clusterLock, userID int, profileID string, refresh profileRefresh, deadline time.Time) error {
	key := profileRefreshKey(userID, profileID)
	for run := 1; ; run++ {
		// A request made before this run started is read by it.
		w.dropProfileRefreshAgain(key)
		err := refresh(ctx, held, userID, profileID)
		switch {
		case errors.Is(err, errProfileRefreshElsewhere):
			// The outside job can ask again after releasing the lock while
			// this run is still recording the stale mark.
			if run < profileRefreshMaxRuns && (deadline.IsZero() || time.Now().Before(deadline)) {
				if w.finishProfileRefresh(key) {
					continue
				}
			} else {
				w.clearProfileRefreshPending(key)
			}
			slog.InfoContext(ctx, "profile is refreshing on another server; left for the stale sweep", "component", "recommendations", "user_id", userID, "profile_id", profileID)
			return err
		case errors.Is(err, errPolicyNotLoaded):
			slog.InfoContext(ctx, "this server has not loaded the latest access policy; profile left for the stale sweep", "component", "recommendations", "user_id", userID, "profile_id", profileID)
		case err != nil:
			slog.ErrorContext(ctx, "profile recommendation refresh failed", "component", "recommendations", "user_id", userID, "profile_id", profileID, "error", err)
		}
		if err != nil {
			w.clearProfileRefreshPending(key)
			return err
		}
		if !w.finishProfileRefresh(key) {
			return nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			slog.InfoContext(ctx, "stale sweep out of time; profile changes left for the next sweep", "component", "recommendations", "user_id", userID, "profile_id", profileID)
			w.clearProfileRefreshPending(key)
			return nil
		}
		if run == profileRefreshMaxRuns {
			slog.InfoContext(ctx, "profile still changing after repeated refreshes; left for the stale sweep", "component", "recommendations", "user_id", userID, "profile_id", profileID, "runs", run)
			w.clearProfileRefreshPending(key)
			return nil
		}
	}
}

// tryProfileLock takes the profile's cluster-wide refresh lock without
// waiting. Every write of a profile's taste profile, clusters or cached rows
// holds it: refreshes and the scheduled taste and cache jobs. Work that holds
// a cluster lock (a job, the stale sweep) passes it as held, and the profile
// lock shares its connection; otherwise held is nil and the profile lock
// takes its own.
func (w *Worker) tryProfileLock(ctx context.Context, held clusterLock, userID int, profileID string) (lock clusterLock, unlock func(), acquired bool, err error) {
	lockCtx, cancel := context.WithTimeout(ctx, jobLockTimeout)
	defer cancel()
	key := profileRefreshLock(userID, profileID)
	if held != nil {
		lock = held
		unlock, acquired, err = held.TryAlso(lockCtx, key)
	} else {
		lock, acquired, err = w.locker.TryLock(lockCtx, key)
		if acquired {
			unlock = lock.Release
		}
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("take profile refresh lock: %w", err)
	}
	return lock, unlock, acquired, nil
}

// markBusyProfileStale marks stale a profile a scheduled job skipped because
// another server held its lock. The holder may be the other scheduled job,
// which rebuilds only its own stage, so the stale sweep runs a full refresh
// after it; the mark is newer than the holder's start, so it is not cleared.
func (w *Worker) markBusyProfileStale(ctx context.Context, userID int, profileID string) {
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), staleMarkTimeout)
	defer cancel()
	w.markProfileStale(markCtx, userID, profileID)
}

// errProfileRefreshElsewhere reports a profile refresh skipped because
// another server holds the profile's refresh lock.
var errProfileRefreshElsewhere = errors.New("profile refresh running on another server")

// errPolicyNotLoaded reports a profile refresh skipped because this server
// has not loaded the stored access policy generation yet.
var errPolicyNotLoaded = errors.New("access policy change not loaded on this server yet")

// profileRefreshLock is the cluster-wide advisory lock key for one profile's
// refresh. Keys hash into the same space as the job locks; a collision only
// defers one refresh to the stale sweep.
func profileRefreshLock(userID int, profileID string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("silo-recs-profile-refresh:" + profileRefreshKey(userID, profileID)))
	return int64(h.Sum64()) //nolint:gosec // a lock key; wrapping is fine
}

// refreshProfile rebuilds one profile's taste profile and cached rows. When
// every step succeeds it clears the stale marks set before the refresh
// started; a mark set while it ran stays for the stale sweep. When a step
// fails it marks the profile stale again, so the sweep retries it.
//
// One server at a time refreshes a profile: otherwise a refresh that read
// older signals could finish last and overwrite a newer one's rows after that
// one cleared the stale mark. A refresh that finds the profile's lock held
// returns errProfileRefreshElsewhere and marks the profile stale; the holder
// clears only marks older than its own start, so the sweep runs it again.
func (w *Worker) refreshProfile(ctx context.Context, held clusterLock, userID int, profileID string) (runErr error) {
	ctx, observation := workmetrics.Start(ctx, "recommendations", time.Time{})
	defer workmetrics.Profile(ctx)()
	defer func() { observation.Finish(telemetry.Outcome(runErr)) }()
	defer func() {
		if runErr == nil {
			return
		}
		// The rebuild may have stored the taste profile, consuming the mark
		// that queued this refresh, before a later step failed.
		markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), staleMarkTimeout)
		defer cancel()
		w.markProfileStale(markCtx, userID, profileID)
	}()
	refreshCtx, cancel := context.WithTimeout(ctx, profileRefreshTimeout)
	defer cancel()

	lock, unlock, acquired, err := w.tryProfileLock(refreshCtx, held, userID, profileID)
	if err != nil {
		return err
	}
	if !acquired {
		return errProfileRefreshElsewhere
	}
	defer unlock()

	// started is read under the lock, after any earlier holder finished.
	repo := w.engine.repo
	started, err := repo.Now(refreshCtx)
	if err != nil {
		return err
	}
	// Checked after started: a policy change committed before the check
	// stops this refresh, and one committed after it is marked, on its first
	// load anywhere, after started, so this refresh does not clear the mark.
	if w.policyCurrent != nil {
		current, err := w.policyCurrent(refreshCtx)
		if err != nil {
			return fmt.Errorf("check access policy generation: %w", err)
		}
		if !current {
			return errPolicyNotLoaded
		}
	}
	signals, err := w.engine.rebuildTasteProfile(refreshCtx, userID, profileID, started)
	if err != nil {
		return fmt.Errorf("refresh taste profile: %w", err)
	}
	if built := w.cacheUserRows(refreshCtx, repo, userID, profileID, cacheExpiry(started)); built.failed > 0 {
		return fmt.Errorf("rebuild recommendation cache: %d steps failed", built.failed)
	}
	// Outside rows come from stored titles and vectors; new seeds' lists
	// wait for the next outside-title run.
	if w.ExternalEnabled() {
		if err := w.refreshExternalRows(refreshCtx, lock, userID, profileID, signals); err != nil {
			return err
		}
	} else if err := w.engine.purgeIfProfileDeleted(refreshCtx, userID, profileID); err != nil {
		return fmt.Errorf("check profile still exists: %w", err)
	}
	// Library rows are already stored. Clear their mark even if the optional
	// outside row rebuild used the rest of the refresh deadline.
	clearCtx, cancelClear := context.WithTimeout(context.WithoutCancel(refreshCtx), staleMarkTimeout)
	defer cancelClear()
	if err := repo.ClearStaleAt(clearCtx, userID, profileID, started); err != nil {
		slog.WarnContext(ctx, "failed to clear stale profile marker", "component", "recommendations", "user_id", userID, "profile_id", profileID, "error", err)
	}
	return nil
}

// refreshExternalRows rebuilds a refreshed profile's outside rows. Only a
// failed deleted-profile check fails the refresh. A failed rebuild leaves the
// profile fresh: its library rows are written, and the outside-title job
// rebuilds the rows on its next run, where keeping the profile stale would
// redo its whole refresh on every sweep while the failure lasts.
func (w *Worker) refreshExternalRows(ctx context.Context, lock clusterLock, userID int, profileID string, signals *tasteSignals) error {
	built, err := w.rebuildProfileExternalRows(ctx, lock, userID, profileID, signals)
	if errors.Is(err, errProfilePurgeCheck) || errors.Is(err, errJobLockLost) {
		return fmt.Errorf("rebuild outside rows: %w", err)
	}
	if err != nil {
		slog.WarnContext(ctx, "rebuilding a profile's outside rows failed", "component", "recommendations", "user_id", userID, "profile_id", profileID, "error", err)
		return nil
	}
	if built.Written == 0 && signals != nil {
		w.maybeBootstrapExternal()
	}
	return nil
}

// claimProfileRefresh marks a profile's refresh pending on this server. It
// returns false when one is already queued or running.
func (w *Worker) claimProfileRefresh(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, exists := w.profileRefreshPending[key]; exists {
		return false
	}
	w.profileRefreshPending[key] = struct{}{}
	return true
}

func (w *Worker) clearProfileRefreshPending(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.profileRefreshPending, key)
	delete(w.profileRefreshAgain, key)
}

// claimProfileRefreshOrAskAgain claims a profile's refresh, as
// claimProfileRefresh does, or, when one is already queued or running on this
// server, asks it to run once more and reports false. A refresh queued here
// reads the change when it starts; one already running may have read the
// signals before it. Both happen under one lock, so the request cannot fall
// between a run that is finishing and its release of the key.
func (w *Worker) claimProfileRefreshOrAskAgain(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, exists := w.profileRefreshPending[key]; !exists {
		w.profileRefreshPending[key] = struct{}{}
		return true
	}
	if w.profileRefreshAgain == nil {
		w.profileRefreshAgain = make(map[string]struct{})
	}
	w.profileRefreshAgain[key] = struct{}{}
	return false
}

// dropProfileRefreshAgain forgets a request to run again.
func (w *Worker) dropProfileRefreshAgain(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.profileRefreshAgain, key)
}

// finishProfileRefresh ends a refresh run. It reports true, keeping the
// pending key, when a request to run again arrived; otherwise it releases the
// key. Both happen under one lock, so a request is never caught between them.
func (w *Worker) finishProfileRefresh(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, again := w.profileRefreshAgain[key]; again {
		delete(w.profileRefreshAgain, key)
		return true
	}
	delete(w.profileRefreshPending, key)
	return false
}

func profileRefreshKey(userID int, profileID string) string {
	return fmt.Sprintf("%d:%s", userID, profileID)
}

// refreshThrottle lets each key through at most once per interval. The zero
// value is ready to use.
type refreshThrottle struct {
	mu        sync.Mutex
	now       func() time.Time // nil means time.Now
	last      map[string]time.Time
	lastPrune time.Time
}

// allow reports whether key may go ahead now, and records it when it may.
func (t *refreshThrottle) allow(key string, interval time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.now != nil {
		now = t.now()
	}
	if t.last == nil {
		t.last = make(map[string]time.Time)
	}
	// Forget expired keys once per interval, so the map holds only the
	// profiles let through recently.
	if now.Sub(t.lastPrune) >= interval {
		for k, at := range t.last {
			if now.Sub(at) >= interval {
				delete(t.last, k)
			}
		}
		t.lastPrune = now
	}
	if at, ok := t.last[key]; ok && now.Sub(at) < interval {
		return false
	}
	t.last[key] = now
	return true
}

// forget drops key's record, so allow lets it through again.
func (t *refreshThrottle) forget(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.last, key)
}

// due reports whether allow would let key go ahead now, without recording
// it.
func (t *refreshThrottle) due(key string, interval time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.now != nil {
		now = t.now()
	}
	at, ok := t.last[key]
	return !ok || now.Sub(at) >= interval
}
