package audiobooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// absLoginSession opens a login session for the account, as a sign-in does.
func absLoginSession(t *testing.T, pool *pgxpool.Pool, userID int) string {
	t.Helper()
	id := uuid.NewString()
	if err := auth.NewSessionRepository(pool).Create(context.Background(), models.AuthSession{
		ID: id, UserID: userID, DeviceName: "abs-compat", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestABSSignInEndsWithItsLoginSessionDB: ending the login session a sign-in
// opened refuses the app's access and refresh tokens, also after it refreshed
// and within the refresh grace period, and the playback it opened, and leaves
// the account's other sign-in alone. Until then the session outlasts the refresh token.
func TestABSSignInEndsWithItsLoginSessionDB(t *testing.T) {
	pool, users, user := absTestAccount(t)
	ctx := t.Context()
	sessions := auth.NewSessionRepository(pool)
	svc := auth.NewService(auth.NewLocalProvider(users, sessions), auth.NewJWTService("abs-signout-test-jwt-secret-0123456789", time.Minute, time.Hour),
		sessions, users, nil, nil, nil)
	limiter := abs.NewLoginLimiter()
	t.Cleanup(limiter.Stop)
	store := &ABSSessionStore{Pool: pool}
	router := chi.NewRouter()
	abs.New(abs.Dependencies{
		MediaStore:    &ABSMediaStore{},
		TokenStore:    store,
		CredValidator: &SiloCredValidator{Auth: svc, Pool: pool, Stores: pgstore.NewPostgresProvider(pool)},
		Config:        &signOutConfig{t: t, pool: pool, userID: user.ID},
		LoginLimiter:  limiter,
	}).Mount(router)

	send := func(path, header, value, body string) (status int, access, refresh string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(header, value)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var resp struct {
			User struct{ AccessToken, RefreshToken string }
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return rec.Code, resp.User.AccessToken, resp.User.RefreshToken
	}
	authorize := func(access string) int {
		status, _, _ := send("/api/authorize", "Authorization", "Bearer "+access, "")
		return status
	}
	// signIn signs in and refreshes once. It returns the login session the
	// sign-in opened, the rotated and the current refresh token, and both
	// access tokens.
	signIn := func() (login string, access, refresh [2]string) {
		t.Helper()
		var status int
		status, access[0], refresh[0] = send("/login", "x-return-tokens", "true",
			fmt.Sprintf(`{"username":%q,"password":%q}`, user.Username, absTestPassword))
		if status != http.StatusOK {
			t.Fatalf("sign-in = %d", status)
		}
		if err := pool.QueryRow(ctx, `SELECT id FROM auth_sessions WHERE user_id = $1 ORDER BY created_at DESC LIMIT 1`, user.ID).Scan(&login); err != nil {
			t.Fatal(err)
		}
		if status, access[1], refresh[1] = send("/auth/refresh", "x-refresh-token", refresh[0], ""); status != http.StatusOK {
			t.Fatalf("refresh = %d", status)
		}
		return login, access, refresh
	}
	lost, lostAccess, lostRefresh := signIn()
	_, keptAccess, keptRefresh := signIn()

	var outlasts bool
	if err := pool.QueryRow(ctx, `SELECT expires_at >= (SELECT MAX(expires_at) FROM abs_sessions WHERE auth_session_id = $1)
		FROM auth_sessions WHERE id = $1`, lost).Scan(&outlasts); err != nil || !outlasts {
		t.Errorf("login session outlasts its refresh token = %v, %v; want true", outlasts, err)
	}
	for _, access := range lostAccess {
		if status := authorize(access); status != http.StatusOK {
			t.Fatalf("before the sign-out, authorize = %d", status)
		}
	}

	// Playback sessions check their sign-in's family.
	playbackAllowed := func() bool {
		t.Helper()
		var family string
		if err := pool.QueryRow(ctx, `SELECT DISTINCT family_id FROM abs_sessions WHERE auth_session_id = $1`, lost).Scan(&family); err != nil {
			t.Fatal(err)
		}
		active, err := store.IsSignInFamilyActive(ctx, strconv.Itoa(user.ID), "", family)
		if err != nil {
			t.Fatal(err)
		}
		return active
	}
	if !playbackAllowed() {
		t.Error("playback refused before the sign-out")
	}

	if err := svc.RevokeSession(ctx, lost, user.ID); err != nil {
		t.Fatal(err)
	}
	if playbackAllowed() {
		t.Error("playback still allowed after its login session ended")
	}
	for i := range lostAccess {
		if status := authorize(lostAccess[i]); status != http.StatusUnauthorized {
			t.Errorf("access token %d after its session ended: %d, want 401", i, status)
		}
		if status, _, _ := send("/auth/refresh", "x-refresh-token", lostRefresh[i], ""); status != http.StatusUnauthorized {
			t.Errorf("refresh token %d after its session ended: %d, want 401", i, status)
		}
	}
	if status := authorize(keptAccess[1]); status != http.StatusOK {
		t.Errorf("the other sign-in's access token: %d, want 200", status)
	}
	if status, _, _ := send("/auth/refresh", "x-refresh-token", keptRefresh[1], ""); status != http.StatusOK {
		t.Errorf("the other sign-in's refresh: %d, want 200", status)
	}
	if got, err := store.ListSignIns(ctx, strconv.Itoa(user.ID), "", ""); err != nil || len(got) != 1 {
		t.Errorf("sign-ins = %+v, %v; want only the other one", got, err)
	}
}

// TestABSRotationOnOlderServerKeepsLoginSessionDB: a server that does not know
// the link yet stores a rotated token pair without it. The session is found
// through the family, so ending it ends that pair, both before and after the
// next refresh here; a sign-in made there has no session to end, so it is not
// renewed and ends, playback included, when its access token expires.
func TestABSRotationOnOlderServerKeepsLoginSessionDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	store := &ABSSessionStore{Pool: pool}
	uid := strconv.Itoa(user.ID)
	sessions := auth.NewSessionRepository(pool)
	token := func(jti string) abs.ABSToken {
		return abs.ABSToken{UserID: uid, Type: "refresh", JTI: jti, ExpiresAt: time.Now().Add(time.Hour)}
	}
	// storeOlder stores an access and a refresh token as such a server does.
	storeOlder := func(family, access, refresh string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO abs_sessions (user_id, token_hash, token_type, device_id, family_id)
			VALUES ($1, $2, 'access', $2, $4), ($1, $3, 'refresh', $3, $4)`,
			user.ID, absTokenHash(access), absTokenHash(refresh), family); err != nil {
			t.Fatal(err)
		}
	}
	revoked := func(jti string) bool {
		t.Helper()
		tok, err := store.GetTokenByJTI(ctx, jti)
		if err != nil {
			t.Fatal(err)
		}
		return tok.RevokedAt != nil
	}

	for _, refreshedHere := range []bool{false, true} {
		login, first := absLoginSession(t, pool, user.ID), uuid.NewString()
		access, refresh := first+"-access", first+"-refresh"
		if err := store.IssueTokens(ctx, abs.TokenSource{LoginSessionID: login}, token(first)); err != nil {
			t.Fatal(err)
		}
		storeOlder(first, access, refresh)
		if revoked(access) || revoked(refresh) {
			t.Fatal("tokens rotated on an older server are refused while their session is live")
		}
		tokens := []string{access, refresh}
		if refreshedHere {
			next := first + "-next"
			if err := store.IssueTokens(ctx, abs.TokenSource{JTI: refresh, Rotate: true}, token(next)); err != nil {
				t.Fatalf("refresh after a rotation on an older server: %v", err)
			}
			tokens = []string{access, next}
		}
		if err := sessions.Revoke(ctx, login); err != nil {
			t.Fatal(err)
		}
		for _, jti := range tokens {
			if !revoked(jti) {
				t.Errorf("refreshed here %v: token %s outlived its login session", refreshedHere, jti)
			}
		}
	}

	foreign := uuid.NewString()
	storeOlder(foreign, foreign+"-access", foreign)
	for _, live := range []bool{true, false} {
		if _, err := pool.Exec(ctx, `UPDATE abs_sessions SET expires_at = now() + CASE
			WHEN token_type = 'refresh' OR $2 THEN interval '1 hour' ELSE interval '-1 second' END
			WHERE family_id = $1`, foreign, live); err != nil {
			t.Fatal(err)
		}
		if got := revoked(foreign + "-access"); got == live {
			t.Errorf("unlinked access token, unexpired %v: revoked %v", live, got)
		}
		if active, err := store.IsSignInFamilyActive(ctx, uid, "", foreign); err != nil || active != live {
			t.Errorf("unlinked sign-in, access token unexpired %v: active %v, %v", live, active, err)
		}
	}
	if err := store.IssueTokens(ctx, abs.TokenSource{JTI: foreign, Rotate: true}, token(foreign+"-next")); !errors.Is(err, abs.ErrNotFound) {
		t.Errorf("renewing a sign-in without a login session: %v, want ErrNotFound", err)
	}
}

// TestABSRefusedSignInLeavesNoLoginSessionDB: a sign-in refused for its
// profile or PIN, after the password matched, leaves no login session behind.
// Neither does one on a server that can't store its signing key.
func TestABSRefusedSignInLeavesNoLoginSessionDB(t *testing.T) {
	pool, users, user := absTestAccount(t)
	ctx := t.Context()
	sessions := auth.NewSessionRepository(pool)
	svc := auth.NewService(auth.NewLocalProvider(users, sessions), auth.NewJWTService("abs-signout-test-jwt-secret-0123456789", time.Minute, time.Hour),
		sessions, users, nil, nil, nil)
	stores := pgstore.NewPostgresProvider(pool)
	userStore, err := stores.ForUser(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	pinHash, err := bcrypt.GenerateFromPassword([]byte("4321"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := userStore.CreateProfile(ctx, userstore.Profile{ID: uuid.NewString(), Name: "Parent", PINHash: string(pinHash), IsPrimary: true}); err != nil {
		t.Fatal(err)
	}
	validator := &SiloCredValidator{Auth: svc, Pool: pool, Stores: stores}
	live := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM auth_sessions WHERE user_id = $1 AND revoked_at IS NULL`, user.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, tc := range []struct {
		name, username, password string
		want                     error
	}{
		{"unknown profile", user.Username + "#nobody", absTestPassword, auth.ErrInvalidCredentials},
		{"no PIN", user.Username + "#Parent", absTestPassword, abs.ErrProfilePINRequired},
		{"wrong PIN", user.Username + "#Parent", absTestPassword + "#0000", abs.ErrProfilePINIncorrect},
	} {
		if _, err := validator.Validate(ctx, tc.username, tc.password); !errors.Is(err, tc.want) {
			t.Errorf("%s: err %v, want %v", tc.name, err, tc.want)
		}
		if n := live(); n != 0 {
			t.Errorf("%s: %d live login sessions left, want none", tc.name, n)
		}
	}
	router := chi.NewRouter()
	abs.New(abs.Dependencies{
		MediaStore:    &ABSMediaStore{},
		TokenStore:    &ABSSessionStore{Pool: pool},
		CredValidator: validator,
		Config:        &ABSConfigProvider{Settings: refusingSettingsStore{err: errors.New("settings are read-only")}},
	}).Mount(router)
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(fmt.Sprintf(`{"username":%q,"password":%q}`, user.Username+"#Parent", absTestPassword+"#4321")))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("no signing key: status %d, want 500", rec.Code)
	}
	if n := live(); n != 0 {
		t.Errorf("no signing key: %d live login sessions left, want none", n)
	}
	if _, err := validator.Validate(ctx, user.Username+"#Parent", absTestPassword+"#4321"); err != nil {
		t.Fatalf("right PIN: %v", err)
	}
	if n := live(); n != 1 {
		t.Errorf("right PIN: %d live login sessions, want 1", n)
	}
}

// TestABSLoginSessionCheckedAtItsUseDB: a key request holds its login session
// until it commits, so ending that session waits for it and refuses the next
// one; and a session that expires after a refresh's transaction began is not
// extended.
func TestABSLoginSessionCheckedAtItsUseDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	login, jti := absLoginSession(t, pool, user.ID), uuid.NewString()
	token := abs.ABSToken{UserID: strconv.Itoa(user.ID), Type: "access", JTI: jti, ExpiresAt: time.Now().Add(time.Hour)}
	if err := (&ABSSessionStore{Pool: pool}).IssueTokens(ctx, abs.TokenSource{LoginSessionID: login}, token); err != nil {
		t.Fatal(err)
	}
	check := absCredentialLive(jti, 0)

	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := check(ctx, tx); err != nil {
			return err
		}
		_, err := pool.Exec(ctx, `SELECT 1 FROM auth_sessions WHERE id = $1 FOR UPDATE NOWAIT`, login)
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "55P03" {
			t.Errorf("locking the session during a key request: %v, want lock not available", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := pool.Exec(ctx, `UPDATE auth_sessions SET expires_at = clock_timestamp() WHERE id = $1`, login); err != nil {
			return err
		}
		if live, err := extendLoginSession(ctx, tx, user.ID, login, []abs.ABSToken{token}); err != nil || live {
			t.Errorf("extending a session that expired meanwhile = %v, %v; want false", live, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return check(ctx, tx) }); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Errorf("key request after its login session ended: %v, want ErrSessionRevoked", err)
	}
}
