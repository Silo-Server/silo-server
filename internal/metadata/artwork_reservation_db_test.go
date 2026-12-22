package metadata

import (
	"context"
	"errors"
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

func (f *collectionRetentionFixture) candidateKeys(t *testing.T, path string) []string {
	t.Helper()
	var keys []string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT object_keys FROM artwork_revision_gc_candidates WHERE original_path = $1`, path).Scan(&keys); err != nil {
		t.Fatalf("read candidate %s: %v", path, err)
	}
	return keys
}

func TestReplacedCollectionBackdropKeepsReservedKeysDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	id := f.newID()
	variants := []string{"original", "w1280", "w300"}
	a := f.image(adminBackdropSlot, id, "a", variants...)
	b := f.image(adminBackdropSlot, id, "b", variants...)
	c := f.image(adminBackdropSlot, id, "c", variants...)
	f.insertCollection(t, adminBackdropSlot, id, a.original)

	if held := f.reserve(t, adminBackdropSlot, b); held {
		t.Fatal("a fresh path reads as held")
	}
	f.mustSetPath(t, adminBackdropSlot, id, b.original)
	if held := f.reserve(t, adminBackdropSlot, c); held {
		t.Fatal("a fresh path reads as held")
	}
	f.mustSetPath(t, adminBackdropSlot, id, c.original)

	// B is displaced by the trigger, which keeps the keys B's reservation
	// recorded instead of expanding the ladder of a poster.
	if got := f.candidateKeys(t, b.original); !slices.Equal(got, b.keys) {
		t.Fatalf("displaced backdrop keys = %v, want exactly %v", got, b.keys)
	}
	f.requireQueuedAtRetention(t, b.original)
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

func TestCollectionReservationHeldWhileCollectorWorksDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	id := f.newID()
	a := f.image(adminPosterSlot, id, "a", "original", "w500", "w300")
	f.insertCollection(t, adminPosterSlot, id, a.original)
	// The collector holds A's row: a worker leased it and may be deleting its
	// objects.
	if _, err := f.pool.Exec(context.Background(), `
		INSERT INTO artwork_revision_gc_candidates (original_path, image_type, object_keys, not_before, next_attempt_at, locked_at, locked_by)
		VALUES ($1, 'poster', $2, NOW() + interval '5 hours', NOW() + interval '5 hours', NOW(), 'worker-held')`,
		a.original, []string{a.original}); err != nil {
		t.Fatalf("seed leased candidate: %v", err)
	}

	if held := f.reserve(t, adminPosterSlot, a); !held {
		t.Fatal("Reserve of a leased path reported it free")
	}

	var keys []string
	var leased, deadlineKept bool
	if err := f.pool.QueryRow(context.Background(), `
		SELECT object_keys, locked_at IS NOT NULL AND locked_by = 'worker-held',
		       not_before BETWEEN NOW() + interval '4 hours' AND NOW() + interval '5 hours 1 minute'
		FROM artwork_revision_gc_candidates WHERE original_path = $1`, a.original).Scan(&keys, &leased, &deadlineKept); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{a.original}) || !leased || !deadlineKept {
		t.Fatalf("a held reservation changed the row: keys %v, leased %v, deadline kept %v", keys, leased, deadlineKept)
	}
	var current string
	if err := f.pool.QueryRow(context.Background(), `SELECT poster_url FROM library_collections WHERE id = $1`, id).Scan(&current); err != nil {
		t.Fatal(err)
	}
	if current != a.original {
		t.Fatalf("collection names %q, want it unchanged at %q", current, a.original)
	}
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

// While a collector pass is deleting storage objects it holds the row locks of
// its whole batch. A reservation of one of those paths reports held at once;
// it does not wait for the pass to finish.
func TestCollectionReservationHeldDuringStorageDeleteDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	img := f.image(adminPosterSlot, f.newID(), "active-delete", "original", "w500", "w300")
	if f.reserve(t, adminPosterSlot, img) {
		t.Fatal("setup: a new path reads as held")
	}
	f.makeDue(t, img)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	deleter := &blockingArtworkRevisionDeleter{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := NewArtworkRevisionGarbageCollector(f.pool, deleter).Run(ctx)
		done <- err
	}()
	defer func() {
		close(deleter.release)
		if err := <-done; err != nil {
			t.Errorf("collector pass: %v", err)
		}
	}()
	select {
	case <-deleter.started:
	case <-ctx.Done():
		t.Fatal("setup: the collector never reached the storage delete")
	}

	// The cutoff is only a test bound: a reservation that waits for the pass
	// runs into it.
	reserveCtx, stopReserve := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stopReserve()
	held, err := catalog.NewArtworkReservations(f.pool).Reserve(reserveCtx, img.original, adminPosterSlot.imageType, img.keys)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("Reserve waited for the collector's storage delete instead of reporting the path held")
	}
	if err != nil || !held {
		t.Fatalf("Reserve = held %v, error %v, want held true and no error", held, err)
	}
}

// A reservation holds its row lock until its transaction ends. A second
// reservation of the same path, with no collector involved, also reports held
// at once and leaves the row as the first transaction left it.
func TestCollectionReservationHeldWhileAnotherReservationHoldsRowDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	id := f.newID()
	img := f.image(adminPosterSlot, id, "busy-row", "original", "w500", "w300")
	if f.reserve(t, adminPosterSlot, img) {
		t.Fatal("setup: a new path reads as held")
	}
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin the transaction that holds the row: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var locked string
	if err := tx.QueryRow(ctx, `
		SELECT original_path FROM artwork_revision_gc_candidates
		WHERE original_path = $1 FOR UPDATE`, img.original).Scan(&locked); err != nil {
		t.Fatalf("lock the row: %v", err)
	}

	// The cutoff is only a test bound: a reservation that waits for the lock
	// runs into it.
	reserveCtx, stopReserve := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stopReserve()
	changed := f.image(adminPosterSlot, id, "busy-row-changed", "original", "w500", "w300")
	held, err := catalog.NewArtworkReservations(f.pool).Reserve(reserveCtx, img.original, adminPosterSlot.imageType, changed.keys)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("Reserve waited for a row another transaction holds instead of reporting the path held")
	}
	if err != nil || !held {
		t.Fatalf("Reserve = held %v, error %v, want held true and no error", held, err)
	}
	if got := f.candidateKeys(t, img.original); !slices.Equal(got, img.keys) {
		t.Fatalf("a held reservation changed the row's keys to %v, want %v", got, img.keys)
	}
}

// With no row for the path yet, the reservation's read finds nothing to lock,
// and its insert would wait for another transaction's uncommitted insert of the
// same path. It reports held at once instead.
func TestCollectionReservationHeldWhileAnotherInsertIsUncommittedDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	img := f.image(adminPosterSlot, f.newID(), "uncommitted-insert", "original", "w500", "w300")
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin the transaction that inserts the row: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO artwork_revision_gc_candidates (original_path, image_type, object_keys, not_before, next_attempt_at)
		VALUES ($1, $2, $3, NOW() + interval '76 hours', NOW() + interval '76 hours')`,
		img.original, adminPosterSlot.imageType, img.keys); err != nil {
		t.Fatalf("insert the row without committing: %v", err)
	}

	// The cutoff is only a test bound: a reservation that waits for the
	// insert runs into it.
	reserveCtx, stopReserve := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stopReserve()
	held, err := catalog.NewArtworkReservations(f.pool).Reserve(reserveCtx, img.original, adminPosterSlot.imageType, img.keys)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("Reserve waited for another transaction's uncommitted insert instead of reporting the path held")
	}
	if err != nil || !held {
		t.Fatalf("Reserve = held %v, error %v, want held true and no error", held, err)
	}
}

func TestUncommittedCollectionUploadIsCollectedDB(t *testing.T) {
	f := newCollectionRetentionFixture(t)
	store := blobstoretest.New()
	id := f.newID()
	variants := []string{"original", "w500", "w300"}
	current := f.image(adminPosterSlot, id, "current", variants...)
	lost := f.image(adminPosterSlot, id, "lost", variants...)
	current.put(t, store)
	f.insertCollection(t, adminPosterSlot, id, current.original)

	// An upload reserved and wrote its revision, then died before it pointed
	// the collection at it.
	f.reserve(t, adminPosterSlot, lost)
	lost.put(t, store)

	f.makeDue(t, lost)
	f.collect(t, store)
	requireStored(t, store, lost, false)
	requireStored(t, store, current, true)
}
