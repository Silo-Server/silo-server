package downloads

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/time/rate"
)

// Download budget leases. A proxy that holds no Redis credentials paces its
// download relays with bytes it leases from the core (POST
// self/proxy/download-budget). The core reserves them from the same shared
// buckets its own transfers charge (Reserve), so every API server and every
// proxy share one server-wide and one per-account budget.
const (
	// BudgetLeaseValidity is how long leased bytes stay spendable after the
	// core answers: a lease is about 250 ms of capacity, so the bound is a
	// few leases long and covers the wait a grant names.
	BudgetLeaseValidity = 2 * time.Second
	// BudgetLeaseMaxWait is the longest wait a lease may carry. A reservation
	// that would have to wait longer is refused, not taken: the core keeps no
	// bytes for it, and the answer names the wait after which asking again
	// has a chance.
	BudgetLeaseMaxWait = time.Second

	minLeaseBytes = minBandwidthChunk
	maxLeaseBytes = 16 * 1024 * 1024
)

// BudgetSource pays for download bytes from a budget outside this process.
// Wait returns once bytes may be sent for userID. A *BudgetUnavailableError
// says the source could not pay Remaining of them and the manager paces those
// with its own limiters; any other error ends the transfer.
type BudgetSource interface {
	Wait(ctx context.Context, userID, bytes int) error
}

// BudgetUnavailableError reports that a budget source cannot reach its budget
// and holds no valid credit for Remaining bytes.
type BudgetUnavailableError struct {
	Remaining int
	Err       error
}

func (e *BudgetUnavailableError) Error() string {
	return fmt.Sprintf("download budget unavailable for %d bytes: %v", e.Remaining, e.Err)
}

func (e *BudgetUnavailableError) Unwrap() error { return e.Err }

// SetBudgetSource makes every throttled transfer of the manager pay through
// source before its own limiters, which then pace only what the source
// reports it cannot pay. The manager's limits (Reload) still decide whether a
// transfer is throttled at all, and size the chunks and leases. A source takes
// precedence over SetSharedBudget. Nil removes it.
func (bm *BandwidthManager) SetBudgetSource(source BudgetSource) {
	if bm == nil {
		return
	}
	bm.mu.Lock()
	defer bm.mu.Unlock()
	bm.source = source
}

func (bm *BandwidthManager) budgetSource() BudgetSource {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	return bm.source
}

// LeaseBytes is the size of one budget lease at the given rates: 250 ms of
// the strictest active rate, which is the burst of that bucket, kept between
// 32 KiB and 16 MiB. With both rates unlimited it is the upper bound.
func LeaseBytes(serverBPS, userBPS int64) int {
	strictest := int64(0)
	for _, bps := range []int64{serverBPS, userBPS} {
		if bps > 0 && (strictest == 0 || bps < strictest) {
			strictest = bps
		}
	}
	if strictest == 0 {
		return maxLeaseBytes
	}
	return int(min(max(strictest/4, minLeaseBytes), maxLeaseBytes))
}

// LeaseBytes is LeaseBytes at the manager's current limits: what a proxy asks
// the core for at a time.
func (bm *BandwidthManager) LeaseBytes() int {
	bm.mu.RLock()
	defer bm.mu.RUnlock()
	return LeaseBytes(bm.serverBPS, bm.userBPS)
}

// Reserve takes up to one lease of bytes for userID, for proxy proxyID, from
// the manager's budgets, shared through Redis when SetSharedBudget gave it a
// client and in-process otherwise. It returns the bytes reserved and the wait
// before they may be sent. A reservation is refused (0 bytes, nothing
// reserved, and the wait after which asking again can succeed) when it would
// wait longer than BudgetLeaseMaxWait, or when it would have to wait on the
// server-wide bucket while an earlier lease of the same proxy still does: a
// proxy holds at most one lease the server-wide bucket owes, so however fast
// it asks, its leases put that bucket at most one lease further into debt
// than the bytes it actually has. A proxyID of 0 has no such bound. A failed
// budget read is an error and reserves nothing it reports; it is never
// retried here, so a lease is charged at most once.
func (bm *BandwidthManager) Reserve(ctx context.Context, proxyID, userID, bytes int) (int, time.Duration, error) {
	if bm == nil || bytes <= 0 {
		return 0, 0, errors.New("download budget: nothing to reserve")
	}
	bm.mu.RLock()
	shared := bm.rates != nil && bm.shared != nil
	bm.mu.RUnlock()
	if !shared {
		return bm.reserveLocal(proxyID, userID, bytes)
	}
	server, user, err := bm.currentRates(ctx)
	if err != nil {
		return 0, 0, err
	}
	charge := min(bytes, LeaseBytes(server, user))
	if server <= 0 && user <= 0 {
		return charge, 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	micros, err := leaseBandwidthScript.Run(ctx, bm.shared,
		[]string{"silo:downloads:{bandwidth}:global", fmt.Sprintf("silo:downloads:{bandwidth}:user:%d", userID),
			fmt.Sprintf("silo:downloads:{bandwidth}:proxy:%d", proxyID)},
		server, user, charge, BudgetLeaseMaxWait.Microseconds(), proxyID).Int64()
	if err != nil {
		return 0, 0, err
	}
	if micros < 0 {
		return 0, time.Duration(-micros) * time.Microsecond, nil
	}
	return charge, time.Duration(micros) * time.Microsecond, nil
}

// reserveLocal is Reserve on the in-process limiters.
func (bm *BandwidthManager) reserveLocal(proxyID, userID, bytes int) (int, time.Duration, error) {
	bm.mu.RLock()
	server, user, serverLim := bm.serverBPS, bm.userBPS, bm.serverLimiter
	bm.mu.RUnlock()
	charge := min(bytes, LeaseBytes(server, user))
	limiters := make([]*rate.Limiter, 0, 2)
	for _, limiter := range []*rate.Limiter{serverLim, bm.getUserLimiter(userID)} {
		if limiter != nil {
			// A lease never exceeds a bucket's burst, which ReserveN refuses.
			charge = min(charge, max(limiter.Burst(), 1))
			limiters = append(limiters, limiter)
		}
	}
	// The proxy's owed lease is checked and recorded under one lock, so two
	// of its leases cannot both be the one the server bucket owes.
	bm.leaseMu.Lock()
	defer bm.leaseMu.Unlock()
	now := bm.clock()
	reservations := make([]*rate.Reservation, 0, len(limiters))
	var delay, serverDelay time.Duration
	for _, limiter := range limiters {
		reservation := limiter.ReserveN(now, charge)
		if !reservation.OK() {
			continue
		}
		reservations = append(reservations, reservation)
		delay = max(delay, reservation.DelayFrom(now))
		if limiter == serverLim {
			serverDelay = reservation.DelayFrom(now)
		}
	}
	owedUntil := bm.proxyOwed[proxyID]
	refuse := time.Duration(0)
	if delay > BudgetLeaseMaxWait {
		refuse = delay - BudgetLeaseMaxWait
	}
	if proxyID > 0 && serverDelay > 0 && owedUntil.After(now) {
		refuse = max(refuse, owedUntil.Sub(now))
	}
	if refuse > 0 {
		for _, reservation := range reservations {
			reservation.CancelAt(now)
		}
		return 0, refuse, nil
	}
	if proxyID > 0 && serverDelay > 0 {
		if bm.proxyOwed == nil {
			bm.proxyOwed = map[int]time.Time{}
		}
		for id, until := range bm.proxyOwed {
			if !until.After(now) {
				delete(bm.proxyOwed, id)
			}
		}
		bm.proxyOwed[proxyID] = now.Add(serverDelay)
	}
	return charge, delay, nil
}

// leaseBandwidthScript is sharedBandwidthScript for a lease: it debits both
// buckets atomically and returns the wait in microseconds, unless that wait
// would exceed ARGV[4] microseconds, or the lease would wait on the server
// bucket (KEYS[1]) while the proxy's earlier lease still does (KEYS[3], the
// time until which the bucket owes proxy ARGV[5] a lease; proxy 0 is not
// tracked). Then it debits nothing and returns minus the wait after which the
// same lease could fit.
var leaseBandwidthScript = redis.NewScript(`
local clock = redis.call('TIME')
local now = tonumber(clock[1]) + tonumber(clock[2]) / 1000000
local n = tonumber(ARGV[3])
local limit = tonumber(ARGV[4]) / 1000000
local proxy = tonumber(ARGV[5])
local delay = 0
local serverWait = 0
local next = {}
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
  if i == 1 then serverWait = wait end
  next[i] = tokens
 end
end
local refuse = 0
if delay > limit then
 refuse = delay - limit
end
if proxy > 0 and serverWait > 0 then
 local owed = tonumber(redis.call('GET', KEYS[3]) or '0')
 if owed > now then
  refuse = math.max(refuse, owed - now)
 end
end
if refuse > 0 then
 return -math.max(1, math.ceil(refuse * 1000000))
end
if proxy > 0 and serverWait > 0 then
 redis.call('SET', KEYS[3], tostring(now + serverWait), 'PX', math.ceil(serverWait * 1000) + 1000)
end
for i = 1,2 do
 local rate = tonumber(ARGV[i])
 if rate > 0 then
  redis.call('HSET', KEYS[i], 'tokens', next[i], 'time', now, 'rate', rate)
  redis.call('EXPIRE', KEYS[i], 60 + math.ceil(delay))
 end
end
return math.ceil(delay * 1000000)
`)
