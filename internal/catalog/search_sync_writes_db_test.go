package catalog

import (
	"errors"
	"maps"
	"testing"

	"github.com/jackc/pgx/v5"
)

// serveFetch makes the fake answer documents/fetch from its index.
func (fx *searchSyncFixture) serveFetch() {
	fx.t.Helper()
	fx.fake.mu.Lock()
	defer fx.fake.mu.Unlock()
	fx.fake.fetch = searchSyncFetchServes
}

// resetSent forgets the requests the fake recorded.
func (fx *searchSyncFixture) resetSent() {
	fx.t.Helper()
	fx.fake.mu.Lock()
	defer fx.fake.mu.Unlock()
	fx.fake.docs, fx.fake.raw, fx.fake.deletes = nil, nil, nil
}

func (fx *searchSyncFixture) setTitle(name, title string) {
	fx.t.Helper()
	if _, err := fx.pool.Exec(fx.t.Context(),
		`UPDATE media_items SET title = $2 WHERE content_id = $1`, fx.id(name), title); err != nil {
		fx.t.Fatal(err)
	}
}

// docDigest returns the doc_digest the title's document carries now.
func (fx *searchSyncFixture) docDigest(name string) string {
	fx.t.Helper()
	docs, err := fx.indexer.LoadDocumentsByIDs(fx.t.Context(), []string{fx.id(name)}, nil, fx.settings.Embedder, fx.settings.SemanticEnabled, false)
	if err != nil || len(docs) != 1 {
		fx.t.Fatalf("loading %s: %d documents, err %v", name, len(docs), err)
	}
	return docs[0].DocDigest
}

// unconfirmed reports whether the title has a row for the active index, and its
// task UID (nil when the row has none).
func (fx *searchSyncFixture) unconfirmed(name string) (exists bool, taskUID *int64) {
	fx.t.Helper()
	err := fx.pool.QueryRow(fx.t.Context(), `
		SELECT task_uid FROM catalog_search_unconfirmed_writes
		WHERE provider = $1 AND index_uid = $2 AND content_id = $3`,
		SearchProviderMeilisearch, fx.state.ActiveIndexUID, fx.id(name)).Scan(&taskUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		fx.t.Fatal(err)
	}
	return true, taskUID
}

func (fx *searchSyncFixture) requireSentCounts(want map[string]int) {
	fx.t.Helper()
	if got := fx.sentCounts(); !maps.Equal(got, want) {
		fx.t.Errorf("documents sent per title = %v, want %v", got, want)
	}
}

func (fx *searchSyncFixture) requireSyncOK() CatalogSearchIndexSyncStats {
	fx.t.Helper()
	stats, err := fx.run()
	if err != nil {
		fx.t.Fatalf("sync: %v", err)
	}
	return stats
}

// requireRebuildPublishDropsTheOldRows publishes a new index the way a rebuild
// does, and expects the old index's row for the title gone and the title, which
// the new index holds as it was, sent no more.
func (fx *searchSyncFixture) requireRebuildPublishDropsTheOldRows(name string) {
	fx.t.Helper()
	const nextIndex = "sync-test-index-2"
	if err := fx.indexer.events.UpdateStateAfterRebuild(fx.t.Context(), SearchProviderMeilisearch, nextIndex, 1, "fingerprint", 2, 0); err != nil {
		fx.t.Fatal(err)
	}
	if exists, _ := fx.unconfirmed(name); exists {
		fx.t.Fatal("the rebuild's publish left a row for the old index")
	}
	fx.state.ActiveIndexUID = nextIndex
	fx.addEvent(fx.pool, SearchIndexEventUpsert, name, "")
	fx.resetSent()
	stats := fx.requireSyncOK()
	fx.requireSentCounts(map[string]int{})
	if stats.Unchanged != 1 {
		fx.t.Errorf("unchanged = %d after the rebuild, want 1", stats.Unchanged)
	}
}

// A title whose write may still apply is written in full until Silo has seen the
// write finish, so a late write can never leave an older state than the one the
// next sync would have sent: title T goes A -> B, the answer to B's write is
// lost, and T reverts to A. Skipping T because the index still shows A would
// let B register and apply afterwards, and T would stay at B.
func TestSearchSyncWritesATitleWhoseEarlierWriteIsUnconfirmedDB(t *testing.T) {
	t.Run("a write of unknown fate", func(t *testing.T) {
		fx := newSearchSyncFixture(t, 10)
		fx.serveFetch()
		fx.addMovie("T", "Title A")
		fx.addMovie("U", "Unrelated")
		fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
		fx.runUntilCaughtUp()
		digestA := fx.docDigest("T")
		if stored, ok := fx.fake.stored(fx.id("T")); !ok || stored.DocDigest != digestA {
			t.Fatalf("after the first sync the index holds %+v (present %v), want digest %s", stored, ok, digestA)
		}
		if exists, _ := fx.unconfirmed("T"); exists {
			t.Fatal("a finished write left a row")
		}

		// Run 1 sends B; the fake accepts it and closes the connection with no
		// answer, so Silo cannot tell whether it registered.
		fx.setTitle("T", "Title B")
		fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
		fx.fake.mu.Lock()
		fx.fake.dropNext = true
		fx.fake.mu.Unlock()
		if _, err := fx.run(); err == nil {
			t.Fatal("run 1 succeeded, want the dropped connection's error")
		}
		if exists, uid := fx.unconfirmed("T"); !exists || uid != nil {
			t.Fatalf("after a write of unknown fate, row = (exists %v, task %v), want a row with no task", exists, uid)
		}

		// Run 2 syncs another title; T's backed-off event waits.
		fx.addEvent(fx.pool, SearchIndexEventUpsert, "U", "")
		fx.resetSent()
		fx.requireSyncOK()
		fx.requireSentCounts(map[string]int{"U": 1})

		// T reverts to A. The index still shows A, because B has not registered,
		// but run 3 must send A: B applies first, then A.
		fx.setTitle("T", "Title A")
		fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
		fx.resetSent()
		fx.requireSyncOK()
		fx.requireSentCounts(map[string]int{"T": 1})
		fx.fake.finishHeld()
		if stored, _ := fx.fake.stored(fx.id("T")); stored.DocDigest != digestA {
			t.Errorf("T ends at digest %s, want %s: the late write overwrote the revert", stored.DocDigest, digestA)
		}

		// A no-op event still sends T: the row stays until the index changes.
		fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
		fx.resetSent()
		fx.requireSyncOK()
		fx.requireSentCounts(map[string]int{"T": 1})

		fx.requireRebuildPublishDropsTheOldRows("T")
	})

	t.Run("a write with a known task", func(t *testing.T) {
		fx := newSearchSyncFixture(t, 10)
		fx.serveFetch()
		fx.addMovie("T", "Title A")
		fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
		fx.runUntilCaughtUp()

		// Run 1 gets a task UID for B, then polling the task fails. The fake
		// holds the task, so it has not applied.
		fx.setTitle("T", "Title B")
		fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
		fx.fake.mu.Lock()
		fx.fake.holdNext, fx.fake.failPolls = true, 1
		fx.fake.mu.Unlock()
		if _, err := fx.run(); err == nil {
			t.Fatal("run 1 succeeded, want the task poll's error")
		}
		fx.fake.mu.Lock()
		task := fx.fake.lastTask
		fx.fake.mu.Unlock()
		if exists, uid := fx.unconfirmed("T"); !exists || uid == nil || *uid != task {
			t.Fatalf("after a registered write, row = (exists %v, task %v), want task %d", exists, uid, task)
		}

		// While the task is held, a no-op event still sends T in full.
		fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
		fx.resetSent()
		fx.requireSyncOK()
		fx.requireSentCounts(map[string]int{"T": 1})
		if exists, uid := fx.unconfirmed("T"); !exists || uid == nil || *uid != task {
			t.Errorf("after a held task, row = (exists %v, task %v), want task %d to stay until its lookup finishes", exists, uid, task)
		}

		// The write above queued behind the held task, so the task has applied: the
		// next no-op event finds it finished and sends nothing.
		fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
		fx.resetSent()
		fx.requireSyncOK()
		fx.requireSentCounts(map[string]int{})
		if exists, _ := fx.unconfirmed("T"); exists {
			t.Error("a finished task left its row")
		}
	})
}
