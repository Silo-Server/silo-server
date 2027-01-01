// Package workpoll asks PostgreSQL, in one statement, which of the server's
// durable queues hold work, and wakes the workers of those that do. Workers
// that each poll their own empty queue keep an idle server, its connection
// pool and PostgreSQL awake all day; one statement a second does not.
//
// The answer is read from the queues themselves, not from an event, so work
// written by any server, by a trigger or before a restart is found on the next
// pass and a lost notification cannot strand it. It needs no Redis. A worker
// whose queue cannot be checked is woken at its own cadence and polls for
// itself, as it would without this package, and does not hold up the others.
package workpoll

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// Tick is the shortest time between two checks of a queue.
	Tick = time.Second
	// FallbackInterval is how often a worker with a watched queue still looks
	// at it unasked, plus fallbackStagger for each queue watched before it.
	// Only work its HasWork condition misses waits this long.
	FallbackInterval = 5 * time.Minute
	// fallbackStagger keeps the fallbacks of workers that started together from
	// firing together, each on a connection of its own.
	fallbackStagger = 5 * time.Second

	// queryTimeout bounds a pass's one statement, and again the checks one by
	// one that follow its failure. conditionTimeout bounds each of those, so a
	// locked table costs the other queues little. Both start once there is a
	// connection, and bound the wait for one separately.
	queryTimeout     = 2 * time.Second
	conditionTimeout = 500 * time.Millisecond
	// retryInterval is how long a queue whose own condition failed stays out of
	// the shared statement.
	retryInterval = time.Minute
)

// Queue is one worker's durable work.
type Queue struct {
	Name string
	// HasWork is a SQL boolean expression without parameters. It must be true
	// for as long as the worker has anything to do, including work another
	// server claimed that this one may have to recover, and an index has to
	// answer it on a large table.
	HasWork string
	// Every is how often to check, a multiple of Tick, and so how often the
	// worker is woken while HasWork stays true.
	Every time.Duration
}

// Signal tells one worker when to look at its queue: whenever C delivers, and
// Interval after it last looked.
type Signal struct {
	C        <-chan struct{}
	Interval time.Duration
}

type watched struct {
	Queue
	wake chan struct{}

	// The rest belongs to run.

	// turn is the last multiple of Every, since run started, that was checked.
	turn int64
	// failing is set while the queue's own condition fails; failedAt is when it
	// last did, since run started.
	failing  bool
	failedAt time.Duration
}

// signal wakes the worker, unless it has yet to act on the last wake.
func (q *watched) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Ping(ctx context.Context) error
}

// Poller checks the queues of one process. Start makes one; the zero Poller
// never signals.
type Poller struct {
	// acquire takes a connection to check on; release returns it.
	acquire func(ctx context.Context) (db querier, release func(), err error)

	mu     sync.Mutex
	queues []*watched
	// down is set while no check gets a connection. It belongs to run.
	down bool
}

// Start returns a Poller that checks its queues until ctx ends.
func Start(ctx context.Context, pool *pgxpool.Pool) *Poller {
	p := &Poller{acquire: func(ctx context.Context) (querier, func(), error) {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return nil, nil, err
		}
		return conn, conn.Release, nil
	}}
	go p.run(ctx)
	return p
}

// Watch adds a queue at any time. Without a Poller the worker's
// signal is its own timer, at the queue's cadence.
func (p *Poller) Watch(q Queue) Signal {
	if p == nil {
		return Signal{Interval: max(Tick, q.Every)}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	wake := make(chan struct{}, 1)
	fallback := FallbackInterval + time.Duration(len(p.queues))*fallbackStagger
	p.queues = append(p.queues, &watched{Queue: q, wake: wake})
	return Signal{C: wake, Interval: fallback}
}

// run checks the queues until ctx ends. It borrows a pool connection for each
// check rather than keeping one, so the pool's limits and lifetimes hold.
func (p *Poller) run(ctx context.Context) {
	start := time.Now()
	ticker := time.NewTicker(Tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.pass(ctx, time.Since(start))
		}
	}
}

// Check runs every queue's condition once and returns the names of the queues
// with work.
func (p *Poller) Check(ctx context.Context) ([]string, error) {
	p.mu.Lock()
	queues := slices.Clone(p.queues)
	p.mu.Unlock()
	busy, err := p.check(ctx, queues...)
	names := make([]string, 0, len(busy))
	for _, q := range busy {
		names = append(names, q.Name)
	}
	return names, err
}

// Names returns the names of the watched queues.
func (p *Poller) Names() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	names := make([]string, 0, len(p.queues))
	for _, q := range p.queues {
		names = append(names, q.Name)
	}
	return names
}

// Unread returns the names of the queues whose worker has yet to act on its last
// wake.
func (p *Poller) Unread() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var names []string
	for _, q := range p.queues {
		if len(q.wake) > 0 {
			names = append(names, q.Name)
		}
	}
	return names
}

// pass checks the queues whose turn has come and wakes the workers of those
// that hold work or could not be checked. elapsed is the time since run
// started.
func (p *Poller) pass(ctx context.Context, elapsed time.Duration) {
	var shared []*watched
	var retry *watched
	for _, q := range p.due(elapsed) {
		switch {
		case !q.failing:
			shared = append(shared, q)
		case retry == nil && elapsed-q.failedAt >= retryInterval:
			retry = q // One a pass, so many failing queues cannot fill it.
		default:
			q.signal()
		}
	}
	if len(shared) > 0 {
		if busy, err := p.check(ctx, shared...); err == nil {
			p.down = false
			wake(busy)
		} else {
			p.checkApart(ctx, elapsed, shared)
		}
	}
	if retry != nil {
		busy, err := p.checkAlone(ctx, retry)
		if err != nil {
			busy = []*watched{retry}
		}
		if !errors.Is(err, errNoConnection) { // That says nothing about the queue.
			retry.failing, retry.failedAt = err != nil, elapsed
		}
		wake(busy)
	}
}

// checkApart checks queues one by one after the statement they share failed.
// A queue whose own condition fails leaves that statement for retryInterval.
// Queues it does not get to are woken unchecked.
func (p *Poller) checkApart(ctx context.Context, elapsed time.Duration, queues []*watched) {
	checks, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var failed []string
	var cause error
	for i, q := range queues {
		busy, err := p.checkAlone(checks, q)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errNoConnection) || checks.Err() != nil {
			wake(queues[i:])
			if err != nil && !p.down && len(failed) == 0 {
				p.down = true
				slog.WarnContext(ctx, "checking the work queues failed; workers poll for themselves until it succeeds",
					"component", "workpoll", "error", err)
			}
			break
		}
		if err != nil {
			q.failing, q.failedAt = true, elapsed
			failed, cause = append(failed, q.Name), err
			busy = queues[i : i+1]
		}
		wake(busy)
	}
	if len(failed) > 0 {
		slog.WarnContext(ctx, "checking some work queues failed; their workers poll for themselves until it succeeds",
			"component", "workpoll", "queues", failed, "error", cause)
	}
}

// due returns the queues whose turn has come. Turns are multiples of Every
// since run started: a slow pass delays a queue once and does not stretch its
// cadence, and queues keep coming due in the same few combinations.
func (p *Poller) due(elapsed time.Duration) []*watched {
	p.mu.Lock()
	defer p.mu.Unlock()
	var due []*watched
	for _, q := range p.queues {
		if turn := int64(elapsed / max(Tick, q.Every)); turn > q.turn {
			q.turn = turn
			due = append(due, q)
		}
	}
	return due
}

var errNoConnection = errors.New("no database connection")

// check returns the queues that hold work.
func (p *Poller) check(ctx context.Context, queues ...*watched) ([]*watched, error) {
	db, release, err := p.connect(ctx, queryTimeout, false)
	if err != nil {
		return nil, err
	}
	defer release()
	return ask(ctx, db, queryTimeout, queues)
}

// checkAlone checks one queue on a connection that has just answered. The pool
// can hand out one that is dead, which says nothing about the queue. What fails
// after the answer is its condition's fault, a lost connection too.
func (p *Poller) checkAlone(ctx context.Context, q *watched) ([]*watched, error) {
	db, release, err := p.connect(ctx, conditionTimeout, true)
	if err != nil {
		return nil, err
	}
	defer release()
	return ask(ctx, db, conditionTimeout, []*watched{q})
}

// connect borrows a connection, with ping one that answers.
func (p *Poller) connect(ctx context.Context, timeout time.Duration, ping bool) (querier, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	db, release, err := p.acquire(ctx)
	if err == nil && ping {
		if err = db.Ping(ctx); err != nil {
			release()
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errNoConnection, err)
	}
	return db, release, nil
}

// ask runs the conditions of queues in one statement and returns those that
// hold work.
func ask(ctx context.Context, db querier, timeout time.Duration, queues []*watched) ([]*watched, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conditions := make([]string, len(queues))
	hasWork := make([]bool, len(queues))
	dest := make([]any, len(queues))
	for i, q := range queues {
		conditions[i] = "(" + q.HasWork + ")"
		dest[i] = &hasWork[i]
	}
	// Use the simple protocol so dynamic queue combinations never prepare
	// statements or evict hot API plans from StatementCacheCapacity.
	if err := db.QueryRow(ctx, "SELECT "+strings.Join(conditions, ", "), pgx.QueryExecModeSimpleProtocol).Scan(dest...); err != nil {
		return nil, err
	}
	var busy []*watched
	for i, q := range queues {
		if hasWork[i] {
			busy = append(busy, q)
		}
	}
	return busy, nil
}

func wake(queues []*watched) {
	for _, q := range queues {
		q.signal()
	}
}
