package backup

import (
	"context"
	"slices"
	"strconv"
	"testing"
)

// TestRestoredCollectionImagesAreReservedBeforeTheyAreCopiedDB: a restore that
// creates an admin collection from a backup reserves the keys of the images it
// copies with the revision collector before it writes them, so the collector
// cannot delete them between the copy and the restore's commit. While a
// collector worker holds the image's path, the collection's restore fails and
// copies nothing; once the worker is gone, the restore pushes the path's
// deadline out by the retention and records the copied keys.
//
// The collection's id is free again after the loss, so the restore copies to
// the paths the backup names, which a replaced earlier revision may have queued
// for deletion.
func TestRestoredCollectionImagesAreReservedBeforeTheyAreCopiedDB(t *testing.T) {
	f := newSelectiveFixture(t)
	ctx := t.Context()
	seed := seedSelective(t, f.pool, f.settings, f.store)
	source, err := backupUnderLock(t, f.svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	f.lose(t, seed)
	poster := "collection-images/" + seed.collectionID + "/poster/original.abcd.jpg"
	posterVariant := "collection-images/" + seed.collectionID + "/poster/w300.abcd.jpg"
	// The images are gone from storage, as in a real loss, so a copy is visible.
	if _, err := f.store.Delete(ctx, []string{poster, posterVariant}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path = $1`, poster)
	})
	// A collector worker leased the path 1 minute ago, so it may be deleting
	// objects the restore would write.
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO artwork_revision_gc_candidates (original_path, image_type, object_keys, not_before, next_attempt_at, locked_at, locked_by)
		VALUES ($1, 'poster', $2, NOW() + interval '5 hours', NOW() + interval '5 hours', NOW() - interval '1 minute', 'worker-held')`,
		poster, []string{poster}); err != nil {
		t.Fatal(err)
	}
	preview, err := f.svc.Preview(ctx, source.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	collectionRef := collectionItemID(seed.collectionID)
	selection := map[string][]string{
		SectionLibraries:   {strconv.Itoa(seed.libraryID), strconv.Itoa(seed.library2ID)},
		SectionCollections: {collectionRef},
	}

	report, err := f.restore(t, source.ID, preview.Digest, selection, &testFence{pool: f.pool})
	if err != nil {
		t.Fatal(err)
	}
	if got := reportOutcomes(report)[SectionCollections+":"+collectionRef]; got != OutcomeFailed {
		t.Fatalf("collection whose image path a collector worker holds = %s (%+v), want failed", got, report.Items)
	}
	for _, key := range []string{poster, posterVariant} {
		if _, err := f.store.Stat(ctx, key); err == nil {
			t.Fatalf("the restore copied %s while the collector held its path", key)
		}
	}
	var keys []string
	var heldBy string
	if err := f.pool.QueryRow(ctx, `SELECT object_keys, locked_by FROM artwork_revision_gc_candidates WHERE original_path = $1`, poster).Scan(&keys, &heldBy); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{poster}) || heldBy != "worker-held" {
		t.Fatalf("a held reservation changed the collector's row: keys %v, held by %q", keys, heldBy)
	}
	if n := countRows(t, f.pool, `SELECT count(*) FROM library_collections WHERE id = $1`, seed.collectionID); n != 0 {
		t.Fatalf("a failed collection left %d rows", n)
	}

	// The worker is gone and its row is due. The restore runs again, reserves
	// the path, and copies.
	if _, err := f.pool.Exec(ctx, `
		UPDATE artwork_revision_gc_candidates
		SET locked_at = NULL, locked_by = '', not_before = NOW() - interval '1 hour', next_attempt_at = NOW() - interval '1 hour'
		WHERE original_path = $1`, poster); err != nil {
		t.Fatal(err)
	}
	if report, err = f.restore(t, source.ID, preview.Digest, selection, &testFence{pool: f.pool}); err != nil {
		t.Fatal(err)
	}
	if got := reportOutcomes(report)[SectionCollections+":"+collectionRef]; got != OutcomeRestored {
		t.Fatalf("collection whose path the collector no longer holds = %s (%+v), want restored", got, report.Items)
	}
	for _, key := range []string{poster, posterVariant} {
		if _, err := f.store.Stat(ctx, key); err != nil {
			t.Fatalf("restored image %s: %v", key, err)
		}
	}
	var imageType string
	var deferred bool
	if err := f.pool.QueryRow(ctx, `
		SELECT image_type, object_keys, not_before > NOW() + interval '75 hours' AND next_attempt_at > NOW() + interval '75 hours'
		FROM artwork_revision_gc_candidates WHERE original_path = $1`, poster).Scan(&imageType, &keys, &deferred); err != nil {
		t.Fatal(err)
	}
	slices.Sort(keys)
	if want := []string{poster, posterVariant}; imageType != "poster" || !slices.Equal(keys, want) || !deferred {
		t.Fatalf("collector row after the restore: type %q, keys %v, deadline 75h away %v; want poster, %v, true", imageType, keys, deferred, want)
	}
}
