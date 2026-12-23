package abs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

type familyTestTokenStore struct {
	*memTokenStore
	revokedFamily string
	activeFamily  bool
}

func (f *familyTestTokenStore) EndSignInFamily(context.Context, string, string, string) (bool, string, error) {
	f.activeFamily = false
	return true, "fam-1", nil
}

func (f *familyTestTokenStore) RevokeTokenFamilyByJTI(_ context.Context, _, _, _ string) (string, error) {
	f.revokedFamily = "fam-1"
	f.activeFamily = false
	return "fam-1", nil
}

func (f *familyTestTokenStore) IsSignInFamilyActive(context.Context, string, string, string) (bool, error) {
	return f.activeFamily, nil
}

func (f *familyTestTokenStore) IsAPIKeyActive(context.Context, int64) (bool, error) {
	return true, nil
}

func TestLogoutAndSignInRevocation_TeardownAndFamilyCheck(t *testing.T) {
	cfg := &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")}
	tokens := &familyTestTokenStore{memTokenStore: newMemTokenStore(), activeFamily: true}
	sess := ABSPlaybackSession{
		ID:             "sess-1",
		UserID:         "1",
		ProfileID:      "p1",
		ContentID:      "book",
		SignInFamilyID: "fam-1",
		StartedAt:      time.Now(),
	}
	pstore := &closingSessionStore{closedSessions: []ABSPlaybackSession{sess}}
	_ = pstore.InsertPlaybackSession(context.Background(), sess)
	native := &trackingNativeSessions{}

	h := New(Dependencies{
		Config:               cfg,
		TokenStore:           tokens,
		PlaybackSessionStore: pstore,
		NativeSessions:       native,
		MediaStore:           noopMediaStore{},
	})
	defer h.Close()

	// Normal logout closes open playback sessions and finishes the native session.
	tok, _ := IssueAccessToken(cfg.secret, "1", "p1", nil, "jti-out", time.Hour)
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.handleLogout(rec, req)
	if !slices.Equal(native.finished, []string{"sess-1"}) {
		t.Fatalf("native finished sessions = %v, want [sess-1]", native.finished)
	}

	// Revoking the sign-in family also causes public track auth to fail closed (403).
	tokens.activeFamily = false
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("sid", "sess-1")
	rctx.URLParams.Add("idx", "1")
	trackReq := httptest.NewRequest(http.MethodGet, "/public/session/sess-1/track/1", nil)
	trackReq = trackReq.WithContext(context.WithValue(trackReq.Context(), chi.RouteCtxKey, rctx))
	trackRec := httptest.NewRecorder()
	h.handlePublicTrack(trackRec, trackReq)
	if trackRec.Code != http.StatusForbidden {
		t.Fatalf("public track after sign-in family revocation = %d, want 403", trackRec.Code)
	}
}
