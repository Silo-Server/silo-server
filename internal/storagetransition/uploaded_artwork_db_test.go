package storagetransition

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// "Preserve personal uploads" copies every size of the artwork uploaded for
// titles and people. The restart clears the row of an upload the new storage
// lacks, so one left out is lost from the library.
func TestPreserveUploadsCopiesUploadedArtworkDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	id := fmt.Sprintf("transition-uploads-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE name = $1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE 'local/%/' || $1 || '%'`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM storage_transition_checkpoints WHERE transition_id = $1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM storage_transition_cursors WHERE transition_id = $1`, id)
	})

	base := &memoryStore{identity: "s3|old|public|", objects: map[string][]byte{}}
	var uploads []string
	// upload stores an image in two sizes and returns the key its row holds.
	upload := func(directory string) string {
		original, size := directory+"/original.r1.webp", directory+"/w500.r1.webp"
		base.objects[original], base.objects[size] = []byte(original), []byte(size)
		uploads = append(uploads, original, size)
		return original
	}
	series := "local/series/" + id + "-series"
	exec(`INSERT INTO media_items (content_id, type, title, backdrop_path, backdrop_source_path)
		VALUES ($1 || '-series', 'series', $1, $2, 'upload://sha256:a')`, id, upload(series+"/0a/backdrop"))
	exec(`INSERT INTO seasons (content_id, series_id, season_number, poster_path, poster_source_path)
		VALUES ($1 || '-s1', $1 || '-series', 1, $2, 'upload://sha256:b')`, id, upload(series+"/seasons/1/0b/poster"))
	exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, still_path, still_source_path)
		VALUES ($1 || '-e1', $1 || '-series', $1 || '-s1', 1, 1, $2, 'upload://sha256:c')`, id, upload(series+"/seasons/1/episodes/1/0c/still"))
	exec(`INSERT INTO people (id, name, photo_path, photo_source_path)
		VALUES ((SELECT coalesce(max(id), 0) + 1 FROM people), $1, $2, 'upload://sha256:d')`, id, upload("local/people/"+id+"/0d/profile"))
	exec(`INSERT INTO series_episode_orders (series_id, layout) VALUES ($1 || '-series', 'custom')`, id)
	exec(`INSERT INTO series_custom_seasons (series_id, number, poster_path, poster_source)
		VALUES ($1 || '-series', 1, $2, 'upload://sha256:e')`, id, upload(series+"/0e/poster"))
	exec(`INSERT INTO series_custom_season_uploads (series_id, source, path)
		VALUES ($1 || '-series', 'upload://sha256:f', $2)`, id, upload(series+"/0f/poster"))
	insertMovie := `INSERT INTO media_items (content_id, type, title, poster_path, poster_source_path)
		VALUES ($1, 'movie', $1, $2, $3)`
	// More than one page of upload directories.
	for i := range 60 {
		movie := fmt.Sprintf("%s-movie-%03d", id, i)
		exec(insertMovie, movie, upload("local/movies/"+movie+"/1a/poster"), "upload://sha256:1a")
	}
	// A sidecar copy lives beside uploads and stays behind.
	sidecar := "local/movies/" + id + "-sidecar/2b/poster/original.r1.webp"
	base.objects[sidecar] = []byte("sidecar")
	exec(insertMovie, id+"-sidecar", sidecar, "file:///media/poster.jpg")
	tracker := catalog.NewArtworkRevisionTracker(pool)
	if err := tracker.TrackArtworkRevision(t.Context(), sidecar, "poster", nil); err != nil {
		t.Fatal(err)
	}

	source := &fencedMemoryStore{memoryStore: base}
	source.onFence = func() {
		// An upload that finished after the first pass read the rows.
		exec(insertMovie, id+"-late", upload("local/movies/"+id+"-late/3c/poster"), "upload://sha256:3c")
		// One whose files are stored but whose row is not saved yet, after more
		// recent images than one batch of the lookup holds.
		exec(`INSERT INTO artwork_revision_gc_candidates (original_path, image_type, not_before)
			SELECT 'local/movies/' || $1 || '-old-' || i || '/5e/poster/original.r1.webp', 'poster', now()
			FROM generate_series(1, 1000) i`, id)
		unsaved := upload("local/movies/" + id + "-unsaved/4d/poster")
		if err := tracker.TrackArtworkRevision(t.Context(), unsaved, "poster", nil); err != nil {
			t.Fatal(err)
		}
	}
	target := &memoryStore{identity: "local|target", objects: map[string][]byte{}}
	settings := stagedSettings(t, stagedTarget{ID: id, Policy: PolicyPreserveUploads, Values: map[string]string{
		settingArtworkBackend: blobstore.BackendLocal, settingArtworkLocalPath: t.TempDir(),
	}})
	service := New(pool, settings, nil, source, nil)
	service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
	value, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{TransitionID: id, Policy: PolicyPreserveUploads}, func(adminjob.StorageTransitionProgress) {})
	if err != nil {
		t.Fatal(err)
	}
	assertObjects(t, "target", target, uploads, []string{sidecar})
	if result := value.(Result); result.CopiedObjects != len(uploads) {
		t.Errorf("copied objects = %d, want %d", result.CopiedObjects, len(uploads))
	}
}
