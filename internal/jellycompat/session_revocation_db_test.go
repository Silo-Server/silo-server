package jellycompat

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestRevokedCompatSessionStaysDeletedPostgres: a replica that still caches
// a compat session after the revoking transaction deleted its row cannot
// write the row back, neither by extending the session nor by storing
// refreshed Silo tokens. Before the revocation both writes update the row.
func TestRevokedCompatSessionStaysDeletedPostgres(t *testing.T) {
	pool, suffix := jellyfin12CompatPool(t)
	ctx := context.Background()
	user, err := auth.NewUserRepository(pool).Create(ctx, models.CreateUserInput{Username: fmt.Sprintf("jfrevoke-%d", suffix),
		Email: fmt.Sprintf("jfrevoke-%d@example.test", suffix), Password: "correct horse battery", Role: models.RoleUser})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user.ID) })
	cipher, err := secret.New([]byte("jellycompat-revoke-test-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	repo := NewSessionRepository(pool, cipher)
	start := time.Now().UTC().Truncate(time.Microsecond)
	now := start
	store := NewPersistentSessionStore(24*time.Hour, func() time.Time { return now }, repo)
	extendToken, refreshToken := fmt.Sprintf("jfrevoke-extend-%d", suffix), fmt.Sprintf("jfrevoke-refresh-%d", suffix)
	// A stored session names its login session through its refresh token.
	bridgedRefresh, err := auth.NewJWTService("jellycompat-revoke-test-secret-0123456789", time.Hour, 24*time.Hour).GenerateRefreshToken(user.ID, models.RoleUser, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{extendToken, refreshToken} {
		if err := store.Put(Session{Token: token, StreamAppUserID: user.ID, PseudoUserID: uuid.New(),
			StreamAppAccessToken: "access", StreamAppRefreshToken: bridgedRefresh, StreamAppTokenExpiry: start.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	setAccess := func(s *Session) error { s.StreamAppAccessToken = "new-access"; return nil }

	// Past half the TTL: Lookup extends both sessions by the database's clock.
	jellyfin12Exec(t, pool, `UPDATE jellycompat_sessions SET expires_at = now() + interval '1 hour' WHERE streamapp_user_id = $1`, user.ID)
	for _, token := range []string{extendToken, refreshToken} {
		if _, err := store.Lookup(ctx, token); err != nil {
			t.Fatalf("live session %s: %v", token, err)
		}
	}
	if err := store.Update(refreshToken, setAccess); err != nil {
		t.Fatalf("storing refreshed tokens on a live session: %v", err)
	}
	stored, err := repo.GetByToken(ctx, refreshToken, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := start.Add(24 * time.Hour); stored.ExpiresAt.Before(want) || stored.ExpiresAt.After(time.Now().Add(24*time.Hour)) || stored.StreamAppAccessToken != "new-access" {
		t.Fatalf("live session row = expires %v access %q, want expires about %v access new-access", stored.ExpiresAt, stored.StreamAppAccessToken, want)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.RevokeSignInsInTransaction(ctx, tx, user.ID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// The store has not evicted the account. Past half the TTL again, so
	// Lookup tries to extend the cached copy.
	now = start.Add(13 * time.Hour)
	if _, err := store.Lookup(ctx, extendToken); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("extending a revoked session = %v, want ErrSessionNotFound", err)
	}
	if err := store.Update(refreshToken, setAccess); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("storing refreshed tokens on a revoked session = %v, want ErrSessionNotFound", err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM jellycompat_sessions WHERE streamapp_user_id = $1`, user.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("revoked account has %d stored compat sessions, want 0", rows)
	}
}

// TestDeletedProfileCompatSessionsEndPostgres: deleting a profile from the
// Postgres user store ends the compat sessions signed in as it, and a lookup
// through a store that already loaded the session refuses it. The account's
// other profile keeps its session.
func TestDeletedProfileCompatSessionsEndPostgres(t *testing.T) {
	pool, suffix := jellyfin12CompatPool(t)
	ctx := context.Background()
	name := fmt.Sprintf("jfprofiledelete-%d", suffix)
	user, err := auth.NewUserRepository(pool).Create(ctx, models.CreateUserInput{Username: name,
		Email: name + "@example.test", Password: "correct horse battery", Role: models.RoleUser})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user.ID) })
	cipher, err := secret.New([]byte("jellycompat-profile-delete-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	bridgedRefresh, err := auth.NewJWTService("jellycompat-profile-delete-secret-0123456789", time.Hour, 24*time.Hour).GenerateRefreshToken(user.ID, models.RoleUser, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	store := NewPersistentSessionStore(24*time.Hour, time.Now, NewSessionRepository(pool, cipher))
	const deletedProfile, keptProfile = "kid", "parent"
	tokens := map[string]string{}
	for _, profileID := range []string{deletedProfile, keptProfile} {
		if err := profiles.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: profileID}); err != nil {
			t.Fatal(err)
		}
		tokens[profileID] = name + "-" + profileID
		if err := store.Put(Session{Token: tokens[profileID], ProfileID: profileID, StreamAppUserID: user.ID, PseudoUserID: uuid.New(),
			StreamAppAccessToken: "access", StreamAppRefreshToken: bridgedRefresh, StreamAppTokenExpiry: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Lookup(ctx, tokens[profileID]); err != nil {
			t.Fatalf("session of %s before the delete: %v", profileID, err)
		}
	}

	if _, err := profiles.DeleteProfile(ctx, deletedProfile); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Lookup(ctx, tokens[deletedProfile]); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("session of the deleted profile = %v, want ErrSessionNotFound", err)
	}
	if _, err := store.Lookup(ctx, tokens[keptProfile]); err != nil {
		t.Fatalf("session of the other profile: %v", err)
	}
}

// TestSignInRacingProfileDeleteKeepsNoSessionPostgres: a password sign-in
// that read the profile list before the profile was deleted, and stores its
// session after the delete purged the profile's sessions, is refused and
// keeps no session.
func TestSignInRacingProfileDeleteKeepsNoSessionPostgres(t *testing.T) {
	pool, suffix := jellyfin12CompatPool(t)
	ctx := context.Background()
	users := auth.NewUserRepository(pool)
	loginSessions := auth.NewSessionRepository(pool)
	svc := auth.NewService(auth.NewLocalProvider(users, loginSessions), auth.NewJWTService("jellycompat-login-test-secret-0123456789", time.Minute, time.Hour),
		loginSessions, users, nil, nil, nil)
	cipher, err := secret.New([]byte("jellycompat-profile-delete-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	const password = "correct horse battery"
	name := fmt.Sprintf("jfdeleteracing-%d", suffix)
	user, err := users.Create(ctx, models.CreateUserInput{Username: name, Email: name + "@example.test", Password: password, Role: models.RoleUser})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user.ID) })
	stores := pgstore.NewPostgresProvider(pool)
	profiles, err := stores.ForUser(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	kid := uuid.NewString()
	for _, p := range []userstore.Profile{{ID: uuid.NewString(), Name: "Main", IsPrimary: true}, {ID: kid, Name: "Kid"}} {
		if err := profiles.CreateProfile(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	resolver := NewLoginResolver(svc, deleteAfterListing{UserStoreProvider: stores, profileID: kid},
		NewPersistentSessionStore(time.Hour, nil, NewSessionRepository(pool, cipher)), nil, nil)

	if _, err := resolver.Resolve(ctx, name+"#Kid", password, "test", ""); !errors.Is(err, ErrProfileNotFound) {
		t.Fatalf("sign-in racing the delete = %v, want ErrProfileNotFound", err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM jellycompat_sessions WHERE streamapp_user_id = $1`, user.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("deleted profile has %d stored compat sessions, want 0", rows)
	}
}

// deleteAfterListing deletes a profile right after a sign-in lists the
// account's profiles, as a delete landing mid sign-in would.
type deleteAfterListing struct {
	userstore.UserStoreProvider
	profileID string
}

func (p deleteAfterListing) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	store, err := p.UserStoreProvider.ForUser(ctx, userID)
	return deletingAfterListStore{UserStore: store, profileID: p.profileID}, err
}

type deletingAfterListStore struct {
	userstore.UserStore
	profileID string
}

func (s deletingAfterListStore) ListProfiles(ctx context.Context) ([]userstore.Profile, error) {
	profiles, err := s.UserStore.ListProfiles(ctx)
	if err == nil {
		_, err = s.DeleteProfile(ctx, s.profileID)
	}
	return profiles, err
}

// An admin shortens "Stay signed in for" and restarts. Apps that signed in
// under the longer limit get one new period from the restart, whether or not
// they are used, and a session a server with the longer limit stores later is
// shortened when it is used. A session a sign-out holds is skipped, not waited
// for: waiting could deadlock with it.
func TestShorterSessionLimitReachesStoredSessionsDB(t *testing.T) {
	pool, suffix := jellyfin12CompatPool(t)
	ctx := t.Context()
	user := loginTestAccount(t, pool, fmt.Sprintf("jfttl%d", suffix), fmt.Sprintf("jfttl%d@example.test", suffix), true)
	cipher, err := secret.New([]byte("jellycompat-lifetime-test-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	bridgedRefresh, err := auth.NewJWTService("jellycompat-lifetime-secret-0123456789", time.Hour, 24*time.Hour).GenerateRefreshToken(user.ID, models.RoleUser, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	repo := NewSessionRepository(pool, cipher)
	const oldLimit, limit = 87600 * time.Hour, 720 * time.Hour
	start := time.Now().UTC().Truncate(time.Microsecond)
	signIn := func(expiresAt time.Time) string {
		t.Helper()
		token := uuid.NewString()
		if err := repo.Upsert(ctx, Session{Token: token, StreamAppUserID: user.ID, PseudoUserID: uuid.New(), StreamAppAccessToken: "access",
			StreamAppRefreshToken: bridgedRefresh, StreamAppTokenExpiry: start.Add(time.Hour), CreatedAt: start, ExpiresAt: expiresAt}); err != nil {
			t.Fatal(err)
		}
		return token
	}
	expiry := func(token string) time.Time {
		t.Helper()
		var at time.Time
		if err := pool.QueryRow(ctx, `SELECT expires_at FROM jellycompat_sessions WHERE token = $1`, token).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	endsSoon := start.Add(time.Hour)
	long, short, signingOut := signIn(start.Add(oldLimit)), signIn(endsSoon), signIn(start.Add(oldLimit))
	// Created after the database's now, as when its clock is behind.
	createdLater := signIn(start.Add(oldLimit))
	jellyfin12Exec(t, pool, `UPDATE jellycompat_sessions SET created_at = now() + interval '1 day' WHERE token = $1`, createdLater)
	// More sessions than one batch of the pass shortens.
	jellyfin12Exec(t, pool, `INSERT INTO jellycompat_sessions SELECT (jsonb_populate_record(s, jsonb_build_object('token', gen_random_uuid()))).*
		FROM jellycompat_sessions s, generate_series(1, $2::int) WHERE s.token = $1`, long, capExpiryBatchSize)
	signOut, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = signOut.Rollback(context.Background()) }()
	if _, err := signOut.Exec(ctx, `DELETE FROM jellycompat_sessions WHERE token = $1`, signingOut); err != nil {
		t.Fatal(err)
	}

	// The interval is far off, so only the pass at startup can shorten it.
	StartSessionCleanupWithPlaybackStore(ctx, repo, nil, nil, limit, time.Hour)
	overLimit := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM jellycompat_sessions WHERE streamapp_user_id = $1 AND expires_at > $2`,
			user.ID, time.Now().Add(limit)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	deadline := time.Now().Add(10 * time.Second)
	for overLimit() > 2 { // signingOut and createdLater
		if time.Now().After(deadline) {
			t.Fatalf("%d sessions still outlast %v, want 2", overLimit(), limit)
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polls the stored expiry, the observable state
	}
	if got := expiry(long); got.Before(start.Add(limit)) {
		t.Errorf("session ends %v after sign-in, want a full %v from the restart", got.Sub(start), limit)
	}
	if got := expiry(short); !got.Equal(endsSoon) {
		t.Errorf("session that ended sooner moved from %v to %v", endsSoon, got)
	}
	if got := expiry(createdLater); !got.Equal(start.Add(oldLimit)) {
		t.Errorf("session created after the database's now moved to end %v after sign-in", got.Sub(start))
	}

	storedLater := signIn(start.Add(oldLimit))
	if _, err := NewPersistentSessionStore(limit, nil, repo).Lookup(ctx, storedLater); err != nil {
		t.Fatal(err)
	}
	if got := expiry(storedLater); got.After(time.Now().Add(limit)) {
		t.Errorf("session stored under the longer limit after the restart ends %v after its use, want %v", got.Sub(start), limit)
	}

	// A server whose clock is behind gives the same full period. A synctest
	// bubble's clock starts in 2000; the database's does not.
	behind := signIn(start.Add(oldLimit))
	synctest.Test(t, func(t *testing.T) {
		if err := repo.CapExpiry(t.Context(), limit); err != nil {
			t.Error(err)
		}
	})
	if got := expiry(behind); got.Before(start.Add(limit)) || got.After(time.Now().Add(limit)) {
		t.Errorf("server with its clock behind left the session ending %v after sign-in, want about %v", got.Sub(start), limit)
	}
}

// refreshingLogins stands in for another request that stores refreshed Silo
// tokens after a lookup read the session: a lookup checks the login session then.
type refreshingLogins struct{ refresh func() error }

func (l refreshingLogins) LoginSessionActive(context.Context, string) (bool, error) {
	return true, l.refresh()
}

// A lookup that changes a session's expiry must not put back Silo tokens another
// request has just refreshed, and must not end the session when this server's
// clock is far behind the other servers'.
func TestLookupRenewsOnlyTheExpiryDB(t *testing.T) {
	pool, suffix := jellyfin12CompatPool(t)
	ctx := t.Context()
	user := loginTestAccount(t, pool, fmt.Sprintf("jfrenew%d", suffix), fmt.Sprintf("jfrenew%d@example.test", suffix), true)
	cipher, err := secret.New([]byte("jellycompat-renew-test-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	jwts := auth.NewJWTService("jellycompat-renew-secret-0123456789", time.Hour, 24*time.Hour)
	bridgedRefresh, err := jwts.GenerateRefreshToken(user.ID, models.RoleUser, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	repo := NewSessionRepository(pool, cipher)
	const limit = 720 * time.Hour
	start := time.Now().UTC().Truncate(time.Microsecond)
	for name, tc := range map[string]struct{ left, clockBehind time.Duration }{
		"extended":                     {left: time.Hour},
		"shortened":                    {left: 87600 * time.Hour},
		"shortened, server far behind": {left: 87600 * time.Hour, clockBehind: 2 * limit},
	} {
		t.Run(name, func(t *testing.T) {
			session := Session{Token: uuid.NewString(), StreamAppUserID: user.ID, PseudoUserID: uuid.New(), StreamAppAccessToken: "old-access",
				StreamAppRefreshToken: bridgedRefresh, StreamAppTokenExpiry: start, CreatedAt: start.Add(-3 * limit), ExpiresAt: start.Add(tc.left)}
			if err := repo.Upsert(ctx, session); err != nil {
				t.Fatal(err)
			}
			store := NewPersistentSessionStore(limit, func() time.Time { return time.Now().Add(-tc.clockBehind) }, repo).
				WithLoginSessions(refreshingLogins{refresh: func() error {
					refreshed := session
					refreshed.StreamAppAccessToken = "new-access"
					return repo.UpdateByToken(ctx, refreshed)
				}})
			if _, err := store.Lookup(ctx, session.Token); err != nil {
				t.Fatal(err)
			}
			stored, err := repo.GetByToken(ctx, session.Token, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if stored.StreamAppAccessToken != "new-access" {
				t.Errorf("lookup put back the access token from before the refresh: %q", stored.StreamAppAccessToken)
			}
			if stored.ExpiresAt.Before(start.Add(limit)) || stored.ExpiresAt.After(time.Now().Add(limit)) {
				t.Errorf("session ends %v after its use, want about %v", stored.ExpiresAt.Sub(start), limit)
			}
		})
	}

	// An app asks every 30 seconds through a server whose clock is behind by
	// more than half the limit, so the session is over by the database's clock
	// before the server sees half of it gone. Moving the row's times back stands
	// in for the 30 seconds passing.
	t.Run("in use, server more than half the limit behind", func(t *testing.T) {
		const limit, clockBehind = 10 * time.Minute, 5*time.Minute + 10*time.Second
		token := uuid.NewString()
		if err := repo.Upsert(ctx, Session{Token: token, StreamAppUserID: user.ID, PseudoUserID: uuid.New(), StreamAppAccessToken: "access",
			StreamAppRefreshToken: bridgedRefresh, StreamAppTokenExpiry: start, CreatedAt: start.Add(-limit), ExpiresAt: start.Add(limit/2 + 15*time.Second)}); err != nil {
			t.Fatal(err)
		}
		store := NewPersistentSessionStore(limit, func() time.Time { return time.Now().Add(-clockBehind) }, repo)
		for asked := 30 * time.Second; asked <= 2*limit; asked += 30 * time.Second {
			jellyfin12Exec(t, pool, `UPDATE jellycompat_sessions SET created_at = created_at - interval '30 seconds',
				expires_at = expires_at - interval '30 seconds' WHERE token = $1`, token)
			if _, err := store.Lookup(ctx, token); err != nil {
				t.Fatalf("app in use refused after %v: %v", asked, err)
			}
		}
	})
}
