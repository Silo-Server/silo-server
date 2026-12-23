package abs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// mintAndPersistAccess mints an access JWT, persists its JTI, and returns the
// raw token + JTI. Mirrors mintAndPersistRefresh in login_refresh_test.go.
func mintAndPersistAccess(t *testing.T, store *memTokenStore, cfg *staticConfig, userID, jti string) string {
	t.Helper()
	access, err := IssueAccessToken(cfg.secret, userID, "", nil, jti, time.Hour)
	if err != nil {
		t.Fatalf("mint access: %v", err)
	}
	if err := store.InsertToken(context.Background(), ABSToken{
		ID: jti, UserID: userID, JTI: jti, ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	return access
}

// TestHandleLogout_WrongSignature_200 covers a token signed by a different
// secret (attacker token, restored from backup, etc.): must 204 and NOT
// revoke (signature mismatch means we can't trust the JTI claim).
func TestHandleLogout_WrongSignature_200(t *testing.T) {
	h, store, _ := newRefreshTestHandler(t)
	jti := "victim-jti"
	_ = store.InsertToken(context.Background(), ABSToken{ID: jti, UserID: "victim", JTI: jti})

	bogus, err := IssueAccessToken([]byte("attacker-secret"), "victim", "", nil, jti, time.Hour)
	if err != nil {
		t.Fatalf("mint bogus: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.Header.Set("Authorization", "Bearer "+bogus)
	rec := httptest.NewRecorder()
	h.handleLogout(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	tok, _ := store.GetTokenByJTI(context.Background(), jti)
	if tok.RevokedAt != nil {
		t.Errorf("victim JTI was revoked via wrong-signature token; want untouched")
	}
}

// TestHandleLogout_RevokesAfterClientHangsUp: an app that disconnects while
// its logout runs is still signed out.
func TestHandleLogout_RevokesAfterClientHangsUp(t *testing.T) {
	for name, demo := range map[string]bool{"profile logout": false, "demo logout": true} {
		t.Run(name, func(t *testing.T) {
			h, store, cfg := newRefreshTestHandler(t)
			h.deps.DemoSettings = demoSetting{on: demo}
			access := mintAndPersistAccess(t, store, cfg, "1", "hang-up")
			ctx, hangUp := context.WithCancel(t.Context())
			hangUp()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/logout", nil)
			req.Header.Set("Authorization", "Bearer "+access)
			h.handleLogout(httptest.NewRecorder(), req)
			if tok, _ := store.GetTokenByJTI(t.Context(), "hang-up"); tok.RevokedAt == nil {
				t.Fatal("the token outlived a logout whose client disconnected")
			}
		})
	}
}
