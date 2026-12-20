package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// avdbLockClass is the high half of the avatar advisory lock's key, which
// PostgreSQL shows as the lock's classid; the low half, objid, is the user id.
const avdbLockClass = 0x53494C41

// --- environment ---

// avdbEnv is one test's database access: an observer pool, outside every
// handler pool, for assertions, the lock lookup and pg_terminate_backend.
type avdbEnv struct {
	t        *testing.T
	dsn      string
	observer *pgxpool.Pool
	suffix   string
}

func newAvdbEnv(t *testing.T) *avdbEnv {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	e := &avdbEnv{t: t, dsn: dsn, suffix: strconv.FormatInt(time.Now().UnixNano(), 36)}
	e.observer = e.pool(2)
	return e
}

// pool opens a pool of at most maxConns connections.
func (e *avdbEnv) pool(maxConns int32) *pgxpool.Pool {
	e.t.Helper()
	cfg, err := pgxpool.ParseConfig(e.dsn)
	if err != nil {
		e.t.Fatal(err)
	}
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(pool.Close)
	return pool
}

// user inserts an account and removes it, and the audit rows naming it, when
// the test ends.
func (e *avdbEnv) user(label, role string) int {
	e.t.Helper()
	var id int
	if err := e.observer.QueryRow(context.Background(), `INSERT INTO users (username, email, password_hash, role, enabled)
		VALUES ($1, $2, 'x', $3, true) RETURNING id`, label+"-"+e.suffix, label+"-"+e.suffix+"@example.invalid", role).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() {
		_, _ = e.observer.Exec(context.Background(), `DELETE FROM activity_log WHERE user_id = $1`, id)
		_, _ = e.observer.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id)
	})
	return id
}

func (e *avdbEnv) accountExists(id int) bool {
	e.t.Helper()
	var n int
	if err := e.observer.QueryRow(context.Background(), `SELECT count(*) FROM users WHERE id = $1`, id).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n == 1
}

// dbNow is the database's clock.
func (e *avdbEnv) dbNow() time.Time {
	e.t.Helper()
	var now time.Time
	if err := e.observer.QueryRow(context.Background(), `SELECT now()`).Scan(&now); err != nil {
		e.t.Fatal(err)
	}
	return now
}

// holdInTx runs lock in a transaction on the observer pool and keeps the
// transaction open until release runs or the test ends. pid is the
// transaction's backend.
func (e *avdbEnv) holdInTx(lock func(ctx context.Context, tx pgx.Tx) error) (pid int, release func()) {
	e.t.Helper()
	ctx := context.Background()
	tx, err := e.observer.Begin(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	release = func() { _ = tx.Rollback(context.Background()) }
	e.t.Cleanup(release)
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		e.t.Fatal(err)
	}
	if err := lock(ctx, tx); err != nil {
		e.t.Fatal(err)
	}
	return pid, release
}

// waitBlockedBy waits until another backend waits on a lock that backend pid
// holds.
func (e *avdbEnv) waitBlockedBy(pid int) {
	e.t.Helper()
	ctx := avdbCtx(e.t, 20*time.Second)
	for {
		var waiting int
		if err := e.observer.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting); err != nil {
			e.t.Fatalf("waiting for a backend blocked by %d: %v", pid, err)
		}
		if waiting > 0 {
			return
		}
		select {
		case <-ctx.Done():
			e.t.Fatalf("no backend waited on backend %d", pid)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// --- the store with gates ---

type avdbHolderKey struct{}

// avdbHolder names the holder a context's store calls belong to, so a gate
// stops one holder and no other.
func avdbHolder(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, avdbHolderKey{}, name)
}

// avdbGate stops the nth call of one kind by one holder until it is opened. A
// "put-done" gate fires after the Put has stored its object; "list" and
// "delete" gates fire before the call acts, as a fence or semaphore wait does,
// so a blocked delete has not yet run its check.
type avdbGate struct {
	holder, op string
	nth, seen  int
	reached    chan struct{}
	release    chan struct{}
	once       sync.Once
}

func (g *avdbGate) open() { g.once.Do(func() { close(g.release) }) }

func (g *avdbGate) waitReached(t *testing.T) {
	t.Helper()
	select {
	case <-g.reached:
	case <-time.After(20 * time.Second):
		t.Fatalf("%s never reached its %s gate", g.holder, g.op)
	}
}

// avdbStore is an in-memory avatar store that can stop a holder's call, fail
// its checked deletes, and refuses nothing else.
type avdbStore struct {
	*blobstoretest.Memory
	mu                sync.Mutex
	gates             []*avdbGate
	failDeleteChecked atomic.Bool
}

var _ blobstore.CheckedDeleter = (*avdbStore)(nil)

func (s *avdbStore) gate(t *testing.T, holder, op string, nth int) *avdbGate {
	t.Helper()
	g := &avdbGate{holder: holder, op: op, nth: nth, reached: make(chan struct{}), release: make(chan struct{})}
	s.mu.Lock()
	s.gates = append(s.gates, g)
	s.mu.Unlock()
	t.Cleanup(g.open)
	return g
}

func (s *avdbStore) hit(ctx context.Context, op string) {
	holder, _ := ctx.Value(avdbHolderKey{}).(string)
	var stop *avdbGate
	s.mu.Lock()
	for _, g := range s.gates {
		if g.holder == holder && g.op == op {
			g.seen++
			if g.seen == g.nth {
				stop = g
			}
		}
	}
	s.mu.Unlock()
	if stop != nil {
		close(stop.reached)
		<-stop.release
	}
}

func (s *avdbStore) Put(ctx context.Context, key string, data []byte) error {
	err := s.Memory.Put(ctx, key, data)
	s.hit(ctx, "put-done")
	return err
}

func (s *avdbStore) List(ctx context.Context, prefix, cursor string, limit int) ([]blobstore.ObjectInfo, string, error) {
	s.hit(ctx, "list")
	return s.Memory.List(ctx, prefix, cursor, limit)
}

func (s *avdbStore) Delete(ctx context.Context, keys []string) (int, error) {
	s.hit(ctx, "delete")
	return s.Memory.Delete(ctx, keys)
}

func (s *avdbStore) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	s.hit(ctx, "delete")
	return s.Memory.DeletePrefix(ctx, prefix)
}

// PutChecked runs the check, then the store's own Put, so a put gate still
// fires on a checked write.
func (s *avdbStore) PutChecked(ctx context.Context, key string, data []byte, check func(context.Context) error) error {
	if err := check(ctx); err != nil {
		return err
	}
	return s.Put(ctx, key, data)
}

func (s *avdbStore) DeleteChecked(ctx context.Context, keys []string, check func(context.Context) error) (int, error) {
	s.hit(ctx, "delete")
	if s.failDeleteChecked.Load() {
		return 0, errors.New("injected delete failure")
	}
	return s.Memory.DeleteChecked(ctx, keys, check)
}

// under lists the keys under prefix, sorted.
func (s *avdbStore) under(prefix string) []string {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var keys []string
	for key := range s.Objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

func (s *avdbStore) body(key string) (string, bool) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	data, ok := s.Objects[key]
	return string(data), ok
}

// --- the world: handlers over a pool, a user store backend and the store ---

// avdbNotifier stands in for the recommendation worker: it uses the same pool
// the handlers do, so a call made while a handler holds the pool's only
// connection cannot finish.
type avdbNotifier struct {
	pool  *pgxpool.Pool
	calls atomic.Int32
	err   atomic.Pointer[error]
}

func (n *avdbNotifier) NotifySignalsChanged(ctx context.Context, _ int, _ string) {
	n.calls.Add(1)
	if _, err := n.pool.Exec(ctx, `SELECT 1`); err != nil {
		n.err.Store(&err)
	}
}

type avdbWorld struct {
	env      *avdbEnv
	pool     *pgxpool.Pool
	inner    userstore.UserStoreProvider
	provider userstore.UserStoreProvider
	store    *avdbStore
	notifier *avdbNotifier
	h        *ProfileHandler
	admin    *AdminHandler
	adminID  int
}

// world builds the handlers the way production wires them: the notifications
// wrapper over the backend's provider, one avatar service over the store.
// maxConns sizes the handlers' pool; lockWait of zero keeps the default wait.
func (e *avdbEnv) world(backend string, maxConns int32, lockWait time.Duration) *avdbWorld {
	e.t.Helper()
	pool := e.pool(maxConns)
	var inner userstore.UserStoreProvider
	switch backend {
	case "postgres":
		inner = pgstore.NewPostgresProvider(pool)
	case "sqlite":
		inner = userdb.NewSQLiteProvider(userdb.NewUserDBPool(userdb.PoolConfig{DataDir: e.t.TempDir()}))
	default:
		e.t.Fatalf("unknown backend %q", backend)
	}
	e.t.Cleanup(func() { _ = inner.Close() })
	system := &notifications.System{
		Interests:   notifications.NewInterestRepository(pool),
		Deliveries:  notifications.NewDeliveryRepository(pool),
		Preferences: notifications.NewPreferencesRepository(pool),
	}
	provider := notifications.WrapUserStoreProvider(inner, system)
	store := &avdbStore{Memory: blobstoretest.New()}
	users := auth.NewUserRepository(pool)
	notifier := &avdbNotifier{pool: pool}

	h := NewProfileHandler(provider)
	h.UserRepo = users
	h.RecWorker = notifier
	h.Avatars = profileavatar.New(profileavatar.Config{
		Store:     store,
		DB:        pool,
		Users:     provider,
		LockWait:  lockWait,
		HeldBound: 20 * time.Second,
	})
	admin := NewAdminHandler(users, pool, provider)
	admin.ProfileAvatars = h
	admin.ArtworkStore = blobstoretest.New()
	return &avdbWorld{env: e, pool: pool, inner: inner, provider: provider, store: store, notifier: notifier, h: h, admin: admin,
		adminID: e.user("avatar-admin", models.RoleAdmin)}
}

// account inserts an account whose first profile is primary.
func (w *avdbWorld) account(label string, profiles ...string) int {
	w.env.t.Helper()
	id := w.env.user(label, models.RoleUser)
	store, err := w.inner.ForUser(context.Background(), id)
	if err != nil {
		w.env.t.Fatal(err)
	}
	for i, profileID := range profiles {
		if err := store.CreateProfile(context.Background(), userstore.Profile{ID: profileID, Name: profileID, IsPrimary: i == 0}); err != nil {
			w.env.t.Fatal(err)
		}
	}
	return id
}

// adminCtx is a request context for a server administrator acting for holder.
// With audited, the request records domain actions, as an admin request does.
func (w *avdbWorld) adminCtx(ctx context.Context, holder string, audited bool) context.Context {
	ctx = apimw.SetClaims(avdbHolder(ctx, holder), &auth.Claims{UserID: w.adminID, Role: "admin", TokenType: auth.TokenTypeAccess, SessionID: "s1"})
	if !audited {
		return ctx
	}
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/profiles/p", nil)
	actor := w.adminID
	ctx = auditmutation.WithAdminAudit(auditmutation.SetLogContext(ctx, &auditmutation.LogContext{Request: req, Started: time.Now(), UserID: &actor, NodeID: "test"}))
	var scoped context.Context
	clientip.Middleware(clientip.NewResolver(nil))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { scoped = r.Context() })).ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx)) //nolint:fatcontext // captures the one request context the middleware builds
	return scoped
}

// upload and clear write as a server administrator through the admin API, so
// the household check passes and the tests exercise the avatar lock.
func (w *avdbWorld) upload(ctx context.Context, holder string, userID int, profileID string, shade uint8) (ProfileView, error) {
	return w.h.UploadAvatar(avdbHolder(ctx, holder), ProfileAvatarUpload{
		UserID: userID, ProfileID: profileID, AccountAdmin: true, ContentType: "image/png", File: bytes.NewReader(avdbPNG(shade)),
	})
}

func (w *avdbWorld) clear(ctx context.Context, holder string, userID int, profileID string) (ProfileView, error) {
	return w.h.DeleteAvatar(avdbHolder(ctx, holder), ProfileAvatarDeleteCommand{UserID: userID, ProfileID: profileID, AccountAdmin: true})
}

// setPreset switches the profile to a preset through the profile update.
func (w *avdbWorld) setPreset(ctx context.Context, holder string, userID int, profileID string) error {
	_, err := w.h.UpdateProfile(w.adminCtx(ctx, holder, false), ProfileUpdateCommand{
		UserID: userID, ProfileID: profileID, AccountAdmin: true,
		Request: ProfileUpdateRequest{Avatar: new("preset:avatar-1")},
	})
	return err
}

func (w *avdbWorld) deleteProfile(ctx context.Context, holder string, audited bool, userID int, profileID string) error {
	return w.h.DeleteProfile(w.adminCtx(ctx, holder, audited), ProfileDeleteCommand{UserID: userID, ProfileID: profileID, AccountAdmin: true})
}

func (w *avdbWorld) deleteAccount(ctx context.Context, holder string, userID int) error {
	return w.admin.DeleteAdminAccount(w.adminCtx(ctx, holder, false), userID, -1, 0)
}

// profile reads the stored profile straight from the backend, bypassing the
// avatar service; nil when it is gone.
func (w *avdbWorld) profile(userID int, profileID string) *userstore.Profile {
	w.env.t.Helper()
	store, err := w.inner.ForUser(context.Background(), userID)
	if err != nil {
		w.env.t.Fatal(err)
	}
	profile, err := store.GetProfile(context.Background(), profileID)
	if err != nil {
		return nil
	}
	return profile
}

// endLockBackend ends the database session that holds userID's avatar lock.
func (w *avdbWorld) endLockBackend(userID int) {
	w.env.t.Helper()
	ctx := context.Background()
	var pid int
	if err := w.env.observer.QueryRow(ctx, `SELECT pid FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 1 AND classid::bigint = $1 AND objid::bigint = $2 AND granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
		int64(avdbLockClass), int64(userID)).Scan(&pid); err != nil {
		w.env.t.Fatalf("finding the holder of the avatar lock: %v", err)
	}
	var ended bool
	if err := w.env.observer.QueryRow(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&ended); err != nil || !ended {
		w.env.t.Fatalf("ending backend %d: %v (ended %v)", pid, err, ended)
	}
}

// --- small helpers ---

// avdbPNG is a small PNG whose pixels depend on shade, so two shades give two
// versions with different revisions.
func avdbPNG(shade uint8) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			img.Set(x, y, color.RGBA{R: shade, G: uint8(x * 4), B: uint8(y * 4), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// avdbRevision is the revision an upload reference names.
func avdbRevision(t *testing.T, ref string) string {
	t.Helper()
	parts, ok := artworkkey.ParseAvatarKey(strings.TrimPrefix(ref, userstore.AvatarUploadPrefix))
	if !ok || parts.Revision == "" {
		t.Fatalf("avatar reference %q is not a versioned avatar key", ref)
	}
	return parts.Revision
}

func avdbFiles(userID int, profileID, revision string) []string {
	return []string{
		artworkkey.AvatarKey(userID, profileID, revision, "original"),
		artworkkey.AvatarKey(userID, profileID, revision, "w256"),
	}
}

func avdbPrefix(userID int, profileID string) string {
	return "profile-avatars/" + strconv.Itoa(userID) + "/" + profileID + "/"
}

func avdbAccountPrefix(userID int) string { return "profile-avatars/" + strconv.Itoa(userID) + "/" }

func (s *avdbStore) wantFiles(t *testing.T, label string, keys []string, present bool) {
	t.Helper()
	for _, key := range keys {
		if _, ok := s.body(key); ok != present {
			t.Errorf("%s: %s present = %v, want %v", label, key, ok, present)
		}
	}
}

type avdbResult struct {
	view ProfileView
	err  error
}

// avdbGo runs f on its own goroutine.
func avdbGo(f func() (ProfileView, error)) <-chan avdbResult {
	ch := make(chan avdbResult, 1)
	go func() {
		view, err := f()
		ch <- avdbResult{view, err}
	}()
	return ch
}

func avdbWait(t *testing.T, what string, ch <-chan avdbResult) avdbResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not finish", what)
		return avdbResult{}
	}
}

// avdbStillWaiting fails when ch has a result: the call should be waiting on
// the lock another holder still has.
func avdbStillWaiting(t *testing.T, what string, ch <-chan avdbResult) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("%s finished (err %v) while another write held the account's lock", what, r.err)
	case <-time.After(300 * time.Millisecond):
	}
}

func requireBusy(t *testing.T, what string, err error) {
	t.Helper()
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.Status != http.StatusServiceUnavailable || apiErr.RetryAfter != 30 || apiErr.Code != "service_unavailable" {
		t.Fatalf("%s: err = %v, want the 503 busy error with Retry-After 30", what, err)
	}
}

func requireStatus(t *testing.T, what string, err error, status int) {
	t.Helper()
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.Status != status {
		t.Fatalf("%s: err = %v, want status %d", what, err, status)
	}
}

func avdbCtx(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

// --- tests ---

// Avatar writers on one account run one after the other: a clear never lands
// between an upload's files and its reference, and an upload never lands
// inside a clear.
func TestAvatarWritersSerializeDB(t *testing.T) {
	t.Run("a clear waits for an upload", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 0)
		uid := w.account("serial-a", "main", "kid")
		ctx := avdbCtx(t, 30*time.Second)

		gate := w.store.gate(t, "U1", "put-done", 2)
		upload := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "U1", uid, "kid", 1) })
		gate.waitReached(t)
		cleared := avdbGo(func() (ProfileView, error) { return w.clear(ctx, "C1", uid, "kid") })
		avdbStillWaiting(t, "the clear", cleared)
		gate.open()

		if r := avdbWait(t, "the upload", upload); r.err != nil {
			t.Fatalf("upload: %v", r.err)
		}
		if r := avdbWait(t, "the clear", cleared); r.err != nil {
			t.Fatalf("clear: %v", r.err)
		}
		if profile := w.profile(uid, "kid"); profile == nil || profile.Avatar != "" {
			t.Errorf("profile after the clear = %+v, want an empty avatar", profile)
		}
		if keys := w.store.under(avdbPrefix(uid, "kid")); len(keys) != 0 {
			t.Errorf("files left after the clear: %v", keys)
		}
	})

	t.Run("an upload waits for a clear", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 0)
		uid := w.account("serial-b", "main", "kid")
		ctx := avdbCtx(t, 30*time.Second)
		if _, err := w.upload(ctx, "seed", uid, "kid", 1); err != nil {
			t.Fatal(err)
		}

		gate := w.store.gate(t, "C1", "delete", 1)
		cleared := avdbGo(func() (ProfileView, error) { return w.clear(ctx, "C1", uid, "kid") })
		gate.waitReached(t)
		upload := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "U1", uid, "kid", 2) })
		avdbStillWaiting(t, "the upload", upload)
		gate.open()

		if r := avdbWait(t, "the clear", cleared); r.err != nil {
			t.Fatalf("clear: %v", r.err)
		}
		r := avdbWait(t, "the upload", upload)
		if r.err != nil {
			t.Fatalf("upload: %v", r.err)
		}
		revision := avdbRevision(t, r.view.Avatar)
		if profile := w.profile(uid, "kid"); profile == nil || avdbRevision(t, profile.Avatar) != revision {
			t.Errorf("profile after the upload = %+v, want the upload's reference", profile)
		}
		w.store.wantFiles(t, "the upload's files", avdbFiles(uid, "kid", revision), true)
	})

	// A write that cannot take the lock in time answers the retryable 503 and
	// changes nothing.
	t.Run("busy", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 300*time.Millisecond)
		uid := w.account("serial-busy", "main", "kid")
		ctx := avdbCtx(t, 30*time.Second)
		if _, err := w.upload(ctx, "seed", uid, "kid", 1); err != nil {
			t.Fatal(err)
		}

		gate := w.store.gate(t, "U1", "put-done", 2)
		holder := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "U1", uid, "kid", 2) })
		gate.waitReached(t)
		profileBefore := w.profile(uid, "kid")
		keysBefore := w.store.under(avdbPrefix(uid, "kid"))

		_, err := w.clear(ctx, "C1", uid, "kid")
		requireBusy(t, "clear", err)
		requireBusy(t, "profile update setting the avatar", w.setPreset(ctx, "P1", uid, "kid"))
		requireBusy(t, "profile delete", w.deleteProfile(ctx, "D1", false, uid, "kid"))

		if got := w.profile(uid, "kid"); !reflect.DeepEqual(got, profileBefore) {
			t.Errorf("profile changed: %+v, was %+v", got, profileBefore)
		}
		if got := w.store.under(avdbPrefix(uid, "kid")); !slices.Equal(got, keysBefore) {
			t.Errorf("files changed: %v, were %v", got, keysBefore)
		}
		gate.open()
		if r := avdbWait(t, "the holder", holder); r.err != nil {
			t.Fatalf("holder: %v", r.err)
		}
	})
}

// A profile save that leaves the avatar as it is writes no avatar, so it takes
// no lock: the web editor sends avatar with every save, and an upload on
// another profile of the account must not make that save answer 503.
func TestUnchangedAvatarSaveTakesNoLockDB(t *testing.T) {
	// The stored avatar in its canonical form, and as the bare preset an older
	// build stored, which the editor sends back as its preset: reference.
	for _, stored := range []string{"preset:avatar-1", "avatar-1"} {
		t.Run(stored, func(t *testing.T) {
			w := newAvdbEnv(t).world("postgres", 4, 300*time.Millisecond)
			uid := w.account("serial-same", "main", "kid")
			ctx := avdbCtx(t, 30*time.Second)
			store, err := w.inner.ForUser(ctx, uid)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateProfile(ctx, "kid", userstore.UpdateProfileInput{Avatar: &stored}); err != nil {
				t.Fatal(err)
			}

			gate := w.store.gate(t, "U1", "put-done", 2)
			holder := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "U1", uid, "main", 1) })
			gate.waitReached(t)
			renamed := "Kid renamed"
			if _, err := w.h.UpdateProfile(w.adminCtx(ctx, "P1", false), ProfileUpdateCommand{
				UserID: uid, ProfileID: "kid", AccountAdmin: true,
				Request: ProfileUpdateRequest{Name: &renamed, Avatar: new("preset:avatar-1")},
			}); err != nil {
				t.Fatalf("a save with the avatar unchanged, while an upload held the lock: %v", err)
			}
			if profile := w.profile(uid, "kid"); profile == nil || profile.Name != renamed || profile.Avatar != stored {
				t.Errorf("profile after the save = %+v, want the new name and the stored avatar %q", profile, stored)
			}
			gate.open()
			if r := avdbWait(t, "the holder", holder); r.err != nil {
				t.Fatalf("holder: %v", r.err)
			}
		})
	}
}

// Every avatar write finishes on a pool of one connection: the lock's own
// connection carries the avatar's SQL, so nothing waits for a second one. The
// notification purge and the recommendation worker's call run after release.
func TestAvatarWritesUseOneConnectionDB(t *testing.T) {
	for _, backend := range []string{"postgres", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			env := newAvdbEnv(t)
			w := env.world(backend, 1, 0)
			uid := w.account("oneconn", "main", "kid")

			step := func(name string, fn func(ctx context.Context) error) {
				t.Helper()
				if err := fn(avdbCtx(t, 5*time.Second)); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}

			step("upload", func(ctx context.Context) error { _, err := w.upload(ctx, "U1", uid, "kid", 1); return err })
			step("clear", func(ctx context.Context) error { _, err := w.clear(ctx, "C1", uid, "kid"); return err })
			step("upload again", func(ctx context.Context) error { _, err := w.upload(ctx, "U1", uid, "kid", 2); return err })

			step("profile update setting the avatar and a scope field", func(ctx context.Context) error {
				_, err := w.h.UpdateProfile(w.adminCtx(ctx, "P1", false), ProfileUpdateCommand{
					UserID: uid, ProfileID: "kid", AccountAdmin: true,
					Request: ProfileUpdateRequest{Avatar: new("preset:avatar-1"), RequireAdvisoryAge: new(true)},
				})
				return err
			})
			if got := w.notifier.calls.Load(); got != 1 {
				t.Errorf("recommendation worker calls = %d, want 1", got)
			}
			if err := w.notifier.err.Load(); err != nil {
				t.Errorf("the recommendation worker's call failed on the shared pool: %v", *err)
			}

			// A profile delete under an admin audit context: the purge of the
			// profile's notification state runs, on either backend.
			if err := notifications.NewPreferencesRepository(env.observer).Upsert(t.Context(), notifications.Preferences{UserID: uid, ProfileID: "kid", Enabled: false}); err != nil {
				t.Fatal(err)
			}
			step("profile delete", func(ctx context.Context) error { return w.deleteProfile(ctx, "D1", true, uid, "kid") })
			var left int
			if err := env.observer.QueryRow(t.Context(), `SELECT count(*) FROM notification_preferences WHERE user_id = $1 AND profile_id = 'kid'`, uid).Scan(&left); err != nil {
				t.Fatal(err)
			}
			if left != 0 {
				t.Errorf("the notification purge left %d preference rows", left)
			}
			if p := w.profile(uid, "kid"); p != nil {
				t.Errorf("profile kid still exists: %+v", p)
			}

			// A second upload that waits for a held first finishes once the
			// first lets go.
			ctx := avdbCtx(t, 5*time.Second)
			gate := w.store.gate(t, "H1", "put-done", 2)
			first := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "H1", uid, "main", 1) })
			gate.waitReached(t)
			second := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "H2", uid, "main", 2) })
			avdbStillWaiting(t, "the second upload", second)
			gate.open()
			if r := avdbWait(t, "the first upload", first); r.err != nil {
				t.Fatalf("first upload: %v", r.err)
			}
			if r := avdbWait(t, "the second upload", second); r.err != nil {
				t.Fatalf("second upload: %v", r.err)
			}

			step("account delete", func(ctx context.Context) error { return w.deleteAccount(ctx, "A1", uid) })
			if env.accountExists(uid) {
				t.Error("the account still exists")
			}
			if keys := w.store.under(avdbAccountPrefix(uid)); len(keys) != 0 {
				t.Errorf("avatar files left after the account delete: %v", keys)
			}
		})
	}
}

// A holder whose lock dies mid-write leaves nothing a later holder cannot
// trust: it writes no reference, deletes no file, and marks no version.
//
//nolint:funlen // One table of the six lock-death schedules over one shared fixture.
func TestAvatarLockDeathDB(t *testing.T) {
	// (a) and (b): the lock dies after the files are stored, before the
	// reference is written. On Postgres the reference write fails on the dead
	// session; on SQLite the lock check before it does.
	for _, backend := range []string{"postgres", "sqlite"} {
		t.Run("lock dies before the reference write on "+backend, func(t *testing.T) {
			w := newAvdbEnv(t).world(backend, 4, 0)
			uid := w.account("death-ab", "main")
			ctx := avdbCtx(t, 30*time.Second)

			gate := w.store.gate(t, "H1", "put-done", 2)
			first := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "H1", uid, "main", 1) })
			gate.waitReached(t)
			w.endLockBackend(uid)
			second, err := w.upload(ctx, "H2", uid, "main", 2)
			if err != nil {
				t.Fatalf("second holder: %v", err)
			}
			gate.open()

			if r := avdbWait(t, "the first holder", first); r.err == nil {
				t.Error("the first holder answered success after its lock died")
			}
			revision := avdbRevision(t, second.Avatar)
			if profile := w.profile(uid, "main"); profile == nil || profile.Avatar != second.Avatar {
				t.Errorf("profile after both holders = %+v, want the second holder's reference %q", profile, second.Avatar)
			}
			w.store.wantFiles(t, "the second holder's files", avdbFiles(uid, "main", revision), true)
		})
	}

	// (c): the holder that lost its lock between its read of the database time
	// and its listing deletes nothing and marks nothing, and the version a
	// stale marker named survives the next holder's pass.
	t.Run("lock dies before the pass lists", func(t *testing.T) {
		env := newAvdbEnv(t)
		w := env.world("postgres", 4, 0)
		uid := w.account("death-c", "main")
		ctx := avdbCtx(t, 30*time.Second)
		prefix := strings.TrimSuffix(avdbPrefix(uid, "main"), "/")

		seed, err := w.upload(ctx, "seed", uid, "main", 1)
		if err != nil {
			t.Fatal(err)
		}
		revA := avdbRevision(t, seed.Avatar)
		stale := env.dbNow().Add(-90 * time.Hour).UTC()
		if err := w.store.Put(ctx, prefix+"/retired/"+revA, []byte(stale.Format(time.RFC3339))); err != nil {
			t.Fatal(err)
		}

		gate := w.store.gate(t, "H1", "list", 1)
		first := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "H1", uid, "main", 2) })
		gate.waitReached(t)
		w.endLockBackend(uid)
		started := env.dbNow()
		second, err := w.upload(ctx, "H2", uid, "main", 3)
		if err != nil {
			t.Fatalf("second holder: %v", err)
		}
		gate.open()
		avdbWait(t, "the first holder", first)

		revM := avdbRevision(t, second.Avatar)
		if profile := w.profile(uid, "main"); profile == nil || profile.Avatar != second.Avatar {
			t.Errorf("profile = %+v, want the second holder's reference", profile)
		}
		w.store.wantFiles(t, "the second holder's files", avdbFiles(uid, "main", revM), true)
		w.store.wantFiles(t, "the first version's files", avdbFiles(uid, "main", revA), true)
		if _, ok := w.store.body(prefix + "/retired/" + revM); ok {
			t.Error("a marker names the current version")
		}
		body, ok := w.store.body(prefix + "/retired/" + revA)
		at, err := time.Parse(time.RFC3339, body)
		if !ok || err != nil || at.Add(2*time.Second).Before(started) {
			t.Errorf("marker of the first version = %q (present %v, parse %v), want the second holder's pass time (after %s)", body, ok, err, started.UTC().Format(time.RFC3339))
		}
	})

	// (d): the lock dies at the upload's first delete, an account delete then
	// completes, and the upload writes nothing.
	t.Run("lock dies before the first marker delete", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 0)
		uid := w.account("death-d", "main")
		ctx := avdbCtx(t, 30*time.Second)

		gate := w.store.gate(t, "H1", "delete", 1)
		first := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "H1", uid, "main", 1) })
		gate.waitReached(t)
		w.endLockBackend(uid)
		if err := w.deleteAccount(ctx, "A1", uid); err != nil {
			t.Fatalf("account delete: %v", err)
		}
		gate.open()

		requireBusy(t, "the upload", avdbWait(t, "the upload", first).err)
		if keys := w.store.under(avdbAccountPrefix(uid)); len(keys) != 0 {
			t.Errorf("files exist for the deleted account: %v", keys)
		}
	})

	// (e): the lock dies while the account delete is between taking it and
	// running; the delete fails and deletes no file.
	t.Run("lock dies before the account delete", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 0)
		uid := w.account("death-e", "main")
		ctx := avdbCtx(t, 30*time.Second)
		seed, err := w.upload(ctx, "seed", uid, "main", 1)
		if err != nil {
			t.Fatal(err)
		}
		files := avdbFiles(uid, "main", avdbRevision(t, seed.Avatar))

		repo := &avdbBlockingRepo{UserRepository: auth.NewUserRepository(w.pool), reached: make(chan struct{}), release: make(chan struct{})}
		t.Cleanup(repo.open)
		admin := NewAdminHandler(repo, w.pool, w.provider)
		admin.ProfileAvatars = w.h
		admin.ArtworkStore = blobstoretest.New()
		deleted := make(chan error, 1)
		go func() { deleted <- admin.DeleteAdminAccount(w.adminCtx(ctx, "A1", false), uid, -1, 0) }()
		select {
		case <-repo.reached:
		case <-time.After(20 * time.Second):
			t.Fatal("the account delete never reached its transaction")
		}
		w.endLockBackend(uid)
		repo.open()

		select {
		case err := <-deleted:
			if err == nil {
				t.Error("the account delete answered success after its lock died")
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the account delete did not finish")
		}
		if !w.env.accountExists(uid) {
			t.Error("the account was deleted")
		}
		w.store.wantFiles(t, "the account's files", files, true)
	})

	// (f): the lock dies after the clear listed its files and before it
	// deleted them; the clear deletes nothing, and a later upload's files and
	// the cleared version's both stand.
	t.Run("lock dies before the removal deletes", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 0)
		uid := w.account("death-f", "main")
		ctx := avdbCtx(t, 30*time.Second)
		seed, err := w.upload(ctx, "seed", uid, "main", 1)
		if err != nil {
			t.Fatal(err)
		}
		filesA := avdbFiles(uid, "main", avdbRevision(t, seed.Avatar))

		gate := w.store.gate(t, "H1", "delete", 1)
		first := avdbGo(func() (ProfileView, error) { return w.clear(ctx, "H1", uid, "main") })
		gate.waitReached(t)
		w.endLockBackend(uid)
		second, err := w.upload(ctx, "H2", uid, "main", 2)
		if err != nil {
			t.Fatalf("second holder: %v", err)
		}
		gate.open()
		avdbWait(t, "the clear", first)

		if profile := w.profile(uid, "main"); profile == nil || profile.Avatar != second.Avatar {
			t.Errorf("profile = %+v, want the second holder's reference", profile)
		}
		w.store.wantFiles(t, "the cleared version's files", filesA, true)
		w.store.wantFiles(t, "the second holder's files", avdbFiles(uid, "main", avdbRevision(t, second.Avatar)), true)
	})
}

// A write queued at a held mutation fence runs its lock check after the fence
// opens: an upload whose lock died during the wait writes no file and answers
// the retryable 503.
func TestAvatarPutQueuedAtFenceLockDeathDB(t *testing.T) {
	w := newAvdbEnv(t).world("postgres", 4, 0)
	uid := w.account("death-fence", "main")
	ctx := avdbCtx(t, 30*time.Second)
	fenced := blobstore.WithMutationFence(w.store)
	w.h.Avatars = profileavatar.New(profileavatar.Config{Store: fenced, DB: w.pool, Users: w.provider, HeldBound: 20 * time.Second})

	// The upload stops inside its marker delete, which holds the fence's
	// request slot. A storage transition's fence queues behind it, then takes
	// the fence once the delete finishes, ahead of the upload's first file.
	gate := w.store.gate(t, "H1", "delete", 1)
	upload := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "H1", uid, "main", 1) })
	gate.waitReached(t)
	type fence struct {
		resume func()
		err    error
	}
	fenceTaken := make(chan fence, 1)
	go func() {
		resume, err := blobstore.PauseMutations(ctx, fenced)
		fenceTaken <- fence{resume, err}
	}()
	select {
	case f := <-fenceTaken:
		t.Fatalf("the fence was taken while a write was in flight: %v", f.err)
	case <-time.After(300 * time.Millisecond):
	}
	gate.open()
	var f fence
	select {
	case f = <-fenceTaken:
	case <-time.After(20 * time.Second):
		t.Fatal("the fence was never taken")
	}
	if f.err != nil {
		t.Fatal(f.err)
	}
	t.Cleanup(f.resume)

	// The upload's first file now waits at the held fence. Its lock dies there.
	avdbStillWaiting(t, "the upload", upload)
	w.endLockBackend(uid)
	f.resume()

	err := avdbWait(t, "the upload", upload).err
	if keys := w.store.under(avdbAccountPrefix(uid)); len(keys) != 0 {
		t.Errorf("files written after the lock died: %v", keys)
	}
	if profile := w.profile(uid, "main"); profile == nil || profile.Avatar != "" {
		t.Errorf("profile after the failed upload = %+v, want an empty avatar", profile)
	}
	requireBusy(t, "the upload", err)
}

// avdbBlockingBus is an event bus whose publish stalls until opened, as a stalled
// Redis does. Like the production bus it ignores the caller's deadline.
type avdbBlockingBus struct {
	stall   atomic.Bool
	reached chan struct{}
	release chan struct{}
	once    sync.Once
	opened  sync.Once
}

func (b *avdbBlockingBus) Publish(context.Context, string, cache.Event) error {
	if b.stall.Load() {
		b.once.Do(func() { close(b.reached) })
		<-b.release
	}
	return nil
}

func (*avdbBlockingBus) Subscribe(context.Context, string, cache.EventHandler) error { return nil }
func (*avdbBlockingBus) Close() error                                                { return nil }
func (b *avdbBlockingBus) open()                                                     { b.opened.Do(func() { close(b.release) }) }

// The settings events of a profile update that sets the avatar go out after the
// account's avatar lock is released, so a stalled event bus does not keep
// another avatar writer waiting for it. The events are the ones the same
// update publishes without an avatar, in the same order.
func TestAvatarProfileUpdateEventsFollowTheLockDB(t *testing.T) {
	w := newAvdbEnv(t).world("postgres", 4, 300*time.Millisecond)
	uid := w.account("events", "main", "kid", "kid2")
	ctx := avdbCtx(t, 30*time.Second)
	bus := &avdbBlockingBus{reached: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(bus.open)
	hub := evt.NewHub("test", bus)
	w.h.EventsHub = hub
	published, unsubscribe := hub.Subscribe()
	t.Cleanup(unsubscribe)

	update := func(holder, profileID string, avatar *string) error {
		_, err := w.h.UpdateProfile(w.adminCtx(ctx, holder, false), ProfileUpdateCommand{
			UserID: uid, ProfileID: profileID, AccountAdmin: true,
			Request: ProfileUpdateRequest{Avatar: avatar, AutoSkipIntro: new(true), AutoSkipCredits: new(true)},
		})
		return err
	}
	// settingsEvents drains what the hub has published to its subscribers: the
	// scope and key of each event, in order.
	settingsEvents := func(profileID string) []string {
		t.Helper()
		var got []string
		for {
			select {
			case env := <-published:
				var payload struct{ Key, Scope string }
				if err := json.Unmarshal(env.Data, &payload); err != nil {
					t.Fatalf("event data %s: %v", env.Data, err)
				}
				if env.Channel != evt.ChannelUserSettings || env.ProfileID != profileID {
					t.Fatalf("event %+v is not a settings event of profile %s", env, profileID)
				}
				got = append(got, payload.Scope+"/"+payload.Key)
			default:
				return got
			}
		}
	}

	if err := update("R1", "kid2", nil); err != nil {
		t.Fatalf("update without an avatar: %v", err)
	}
	want := settingsEvents("kid2")
	if len(want) == 0 {
		t.Fatal("an update without an avatar published no settings events")
	}

	bus.stall.Store(true)
	first := avdbGo(func() (ProfileView, error) { return ProfileView{}, update("P1", "kid", new("preset:avatar-1")) })
	select {
	case <-bus.reached:
	case <-time.After(20 * time.Second):
		t.Fatal("the update never reached its event publish")
	}
	if r := avdbWait(t, "the clear", avdbGo(func() (ProfileView, error) { return w.clear(ctx, "C1", uid, "main") })); r.err != nil {
		t.Fatalf("clear while the update's event publish was stalled: %v", r.err)
	}
	bus.open()
	if r := avdbWait(t, "the update", first); r.err != nil {
		t.Fatalf("update with an avatar: %v", r.err)
	}
	if got := settingsEvents("kid"); !slices.Equal(got, want) {
		t.Errorf("the update with an avatar published %v, want %v", got, want)
	}
}

// avdbBlockingRepo is the account repository with its session-bound delete
// held back until the test opens it.
type avdbBlockingRepo struct {
	*auth.UserRepository
	reached chan struct{}
	release chan struct{}
	once    sync.Once
	opened  sync.Once
}

func (r *avdbBlockingRepo) open() { r.opened.Do(func() { close(r.release) }) }

func (r *avdbBlockingRepo) MutateAdminAccountIn(ctx context.Context, session pglock.Session, id int, revision int64, input *models.UpdateUserInput, validate func(*models.User, pgx.Tx) (bool, error)) (auth.AdminUserSnapshot, error) {
	r.once.Do(func() { close(r.reached) })
	<-r.release
	return r.UserRepository.MutateAdminAccountIn(ctx, session, id, revision, input, validate)
}

// An account delete and an upload on the same account never overlap: the
// upload that waited for the delete finds the account gone and writes nothing.
func TestAccountDeleteAgainstAvatarUploadDB(t *testing.T) {
	for _, backend := range []string{"postgres", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			w := newAvdbEnv(t).world(backend, 4, 0)
			uid := w.account("delete-upload", "main")
			ctx := avdbCtx(t, 30*time.Second)

			repo := &avdbBlockingRepo{UserRepository: auth.NewUserRepository(w.pool), reached: make(chan struct{}), release: make(chan struct{})}
			t.Cleanup(repo.open)
			admin := NewAdminHandler(repo, w.pool, w.provider)
			admin.ProfileAvatars = w.h
			admin.ArtworkStore = blobstoretest.New()
			deleted := make(chan error, 1)
			go func() { deleted <- admin.DeleteAdminAccount(w.adminCtx(ctx, "A1", false), uid, -1, 0) }()
			select {
			case <-repo.reached:
			case <-time.After(20 * time.Second):
				t.Fatal("the account delete never reached its transaction")
			}
			upload := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "U1", uid, "main", 1) })
			avdbStillWaiting(t, "the upload", upload)
			repo.open()

			if err := <-deleted; err != nil {
				t.Fatalf("account delete: %v", err)
			}
			requireStatus(t, "the upload", avdbWait(t, "the upload", upload).err, http.StatusNotFound)
			if keys := w.store.under(avdbAccountPrefix(uid)); len(keys) != 0 {
				t.Errorf("files exist for the deleted account: %v", keys)
			}
		})
	}

	// An upload that holds the lock past the delete's wait makes the delete
	// answer the retryable 503, and the account stays.
	t.Run("busy", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 300*time.Millisecond)
		uid := w.account("delete-busy", "main")
		ctx := avdbCtx(t, 30*time.Second)

		gate := w.store.gate(t, "U1", "put-done", 2)
		upload := avdbGo(func() (ProfileView, error) { return w.upload(ctx, "U1", uid, "main", 1) })
		gate.waitReached(t)
		requireBusy(t, "account delete", w.deleteAccount(ctx, "A1", uid))
		if !w.env.accountExists(uid) {
			t.Error("the account was deleted")
		}
		gate.open()
		if r := avdbWait(t, "the upload", upload); r.err != nil {
			t.Fatalf("upload: %v", r.err)
		}
	})
}

// A profile or account delete runs to its end however long it waits: the
// avatar lock's hold bound starts after the delete, for the file removal.
// Another transaction holds what each delete needs for longer than the bound,
// as an import into the account does for a profile delete and a restore into
// it does for an account delete.
func TestAvatarDeletesOutlastTheHoldBoundDB(t *testing.T) {
	const bound = 100 * time.Millisecond
	for _, tc := range []struct {
		name  string
		hold  func(ctx context.Context, tx pgx.Tx, uid int) error
		del   func(ctx context.Context, w *avdbWorld, uid int) error
		gone  func(w *avdbWorld, uid int) bool
		files func(uid int) string
	}{
		{
			name: "profile delete",
			hold: func(ctx context.Context, tx pgx.Tx, uid int) error { return pgstore.LockAccountForImport(ctx, tx, uid) },
			del: func(ctx context.Context, w *avdbWorld, uid int) error {
				return w.deleteProfile(ctx, "D1", false, uid, "kid")
			},
			gone:  func(w *avdbWorld, uid int) bool { return w.profile(uid, "kid") == nil },
			files: func(uid int) string { return avdbPrefix(uid, "kid") },
		},
		{
			name: "account delete",
			hold: func(ctx context.Context, tx pgx.Tx, uid int) error {
				_, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR KEY SHARE`, uid)
				return err
			},
			del:   func(ctx context.Context, w *avdbWorld, uid int) error { return w.deleteAccount(ctx, "A1", uid) },
			gone:  func(w *avdbWorld, uid int) bool { return !w.env.accountExists(uid) },
			files: avdbAccountPrefix,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAvdbEnv(t).world("postgres", 4, 0)
			w.h.Avatars = profileavatar.New(profileavatar.Config{Store: w.store, DB: w.pool, Users: w.provider, HeldBound: bound})
			uid := w.account("slow-delete", "main", "kid")
			ctx := avdbCtx(t, 30*time.Second)
			if _, err := w.upload(ctx, "seed", uid, "kid", 1); err != nil {
				t.Fatal(err)
			}

			pid, release := w.env.holdInTx(func(ctx context.Context, tx pgx.Tx) error { return tc.hold(ctx, tx, uid) })
			deleted := avdbGo(func() (ProfileView, error) { return ProfileView{}, tc.del(ctx, w, uid) })
			w.env.waitBlockedBy(pid)
			select {
			case r := <-deleted:
				t.Fatalf("the %s ended (err %v) while it waited longer than the hold bound", tc.name, r.err)
			case <-time.After(3 * bound):
			}
			release()

			if r := avdbWait(t, "the "+tc.name, deleted); r.err != nil {
				t.Fatalf("%s: %v", tc.name, r.err)
			}
			if !tc.gone(w, uid) {
				t.Errorf("the %s left its row", tc.name)
			}
			if keys := w.store.under(tc.files(uid)); len(keys) != 0 {
				t.Errorf("files left after the %s: %v", tc.name, keys)
			}
		})
	}
}

// avdbLogs collects log lines.
type avdbLogs struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *avdbLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *avdbLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Every avatar file goes at once with the write that retires it, and none goes
// with a write that did not commit.
//
//nolint:funlen // One subtest per removal route over one shared fixture.
func TestAvatarRemovalAtOnceDB(t *testing.T) {
	// seed gives a profile two uploaded versions, then points it at a preset
	// without removing their files, as a store that lost a removal would be.
	seed := func(t *testing.T, w *avdbWorld, uid int, profileID string) {
		t.Helper()
		ctx := avdbCtx(t, 30*time.Second)
		for shade := uint8(1); shade <= 2; shade++ {
			if _, err := w.upload(ctx, "seed", uid, profileID, shade); err != nil {
				t.Fatal(err)
			}
		}
		store, err := w.inner.ForUser(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateProfile(ctx, profileID, userstore.UpdateProfileInput{Avatar: new("preset:avatar-1")}); err != nil {
			t.Fatal(err)
		}
		if keys := w.store.under(avdbPrefix(uid, profileID)); len(keys) < 4 {
			t.Fatalf("seeded files = %v, want both versions", keys)
		}
	}

	t.Run("profile delete removes every file", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 0)
		uid := w.account("removal-a", "main", "kid")
		seed(t, w, uid, "kid")
		if err := w.deleteProfile(avdbCtx(t, 30*time.Second), "D1", false, uid, "kid"); err != nil {
			t.Fatal(err)
		}
		if keys := w.store.under(avdbPrefix(uid, "kid")); len(keys) != 0 {
			t.Errorf("files left after the profile delete: %v", keys)
		}
	})

	t.Run("clear on a preset keeps the preset and removes the files", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 0)
		uid := w.account("removal-b", "main", "kid")
		seed(t, w, uid, "kid")
		if _, err := w.clear(avdbCtx(t, 30*time.Second), "C1", uid, "kid"); err != nil {
			t.Fatal(err)
		}
		if profile := w.profile(uid, "kid"); profile == nil || profile.Avatar != "preset:avatar-1" {
			t.Errorf("profile after the clear = %+v, want the preset kept", profile)
		}
		if keys := w.store.under(avdbPrefix(uid, "kid")); len(keys) != 0 {
			t.Errorf("files left after the clear: %v", keys)
		}
	})

	t.Run("a preset switch removes every file", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 0)
		uid := w.account("removal-c", "main", "kid")
		ctx := avdbCtx(t, 30*time.Second)
		for shade := uint8(1); shade <= 2; shade++ {
			if _, err := w.upload(ctx, "seed", uid, "kid", shade); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.setPreset(ctx, "P1", uid, "kid"); err != nil {
			t.Fatal(err)
		}
		// The old client sends avatar-1. The profile ID "kid" maps to the horse.
		if profile := w.profile(uid, "kid"); profile == nil || profile.Avatar != "preset:farm-horse" {
			t.Errorf("profile after the switch = %+v, want preset:farm-horse", profile)
		}
		if keys := w.store.under(avdbPrefix(uid, "kid")); len(keys) != 0 {
			t.Errorf("files left after the switch: %v", keys)
		}
	})

	t.Run("a profile delete whose removal fails still succeeds", func(t *testing.T) {
		logs := &avdbLogs{}
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
		t.Cleanup(func() { slog.SetDefault(previous) })

		w := newAvdbEnv(t).world("postgres", 4, 0)
		uid := w.account("removal-d", "main", "kid")
		seed(t, w, uid, "kid")
		w.store.failDeleteChecked.Store(true)
		if err := w.deleteProfile(avdbCtx(t, 30*time.Second), "D1", false, uid, "kid"); err != nil {
			t.Fatalf("profile delete: %v", err)
		}
		if profile := w.profile(uid, "kid"); profile != nil {
			t.Errorf("profile still exists: %+v", profile)
		}
		if !strings.Contains(logs.String(), "removing avatar files failed") {
			t.Errorf("no warning logged for the failed removal; logs: %q", logs.String())
		}
	})

	t.Run("an account delete refused for a stale revision keeps every avatar", func(t *testing.T) {
		w := newAvdbEnv(t).world("postgres", 4, 0)
		uid := w.account("removal-e", "main", "kid")
		ctx := avdbCtx(t, 30*time.Second)
		for _, profileID := range []string{"main", "kid"} {
			if _, err := w.upload(ctx, "seed", uid, profileID, 1); err != nil {
				t.Fatal(err)
			}
		}
		before := w.store.under(avdbAccountPrefix(uid))

		err := w.admin.DeleteAdminAccount(w.adminCtx(ctx, "A1", false), uid, 99999, 0)
		if !errors.Is(err, auth.ErrAdminUserRevision) {
			t.Fatalf("account delete = %v, want the stale revision refusal", err)
		}
		if !w.env.accountExists(uid) {
			t.Error("the account was deleted")
		}
		if got := w.store.under(avdbAccountPrefix(uid)); !slices.Equal(got, before) {
			t.Errorf("avatar files changed: %v, were %v", got, before)
		}
	})
}
