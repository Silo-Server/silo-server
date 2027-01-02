package audiobooks

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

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
	login := absLoginSession(t, pool, user.ID)
	insert := func(token, kind, profile string, created time.Time, expires time.Time) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO abs_sessions (user_id, profile_id, token_hash, token_type, device_id, created_at, last_seen_at, expires_at, auth_session_id)
			VALUES ($1, $2, $3, $4, $3, $5, $5, $6, $7)`, user.ID, profile, absTokenHash(token), kind, created, expires, login); err != nil {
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

	// Sign-in A, refreshed once: the new pair joins the family its first pair has.
	aAt := time.Now().Add(-2 * time.Hour)
	firstAccessA, firstA := jti("first-access"), jti("refresh")
	insert(firstAccessA, "access", "", aAt, later)
	insert(firstA, "refresh", "", aAt, later)
	if _, err := pool.Exec(ctx, `UPDATE abs_sessions SET family_id = $1 WHERE token_hash IN ($1, $2)`, absTokenHash(firstA), absTokenHash(firstAccessA)); err != nil {
		t.Fatal(err)
	}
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
	// Ending A via its rotated refresh token must also revoke the access token
	// from before the rotation (S6).
	if ended, err := store.EndSignIn(ctx, uid, "", rowID(refreshA)); err != nil || !ended {
		t.Fatalf("ending A = %v, %v", ended, err)
	}
	for _, token := range []string{firstAccessA, accessA, refreshA} {
		if tok, err := store.GetTokenByJTI(ctx, token); err != nil || tok.RevokedAt == nil {
			t.Errorf("%s after ending A: revoked=%v err=%v; want revoked", token, err == nil && tok.RevokedAt != nil, err)
		}
	}
}

// TestABSLogoutRevokesTokensBeingIssuedDB: a refresh that is still storing its
// tokens when the profile logs out must not leave them working afterwards.
func TestABSLogoutRevokesTokensBeingIssuedDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	store := &ABSSessionStore{Pool: pool}
	uid := strconv.Itoa(user.ID)
	presented := fmt.Sprintf("presented-%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `INSERT INTO abs_sessions (user_id, token_hash, token_type, device_id, family_id, auth_session_id)
		VALUES ($1, $2, 'refresh', $2, $2, $3)`, user.ID, absTokenHash(presented), absLoginSession(t, pool, user.ID)); err != nil {
		t.Fatal(err)
	}

	// Holding the presented token's row stops the refresh inside its transaction.
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.WithoutCancel(ctx)) }()
	var pid int
	if err := blocker.QueryRow(ctx, `SELECT pg_backend_pid() FROM abs_sessions WHERE token_hash = $1 FOR UPDATE`, absTokenHash(presented)).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	// waitQueued returns once n backends wait on the blocker, directly or
	// behind one another.
	waitQueued := func(n int) {
		t.Helper()
		pollCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for queued := 0; queued < n; {
			if err := pool.QueryRow(pollCtx, `WITH RECURSIVE queue(pid) AS (
				SELECT $1::int
				UNION SELECT a.pid FROM pg_stat_activity a JOIN queue q ON q.pid = ANY(pg_blocking_pids(a.pid)))
				SELECT count(*) - 1 FROM queue`, pid).Scan(&queued); err != nil {
				t.Fatalf("waiting for %d queued requests, have %d: %v", n, queued, err)
			}
		}
	}

	refreshed, loggedOut := make(chan error, 1), make(chan error, 1)
	go func() {
		refreshed <- store.IssueTokens(ctx, abs.TokenSource{JTI: presented, Rotate: true},
			abs.ABSToken{UserID: uid, Type: "refresh", JTI: presented + "-next", ExpiresAt: time.Now().Add(time.Hour)})
	}()
	waitQueued(1)
	go func() { loggedOut <- store.RevokeTokensForPrincipal(ctx, uid, "") }()
	waitQueued(2)
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-refreshed; err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if err := <-loggedOut; err != nil {
		t.Fatalf("logout: %v", err)
	}
	if live := liveABSTokens(t, pool, user.ID); live != 0 {
		t.Fatalf("%d refreshed tokens outlived the logout", live)
	}
}
