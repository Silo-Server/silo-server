package metadata

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// reservedImage is one collection image revision as an upload writes it: the
// original and every variant of its type, under one revision.
type reservedImage struct {
	original string
	keys     []string
}

func (f *collectionRetentionFixture) image(slot collectionSlot, id, seed string, variants ...string) reservedImage {
	dir := slot.prefix + "/" + id + "/" + slot.imageType
	img := reservedImage{}
	for _, variant := range variants {
		key := artworkkey.Build(dir, variant, revision(f.tag+seed), ".webp")
		img.keys = append(img.keys, key)
		if variant == artworkkey.OriginalVariant {
			img.original = key
		}
	}
	return img
}

func (img reservedImage) put(t *testing.T, store *blobstoretest.Memory) {
	t.Helper()
	for _, key := range img.keys {
		if err := store.Put(context.Background(), key, []byte(key)); err != nil {
			t.Fatal(err)
		}
	}
}

func requireStored(t *testing.T, store *blobstoretest.Memory, img reservedImage, want bool) {
	t.Helper()
	for _, key := range img.keys {
		_, err := store.Stat(context.Background(), key)
		if (err == nil) != want {
			t.Fatalf("object %s stored = %v, want %v", key, err == nil, want)
		}
	}
}

func (f *collectionRetentionFixture) reserve(t *testing.T, slot collectionSlot, img reservedImage) bool {
	t.Helper()
	held, err := catalog.NewArtworkReservations(f.pool).Reserve(context.Background(), img.original, slot.imageType, img.keys)
	if err != nil {
		t.Fatalf("Reserve %s: %v", img.original, err)
	}
	return held
}

func (f *collectionRetentionFixture) makeDue(t *testing.T, images ...reservedImage) {
	t.Helper()
	originals := make([]string, 0, len(images))
	for _, img := range images {
		originals = append(originals, img.original)
	}
	if _, err := f.pool.Exec(context.Background(), `
		UPDATE artwork_revision_gc_candidates
		SET not_before = NOW() - interval '1 hour', next_attempt_at = NOW() - interval '1 hour'
		WHERE original_path = ANY($1)`, originals); err != nil {
		t.Fatalf("make candidates due: %v", err)
	}
}

func (f *collectionRetentionFixture) collect(t *testing.T, store *blobstoretest.Memory) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := NewArtworkRevisionGarbageCollector(f.pool, store).Run(ctx); err != nil {
		t.Fatalf("collector pass: %v", err)
	}
}

func TestReuploadedCollectionImageSurvivesCollectorDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	store := blobstoretest.New()
	id := f.newID()
	variants := []string{"original", "w500", "w300"}
	a := f.image(adminPosterSlot, id, "a", variants...)
	b := f.image(adminPosterSlot, id, "b", variants...)
	a.put(t, store)
	f.insertCollection(t, adminPosterSlot, id, a.original)

	// A is replaced by B, so A waits to be collected.
	f.reserve(t, adminPosterSlot, b)
	b.put(t, store)
	f.mustSetPath(t, adminPosterSlot, id, b.original)
	f.requireQueuedAtRetention(t, a.original)

	// A is uploaded again: reserved, written, committed.
	if held := f.reserve(t, adminPosterSlot, a); held {
		t.Fatal("a path waiting for its deadline reads as held")
	}
	a.put(t, store)
	f.mustSetPath(t, adminPosterSlot, id, a.original)

	f.makeDue(t, a, b)
	f.collect(t, store)
	requireStored(t, store, a, true)
	requireStored(t, store, b, false)
}

// A lease the collector's own claim treats as free is free to a reservation too:
// a worker that died after it committed its delete, or after it claimed the row,
// never releases it, and the path would answer held until a later pass claimed
// it. A reservation over such a row rewrites it. A lease inside the collector's
// lease length stays held: its worker may still be deleting objects. The ages
// straddle artworkRevisionGCLease, which both the claim and the reservation read.
func TestCollectionReservationTakesOverAnExpiredLeaseDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	for _, tc := range []struct {
		name     string
		age      time.Duration
		wantHeld bool
	}{
		{"leased a minute ago", time.Minute, true},
		{"leased a minute inside the lease", artworkRevisionGCLease - time.Minute, true},
		{"leased a minute past the lease", artworkRevisionGCLease + time.Minute, false},
		{"leased hours ago", 3 * time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := f.image(adminPosterSlot, f.newID(), "lease", "original", "w500", "w300")
			// A worker deleted the path's objects and committed that, so the row
			// carries deleted_at and its lease; the worker is gone.
			if _, err := f.pool.Exec(context.Background(), `
				INSERT INTO artwork_revision_gc_candidates (
					original_path, image_type, object_keys, not_before, next_attempt_at, locked_at, locked_by, deleted_at
				) VALUES (
					$1, 'poster', $2, NOW() - interval '1 hour', NOW() - interval '1 hour',
					NOW() - make_interval(secs => $3::double precision), 'worker-gone',
					NOW() - make_interval(secs => $3::double precision)
				)`, img.original, []string{img.original}, tc.age.Seconds()); err != nil {
				t.Fatalf("seed the leased candidate: %v", err)
			}

			if held := f.reserve(t, adminPosterSlot, img); held != tc.wantHeld {
				t.Fatalf("Reserve of a path leased %s ago = held %v, want %v", tc.age, held, tc.wantHeld)
			}

			var keys []string
			var lockedBy string
			var leased, deleted bool
			if err := f.pool.QueryRow(context.Background(), `
				SELECT object_keys, locked_by, locked_at IS NOT NULL, deleted_at IS NOT NULL
				FROM artwork_revision_gc_candidates WHERE original_path = $1`, img.original).Scan(&keys, &lockedBy, &leased, &deleted); err != nil {
				t.Fatal(err)
			}
			if tc.wantHeld {
				if !slices.Equal(keys, []string{img.original}) || lockedBy != "worker-gone" || !leased || !deleted {
					t.Fatalf("a held reservation changed the row: keys %v, locked by %q, leased %v, deleted %v", keys, lockedBy, leased, deleted)
				}
				return
			}
			if !slices.Equal(keys, img.keys) || lockedBy != "" || leased || deleted {
				t.Fatalf("a reservation over an expired lease left keys %v, locked by %q, leased %v, deleted %v; want its own keys %v, free, not deleted", keys, lockedBy, leased, deleted, img.keys)
			}
			f.requireQueuedAtRetention(t, img.original)
		})
	}
}
