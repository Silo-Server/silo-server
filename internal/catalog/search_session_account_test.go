package catalog

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// A search read on another account's behalf keeps its ranking among the
// caller's sessions (SessionAccount), never among the account's own, whose
// retained sessions are capped and would be evicted by the caller's searches.
func TestMeilisearchSessionsUseTheSessionAccount(t *testing.T) {
	provider := &MeilisearchSearchProvider{sessions: &memorySearchSessionStore{}}
	req := CatalogSearchRequest{
		CursorPaging: true, Query: "heat", ItemTypes: []string{"movie"}, Limit: 20,
		Access: AccessFilter{UserID: 7, ProfileID: "p-kid"}, SessionAccount: 2,
	}
	config := provider.cursorConfig()
	sessionID, err := provider.sessions.put(t.Context(), 2, searchRankingSession{
		Scope: searchScopeDigest(req), Config: config, ExpiresAt: time.Now().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	req.Continuation = &CatalogSearchCursor{Provider: SearchProviderMeilisearch, Config: config, SessionID: sessionID}
	if _, err := provider.searchCursorPage(t.Context(), req); err != nil {
		t.Fatalf("continuation from the session account = %v", err)
	}
	req.SessionAccount = 0
	if _, err := provider.searchCursorPage(t.Context(), req); !errors.Is(err, ErrCatalogCursorChanged) {
		t.Fatalf("continuation from account 7's own sessions = %v, want %v", err, ErrCatalogCursorChanged)
	}
}

type searchScriptHook struct {
	evals    atomic.Int32
	evalshas atomic.Int32
}

func (h *searchScriptHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *searchScriptHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		switch cmd.Name() {
		case "eval":
			h.evals.Add(1)
		case "evalsha":
			h.evalshas.Add(1)
		}
		return next(ctx, cmd)
	}
}
func (h *searchScriptHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestRedisSearchSessionStoreUsesEvalSHA(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	hook := &searchScriptHook{}
	rdb.AddHook(hook)

	store := &redisSearchSessionStore{client: rdb}
	session := searchRankingSession{
		Scope:       "scope-1",
		Config:      "cfg-1",
		IDs:         []string{"movie:1", "movie:2"},
		Mode:        searchModeKeyword,
		WindowLimit: 1000,
		ExpiresAt:   time.Now().Add(5 * time.Minute),
	}
	var lastID string
	for range 5 {
		id, err := store.put(t.Context(), 42, session)
		if err != nil {
			t.Fatalf("put: %v", err)
		}
		lastID = id
	}
	got, err := store.get(t.Context(), 42, lastID)
	if err != nil || len(got.IDs) != 2 || got.IDs[0] != "movie:1" {
		t.Fatalf("get = %+v, err=%v", got, err)
	}
	// First call misses NOSCRIPT and falls back to EVAL once; remaining 4 run EVALSHA only.
	if hook.evals.Load() != 1 || hook.evalshas.Load() != 5 {
		t.Fatalf("eval=%d evalsha=%d, want 1/5", hook.evals.Load(), hook.evalshas.Load())
	}
}
