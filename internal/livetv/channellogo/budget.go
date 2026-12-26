package channellogo

import (
	"strconv"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

// Budget bounds the costly logo requests one client address may make: a
// request that may read the database or fetch from a provider (a logo not
// stored yet), and a URL this server did not sign. Serving a stored logo,
// or answering 304, costs nothing upstream and is never counted, so a page
// that has its logos already shows them however fast it is scrolled.
type Budget struct {
	// PerSecond is the sustained rate, Burst how many at once.
	PerSecond float64
	Burst     int
}

// DefaultBudget is sized from what a page asks for when nothing is stored:
// On Now with 250 cards asks for 250 logos at once (one size per tile), and
// a fast scroll of a large Full Guide asks for 20 to 30 rows a second. The
// burst covers a cold page and a long scroll several times over, for a
// household of viewers behind one address; the rate covers scrolling
// without end. What a client is refused it asks for again later; nothing
// it is refused is remembered as broken.
var DefaultBudget = Budget{PerSecond: 40, Burst: 1200}

// There is no total over all addresses: one would let a few addresses lock
// every other out. What costly requests can make the server do is bounded
// where it is done: at most one database read per channel every viewTTL,
// one fetch per logo address however many ask, a bounded fetch queue with
// limits per host, per source and in all, and failures remembered.

// maxAddresses bounds the addresses whose budget is kept. An address whose
// budget is full again is forgotten; one that has spent any never is, so
// making room cannot give it its burst back. Past the bound, new addresses
// share one budget (overflowAddress) until room is made.
const maxAddresses = 20_000

const overflowAddress = "overflow"

// RateLimitedError is a request over its address's budget.
type RateLimitedError struct {
	RetryAfter time.Duration
}

func (e *RateLimitedError) Error() string {
	return "channel logo: rate limited, retry after " + strconv.Itoa(int(e.RetryAfter/time.Second)) + "s"
}

// budgets keeps a token bucket per client address.
type budgets struct {
	budget Budget
	now    func() time.Time

	mu       sync.Mutex
	buckets  map[string]*tokens
	prunedAt time.Time
}

type tokens struct {
	left float64
	at   time.Time
}

func newBudgets(b Budget, now func() time.Time) *budgets {
	if b.PerSecond <= 0 || b.Burst <= 0 {
		b = DefaultBudget
	}
	return &budgets{budget: b, now: now, buckets: map[string]*tokens{}}
}

// refill brings t up to now under b.
func (t *tokens) refill(b Budget, now time.Time) {
	if elapsed := now.Sub(t.at).Seconds(); elapsed > 0 {
		t.left = min(float64(b.Burst), t.left+elapsed*b.PerSecond)
		t.at = now
	}
}

// wait is how long until t has one request again.
func (t *tokens) wait(b Budget) time.Duration {
	wait := time.Duration((1 - t.left) / b.PerSecond * float64(time.Second))
	return max(wait.Round(time.Second), time.Second)
}

// admit spends one request of the budget of the client at addr (an IPv6
// client by its /64, as the server's rate limiter counts it) at now, or
// answers how long until there is one again.
func (b *budgets) admit(addr string, now time.Time) (time.Duration, bool) {
	addr = ratelimit.SourceKey(addr)
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.buckets[addr]
	if t == nil {
		if len(b.buckets) >= maxAddresses && now.Sub(b.prunedAt) >= time.Second {
			// At most once a second: while every address kept has spent,
			// pruning finds nothing, and new addresses share the overflow.
			b.pruneLocked(now)
			b.prunedAt = now
		}
		if len(b.buckets) >= maxAddresses {
			addr = overflowAddress
			t = b.buckets[addr]
		}
		if t == nil {
			t = &tokens{left: float64(b.budget.Burst), at: now}
			b.buckets[addr] = t
		}
	}
	t.refill(b.budget, now)
	if t.left < 1 {
		return t.wait(b.budget), false
	}
	t.left--
	return 0, true
}

// pruneLocked forgets the addresses whose budget is full again. An address
// that has spent any is kept.
func (b *budgets) pruneLocked(now time.Time) {
	for addr, t := range b.buckets {
		if addr == overflowAddress {
			continue
		}
		if t.left+now.Sub(t.at).Seconds()*b.budget.PerSecond >= float64(b.budget.Burst) {
			delete(b.buckets, addr)
		}
	}
}
