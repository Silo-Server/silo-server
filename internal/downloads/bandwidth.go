package downloads

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"golang.org/x/time/rate"
)

// BandwidthManager enforces server-wide and per-user bandwidth limits
// using token bucket rate limiters.
type BandwidthManager struct {
	mu            sync.RWMutex
	serverLimiter *rate.Limiter // nil when no server cap
	userLimiters  sync.Map      // map[int]*rate.Limiter
	shared        *redis.Client
	rates         func(context.Context) (int64, int64, error)
	serverBPS     int64
	userBPS       int64
	// ratesKnown and ratesAt track the shared-mode copy of the two settings.
	// ratesMu lets one transfer refresh them while the others keep sending.
	ratesMu    sync.Mutex
	ratesKnown bool
	ratesAt    time.Time
	// source, when set, pays for bytes before the limiters (budget_lease.go).
	source BudgetSource
	// leaseMu guards proxyOwed: per proxy, until when the in-process server
	// bucket owes its last lease (reserveLocal).
	leaseMu   sync.Mutex
	proxyOwed map[int]time.Time
	// limitersPruned is when getUserLimiter last dropped idle per-user
	// limiters (unix nanoseconds).
	limitersPruned atomic.Int64
	// now is the clock a transfer's paid-ahead credit expires by; tests
	// replace it.
	now func() time.Time
}

// bandwidthRatesTTL bounds how long an edit takes to reach transfers that are
// already running, without a settings query per chunk.
const bandwidthRatesTTL = 5 * time.Second

// sharedBudgetGrace is how long a transfer retries an unavailable budget before
// it fails closed. It rides out a brief Redis or database hiccup. Tests shorten it.
var (
	sharedBudgetGrace = 10 * time.Second
	sharedBudgetRetry = 250 * time.Millisecond
)

// NewBandwidthManager creates a bandwidth manager with the given limits.
// A value of 0 for either limit means unlimited.
func NewBandwidthManager(serverBPS, userBPS int64) *BandwidthManager {
	bm := &BandwidthManager{
		serverBPS: serverBPS,
		userBPS:   userBPS,
	}
	if serverBPS > 0 {
		burst := max(int(serverBPS/4), 32*1024) // 250ms burst window, min 32KB
		bm.serverLimiter = rate.NewLimiter(rate.Limit(serverBPS), burst)
	}
	return bm
}

// SetSharedBudget uses cluster-wide byte buckets in Redis. Rates come from the
// authoritative settings, refreshed at most every bandwidthRatesTTL and seeded
// from the manager's current limits. The client must honor context deadlines
// (cache.NewDeadlineRedisClientForRole) so a stalled Sentinel cannot outlast
// a budget call's timeout. Without Redis the manager keeps its
// in-process limiters, which is exact for a single API process.
func (bm *BandwidthManager) SetSharedBudget(client *redis.Client, rates func(context.Context) (int64, int64, error)) {
	if client == nil {
		return
	}
	bm.mu.Lock()
	defer bm.mu.Unlock()
	bm.rates = rates
	bm.shared = client.WithTimeout(time.Second)
	bm.ratesKnown, bm.ratesAt = true, time.Now()
}

// Reload updates the standalone manager without replacing its buckets. Active
// readers acquire the current limits on every read, even when initially unlimited.
func (bm *BandwidthManager) Reload(serverBPS, userBPS int64) {
	if bm == nil {
		return
	}
	bm.mu.Lock()
	defer bm.mu.Unlock()
	bm.serverBPS, bm.userBPS = serverBPS, userBPS
	bm.ratesKnown, bm.ratesAt = true, time.Now()
	if serverBPS > 0 {
		if bm.serverLimiter == nil {
			bm.serverLimiter = rate.NewLimiter(rate.Limit(serverBPS), bandwidthBurst(serverBPS))
		} else {
			bm.serverLimiter.SetLimit(rate.Limit(serverBPS))
			bm.serverLimiter.SetBurst(bandwidthBurst(serverBPS))
		}
	} else {
		bm.serverLimiter = nil
	}
	bm.userLimiters.Range(func(_, value any) bool {
		limiter, _ := value.(*rate.Limiter)
		if userBPS > 0 {
			limiter.SetLimit(rate.Limit(userBPS))
			limiter.SetBurst(bandwidthBurst(userBPS))
		}
		return true
	})
}

func bandwidthBurst(bps int64) int { return int(max(bps/4, 32*1024)) }

const minBandwidthChunk, maxBandwidthChunk = 32 * 1024, 1024 * 1024

// bandwidthChunk sizes one charged read: about 25 ms of the strictest active
// rate, so a fast capped transfer is not bounded by one budget round trip per
// 32 KiB. It never exceeds the strictest bucket's burst.
func bandwidthChunk(serverBPS, userBPS int64) int {
	strictest := int64(0)
	for _, bps := range []int64{serverBPS, userBPS} {
		if bps > 0 && (strictest == 0 || bps < strictest) {
			strictest = bps
		}
	}
	if strictest == 0 {
		return minBandwidthChunk
	}
	return int(min(max(strictest/40, minBandwidthChunk), maxBandwidthChunk))
}

func (bm *BandwidthManager) getUserLimiter(userID int) *rate.Limiter {
	bm.mu.RLock()
	ubps := bm.userBPS
	bm.mu.RUnlock()
	if ubps <= 0 {
		return nil
	}
	if v, ok := bm.userLimiters.Load(userID); ok {
		lim, _ := v.(*rate.Limiter)
		return lim
	}
	bm.pruneUserLimiters()
	burst := max(int(ubps/4), 32*1024)
	limiter := rate.NewLimiter(rate.Limit(ubps), burst)
	actual, _ := bm.userLimiters.LoadOrStore(userID, limiter)
	lim, _ := actual.(*rate.Limiter)
	return lim
}

// userLimiterPruneInterval spaces the sweeps of idle per-user limiters.
const userLimiterPruneInterval = time.Minute

// pruneUserLimiters drops, at most once per userLimiterPruneInterval and only
// when a new account's limiter is about to be added, every per-user limiter
// whose bucket is full. A full bucket admits exactly what a new one would, so
// no account's pace changes; the map keeps only the accounts that sent within
// about one burst window, however many account ids leases or transfers have
// named (a proxy's lease names any id it likes).
func (bm *BandwidthManager) pruneUserLimiters() {
	now := bm.clock()
	last := bm.limitersPruned.Load()
	if now.UnixNano()-last < int64(userLimiterPruneInterval) || !bm.limitersPruned.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	bm.userLimiters.Range(func(key, value any) bool {
		if limiter, _ := value.(*rate.Limiter); limiter != nil && limiter.TokensAt(now) >= float64(limiter.Burst()) {
			bm.userLimiters.CompareAndDelete(key, value)
		}
		return true
	})
}

// ThrottledReader wraps an io.ReadSeeker with bandwidth limiting for the given user.
// If no limits are configured, the original reader is returned as-is.
func (bm *BandwidthManager) ThrottledReader(ctx context.Context, r io.ReadSeeker, userID int) io.ReadSeeker {
	limited := bm.ThrottledStreamReader(ctx, r, userID)
	if limited == r {
		return r
	}
	return &throttledReadSeeker{Reader: limited, seeker: r}
}

// ThrottledStreamReader applies the same aggregate limits to a non-seekable
// stream, such as an authenticated response relayed from a transcode node. A
// transfer that starts with both limits off gets the raw reader, keeping
// sendfile and avoiding per-chunk work; a later edit applies to new transfers.
func (bm *BandwidthManager) ThrottledStreamReader(ctx context.Context, r io.Reader, userID int) io.Reader {
	if bm == nil {
		return r
	}
	if server, user := bm.limits(ctx); server <= 0 && user <= 0 {
		return r
	}
	return &throttledReader{r: r, ctx: ctx, manager: bm, userID: userID}
}

// limits returns the limits a new transfer starts with. A failed shared-mode
// read reports a limit so the transfer is throttled and fails closed.
func (bm *BandwidthManager) limits(ctx context.Context) (int64, int64) {
	if bm.rates == nil {
		bm.mu.RLock()
		defer bm.mu.RUnlock()
		return bm.serverBPS, bm.userBPS
	}
	server, user, err := bm.currentRates(ctx)
	if err != nil {
		return 1, 1
	}
	return server, user
}

type throttledReadSeeker struct {
	io.Reader
	seeker io.Seeker
}

func (r *throttledReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return r.seeker.Seek(offset, whence)
}

// throttledReader applies bandwidth limiting to forward reads.
type throttledReader struct {
	r         io.Reader
	ctx       context.Context
	manager   *BandwidthManager
	userID    int
	bytesRead int64
	// credit is budget already paid for but not yet read. Callers such as
	// io.Copy read at most 32 KiB at a time; paying a whole chunk ahead keeps a
	// fast cap from being bounded by one budget round trip per read.
	credit int
	// creditAt is when credit was paid. Under a budget source, credit older
	// than BudgetLeaseValidity is dropped: it came from a lease that has
	// ended, so a transfer resumed after a pause or a seek pays again.
	creditAt time.Time
}

func (t *throttledReader) Read(p []byte) (int, error) {
	// Bound exposure to one charged chunk, regardless of io.Copy's buffer size.
	t.manager.mu.RLock()
	chunk := bandwidthChunk(t.manager.serverBPS, t.manager.userBPS)
	t.manager.mu.RUnlock()
	if len(p) > chunk {
		p = p[:chunk]
	}
	if err := t.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := t.r.Read(p)
	if t.credit > 0 && t.manager.budgetSource() != nil && t.manager.clock().Sub(t.creditAt) > BudgetLeaseValidity {
		t.credit = 0
	}
	if n > t.credit {
		charge := max(chunk, n)
		if chargeErr := t.manager.wait(t.ctx, t.userID, charge); chargeErr != nil {
			// io.Copy writes n even with an error: never expose uncharged bytes.
			return 0, chargeErr
		}
		t.credit += charge
		t.creditAt = t.manager.clock()
	}
	if n > 0 {
		t.credit -= n
		t.bytesRead += int64(n)
	}
	return n, err
}

// clock is the manager's time, time.Now unless a test set one.
func (bm *BandwidthManager) clock() time.Time {
	if bm.now != nil {
		return bm.now()
	}
	return time.Now()
}

// wait pays for bytes of userID's transfer. A budget source pays first; what
// it reports it cannot pay is paced by the in-process limiters at the
// manager's own limits.
func (bm *BandwidthManager) wait(ctx context.Context, userID, bytes int) error {
	if source := bm.budgetSource(); source != nil {
		err := source.Wait(ctx, userID, bytes)
		unavailable, ok := errors.AsType[*BudgetUnavailableError](err)
		if !ok {
			return err
		}
		return bm.waitLocal(ctx, userID, min(max(unavailable.Remaining, 0), bytes))
	}
	if bm.rates == nil {
		return bm.waitLocal(ctx, userID, bytes)
	}
	return bm.waitShared(ctx, userID, bytes)
}

// waitLocal pays for bytes with the in-process limiters.
func (bm *BandwidthManager) waitLocal(ctx context.Context, userID, bytes int) error {
	bm.mu.RLock()
	serverLim := bm.serverLimiter
	bm.mu.RUnlock()
	userLim := bm.getUserLimiter(userID)
	for _, limiter := range []*rate.Limiter{serverLim, userLim} {
		if limiter == nil {
			continue
		}
		// Reload can shrink the burst after this chunk was sized, and
		// WaitN refuses a request above the burst; pay it in pieces.
		for remaining := bytes; remaining > 0; {
			piece := min(remaining, max(limiter.Burst(), 1))
			if err := limiter.WaitN(ctx, piece); err != nil {
				return err
			}
			remaining -= piece
		}
	}
	return nil
}

// waitShared pays for bytes from the shared Redis buckets.
func (bm *BandwidthManager) waitShared(ctx context.Context, userID, bytes int) error {
	var failingSince time.Time
	for bytes > 0 {
		charge, delay, err := bm.chargeShared(ctx, userID, bytes)
		if err != nil {
			if delay, err = budgetRetry(ctx, &failingSince, err); err != nil {
				return err
			}
		} else {
			failingSince = time.Time{}
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		bytes -= charge
	}
	return nil
}

// chargeShared reserves up to one chunk of bytes in the shared buckets and
// returns how many it reserved and how long to wait before sending them.
func (bm *BandwidthManager) chargeShared(ctx context.Context, userID, bytes int) (int, time.Duration, error) {
	// currentRates bounds its own settings read and needs the transfer's
	// context to tell a canceled transfer from a slow read.
	server, user, err := bm.currentRates(ctx)
	if err != nil {
		return 0, 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// A rate lowered mid-read can leave the bytes above the new burst; charge
	// them in pieces so one reservation stays about a chunk long.
	charge := min(bytes, bandwidthChunk(server, user))
	if server <= 0 && user <= 0 {
		return charge, 0, nil
	}
	micros, err := sharedBandwidthScript.Run(ctx, bm.shared,
		[]string{"silo:downloads:{bandwidth}:global", fmt.Sprintf("silo:downloads:{bandwidth}:user:%d", userID)},
		server, user, charge).Int64()
	if err != nil {
		return 0, 0, err
	}
	return charge, time.Duration(micros) * time.Microsecond, nil
}

// budgetRetry returns how long to wait before retrying a failed budget call,
// or the error that ends the transfer once failures outlast sharedBudgetGrace.
func budgetRetry(ctx context.Context, failingSince *time.Time, err error) (time.Duration, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if failingSince.IsZero() {
		*failingSince = time.Now()
	}
	if time.Since(*failingSince) >= sharedBudgetGrace {
		return 0, fmt.Errorf("download bandwidth budget unavailable: %w", err)
	}
	return sharedBudgetRetry, nil
}

// currentRates returns the shared-mode rates, reading the settings at most once
// per bandwidthRatesTTL. A failed read keeps the last known rates, so a database
// hiccup neither stops transfers nor lifts their limits. Without known rates it
// returns the error and the caller fails closed.
func (bm *BandwidthManager) currentRates(ctx context.Context) (int64, int64, error) {
	bm.mu.RLock()
	server, user, known, at := bm.serverBPS, bm.userBPS, bm.ratesKnown, bm.ratesAt
	bm.mu.RUnlock()
	if known && time.Since(at) < bandwidthRatesTTL {
		return server, user, nil
	}
	if known && !bm.ratesMu.TryLock() {
		return server, user, nil
	}
	if !known {
		bm.ratesMu.Lock()
	}
	defer bm.ratesMu.Unlock()
	bm.mu.RLock()
	if bm.ratesKnown && time.Since(bm.ratesAt) < bandwidthRatesTTL {
		server, user = bm.serverBPS, bm.userBPS
		bm.mu.RUnlock()
		return server, user, nil
	}
	bm.mu.RUnlock()

	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	freshServer, freshUser, err := bm.rates(readCtx)
	bm.mu.Lock()
	defer bm.mu.Unlock()
	if err != nil {
		if !bm.ratesKnown {
			return 0, 0, err
		}
		// A transfer that ended mid-read says nothing about the settings.
		if ctx.Err() == nil {
			// Retry the read in about a second rather than on every chunk.
			bm.ratesAt = time.Now().Add(time.Second - bandwidthRatesTTL)
			slog.WarnContext(ctx, "download bandwidth settings unavailable; keeping last known limits",
				"component", "downloads", "error", err)
		}
		return bm.serverBPS, bm.userBPS, nil
	}
	bm.serverBPS, bm.userBPS = freshServer, freshUser
	bm.ratesKnown, bm.ratesAt = true, time.Now()
	return freshServer, freshUser, nil
}

// Both buckets are debited atomically. Redis time prevents node clock skew;
// stored balances/rates survive restarts and rate edits do not refill budgets.
// A charge always reserves its bytes, letting the balance go negative, and
// returns the wait until they are paid for, so waiters are served in order.
// A bucket whose rate is 0 is left alone: a replica with stale settings must
// not reset a balance the others are still charging.
var sharedBandwidthScript = redis.NewScript(`
local clock = redis.call('TIME')
local now = tonumber(clock[1]) + tonumber(clock[2]) / 1000000
local n = tonumber(ARGV[3])
local delay = 0
for i = 1,2 do
 local rate = tonumber(ARGV[i])
 if rate > 0 then
  local burst = math.max(rate / 4, 32768)
  local state = redis.call('HMGET', KEYS[i], 'tokens', 'time', 'rate')
  local tokens = burst
  if state[1] then
   tokens = math.min(burst, tonumber(state[1]) + math.max(0, now - tonumber(state[2])) * tonumber(state[3]))
  end
  tokens = tokens - n
  local wait = math.max(0, -tokens) / rate
  delay = math.max(delay, wait)
  redis.call('HSET', KEYS[i], 'tokens', tokens, 'time', now, 'rate', rate)
  redis.call('EXPIRE', KEYS[i], 60 + math.ceil(wait))
 end
end
return math.ceil(delay * 1000000)
`)

func (t *throttledReader) BytesRead() int64 { return t.bytesRead }
