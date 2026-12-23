package catalog

import "testing"

// A server that loses its lock session in the middle of a run does not settle
// rows it no longer owns. Server 1 sends A and its session ends; server 2 takes
// the lock and sends B, whose answer is lost; then server 1 sees A finish. If
// server 1 deleted the row, T would be skippable while B may still apply.
func TestSearchSyncWithALostLockLeavesTheNextRunsPinDB(t *testing.T) {
	fx := newSearchSyncFixture(t, 10)
	fx.serveFetch()
	ctx := t.Context()
	fx.addMovie("T", "Title A")
	fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")

	session, err := fx.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Release()
	fx.fake.mu.Lock()
	fx.fake.onDocsReq = func() {
		if err := session.Conn().Close(ctx); err != nil {
			t.Errorf("ending server 1's session: %v", err)
		}
		// Server 2's run marks T for its own write, whose fate it never learns.
		if _, err := fx.indexer.events.MarkUnconfirmedWrites(ctx, fx.pool, SearchProviderMeilisearch, fx.state.ActiveIndexUID, []string{fx.id("T")}); err != nil {
			t.Errorf("server 2's mark: %v", err)
		}
	}
	fx.fake.mu.Unlock()

	_, err = fx.indexer.syncPendingEventsLocked(ctx, session, nil, fx.settings, fx.client, fx.state, CatalogSearchIndexSyncStats{})
	if err == nil {
		t.Error("the run whose lock session ended succeeded, want its settle to fail")
	}
	if exists, uid := fx.unconfirmed("T"); !exists || uid != nil {
		t.Errorf("after server 1's settle, row = (exists %v, task %v), want server 2's row with no task", exists, uid)
	}
}
