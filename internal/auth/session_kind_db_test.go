package auth

import (
	"context"
	"crypto/rand"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestActiveSessionKindDB: the per-request session lookup says whether
// another app's key opened the session, and nothing else carries that kind.
// A session opened with a key enrolled through a grant carries
// SessionKindGrantedApp; a session the person's own device key opened, a
// password session, a device signed in by code and a demo session carry
// none; a session
// naming a device key whose row is missing carries it, failing closed.
// Catches the join or its predicate drifting from ReadSessionOrigin, which
// would let another app's session through every refused operation, or
// refuse the person's own devices.
func TestActiveSessionKindDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	name := "sessionkind-" + uuid.NewString()[:8]
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role, permissions)
		VALUES ($1, $2, 'x', 'user', '{}') RETURNING id`, name, name+"@example.test").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	var sessions []string
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		_, _ = pool.Exec(cleanup, `DELETE FROM auth_sessions WHERE id = ANY($1)`, sessions)
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id = $1`, userID)
	})
	key := func(enrolledVia string) string {
		t.Helper()
		publicKey := make([]byte, 32)
		if _, err := rand.Read(publicKey); err != nil {
			t.Fatal(err)
		}
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO auth_device_keys (id, user_id, public_key, key_id, kind, name, enrolled_via)
			VALUES ($1::uuid, $2, $3, $4, 'app', 'app', $5)`, id, userID, publicKey, "key-"+id, enrolledVia); err != nil {
			t.Fatal(err)
		}
		return id
	}
	session := func(openedVia string, deviceKey *string) string {
		t.Helper()
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO auth_sessions (id, user_id, device_name, expires_at, opened_via, device_key_id)
			VALUES ($1, $2, 'test', $3, $4, $5::uuid)`, id, userID, time.Now().Add(time.Hour), openedVia, deviceKey); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, id)
		return id
	}
	grant, own := key(models.AppKeyEnrolledGrant), key(models.AppKeyEnrolledSession)
	// The reference to a key cascades, so a session naming a missing row
	// can only be written with the foreign key checks off.
	missing := uuid.NewString()
	dangling := uuid.NewString()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(ctx, `SET session_replication_role = replica`)
	if err == nil {
		_, err = conn.Exec(ctx, `INSERT INTO auth_sessions (id, user_id, device_name, expires_at, opened_via, device_key_id)
			VALUES ($1, $2, 'test', $3, 'app_key', $4::uuid)`, dangling, userID, time.Now().Add(time.Hour), missing)
		sessions = append(sessions, dangling)
		_, _ = conn.Exec(ctx, `RESET session_replication_role`)
	}
	conn.Release()
	if err != nil {
		t.Fatalf("writing a session that names a missing key: %v", err)
	}

	repo := NewSessionRepository(pool)
	for _, tc := range []struct {
		name    string
		session string
		want    SessionKind
		wantKey string // GrantedAppKeyID, which the PIN check counts by
	}{
		{"another app's key", session(models.SessionOpenedAppKey, &grant), SessionKindGrantedApp, grant},
		{"the person's own device key", session(models.SessionOpenedAppKey, &own), "", ""},
		{"password", session(models.SessionOpenedPassword, nil), "", ""},
		{"device signed in by code", session(models.SessionOpenedDeviceLogin, nil), "", ""},
		{"demo sign-in", session(models.SessionOpenedDemo, nil), "", ""},
		{"key row missing", dangling, SessionKindGrantedApp, missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority, active, err := repo.ActiveSession(ctx, tc.session, userID)
			if err != nil || !active {
				t.Fatalf("active = %v, err = %v", active, err)
			}
			if authority.Kind != tc.want || authority.GrantedAppKeyID != tc.wantKey {
				t.Fatalf("kind = %q, key = %q, want %q, %q", authority.Kind, authority.GrantedAppKeyID, tc.want, tc.wantKey)
			}
		})
	}
}

// TestSessionOpenedViaMatchesSchemaDB: the values the schema accepts for
// auth_sessions.opened_via are exactly the ones the authority table decides
// (everySessionOpenedVia, which also holds "" for none). Catches a kind
// added to the schema or the code alone: a stored kind the code has no rule
// for, or a rule for a kind no row can hold.
func TestSessionOpenedViaMatchesSchemaDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var def string
	if err := pool.QueryRow(t.Context(), `SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conname = 'auth_sessions_opened_via_check' AND conrelid = 'auth_sessions'::regclass`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	schema := []string{""}
	for _, m := range regexp.MustCompile(`'([a-z_]+)'::text`).FindAllStringSubmatch(def, -1) {
		schema = append(schema, m[1])
	}
	code := slices.Clone(everySessionOpenedVia)
	slices.Sort(schema)
	slices.Sort(code)
	if !slices.Equal(schema, code) {
		t.Fatalf("schema accepts %q, the code decides %q", schema, code)
	}
}

// TestLiveSessionsDB: the batched check behind the periodic recheck of open
// media responses answers for many login sessions in one query. A session is
// live for its own account only, and until it is revoked or expires. Catches
// the join dropping the account match, which would keep a response open on
// another account's session id, and the predicate missing a revocation or an
// expiry, which is all that check is for.
func TestLiveSessionsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var users []int
	var sessions []string
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		_, _ = pool.Exec(cleanup, `DELETE FROM auth_sessions WHERE id = ANY($1)`, sessions)
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id = ANY($1)`, users)
	})
	user := func() int {
		t.Helper()
		name := "livesessions-" + uuid.NewString()[:8]
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role, permissions)
			VALUES ($1, $2, 'x', 'user', '{}') RETURNING id`, name, name+"@example.test").Scan(&id); err != nil {
			t.Fatal(err)
		}
		users = append(users, id)
		return id
	}
	session := func(userID int, expires time.Time, revoked bool) string {
		t.Helper()
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO auth_sessions (id, user_id, device_name, expires_at, revoked_at)
			VALUES ($1, $2, 'test', $3, CASE WHEN $4 THEN NOW() END)`, id, userID, expires, revoked); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, id)
		return id
	}
	owner, other := user(), user()
	soon := time.Now().Add(time.Hour)
	signedIn := session(owner, soon, false)
	revoked := session(owner, soon, true)
	expired := session(owner, time.Now().Add(-time.Minute), false)
	othersSession := session(other, soon, false)

	repo := NewSessionRepository(pool)
	live, err := repo.LiveSessions(ctx,
		[]string{signedIn, revoked, expired, othersSession, othersSession, uuid.NewString()},
		[]int{owner, owner, owner, other, owner, owner})
	if err != nil {
		t.Fatal(err)
	}
	if !live[signedIn] || !live[othersSession] {
		t.Fatalf("live = %v, want the two signed-in sessions", live)
	}
	if live[revoked] || live[expired] || len(live) != 2 {
		t.Fatalf("live = %v, want neither the revoked nor the expired session", live)
	}
	// The same session id named with another account is not that account's.
	live, err = repo.LiveSessions(ctx, []string{othersSession}, []int{owner})
	if err != nil || len(live) != 0 {
		t.Fatalf("another account's session = %v, %v; want it not live for this account", live, err)
	}
	if live, err := repo.LiveSessions(ctx, nil, nil); err != nil || len(live) != 0 {
		t.Fatalf("no sessions = %v, %v", live, err)
	}
}
