package webhooksync

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// orderFixture is a Jellyfin connection whose external user maps to a profile,
// with movies for its deliveries to match.
type orderFixture struct {
	suffix, connectionID, profileID string
	userID                          int
	pool                            *pgxpool.Pool
}

func newOrderFixture(t *testing.T, movies int) *orderFixture {
	t.Helper()
	if os.Getenv("SILO_TEST_DATABASE_URL") == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	f := &orderFixture{suffix: uuid.NewString(), connectionID: uuid.NewString(), profileID: uuid.NewString()}
	f.pool = orderPool(t, 4, nil)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if err := f.pool.QueryRow(t.Context(), `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "webhook-order-"+f.suffix).Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		exec(`DELETE FROM users WHERE id = $1`, f.userID)
		exec(`DELETE FROM media_items WHERE content_id LIKE $1`, f.suffix+"-%")
	})
	exec(`INSERT INTO user_profiles(id,user_id,name) VALUES($1,$2,'Viewer')`, f.profileID, f.userID)
	exec(`INSERT INTO webhook_sync_connections(id,user_id,provider,webhook_secret) VALUES($1,$2,$3,$4)`, f.connectionID, f.userID, ProviderJellyfin, f.suffix)
	exec(`INSERT INTO webhook_sync_profile_mappings(connection_id,external_user_id,external_user_name,silo_profile_id) VALUES($1,'external-user','Viewer',$2)`, f.connectionID, f.profileID)
	for i := range movies {
		exec(`INSERT INTO media_items(content_id,type,title,status,tmdb_id) VALUES($1,'movie','Movie','matched',$1)`, f.item(i))
	}
	return f
}

func (f *orderFixture) item(i int) string { return fmt.Sprintf("%s-%d", f.suffix, i) }

func orderPool(t *testing.T, maxConns int32, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = maxConns
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// node is one API node's webhook service on a pool of its own.
func (f *orderFixture) node(t *testing.T, pool *pgxpool.Pool, wrap func(userstore.UserStoreProvider) userstore.UserStoreProvider) *Service {
	t.Helper()
	cipher, err := secret.New([]byte("synthetic-webhook-sync-test-key-material"))
	if err != nil {
		t.Fatal(err)
	}
	var stores userstore.UserStoreProvider = pgstore.NewPostgresProvider(pool)
	if wrap != nil {
		stores = wrap(stores)
	}
	return NewService(NewRepository(pool, cipher), historyimport.NewRepository(pool, cipher), stores)
}

func (f *orderFixture) deliver(ctx context.Context, svc *Service, body string) (*ProcessWebhookResult, error) {
	req := httptest.NewRequest("POST", "/webhook", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return svc.ProcessWebhookBounded(ctx, f.suffix, req, 1<<20)
}

func (f *orderFixture) mark(item int, at time.Time, played bool) string {
	return fmt.Sprintf(`{ "notification_type": "UserDataSaved", "timestamp": %q, %s,
		"user_data": { "save_reason": "TogglePlayed", "played": %t } }`, at.Format(time.RFC3339Nano), f.subject(item), played)
}

func (f *orderFixture) stop(item int, at time.Time, seconds int) string {
	return fmt.Sprintf(`{ "notification_type": "PlaybackStop", "timestamp": %q, %s,
		"playback": { "position_ticks": %d, "played_to_completion": false, "runtime_ticks": 60000000000 } }`, at.Format(time.RFC3339Nano), f.subject(item), seconds*10_000_000)
}

func (f *orderFixture) subject(item int) string {
	return fmt.Sprintf(`"user": { "id": "external-user", "name": "Viewer" },
		"item": { "id": %[1]q, "type": "Movie", "name": "Movie", "provider_ids": { "tmdb": %[1]q } }`, f.item(item))
}

// requireState checks the profile's watch state for an item ("none", "watched"
// or a position) and the time of the last event saved for it.
func (f *orderFixture) requireState(t *testing.T, item int, want string, wantEvent time.Time) {
	t.Helper()
	store, err := pgstore.NewPostgresProvider(f.pool).ForUser(t.Context(), f.userID)
	if err != nil {
		t.Fatal(err)
	}
	progress, err := store.GetProgress(t.Context(), f.profileID, f.item(item))
	if err != nil {
		t.Fatal(err)
	}
	got := "none"
	if progress != nil {
		got = fmt.Sprint(progress.PositionSeconds)
		if progress.Completed {
			got = "watched"
		}
	}
	if got != want {
		t.Errorf("final watch state = %s, want %s", got, want)
	}
	var lastEvent time.Time
	if err := f.pool.QueryRow(t.Context(), `SELECT last_event_at FROM webhook_sync_item_state WHERE connection_id = $1 AND external_item_id = $2`, f.connectionID, f.item(item)).Scan(&lastEvent); err != nil {
		t.Fatal(err)
	}
	if !lastEvent.Equal(wantEvent) {
		t.Errorf("saved last event = %s, want the newest one, %s", lastEvent.UTC(), wantEvent)
	}
}

// pausingStores holds the first watch-state write of any user store, before or
// after it is made, from closing paused until resume is closed.
type pausingStores struct {
	userstore.UserStoreProvider
	once           *sync.Once
	beforeWrite    bool
	paused, resume chan struct{}
}

func (p pausingStores) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	store, err := p.UserStoreProvider.ForUser(ctx, userID)
	return pausingStore{UserStore: store, stores: p}, err
}

type pausingStore struct {
	userstore.UserStore
	stores pausingStores
}

func (s pausingStore) write(write func() error) error {
	pause := func() {
		s.stores.once.Do(func() {
			close(s.stores.paused)
			<-s.stores.resume
		})
	}
	if s.stores.beforeWrite {
		pause()
	}
	defer pause()
	return write()
}

func (s pausingStore) SetProgressAt(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) error {
	return s.write(func() error {
		return s.UserStore.SetProgressAt(ctx, profileID, mediaItemID, position, duration, completed, updatedAt)
	})
}

func (s pausingStore) ClearWatchedState(ctx context.Context, profileID string, mediaItemIDs []string, clearedAt time.Time) error {
	return s.write(func() error {
		return s.UserStore.ClearWatchedState(ctx, profileID, mediaItemIDs, clearedAt)
	})
}

// lockTries signals once a node has tried for an advisory lock.
type lockTries struct {
	once  sync.Once
	tried chan struct{}
}

func (l *lockTries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, l, strings.Contains(data.SQL, "pg_try_advisory_lock"))
}

func (l *lockTries) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if try, _ := ctx.Value(l).(bool); try {
		l.once.Do(func() { close(l.tried) })
	}
}

// Two API nodes handle deliveries for one external user and item at the same
// time: the newer one arrives while the older one is about to write watch
// state, or has written it but not yet saved its item state (#2192). The newer
// event decides the outcome.
func TestConcurrentWebhookDeliveriesKeepNewestEventDB(t *testing.T) {
	f := newOrderFixture(t, 4)
	at := time.Date(2026, 4, 7, 12, 0, 0, 200_000_000, time.UTC)
	sameSecond, nextSecond := at.Add(500*time.Millisecond), at.Add(1500*time.Millisecond)
	for i, tc := range []struct {
		name         string
		older, newer string
		beforeWrite  bool
		want         string
		newest       time.Time
	}{
		{"unplayed after the played write", f.mark(0, at, true), f.mark(0, sameSecond, false), false, "none", sameSecond},
		{"unplayed before the played write", f.mark(1, at, true), f.mark(1, sameSecond, false), true, "none", sameSecond},
		{"played after the unplayed write", f.mark(2, at, false), f.mark(2, sameSecond, true), false, "watched", sameSecond},
		{"later stop before the earlier stop's write", f.stop(3, at, 3000), f.stop(3, nextSecond, 300), true, "300", nextSecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			pause := pausingStores{once: new(sync.Once), beforeWrite: tc.beforeWrite, paused: make(chan struct{}), resume: make(chan struct{})}
			olderNode := f.node(t, orderPool(t, 8, nil), func(stores userstore.UserStoreProvider) userstore.UserStoreProvider {
				pause.UserStoreProvider = stores
				return pause
			})
			tries := &lockTries{tried: make(chan struct{})}
			newerNode := f.node(t, orderPool(t, 8, tries), nil)

			olderDone, newerDone := make(chan error, 1), make(chan error, 1)
			go func() { _, err := f.deliver(ctx, olderNode, tc.older); olderDone <- err }()
			select {
			case <-pause.paused:
			case err := <-olderDone:
				t.Fatalf("older delivery finished without writing watch state, err %v", err)
			}
			go func() { _, err := f.deliver(ctx, newerNode, tc.newer); newerDone <- err }()
			// The newer delivery either waits for the older one or finishes.
			select {
			case <-tries.tried:
			case err := <-newerDone:
				newerDone <- err
			}
			close(pause.resume)
			if err := <-olderDone; err != nil {
				t.Errorf("older delivery: %v", err)
			}
			if err := <-newerDone; err != nil {
				t.Errorf("newer delivery: %v", err)
			}
			f.requireState(t, i, tc.want, tc.newest)
		})
	}
}

// A burst of deliveries for different items, as a bulk played mark sends, is
// applied in full even when a pool has no connection to spare for a lock.
func TestWebhookDeliveryBurstOnSmallPoolsDB(t *testing.T) {
	const movies = 12
	f := newOrderFixture(t, movies)
	at := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	for _, maxConns := range []int32{1, 4, 8} {
		t.Run(fmt.Sprintf("%d connections", maxConns), func(t *testing.T) {
			at = at.Add(time.Hour)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			svc := f.node(t, orderPool(t, maxConns, nil), nil)
			var wg sync.WaitGroup
			for i := range movies {
				wg.Go(func() {
					if result, err := f.deliver(ctx, svc, f.mark(i, at, true)); err != nil || result.Outcome != OutcomeApplied {
						t.Errorf("movie %d: result %+v, err %v; want applied", i, result, err)
					}
				})
			}
			wg.Wait()
		})
	}
}

// Other long-held locks can pin all but one connection of a small pool, as a
// library refresh does. A delivery still applies on the one that is left.
func TestWebhookDeliveryAppliesOnLastFreeConnectionDB(t *testing.T) {
	f := newOrderFixture(t, 1)
	at := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	pool := orderPool(t, 4, nil)
	for range 3 {
		conn, err := pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Release)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if result, err := f.deliver(ctx, f.node(t, pool, nil), f.mark(0, at, true)); err != nil || result.Outcome != OutcomeApplied {
		t.Fatalf("result %+v, err %v; want applied", result, err)
	}
	f.requireState(t, 0, "watched", at)
}
