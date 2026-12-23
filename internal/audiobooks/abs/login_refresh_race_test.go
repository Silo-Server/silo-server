package abs

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// barrierStore wraps memTokenStore and gates the FIRST IssueTokens call on
// `release` so both goroutines in the concurrent test can complete their
// initial GetTokenByJTI lookup before either rotation fires. Without this,
// the Go scheduler can serialize the test enough that goroutine B's
// GetTokenByJTI sees A's already-revoked old JTI and 401s — which is a
// real race-loser scenario in production but not the case where both
// requests reach the rotation.
type barrierStore struct {
	*memTokenStore
	arrived chan struct{}
	release chan struct{}
}

func (b *barrierStore) IssueTokens(ctx context.Context, from TokenSource, tokens ...ABSToken) error {
	if from.Rotate {
		select {
		case b.arrived <- struct{}{}:
		default:
		}
		<-b.release
	}
	return b.memTokenStore.IssueTokens(ctx, from, tokens...)
}

// Two refreshes racing with one token both keep the client signed in, as
// real ABS's grace period does: one rotates, the other answers with the
// refresh token the first one minted. The presented token ends up revoked.
func TestHandleRefresh_ConcurrentRotationsBothStaySignedIn(t *testing.T) {
	cfg := &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")}
	mem := newMemTokenStore()
	gate := &barrierStore{memTokenStore: mem, arrived: make(chan struct{}, 2), release: make(chan struct{})}
	h := New(Dependencies{Config: cfg, TokenStore: gate, MediaStore: noopMediaStore{}})

	jti := "race-old-jti"
	refresh, err := IssueRefreshToken(cfg.secret, "race-user", "", nil, jti, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if err := mem.InsertToken(context.Background(), ABSToken{
		ID: jti, UserID: "race-user", JTI: jti, ExpiresAt: time.Now().Add(30 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	results := make(chan *httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { results <- refreshRequest(h, refresh) })
	}

	// Wait until both goroutines have reached the rotation barrier before
	// releasing the gate so one rotation wins and the other finds the token rotated.
	for range 2 {
		select {
		case <-gate.arrived:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for concurrent refresh rotations to reach barrier")
		}
	}
	close(gate.release)
	wg.Wait()
	close(results)

	refreshTokens := map[string]bool{}
	for rec := range results {
		refreshTokens[refreshJTI(t, cfg, refreshedUser(t, rec))] = true
	}
	if len(refreshTokens) != 1 {
		t.Errorf("got %d distinct refresh tokens; want both answers to carry the one current token", len(refreshTokens))
	}
	old, _ := mem.GetTokenByJTI(context.Background(), jti)
	if old.RevokedAt == nil {
		t.Errorf("old refresh JTI %s not revoked after concurrent rotations", jti)
	}
}
