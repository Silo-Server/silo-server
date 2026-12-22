package workpoll

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
)

type fakeDB struct {
	mu   sync.Mutex
	work map[string]bool
	err  error
	// gone is set while every connection the pool hands out is dead.
	gone bool
	// broken answers any statement that asks the named condition.
	broken map[string]func(context.Context) error
}

func (db *fakeDB) set(work map[string]bool, err error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.work, db.err = work, err
}

func (db *fakeDB) Ping(context.Context) error {
	if db.gone {
		return errors.New("broken pipe")
	}
	return nil
}

type fakeRow struct {
	values []bool
	err    error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i, value := range r.values {
		*dest[i].(*bool) = value
	}
	return nil
}

func (db *fakeDB) QueryRow(ctx context.Context, sql string, _ ...any) pgx.Row {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.err != nil {
		return fakeRow{err: db.err}
	}
	var values []bool
	for condition := range strings.SplitSeq(strings.TrimPrefix(sql, "SELECT "), ", ") {
		name := strings.Trim(condition, "()")
		if fail := db.broken[name]; fail != nil {
			return fakeRow{err: fail(ctx)}
		}
		values = append(values, db.work[name])
	}
	return fakeRow{values: values}
}

// startPoller runs a poller on db and returns the wakes each watched queue's
// worker has had since the last call, plus the number of connections held.
func startPoller(ctx context.Context, db *fakeDB, queues map[string]time.Duration) (wakes func() map[string]int, held *int, stopped <-chan struct{}) {
	held = new(int)
	poller := &Poller{acquire: func(context.Context) (querier, func(), error) {
		*held++
		return db, func() { *held-- }, nil
	}}
	var mu sync.Mutex
	woken := map[string]int{}
	for _, name := range slices.Sorted(maps.Keys(queues)) {
		signal := poller.Watch(Queue{Name: name, HasWork: name, Every: queues[name]})
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-signal.C:
					mu.Lock()
					woken[name]++
					mu.Unlock()
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() { defer close(done); poller.run(ctx) }()
	return func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		counts := maps.Clone(woken)
		clear(woken)
		return counts
	}, held, done
}

// A queue's worker is woken at the queue's own cadence for as long as it holds
// work, and not while it is empty. While the check fails, every worker is
// woken at that cadence, so a database error never strands work.
func TestPollerWakesWorkersOfBusyQueues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		db := &fakeDB{}
		wakes, held, done := startPoller(ctx, db, map[string]time.Duration{"fast": time.Second, "slow": 5 * time.Second})

		expect := func(step string, fast, slow int) {
			t.Helper()
			wakes()
			time.Sleep(10 * time.Second) //nolint:forbidigo // synctest's fake clock drives the poller.
			synctest.Wait()
			if woken := wakes(); woken["fast"] != fast || woken["slow"] != slow {
				t.Fatalf("%s: woke fast %d and slow %d times in 10s, want %d and %d", step, woken["fast"], woken["slow"], fast, slow)
			}
		}
		expect("empty queues", 0, 0)
		db.set(map[string]bool{"slow": true}, nil)
		expect("work in one queue", 0, 2)
		db.gone = true
		db.set(nil, errors.New("broken pipe"))
		expect("database gone", 10, 2)
		db.gone = false
		db.set(nil, nil)
		expect("database back", 0, 0) // At once: no queue was at fault.
		db.set(nil, errors.New("relation does not exist"))
		expect("every condition rejected", 10, 2)
		db.set(nil, nil)
		time.Sleep(2 * retryInterval) //nolint:forbidigo // Each queue rejoins the shared statement.
		synctest.Wait()
		expect("recovered and empty", 0, 0)
		cancel()
		<-done
		if *held != 0 {
			t.Fatalf("run returned holding %d connections", *held)
		}
	})
}

// A queue whose table is locked, or whose condition the server rejects, polls
// for itself. The other queues keep their cadence and stay quiet while empty,
// and the log says so once.
func TestPollerKeepsABrokenQueueApart(t *testing.T) {
	for name, fail := range map[string]func(context.Context) error{
		"locked":   func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		"rejected": func(context.Context) error { return errors.New("column does not exist") },
		// The connection had just answered, so its end is the condition's doing.
		"ends its connection": func(context.Context) error { return io.ErrUnexpectedEOF },
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			defer slog.SetDefault(previous)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				db := &fakeDB{
					work:   map[string]bool{"busy": true},
					broken: map[string]func(context.Context) error{"broken": fail},
				}
				wakes, _, done := startPoller(ctx, db, map[string]time.Duration{
					"broken": 5 * time.Second, "busy": 5 * time.Second, "empty": time.Second,
				})
				time.Sleep(10*time.Minute + Tick/2) //nolint:forbidigo // synctest's fake clock drives the poller.
				synctest.Wait()
				woken := wakes()
				cancel()
				<-done
				if woken["broken"] != 120 || woken["busy"] != 120 {
					t.Errorf("woke the broken queue's worker %d times and a busy one's %d in 10m, want 120 each", woken["broken"], woken["busy"])
				}
				if woken["empty"] > 1 {
					t.Errorf("woke an empty queue's worker %d times in 10m", woken["empty"])
				}
			})
			if lines := strings.Count(logged.String(), "\n"); lines != 1 || !strings.Contains(logged.String(), "queues=[broken]") {
				t.Errorf("logged %d lines, want one that names the queue:\n%s", lines, logged.String())
			}
		})
	}
}

// While no check gets a connection, because the database is down or every
// connection of the pool is in use, each worker still wakes to poll for itself.
func TestPollerWakesEveryWorkerWithoutAConnection(t *testing.T) {
	for name, acquire := range map[string]func(context.Context) error{
		"database down": func(context.Context) error { return errors.New("connection refused") },
		"pool in use":   func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				poller := &Poller{acquire: func(ctx context.Context) (querier, func(), error) { return nil, nil, acquire(ctx) }}
				var workers sync.WaitGroup
				ctx, cancel := context.WithCancel(t.Context())
				for _, every := range []time.Duration{time.Second, 5 * time.Second} {
					queued := poller.Watch(Queue{Name: every.String(), HasWork: "false", Every: every})
					workers.Go(func() {
						for range 3 {
							select {
							case <-queued.C:
							case <-time.After(3*every + 2*(queryTimeout+conditionTimeout)):
								t.Errorf("the worker of the %v queue was not woken", every)
							}
						}
					})
				}
				go poller.run(ctx)
				workers.Wait()
				cancel()
				synctest.Wait()
			})
		})
	}
}

// slowDB takes 5 ms for any statement.
type slowDB struct{ *fakeDB }

func (db slowDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	select {
	case <-ctx.Done():
		return fakeRow{err: ctx.Err()}
	case <-time.After(5 * time.Millisecond):
		return db.fakeDB.QueryRow(ctx, sql, args...)
	}
}

// A connection that a busy pool hands out late leaves a condition its full
// time, so the wait does not set a healthy queue aside.
func TestPollerDoesNotBlameAQueueForTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		acquires := 0
		poller := &Poller{acquire: func(ctx context.Context) (querier, func(), error) {
			acquires++
			if acquires == 1 { // The shared statement gets none in time.
				<-ctx.Done()
				return nil, nil, ctx.Err()
			}
			time.Sleep(conditionTimeout - time.Millisecond) //nolint:forbidigo // synctest's fake clock.
			return slowDB{&fakeDB{}}, func() {}, nil
		}}
		poller.Watch(Queue{Name: "healthy", HasWork: "healthy", Every: Tick})
		poller.pass(t.Context(), Tick)
		if acquires != 2 || poller.queues[0].failing {
			t.Fatalf("after %d connections the healthy queue is set aside: %v", acquires, poller.queues[0].failing)
		}
	})
}

// A queue that was set aside is tried again after retryInterval. A try without a
// connection says nothing about its condition, so the queue rejoins the others
// on the first pass after the outage and not retryInterval later.
func TestPollerTakesAQueueBackRightAfterAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := &fakeDB{broken: map[string]func(context.Context) error{
			"repaired": func(context.Context) error { return errors.New("column does not exist") },
		}}
		poller := &Poller{acquire: func(context.Context) (querier, func(), error) { return db, func() {}, nil }}
		poller.Watch(Queue{Name: "repaired", HasWork: "repaired", Every: Tick})
		expect := func(step string, elapsed time.Duration, aside bool) {
			t.Helper()
			poller.pass(t.Context(), elapsed)
			if got := poller.queues[0].failing; got != aside {
				t.Fatalf("%s: set aside = %v, want %v", step, got, aside)
			}
		}
		expect("broken condition", Tick, true)
		db.broken, db.gone = nil, true
		expect("repaired, but no connection", Tick+retryInterval, true)
		db.gone = false
		expect("connection back", 2*Tick+retryInterval, false)
	})
}
