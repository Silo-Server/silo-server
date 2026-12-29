package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

type PersonRefresher interface {
	// RefreshPersonUnlessStartedSince refreshes a person unless a lookup for
	// them, on any API node, started after since: the claim, or the page
	// request.
	RefreshPersonUnlessStartedSince(ctx context.Context, id int64, since time.Time) (*models.Person, error)
	// ClaimCandidates claims up to limit people due for a background lookup,
	// so API nodes sweeping at once never get the same person.
	ClaimCandidates(ctx context.Context, limit int) ([]int64, error)
}

// Background lookups pause when a provider rate limits: first for
// personRefreshRateLimitBackoff, doubling on each further limit up to
// personRefreshMaxRateLimitBackoff, or for as long as the provider asked if
// that's longer. A lookup that isn't rate limited resets the backoff.
const (
	personRefreshRateLimitBackoff    = time.Minute
	personRefreshMaxRateLimitBackoff = 15 * time.Minute
)

// rateLimitedLookup is implemented by the refresher's error for a lookup a
// provider rate limited.
type rateLimitedLookup interface {
	RateLimitRetryAfter() time.Duration
}

type PersonRefreshWorkerConfig struct {
	// OnDemandOnly services page requests without claiming background batches.
	OnDemandOnly bool
	// Interval is how often an idle worker looks for due people. While a
	// sweep keeps claiming full batches, the next batch starts right away.
	Interval time.Duration
	// Delay is the pause between background lookups until SetRatePerMinute
	// replaces it.
	Delay          time.Duration
	BatchSize      int
	RefreshTimeout time.Duration
	// ClaimLease is how long a claim holds a person before another node may
	// claim them (catalog.PersonRefreshAttemptLease). A batch stops starting
	// lookups once less than RefreshTimeout is left on it.
	ClaimLease time.Duration
	// Concurrency is how many background lookups may be in flight at once.
	// Starts stay paced by Delay (the configured rate); this only lets a slow
	// provider answer overlap with the next start. Below 2 runs them one at a
	// time.
	Concurrency int
	// Matching reports whether this server is matching a title. While it is,
	// each Interval runs one background batch. Nil never holds lookups back.
	Matching func() bool
}

func DefaultPersonRefreshWorkerConfig() PersonRefreshWorkerConfig {
	return PersonRefreshWorkerConfig{
		Interval:       10 * time.Minute,
		Delay:          200 * time.Millisecond,
		BatchSize:      100,
		RefreshTimeout: 2 * time.Minute,
		ClaimLease:     time.Hour,
		Concurrency:    4,
	}
}

type PersonRefreshWorker struct {
	service PersonRefresher
	config  PersonRefreshWorkerConfig

	mu          sync.Mutex
	manualQueue []int64
	// queued holds each pending on-demand request's cutoff: the attempt the
	// page saw (see Enqueue).
	queued map[int64]time.Time
	stop   chan struct{}
	wake   chan struct{}

	// delay is the pause between background lookups, in nanoseconds.
	delay atomic.Int64
	// backoff and pausedUntil hold the rate-limit pause, under mu.
	backoff     time.Duration
	pausedUntil time.Time
	// nextLookup is the earliest a background lookup may start, so the rate
	// holds across batches. Only the worker goroutine uses it.
	nextLookup time.Time
	now        func() time.Time
}

func NewPersonRefreshWorker(service PersonRefresher, config PersonRefreshWorkerConfig) *PersonRefreshWorker {
	if config.Interval <= 0 {
		config.Interval = 10 * time.Minute
	}
	if config.Delay < 0 {
		config.Delay = 0
	}
	if config.BatchSize <= 0 {
		config.BatchSize = 100
	}
	if config.RefreshTimeout <= 0 {
		config.RefreshTimeout = 2 * time.Minute
	}
	if config.ClaimLease <= 0 {
		config.ClaimLease = time.Hour
	}
	if config.Concurrency < 1 {
		config.Concurrency = 1
	}
	if config.Matching == nil {
		config.Matching = func() bool { return false }
	}

	w := &PersonRefreshWorker{
		service: service,
		config:  config,
		queued:  make(map[int64]time.Time),
		stop:    make(chan struct{}),
		wake:    make(chan struct{}, 1),
		now:     time.Now,
	}
	w.delay.Store(int64(config.Delay))
	return w
}

// SetRatePerMinute caps background lookups at perMinute, the
// metadata.person_refresh_per_minute setting. It applies from the next lookup
// and ignores values below 1.
func (w *PersonRefreshWorker) SetRatePerMinute(perMinute int) {
	if perMinute < 1 {
		return
	}
	w.delay.Store(int64(time.Minute / time.Duration(perMinute)))
}

// Enqueue asks for an on-demand lookup, such as for a person whose page was
// just opened. It runs before the rest of any background batch in progress.
// lastAttempt is the person's metadata_refresh_attempted_at as the page read
// it; the request is dropped if a lookup started after that.
func (w *PersonRefreshWorker) Enqueue(id int64, lastAttempt *time.Time) {
	if id <= 0 {
		return
	}

	w.mu.Lock()
	if _, exists := w.queued[id]; exists {
		w.mu.Unlock()
		return
	}
	w.queued[id] = requestCutoff(lastAttempt)
	w.manualQueue = append(w.manualQueue, id)
	w.mu.Unlock()

	w.signalWake()
}

func (w *PersonRefreshWorker) signalWake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *PersonRefreshWorker) Start() {
	go func() {
		var tick <-chan time.Time
		if !w.config.OnDemandOnly {
			ticker := time.NewTicker(w.config.Interval)
			defer ticker.Stop()
			tick = ticker.C
		}

		for {
			select {
			case <-w.stop:
				return
			case <-w.wake:
				w.drain(false)
			case <-tick:
				w.drain(true)
			}
		}
	}()
}

func (w *PersonRefreshWorker) Stop() {
	close(w.stop)
}

// drain runs background batches back to back while each claims a full batch,
// so a backlog is worked through continuously instead of one batch per
// Interval. It returns once a batch comes up short or the worker stops. While
// this server matches titles, only the first batch of a tick runs: matching
// shares the providers' request limits, and a long scan still doesn't stop
// background lookups.
func (w *PersonRefreshWorker) drain(tick bool) {
	for w.processBatch(tick) {
		if w.stopped() {
			return
		}
		tick = false
	}
}

// processBatch runs the on-demand queue, then claims and refreshes one
// background batch. On-demand requests that arrive meanwhile run between its
// lookups. It reports whether the batch was full, meaning more may be due.
// It claims nothing while a provider's rate limit pauses background lookups,
// or, unless evenIfMatching is set, while this server matches titles.
//
// A lookup renews its person's lease when it starts, but claimed people it
// hasn't reached yet are only held by the claim. When slow lookups use up the
// claim's lease, the batch stops before another node could claim the rest;
// they come back once their lease runs out.
func (w *PersonRefreshWorker) processBatch(evenIfMatching bool) bool {
	if w.service == nil {
		return false
	}

	done := map[int64]struct{}{}
	w.runManual(done)
	if w.config.OnDemandOnly || w.stopped() {
		// Claiming now would lease a batch no one looks up until the lease
		// runs out.
		return false
	}
	if w.paused() || (!evenIfMatching && w.config.Matching()) {
		return false
	}
	claimedAt := w.now()
	lastStart := claimedAt.Add(w.config.ClaimLease - w.config.RefreshTimeout)
	limit := w.claimLimit()
	batch, err := w.service.ClaimCandidates(context.Background(), limit)
	if err != nil {
		slog.Warn("person refresh worker: failed to claim candidates", "error", err)
		return false
	}

	// Lookups start at the configured rate but may overlap, so a provider's
	// network latency does not cap throughput below that rate. Only this
	// goroutine starts them; at most config.Concurrency run at once.
	slots := make(chan struct{}, w.config.Concurrency)
	var inFlight sync.WaitGroup
	var limited atomic.Bool
	attempted := false
	leaseExhausted := false
	stopped := false

batchLoop:
	for index, id := range batch {
		if !w.waitForNextLookup(id, done) {
			stopped = true
			break
		}
		w.runManual(done)
		if w.stopped() {
			stopped = true
			break
		}
		if w.paused() {
			// The rest of the batch comes back when its claims' lease runs
			// out.
			break
		}
		if _, ran := done[id]; ran || w.isQueued(id) {
			// Its on-demand lookup already ran, or is pending and will cover it.
			continue
		}
		if w.now().After(lastStart) {
			slog.Warn("person refresh worker: batch outlasted its claim; leaving the rest for later",
				"remaining", len(batch)-index)
			leaseExhausted = true
			break
		}
		if w.config.Concurrency <= 1 {
			attempted = true
			w.nextLookup = w.now().Add(time.Duration(w.delay.Load()))
			if err := w.refresh(id, claimedAt); w.recordRateLimit(err) {
				// The rest of the batch comes back when its claims' lease runs out.
				limited.Store(true)
				break
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-w.stop:
			stopped = true
			break batchLoop
		}
		// Waiting for a slot can outlast a lookup's rate limit or the claim's
		// lease, so check both again before starting this lookup.
		if limited.Load() || w.paused() {
			<-slots
			break
		}
		if w.now().After(lastStart) {
			<-slots
			slog.Warn("person refresh worker: batch outlasted its claim; leaving the rest for later",
				"remaining", len(batch)-index)
			leaseExhausted = true
			break
		}
		// Pace from when the lookup starts, not from before the slot wait,
		// so a long wait doesn't let the next lookup start right after it.
		attempted = true
		w.nextLookup = w.now().Add(time.Duration(w.delay.Load()))
		inFlight.Add(1)
		go func() {
			defer inFlight.Done()
			defer func() { <-slots }()
			if err := w.refresh(id, claimedAt); w.recordRateLimit(err) {
				limited.Store(true)
			}
		}()
	}
	inFlight.Wait()
	if stopped || limited.Load() || w.paused() {
		// The rest of the batch comes back when its claims' lease runs out.
		return false
	}
	if attempted {
		w.resetBackoff()
	}
	if leaseExhausted {
		return true
	}
	return len(batch) >= limit
}

// claimLimit is how many people to claim: the batch size, or fewer when the
// lookup rate is too slow to start them all before the claim's lease runs
// out, so a slow rate doesn't claim people only to release them.
func (w *PersonRefreshWorker) claimLimit() int {
	delay := time.Duration(w.delay.Load())
	if delay <= 0 {
		return w.config.BatchSize
	}
	fits := int((w.config.ClaimLease-w.config.RefreshTimeout)/delay) + 1
	return max(1, min(w.config.BatchSize, fits))
}

// waitForNextLookup waits until the rate allows the next background lookup,
// running on-demand requests that arrive meanwhile (recorded in done) so a
// person page doesn't wait out a slow rate. It returns early once such a
// request covers id, the next background lookup, and reports false if the
// worker stopped.
func (w *PersonRefreshWorker) waitForNextLookup(id int64, done map[int64]struct{}) bool {
	for {
		wait := w.nextLookup.Sub(w.now())
		if wait <= 0 {
			return true
		}
		select {
		case <-time.After(wait):
			return true
		case <-w.wake:
			w.runManual(done)
			if _, ran := done[id]; ran {
				return true
			}
		case <-w.stop:
			return false
		}
	}
}

// recordRateLimit pauses background lookups when err reports a provider rate
// limit and reports whether it paused. Backoff is reset only after an entire
// background batch completes without hitting a rate limit (resetBackoff), so a
// concurrent lookup that finishes with success cannot clear a rate limit seen
// in the same batch.
func (w *PersonRefreshWorker) recordRateLimit(err error) bool {
	var limited rateLimitedLookup
	if !errors.As(err, &limited) {
		return false
	}

	w.mu.Lock()
	if w.backoff == 0 {
		w.backoff = personRefreshRateLimitBackoff
	} else {
		w.backoff = min(w.backoff*2, personRefreshMaxRateLimitBackoff)
	}
	// A pause already longer, such as a provider's Retry-After from an
	// earlier lookup, stands: a later rate limit never shortens it.
	now := w.now()
	if until := now.Add(max(w.backoff, limited.RateLimitRetryAfter())); until.After(w.pausedUntil) {
		w.pausedUntil = until
	}
	wait := w.pausedUntil.Sub(now)
	w.mu.Unlock()

	slog.Warn("person refresh worker: provider rate limited; pausing background lookups", "pause", wait)
	time.AfterFunc(wait, w.signalWake)
	return true
}

func (w *PersonRefreshWorker) resetBackoff() {
	w.mu.Lock()
	w.backoff = 0
	w.mu.Unlock()
}

func (w *PersonRefreshWorker) paused() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now().Before(w.pausedUntil)
}

// runManual refreshes every on-demand request queued so far, recording each
// in done.
func (w *PersonRefreshWorker) runManual(done map[int64]struct{}) {
	for {
		// A stopping worker finishes the lookup in progress and starts no
		// more, as each can take up to RefreshTimeout.
		if w.stopped() {
			return
		}
		w.mu.Lock()
		if len(w.manualQueue) == 0 {
			w.mu.Unlock()
			return
		}
		id := w.manualQueue[0]
		w.manualQueue = w.manualQueue[1:]
		requestedAt := w.queued[id]
		w.mu.Unlock()

		// A page's lookup that a provider rate limited pauses the
		// background lookups too; a success doesn't reset their backoff.
		if err := w.refresh(id, requestedAt); err != nil {
			w.recordRateLimit(err)
		}
		done[id] = struct{}{}

		w.mu.Lock()
		delete(w.queued, id)
		w.mu.Unlock()
	}
}

// neverAttempted is the cutoff for a page that saw no attempt: any lookup
// started since then makes the request redundant.
var neverAttempted = time.Unix(0, 0).UTC()

// requestCutoff is the since for an on-demand request whose page saw
// lastAttempt as the person's latest lookup, so any lookup that started after
// the page read the person, on any node, covers it.
func requestCutoff(lastAttempt *time.Time) time.Time {
	if lastAttempt == nil {
		return neverAttempted
	}
	return *lastAttempt
}

// refresh looks id up unless a lookup started after since: the claim, or the
// attempt the requesting page saw.
func (w *PersonRefreshWorker) refresh(id int64, since time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), w.config.RefreshTimeout)
	defer cancel()
	_, err := w.service.RefreshPersonUnlessStartedSince(ctx, id, since)
	// A rate-limited lookup, answered or not, is logged when the worker
	// pauses for it.
	var limited rateLimitedLookup
	if err != nil && !errors.As(err, &limited) {
		slog.Warn("person refresh worker: refresh failed", "person_id", id, "error", err)
	}
	return err
}

func (w *PersonRefreshWorker) isQueued(id int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.queued[id]
	return ok
}

func (w *PersonRefreshWorker) stopped() bool {
	select {
	case <-w.stop:
		return true
	default:
		return false
	}
}
