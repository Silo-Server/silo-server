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

func seedWebhookLibrary(t *testing.T, pool *pgxpool.Pool, name string) int {
	t.Helper()
	var folder int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, name).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder) })
	return folder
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
	folder := seedWebhookLibrary(t, f.pool, f.suffix)
	for i := range movies {
		exec(`INSERT INTO media_items(content_id,type,title,status,tmdb_id) VALUES($1,'movie','Movie','matched',$1)`, f.item(i))
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ($1,$2)`, f.item(i), folder)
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
// after it is made, from closing paused until resume is closed. For a
// conditional clear, before the write means after its check.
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

func (s pausingStore) pause() {
	s.stores.once.Do(func() {
		close(s.stores.paused)
		<-s.stores.resume
	})
}

func (s pausingStore) write(write func() error) error {
	if s.stores.beforeWrite {
		s.pause()
	}
	defer s.pause()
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

func (s pausingStore) ClearWatchedStateUnless(ctx context.Context, profileID, mediaItemID string, clearedAt time.Time, keep func(*userstore.WatchProgress) (bool, error)) (bool, error) {
	cleared, err := s.UserStore.ClearWatchedStateUnless(ctx, profileID, mediaItemID, clearedAt,
		func(progress *userstore.WatchProgress) (bool, error) {
			kept, err := keep(progress)
			if s.stores.beforeWrite {
				s.pause()
			}
			return kept, err
		})
	if !s.stores.beforeWrite {
		s.pause()
	}
	return cleared, err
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

// Silo playback saves while a mark-unplayed delivery sits between its progress
// check and its removal. Each save waits for the profile's history lock, which
// the delivery holds, and survives the removal (#2192).
func TestPlaybackDuringMarkUnplayedSurvivesDB(t *testing.T) {
	f := newOrderFixture(t, 4)
	at := time.Date(2026, 4, 7, 12, 0, 0, 200_000_000, time.UTC)
	thresholds := userstore.ProgressThresholds{}
	session, file := f.playbackAttempt(t)

	type playbackWrite func(ctx context.Context, store userstore.UserStore, item string) error
	heartbeat := func(ctx context.Context, store userstore.UserStore, item string) error {
		_, _, err := store.(userstore.SequencedPlaybackProgressWriter).WriteSequencedPlaybackProgress(ctx,
			userstore.PlaybackSample{SessionID: session, Sequence: 1, AcceptedAt: at.Add(-100 * time.Millisecond)},
			f.profileID, item, 900, 6000, thresholds, userstore.VersionHints{FileID: file})
		return err
	}
	// An earlier resume point, and a play that has not finished.
	play := uuid.NewString()
	startPlay := func(ctx context.Context, store userstore.UserStore, item string) error {
		if err := store.SetProgressAt(ctx, f.profileID, item, 300, 6000, false, at.Add(-time.Hour)); err != nil {
			return err
		}
		_, err := userstore.AddVisibleHistory(ctx, store, userstore.WatchHistoryEntry{
			ID: play, ProfileID: f.profileID, MediaItemID: item,
			WatchedAt: at.Add(-time.Hour).Format(time.RFC3339Nano), Source: userstore.WatchHistorySourcePlayback,
		})
		return err
	}
	seek := func(ctx context.Context, store userstore.UserStore, item string) error {
		return store.UpdateProgress(ctx, f.profileID, item, 600, 6000, thresholds)
	}
	finishPlay := func(ctx context.Context, store userstore.UserStore, item string) error {
		_, err := userstore.AddVisibleHistory(ctx, store, userstore.WatchHistoryEntry{
			ID: play, ProfileID: f.profileID, MediaItemID: item, Completed: true, Source: userstore.WatchHistorySourcePlayback,
		})
		return err
	}
	stop := func(ctx context.Context, store userstore.UserStore, item string) error {
		_, _, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
			Entry: userstore.WatchHistoryEntry{
				ID: uuid.NewString(), ProfileID: f.profileID, MediaItemID: item,
				DurationSeconds: 6000, Completed: true, Source: userstore.WatchHistorySourcePlayback,
			},
			ReplayUntil: time.Now().Add(time.Hour), PositionSeconds: 5900,
			Stop: &userstore.PlaybackSample{SessionID: session, AcceptedAt: at.Add(-100 * time.Millisecond)},
		})
		return err
	}
	offlineSync := func(ctx context.Context, store userstore.UserStore, item string) error {
		_, err := store.SetProgressIfNewer(ctx, f.profileID, item, 1200, 6000, false, at.Add(time.Minute))
		return err
	}

	for i, tc := range []struct {
		name  string
		seed  playbackWrite   // the watch state before the delivery
		saves []playbackWrite // sent while the delivery holds the lock
		// A waiting heartbeat must not hold its attempt's row, which newer
		// samples, replans and stops of the session need.
		attemptFree bool
		want        string
		plays       int
	}{
		{name: "first heartbeat", saves: []playbackWrite{heartbeat}, attemptFree: true, want: "900"},
		{name: "progress update and finished play", seed: startPlay, saves: []playbackWrite{seek, finishPlay}, want: "600", plays: 1},
		{name: "playback stop", saves: []playbackWrite{stop}, want: "watched", plays: 1},
		{name: "offline sync", saves: []playbackWrite{offlineSync}, want: "1200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			item := f.item(i)
			store, err := pgstore.NewPostgresProvider(f.pool).ForUser(ctx, f.userID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.seed != nil {
				if err := tc.seed(ctx, store, item); err != nil {
					t.Fatal(err)
				}
			}
			pause := pausingStores{once: new(sync.Once), beforeWrite: true, paused: make(chan struct{}), resume: make(chan struct{})}
			node := f.node(t, orderPool(t, 8, nil), func(stores userstore.UserStoreProvider) userstore.UserStoreProvider {
				pause.UserStoreProvider = stores
				return pause
			})

			var result *ProcessWebhookResult
			var deliveryErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				result, deliveryErr = f.deliver(ctx, node, f.mark(i, at, false))
			}()
			release := sync.OnceFunc(func() { close(pause.resume) })
			defer func() { release(); <-done }()
			select {
			case <-pause.paused:
			case <-done:
				t.Fatalf("unplayed delivery finished without removing watch state, err %v", deliveryErr)
			}

			holder := f.historyLockHolder(t)
			var saved []chan error
			for _, write := range tc.saves {
				saver, backend := f.ownBackend(t)
				saving := make(chan error, 1)
				saved = append(saved, saving)
				go func() { saving <- write(ctx, saver, item) }()
				f.awaitBlocked(t, ctx, backend, holder, saving)
			}
			if tc.attemptFree {
				var locked int
				if err := f.pool.QueryRow(ctx, `SELECT 1 FROM playback_v3_attempts WHERE session_id = $1 FOR UPDATE NOWAIT`, session).Scan(&locked); err != nil {
					t.Errorf("the waiting heartbeat holds its attempt row: %v", err)
				}
			}
			release()
			<-done
			for _, saving := range saved {
				if err := <-saving; err != nil {
					t.Errorf("playback save: %v", err)
				}
			}

			if deliveryErr != nil {
				t.Fatalf("unplayed delivery: %v", deliveryErr)
			}
			if result.Outcome != OutcomeApplied {
				t.Errorf("unplayed delivery = %s %q, want it applied", result.Outcome, result.Summary)
			}
			f.requireState(t, i, tc.want, at)
			plays, err := store.ListCompletedHistoryItems(ctx, userstore.CompletedHistoryItemQuery{ProfileID: f.profileID, MediaItemIDs: []string{item}})
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, entry := range plays {
				count += entry.PlayCount
			}
			if count != tc.plays {
				t.Errorf("completed plays = %d, want %d", count, tc.plays)
			}
		})
	}
}

// playbackAttempt starts a live playback session for the profile and returns it
// with the file it plays.
func (f *orderFixture) playbackAttempt(t *testing.T) (session string, file int) {
	t.Helper()
	folder := seedWebhookLibrary(t, f.pool, "playback-"+f.suffix)
	if err := f.pool.QueryRow(t.Context(), `INSERT INTO media_files(media_folder_id,file_path) VALUES($1,$2) RETURNING id`, folder, "/"+f.suffix+".mkv").Scan(&file); err != nil {
		t.Fatal(err)
	}
	session = uuid.NewString()
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO playback_v3_attempts (playback_attempt_id, session_id, user_id, profile_id,
			requested_media_file_id, effective_media_file_id, current_plan_id, current_plan, normalized_request, expires_at, last_sequence)
		VALUES ($1::uuid::text, $1::uuid, $2, $3, $4, $4, 'plan', '{}', '{}', NOW() + interval '1 hour', 1)`,
		session, f.userID, f.profileID, file); err != nil {
		t.Fatal(err)
	}
	return session, file
}

// historyLockHolder is the backend holding the profile's history lock
// exclusively.
func (f *orderFixture) historyLockHolder(t *testing.T) (backend int32) {
	t.Helper()
	if err := f.pool.QueryRow(t.Context(), `SELECT pid FROM pg_locks
		WHERE locktype = 'advisory' AND mode = 'ExclusiveLock' AND granted AND objsubid = 2
		  AND classid = $1::integer::oid AND objid = hashtext('imported-history:' || $2)::oid`,
		f.userID, f.profileID).Scan(&backend); err != nil {
		t.Fatalf("find the holder of the profile's history lock: %v", err)
	}
	return backend
}

// ownBackend is a user store on a connection of its own, and that connection's
// backend.
func (f *orderFixture) ownBackend(t *testing.T) (userstore.UserStore, int32) {
	t.Helper()
	pool := orderPool(t, 1, nil)
	var backend int32
	if err := pool.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&backend); err != nil {
		t.Fatal(err)
	}
	store, err := pgstore.NewPostgresProvider(pool).ForUser(t.Context(), f.userID)
	if err != nil {
		t.Fatal(err)
	}
	return store, backend
}

// awaitBlocked waits until backend waits on holder, and fails the test if the
// save reporting on done finishes instead.
func (f *orderFixture) awaitBlocked(t *testing.T, ctx context.Context, backend, holder int32, done chan error) {
	t.Helper()
	for {
		select {
		case err := <-done:
			done <- err
			t.Errorf("playback save finished while the delivery held the profile, err %v", err)
			return
		default:
		}
		var blocked bool
		if err := f.pool.QueryRow(ctx, `SELECT $1::integer = ANY(pg_blocking_pids($2::integer))`, holder, backend).Scan(&blocked); err != nil {
			t.Errorf("read what blocks the save: %v", err)
			return
		}
		if blocked {
			return
		}
	}
}
