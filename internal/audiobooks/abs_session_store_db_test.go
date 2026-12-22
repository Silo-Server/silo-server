package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
)

// TestABSTokenIssuanceWaitsForTheAccountDB: IssueTokens takes turns on the
// account's users row with a sign-out everywhere and a profile's logout. A
// sign-out holding it makes issuance wait and then refuse; issuance holding
// it makes either one wait and then revoke what was issued.
func TestABSTokenIssuanceWaitsForTheAccountDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	store := &ABSSessionStore{Pool: pool}
	// seed stores a live token for the account and returns its JTI.
	seed := func(t *testing.T, name string) string {
		t.Helper()
		jti := fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
		if _, err := pool.Exec(ctx, `INSERT INTO abs_sessions (user_id, token_hash, token_type, device_id)
			VALUES ($1, $2, 'access', $3)`, user.ID, absTokenHash(jti), jti); err != nil {
			t.Fatal(err)
		}
		return jti
	}
	issue := func(from abs.TokenSource) <-chan error {
		jti := fmt.Sprintf("issued-%d", time.Now().UnixNano())
		done := make(chan error, 1)
		go func() {
			done <- store.IssueTokens(ctx, from, abs.ABSToken{ID: jti, UserID: strconv.Itoa(user.ID), Type: "access", JTI: jti,
				ExpiresAt: time.Now().Add(time.Hour)})
		}()
		return done
	}

	t.Run("sign-out holds the account", func(t *testing.T) {
		presented := seed(t, "presented")
		holder, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
		if _, err := holder.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, user.ID); err != nil {
			t.Fatal(err)
		}
		if err := auth.RevokeSignInsInTransaction(ctx, holder, user.ID); err != nil {
			t.Fatal(err)
		}
		issued := issue(abs.TokenSource{JTI: presented})
		if waiterOn(t, pool, backendPID(t, holder), issued) == 0 {
			t.Fatalf("issuance finished without waiting for the sign-out: %v", <-issued)
		}
		if err := holder.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-issued; !errors.Is(err, abs.ErrNotFound) {
			t.Fatalf("issuance after the sign-out = %v, want ErrNotFound", err)
		}
		if live := liveABSTokens(t, pool, user.ID); live != 0 {
			t.Fatalf("%d tokens live after the sign-out", live)
		}
	})

	for _, signOut := range []struct {
		name string
		run  func() error
	}{
		{"issuance holds the account, sign-out everywhere waits", func() error { return signOutEverywhere(ctx, pool, user.ID) }},
		{"issuance holds the account, profile logout waits", func() error {
			return store.RevokeTokensForPrincipal(ctx, strconv.Itoa(user.ID), "")
		}},
	} {
		t.Run(signOut.name, func(t *testing.T) {
			presented := seed(t, "refresh")
			// Hold issuance inside its transaction, after it locked the account:
			// rotating the presented token waits for this row lock.
			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(context.WithoutCancel(ctx)) }()
			if _, err := blocker.Exec(ctx, `SELECT 1 FROM abs_sessions WHERE token_hash = $1 FOR UPDATE`, absTokenHash(presented)); err != nil {
				t.Fatal(err)
			}
			issued := issue(abs.TokenSource{JTI: presented, Rotate: true})
			issuer := waiterOn(t, pool, backendPID(t, blocker), issued)
			if issuer == 0 {
				t.Fatalf("issuance finished without rotating: %v", <-issued)
			}
			signedOut := make(chan error, 1)
			go func() { signedOut <- signOut.run() }()
			if waiterOn(t, pool, issuer, signedOut) == 0 {
				t.Fatalf("the sign-out finished without waiting for issuance: %v", <-signedOut)
			}
			if err := blocker.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-issued; err != nil {
				t.Fatalf("issuance before the sign-out: %v", err)
			}
			if err := <-signedOut; err != nil {
				t.Fatal(err)
			}
			if live := liveABSTokens(t, pool, user.ID); live != 0 {
				t.Fatalf("%d tokens issued before the sign-out outlived it", live)
			}
		})
	}
}

func backendPID(t *testing.T, tx pgx.Tx) int {
	t.Helper()
	var pid int
	if err := tx.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

// waiterOn waits until a backend of this database waits on a lock pid holds
// and returns its pid, or returns 0 once done has a result.
func waiterOn(t *testing.T, pool *pgxpool.Pool, pid int, done <-chan error) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		if len(done) > 0 {
			return 0
		}
		var waiter int
		err := pool.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
			WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid)) LIMIT 1`, pid).Scan(&waiter)
		if err == nil {
			return waiter
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("waiting for a backend to wait on %d: %v", pid, err)
		}
	}
}

// TestABSRefreshRotationRecordsItsSuccessorDB: rotating a refresh token
// records the refresh token that replaced it, which the refresh grace period
// follows to answer a reuse of the old token, and leaves that successor live.
func TestABSRefreshRotationRecordsItsSuccessorDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	store := &ABSSessionStore{Pool: pool}
	token := func(kind string) abs.ABSToken {
		jti := fmt.Sprintf("%s-%d", kind, time.Now().UnixNano())
		return abs.ABSToken{ID: jti, UserID: strconv.Itoa(user.ID), Type: kind, JTI: jti, ExpiresAt: time.Now().Add(time.Hour)}
	}
	old := token("refresh")
	if _, err := pool.Exec(ctx, `INSERT INTO abs_sessions (user_id, token_hash, token_type, device_id)
		VALUES ($1, $2, 'refresh', $3)`, user.ID, absTokenHash(old.JTI), old.JTI); err != nil {
		t.Fatal(err)
	}

	next := token("refresh")
	if err := store.IssueTokens(ctx, abs.TokenSource{JTI: old.JTI, Rotate: true}, token("access"), next); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	rotated, err := store.GetTokenByJTI(ctx, old.JTI)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.RevokedAt == nil || rotated.ReplacedBy != next.JTI {
		t.Fatalf("rotated token revoked=%v replacedBy=%q, want revoked and replaced by %q", rotated.RevokedAt != nil, rotated.ReplacedBy, next.JTI)
	}
	current, err := store.GetTokenByJTI(ctx, next.JTI)
	if err != nil {
		t.Fatal(err)
	}
	if current.RevokedAt != nil || current.ReplacedBy != "" {
		t.Fatalf("successor revoked=%v replacedBy=%q, want live and never rotated", current.RevokedAt != nil, current.ReplacedBy)
	}
}

// TestABSSignInsDB: a user's sign-ins are their live refresh tokens, each
// tied to the access tokens stored with it, so the request's own sign-in is
// marked current and ending one revokes its tokens; rotated, expired and
// other profiles' tokens are not listed.
func TestABSSignInsDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	store := &ABSSessionStore{Pool: pool}
	uid := strconv.Itoa(user.ID)
	jti := func(kind string) string { return fmt.Sprintf("%s-%d", kind, time.Now().UnixNano()) }
	insert := func(token, kind, profile string, created time.Time, expires time.Time) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO abs_sessions (user_id, profile_id, token_hash, token_type, device_id, created_at, last_seen_at, expires_at)
			VALUES ($1, $2, $3, $4, $3, $5, $5, $6)`, user.ID, profile, absTokenHash(token), kind, created, expires); err != nil {
			t.Fatal(err)
		}
	}
	rowID := func(token string) string {
		t.Helper()
		var id int64
		if err := pool.QueryRow(ctx, `SELECT id FROM abs_sessions WHERE token_hash = $1`, absTokenHash(token)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return strconv.FormatInt(id, 10)
	}
	later := time.Now().Add(time.Hour)

	// Sign-in A, refreshed once after upgrade from a pre-family_id pair:
	// rotating firstA must bind legacyAccessA (same created_at) into A's family.
	aAt := time.Now().Add(-2 * time.Hour)
	legacyAccessA, firstA := jti("legacy-access"), jti("refresh")
	insert(legacyAccessA, "access", "", aAt, later)
	insert(firstA, "refresh", "", aAt, later)
	accessA, refreshA := jti("access"), jti("refresh")
	if err := store.IssueTokens(ctx, abs.TokenSource{JTI: firstA, Rotate: true},
		abs.ABSToken{UserID: uid, Type: "access", JTI: accessA, ExpiresAt: later},
		abs.ABSToken{UserID: uid, Type: "refresh", JTI: refreshA, ExpiresAt: later}); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	// Sign-in B, an hour old; another profile's sign-in; an expired one.
	bAt := time.Now().Add(-time.Hour)
	accessB, refreshB := jti("access"), jti("refresh")
	insert(accessB, "access", "", bAt, later)
	insert(refreshB, "refresh", "", bAt, later)
	otherProfile := jti("refresh")
	insert(otherProfile, "refresh", "kid", bAt, later)
	insert(jti("refresh"), "refresh", "", bAt, time.Now().Add(-time.Minute))

	got, err := store.ListSignIns(ctx, uid, "", accessA)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != rowID(refreshA) || !got[0].Current || got[1].ID != rowID(refreshB) || got[1].Current {
		t.Fatalf("sign-ins = %+v; want A (current) then B", got)
	}

	if ended, err := store.EndSignIn(ctx, uid, "", rowID(otherProfile)); err != nil || ended {
		t.Fatalf("ending another profile's sign-in = %v, %v; want none", ended, err)
	}
	if ended, err := store.EndSignIn(ctx, uid, "", rowID(refreshB)); err != nil || !ended {
		t.Fatalf("ending B = %v, %v", ended, err)
	}
	for _, token := range []string{accessB, refreshB} {
		if tok, err := store.GetTokenByJTI(ctx, token); err != nil || tok.RevokedAt == nil {
			t.Errorf("%s after ending B: revoked=%v err=%v; want revoked", token, err == nil && tok.RevokedAt != nil, err)
		}
	}
	if tok, err := store.GetTokenByJTI(ctx, accessA); err != nil || tok.RevokedAt != nil {
		t.Errorf("A's access token after ending B: %+v, %v; want live", tok, err)
	}
	if ended, err := store.EndSignIn(ctx, uid, "", rowID(refreshB)); err != nil || ended {
		t.Fatalf("ending B again = %v, %v; want none", ended, err)
	}
	// Ending A via its rotated post-upgrade refresh token must also revoke the
	// pre-upgrade legacy access token from the same sign-in (S6).
	if ended, err := store.EndSignIn(ctx, uid, "", rowID(refreshA)); err != nil || !ended {
		t.Fatalf("ending A = %v, %v", ended, err)
	}
	for _, token := range []string{legacyAccessA, accessA, refreshA} {
		if tok, err := store.GetTokenByJTI(ctx, token); err != nil || tok.RevokedAt == nil {
			t.Errorf("%s after ending A: revoked=%v err=%v; want revoked", token, err == nil && tok.RevokedAt != nil, err)
		}
	}
}
