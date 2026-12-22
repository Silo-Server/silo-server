package catalog

import (
	"slices"
	"testing"
)

// A rebuild marks exactly the events that were pending when it started. Event
// IDs come from a sequence, so a transaction can take an ID below one that
// commits first and commit after the rebuild's scan read its title: marking
// every event up to the highest ID would mark that event processed without
// indexing its change.
func TestSearchRebuildLeavesAnEventCommittedAfterTheScanPendingDB(t *testing.T) {
	fx := newSearchSyncFixture(t, 10)
	ctx := t.Context()
	fx.addMovie("T1", "Before")
	fx.addMovie("T2", "Other")

	// A second connection takes the lower event ID and edits T1's title, but does
	// not commit until the rebuild's first document request: after the scan read
	// T1 as "Before".
	tx, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	low := fx.addEvent(tx, SearchIndexEventUpsert, "T1", "")
	if _, err := tx.Exec(ctx, `UPDATE media_items SET title = 'After' WHERE content_id = $1`, fx.id("T1")); err != nil {
		t.Fatal(err)
	}
	high := fx.addEvent(fx.pool, SearchIndexEventUpsert, "T2", "")
	if high <= low {
		t.Fatalf("event IDs = %d then %d, want the committed event's ID above the open one's", low, high)
	}
	fx.fake.mu.Lock()
	fx.fake.onDocsReq = func() {
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("committing the second connection: %v", err)
		}
	}
	fx.fake.mu.Unlock()

	if _, err := fx.indexer.rebuildLocked(ctx, nil, fx.settings, fx.client); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	fx.requireOnlyEvents(low, high)
	fx.requireProcessed(true, high)
	fx.requireProcessed(false, low)

	fx.fake.mu.Lock()
	fx.fake.docs, fx.fake.deletes = nil, nil
	fx.fake.mu.Unlock()
	if _, err := fx.run(); err != nil {
		t.Fatalf("sync after the rebuild: %v", err)
	}
	if got, want := fx.sent(), []searchSyncDoc{{ContentID: "T1", Title: "After"}}; !slices.Equal(got, want) {
		t.Errorf("the sync after the rebuild sent %v, want %v", got, want)
	}
	fx.requireProcessed(true, low)
}

// An event that commits after the rebuild reads the highest event ID is still
// one of the pending events it covers. The published watermark must reach it:
// PruneProcessed keeps every event above the watermark, so on a server that then
// goes idle the processed event would never be pruned.
func TestSearchRebuildWatermarkCoversEveryEventItMarksDB(t *testing.T) {
	fx := newSearchSyncFixture(t, 10)
	ctx := t.Context()
	fx.addMovie("T1", "Title")
	event := fx.addEvent(fx.pool, SearchIndexEventUpsert, "T1", "")

	covered, highWater, err := fx.indexer.rebuildCoverage(ctx, event-1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(covered, event) || highWater < event {
		t.Errorf("rebuild covers events %v with watermark %d, want event %d covered and the watermark at or above it", covered, highWater, event)
	}
}
