package catalog

import (
	"errors"
	"testing"
	"time"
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
