package handlers

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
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
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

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

// Every avatar file goes at once with the write that retires it, and none goes
// with a write that did not commit.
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
