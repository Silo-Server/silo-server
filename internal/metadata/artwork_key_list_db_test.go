package metadata

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// TestArtworkKeyListIsStoredOnceDB tracks a finished upload: its key list is
// stored once, still proves which sizes exist, and still names every object
// the collector has to delete.
func TestArtworkKeyListIsStoredOnceDB(t *testing.T) {
	pool := artworkRevisionGCTestPool(t)
	ctx := t.Context()
	original := fmt.Sprintf("tmdb/movies/%d/poster/original.once.webp", time.Now().UnixNano())
	// A size no current ladder names, as an earlier one stored.
	retired := artworkkey.Variant(original, "w780")
	keys := append(artworkkey.ObjectKeys(original, ImageCacheImagePoster), retired)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path = $1`, original)
	})
	tracker := catalog.NewArtworkRevisionTracker(pool)
	// Only the first upload of a revision may skip looking for its objects.
	for _, want := range []bool{true, false} {
		if created, err := tracker.StartArtworkRevision(ctx, original, ImageCacheImagePoster); err != nil || created != want {
			t.Fatalf("StartArtworkRevision = %v, %v, want %v", created, err, want)
		}
	}
	if err := tracker.TrackArtworkRevision(ctx, original, ImageCacheImagePoster, keys); err != nil {
		t.Fatal(err)
	}

	var id int64
	var objectKeys, publishedKeys []string
	var missingRung bool
	if err := pool.QueryRow(ctx, `
		SELECT id, object_keys, published_keys, `+ladderMissingRungSQL("$1", ladderRungLiteral(ImageCacheImagePoster))+`
		FROM artwork_revision_gc_candidates WHERE original_path = $1`, original).Scan(&id, &objectKeys, &publishedKeys, &missingRung); err != nil {
		t.Fatal(err)
	}
	if len(objectKeys) != 0 || !slices.Equal(publishedKeys, keys) {
		t.Errorf("object_keys %v and published_keys %v, want the list in published_keys alone", objectKeys, publishedKeys)
	}
	if missingRung {
		t.Error("the size backfill would cache the revision again")
	}

	const worker = "key-list-test"
	if _, err := pool.Exec(ctx, `UPDATE artwork_revision_gc_candidates SET locked_at = NOW(), locked_by = $2 WHERE id = $1`, id, worker); err != nil {
		t.Fatal(err)
	}
	deleter := &blockingArtworkRevisionDeleter{started: make(chan struct{})}
	collector := NewArtworkRevisionGarbageCollector(pool, deleter)
	if _, _, err := collector.processCandidatesToHeal(ctx, []artworkRevisionGCCandidate{{id: id, originalPath: original}}, worker); err != nil {
		t.Fatal(err)
	}
	if len(deleter.deleted) != 1 || !slices.Equal(slices.Sorted(slices.Values(deleter.deleted[0])), slices.Sorted(slices.Values(keys))) {
		t.Errorf("the collector deleted %v, want %v", deleter.deleted, keys)
	}
}
