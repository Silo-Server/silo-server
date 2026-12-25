package metadata

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore"
)

// presentObjects reports the keys it holds as present and any other as missing.
type presentObjects map[string]bool

func (p presentObjects) Stat(_ context.Context, key string) (blobstore.ObjectInfo, error) {
	if p[key] {
		return blobstore.ObjectInfo{}, nil
	}
	return blobstore.ObjectInfo{}, blobstore.ErrNotFound
}

// An uploaded image's row is the only pointer to its object: a bulk reset
// must keep the row while the object survives and clear it once it is gone.
func TestArtworkReconcileBulkResetVerifiesUploadsDB(t *testing.T) {
	pool := storedArtworkReleaseTestPool(t)
	ctx := t.Context()
	const (
		kept = "local/movies/up-kept/1a2b3c4d/poster/original.r1.webp"
		lost = "local/movies/up-lost/5e6f7a8b/poster/original.r1.webp"
	)
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, locked_fields, poster_path, poster_source_path) VALUES
		('provider', 'movie', '{}', 'tmdb/movies/1/poster/original.r1.webp', 'tmdb://poster/p.jpg'),
		('sidecar', 'movie', '{}', 'local/movies/2/poster/original.r1.webp', 'file:///m/poster.jpg?v=1-1'),
		('up-kept', 'movie', '{10}', $1, 'upload://sha256:aa'),
		('up-lost', 'movie', '{10}', $2, 'upload://sha256:bb')`, kept, lost); err != nil {
		t.Fatal(err)
	}
	var surface artworkSweepSurface
	for _, s := range artworkSweepSurfaces() {
		if s.name == "item posters" {
			surface = s
		}
	}

	r := &ArtworkCacheReconciler{pool: pool, s3: presentObjects{kept: true}}
	var stats ArtworkReconcileStats
	if err := r.bulkResetSurface(ctx, surface, &stats); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"provider": "tmdb://poster/p.jpg",
		"sidecar":  "",
		"up-kept":  kept,
		"up-lost":  "",
	}
	for id, path := range want {
		var got string
		if err := pool.QueryRow(ctx, `SELECT poster_path FROM media_items WHERE content_id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != path {
			t.Errorf("%s poster_path = %q, want %q", id, got, path)
		}
	}
}

// Catalog reads trust the publication manifest, so the verify sweep checks every
// size a revision published, not only the stored key. A provider poster missing
// one size is reset to its source like a missing stored key. Uploaded and
// sidecar posters keep their intact originals and are reported: clearing an
// upload loses it, and a refresh does not restore a locked sidecar.
func TestArtworkReconcileFindsMissingPublishedSizeDB(t *testing.T) {
	pool := storedArtworkReleaseTestPool(t)
	ctx := t.Context()
	const (
		provider = "tmdb/movies/9/poster/original.r1.webp"
		uploaded = "local/movies/up/1a2b3c4d/poster/original.r1.webp"
		sidecar  = "local/movies/side/5e6f7a8b/poster/original.r1.webp"
	)
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, locked_fields, poster_path, poster_source_path) VALUES
		('provider', 'movie', '{}', $1, 'tmdb://poster/p.jpg'),
		('uploaded', 'movie', '{10}', $2, 'upload://sha256:aa'),
		('sidecar', 'movie', '{}', $3, 'file:///m/poster.jpg?v=1-1')`, provider, uploaded, sidecar); err != nil {
		t.Fatal(err)
	}
	for _, original := range []string{provider, uploaded, sidecar} {
		if _, err := pool.Exec(ctx, `INSERT INTO artwork_revision_gc_candidates (original_path, image_type, object_keys, published_keys, not_before)
			VALUES ($1, 'poster', $2, $2, NOW())`, original, []string{original, variantKey(original, "w500")}); err != nil {
			t.Fatal(err)
		}
	}
	var surface artworkSweepSurface
	for _, s := range artworkSweepSurfaces() {
		if s.name == "item posters" {
			surface = s
		}
	}
	// Every original survives; every w500 size was deleted outside Silo.
	r := &ArtworkCacheReconciler{pool: pool, s3: presentObjects{provider: true, uploaded: true, sidecar: true}}
	var stats ArtworkReconcileStats
	if err := r.sweepSurface(ctx, surface, &stats, func(int) {}); err != nil {
		t.Fatal(err)
	}
	if stats.Checked != 3 || stats.Requeued != 1 || stats.Cleared != 0 || stats.Unrecovered != 2 || stats.Verified != 0 {
		t.Fatalf("stats = %#v, want the provider poster reset and the other two kept and reported", stats)
	}
	for id, path := range map[string]string{"provider": "tmdb://poster/p.jpg", "uploaded": uploaded, "sidecar": sidecar} {
		var got string
		if err := pool.QueryRow(ctx, `SELECT poster_path FROM media_items WHERE content_id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != path {
			t.Errorf("%s poster_path = %q, want %q", id, got, path)
		}
	}
}

// A live TV image whose object is gone from the bucket is cleared, so list
// reads hand out the server's route again, which fetches and stores it anew;
// one whose object is there is kept.
func TestArtworkReconcileClearsAMissingTVImageDB(t *testing.T) {
	pool := storedArtworkReleaseTestPool(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `CREATE TABLE tv_image_objects (kind TEXT NOT NULL, digest TEXT NOT NULL, store TEXT NOT NULL,
		original_key TEXT NOT NULL, fetched_at TIMESTAMPTZ NOT NULL DEFAULT now(), named_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (kind, digest))`); err != nil {
		t.Fatal(err)
	}
	const (
		gone = "tv-images/logos/00000000000000000000000000000001/00000001/logo/original.r1.webp"
		kept = "tv-images/logos/00000000000000000000000000000002/00000001/logo/original.r1.webp"
	)
	if _, err := pool.Exec(ctx, `INSERT INTO tv_image_objects (kind, digest, store, original_key) VALUES
		('channel-logo', '00000000000000000000000000000001', 's3|x', $1),
		('channel-logo', '00000000000000000000000000000002', 's3|x', $2)`, gone, kept); err != nil {
		t.Fatal(err)
	}
	var surface artworkSweepSurface
	for _, s := range artworkSweepSurfaces() {
		if s.table == "tv_image_objects" {
			surface = s
		}
	}
	if surface.table == "" {
		t.Fatal("live TV images are not a reconcile surface")
	}
	r := &ArtworkCacheReconciler{pool: pool, s3: presentObjects{kept: true}}
	var stats ArtworkReconcileStats
	if err := r.sweepSurface(ctx, surface, &stats, func(int) {}); err != nil {
		t.Fatal(err)
	}
	for digest, want := range map[string]string{"00000000000000000000000000000001": "", "00000000000000000000000000000002": kept} {
		var got string
		if err := pool.QueryRow(ctx, `SELECT original_key FROM tv_image_objects WHERE digest = $1`, digest).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: original_key %q, want %q", digest, got, want)
		}
	}
}
