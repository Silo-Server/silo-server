package catalog

import (
	"context"
	"fmt"
	"testing"
)

// A title with two writes in flight stays written in full when the run that sent
// the newer one cannot record its result. Title T goes A -> B -> A. Run 1 sends A
// and gets a task UID, then polling fails, so the row holds A's task. Run 2 sends
// B, Meilisearch accepts it, the answer is lost and the statement that records
// the result fails. A's task then finishes, and the revert to A must still be
// written: B applies after A, and a skipped revert would leave T at B.
func TestSearchSyncKeepsATitlePinnedWhenTheNewerWritesSettleFailsDB(t *testing.T) {
	fx := newSearchSyncFixture(t, 10)
	fx.serveFetch()
	ctx := t.Context()
	fx.addMovie("T", "Title A")
	fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")

	fx.fake.mu.Lock()
	fx.fake.holdNext, fx.fake.failPolls = true, 1
	fx.fake.mu.Unlock()
	if _, err := fx.run(); err == nil {
		t.Fatal("run 1 succeeded, want the task poll's error")
	}
	if exists, uid := fx.unconfirmed("T"); !exists || uid == nil {
		t.Fatalf("after run 1, row = (exists %v, task %v), want a row holding A's task", exists, uid)
	}

	// From the moment run 2's request reaches Meilisearch, every statement that
	// changes a row of this test's titles fails, as a database that went away
	// would make it.
	const function = "search_sync_settle_fault"
	exec := func(sql string) {
		t.Helper()
		if _, err := fx.pool.Exec(ctx, sql); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	dropFault := func() {
		_, _ = fx.pool.Exec(context.Background(), "DROP TRIGGER IF EXISTS "+function+" ON catalog_search_unconfirmed_writes")
		_, _ = fx.pool.Exec(context.Background(), "DROP FUNCTION IF EXISTS "+function+"()")
	}
	t.Cleanup(dropFault)
	exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF starts_with(COALESCE(NEW.content_id, OLD.content_id), '%s') THEN RAISE EXCEPTION 'settle fault'; END IF;
			RETURN COALESCE(NEW, OLD);
		END $$`, function, fx.prefix))
	fx.setTitle("T", "Title B")
	fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
	fx.fake.mu.Lock()
	fx.fake.dropNext = true
	fx.fake.onDocsReq = func() {
		exec(fmt.Sprintf("CREATE TRIGGER %s BEFORE UPDATE OR DELETE ON catalog_search_unconfirmed_writes FOR EACH ROW EXECUTE FUNCTION %s()", function, function))
	}
	fx.fake.mu.Unlock()
	if _, err := fx.run(); err == nil {
		t.Fatal("run 2 succeeded, want the dropped connection's error")
	}
	dropFault()

	// A's task finishes; B's stays queued.
	fx.fake.mu.Lock()
	if len(fx.fake.held) != 2 {
		fx.fake.mu.Unlock()
		t.Fatalf("the fake holds %d tasks, want A's and B's", len(fx.fake.held))
	}
	fx.fake.applyLocked(fx.fake.held[0])
	fx.fake.held = fx.fake.held[1:]
	fx.fake.mu.Unlock()

	// T reverts to A. The index shows A, but B has not applied.
	fx.setTitle("T", "Title A")
	event := fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
	want := fx.docDigest("T")
	fx.resetSent()
	fx.requireSyncOK()
	fx.requireProcessed(true, event)
	fx.fake.finishHeld()
	if got, ok := fx.fake.stored(fx.id("T")); !ok || got.DocDigest != want {
		t.Fatalf("late write overwrote the processed revert: the index holds digest %s, want %s", got.DocDigest, want)
	}
}
