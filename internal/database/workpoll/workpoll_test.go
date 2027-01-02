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
	broken         map[string]func(context.Context) error
	nonSimpleQuery bool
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

func (db *fakeDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	db.mu.Lock()
	defer db.mu.Unlock()
	if len(args) == 0 || args[0] != pgx.QueryExecModeSimpleProtocol {
		db.nonSimpleQuery = true
	}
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
		if db.nonSimpleQuery {
			t.Fatal("workpoll executed a query without QueryExecModeSimpleProtocol")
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
