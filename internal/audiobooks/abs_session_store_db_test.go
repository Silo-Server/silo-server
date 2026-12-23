package audiobooks

import (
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
