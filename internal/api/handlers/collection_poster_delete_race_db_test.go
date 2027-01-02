package handlers

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// secondPutStore runs onSecondPut before it stores the second object, so a
// test can act while an upload has written one of its objects and not the rest.
type secondPutStore struct {
	*blobstoretest.Memory
	puts        int
	onSecondPut func()
	onDelete    func()
}

func (s *secondPutStore) Delete(ctx context.Context, keys []string) (int, error) {
	if s.onDelete != nil {
		s.onDelete()
	}
	return s.Memory.Delete(ctx, keys)
}

func (s *secondPutStore) Put(ctx context.Context, key string, data []byte) error {
	s.puts++
	if s.puts == 2 {
		s.onSecondPut()
	}
	return s.Memory.Put(ctx, key, data)
}

// A collection deleted while an upload writes its image has removed its
// artwork before the upload's last objects land. The upload removes what it
// wrote and reports the collection gone.
func TestImageUploadDuringCollectionDeleteLeavesNoObjectsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	reservations := catalog.NewArtworkReservations(pool)

	// run uploads through upload, deletes the collection through remove while
	// the objects are written, and returns the upload's error.
	run := func(t *testing.T, store *secondPutStore, prefix, id string, upload, remove func() error) error {
		t.Helper()
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE $1`, prefix+"/"+id+"/%")
		})
		store.onSecondPut = func() {
			if err := remove(); err != nil {
				t.Errorf("delete during the upload: %v", err)
			}
		}
		uploadErr := upload()
		if store.puts < 2 {
			t.Fatalf("the upload wrote %d objects, so the delete never ran", store.puts)
		}
		left, _, err := store.List(ctx, prefix+"/"+id+"/", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, object := range left {
			t.Errorf("deleted collection keeps %s", object.Key)
		}
		return uploadErr
	}

	t.Run("personal poster", func(t *testing.T) {
		h, userID, profileID, id := newPersonalCollectionDB(t, pool)
		store := &secondPutStore{Memory: blobstoretest.New()}
		h.ArtworkStore = store

		err := run(t, store, userCollectionImagePrefix, id, func() error {
			_, err := h.UploadPersonalCollectionPoster(ctx, userID, profileID, id, testCollectionPosterJPEG(t))
			return err
		}, func() error { return h.DeletePersonalCollection(ctx, userID, profileID, id) })
		if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusNotFound {
			t.Errorf("upload error = %v, want a 404", err)
		}
	})

	t.Run("server backdrop", func(t *testing.T) {
		id, _ := newServerCollectionDB(t, pool)
		store := &secondPutStore{Memory: blobstoretest.New()}
		h := &LibraryCollectionHandler{repo: catalog.NewLibraryCollectionRepository(pool), ArtworkStore: store, ArtworkReservations: reservations}
		// A selective restore starting during storage deletion must be
		// refused before it can write the same objects.
		store.onDelete = func() {
			var path string
			var keys []string
			if err := pool.QueryRow(ctx, `SELECT original_path, object_keys FROM artwork_revision_gc_candidates WHERE original_path LIKE $1`,
				adminCollectionImagePrefix+"/"+id+"/%").Scan(&path, &keys); err != nil {
				t.Fatal(err)
			}
			held, err := reservations.Reserve(ctx, path, adminCollectionBackdrop, keys)
			if err != nil || !held {
				t.Errorf("reservation during delete = (%v, %v), want held", held, err)
			}
		}

		err := run(t, store, adminCollectionImagePrefix, id, func() error {
			return h.UploadAdminCollectionArtwork(ctx, id, adminCollectionBackdrop, testCollectionPosterJPEG(t))
		}, func() error { return h.deleteServerCollection(ctx, id) })
		if !errors.Is(err, catalog.ErrLibraryCollectionNotFound) {
			t.Errorf("upload error = %v, want ErrLibraryCollectionNotFound", err)
		}
	})

	t.Run("restore writing the same revision", func(t *testing.T) {
		testRestoredCollectionImage(t, pool, false)
	})
	t.Run("restore committed the same revision", func(t *testing.T) {
		testRestoredCollectionImage(t, pool, true)
	})
}

func newServerCollectionDB(t *testing.T, pool *pgxpool.Pool) (string, int) {
	t.Helper()
	ctx := t.Context()
	id := "restore-race-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	var libraryID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`, id).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM library_collections WHERE id = $1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, libraryID)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, id, libraryID); err != nil {
		t.Fatal(err)
	}
	return id, libraryID
}

func testRestoredCollectionImage(t *testing.T, pool *pgxpool.Pool, committed bool) {
	ctx := t.Context()
	id, libraryID := newServerCollectionDB(t, pool)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE $1`, adminCollectionImagePrefix+"/"+id+"/%")
	})
	store := newPutRecordingStore()
	h := &LibraryCollectionHandler{repo: catalog.NewLibraryCollectionRepository(pool), ArtworkStore: store, ArtworkReservations: catalog.NewArtworkReservations(pool)}
	data := testCollectionPosterJPEG(t)
	if err := h.UploadAdminCollectionArtwork(ctx, id, collectionImagePoster, data); err != nil {
		t.Fatal(err)
	}
	backup, keys := maps.Clone(store.Objects), store.written()
	// Re-upload the same image, losing the collection during the write.
	h.ArtworkStore = &secondPutStore{Memory: store.Memory, onSecondPut: func() {
		if err := h.deleteServerCollection(ctx, id); err != nil {
			t.Fatal(err)
		}
	}}
	path, _, err := h.processCollectionImage(ctx, id, collectionImagePoster, data)
	if err != nil || backup[path] == nil {
		t.Fatalf("re-upload path %q, error %v, want backed-up image", path, err)
	}
	if err := h.repo.Update(ctx, catalog.UpdateLibraryCollectionInput{ID: id, PosterURL: &path}); !errors.Is(err, catalog.ErrLibraryCollectionNotFound) {
		t.Fatalf("upload update = %v, want collection gone", err)
	}

	// Like selective restore, reserve and copy the backup's objects before
	// creating the collection with its old ID, all in one transaction.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if held, err := catalog.ReserveArtworkInTx(ctx, tx, path, collectionImagePoster, keys); err != nil || held {
		t.Fatalf("restore reservation = (%v, %v), want free", held, err)
	}
	for _, key := range keys {
		if err := store.Put(ctx, key, backup[key]); err != nil {
			t.Fatal(err)
		}
	}
	if committed {
		if _, err := tx.Exec(ctx, `INSERT INTO library_collections (id, library_id, slug, title, collection_type, poster_url) VALUES ($1, $2, $1, $1, 'manual', $3)`, id, libraryID, path); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	h.removeAbandonedCollectionImage(ctx, id, path)
	for _, key := range keys {
		if _, err := store.Stat(ctx, key); err != nil {
			t.Errorf("restored %s is gone: %v", key, err)
		}
	}
}

// newPersonalCollectionDB creates an account with one profile and one manual
// collection of its own, and a handler that serves them from pool.
func newPersonalCollectionDB(t *testing.T, pool *pgxpool.Pool) (h *CollectionHandler, userID int, profileID, collectionID string) {
	t.Helper()
	ctx := t.Context()
	profileID = "poster-race-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, profileID).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	provider := pgstore.NewPostgresProvider(pool)
	users, err := provider.ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := users.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Race"}); err != nil {
		t.Fatal(err)
	}
	c, err := users.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: profileID, Name: "Race", CollectionType: userstore.CollectionTypeManual})
	if err != nil {
		t.Fatal(err)
	}
	h = NewCollectionHandler(provider)
	h.ArtworkReservations = catalog.NewArtworkReservations(pool)
	return h, userID, profileID, c.ID
}

// An update waits for the collection's row. When the request ends first, the
// creator gets a server error, not a claim that somebody else created the
// collection, and an upload keeps the objects it wrote for the revision
// collector: only a missing collection makes them safe to delete at once.
func TestInterruptedPersonalCollectionUpdateIsNotForbiddenDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h, userID, profileID, id := newPersonalCollectionDB(t, pool)
	store := blobstoretest.New()
	h.ArtworkStore = store
	prefix := userCollectionImagePrefix + "/" + id + "/"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE $1`, prefix+"%")
	})

	holder, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	if _, err := holder.Exec(t.Context(), `SELECT 1 FROM user_personal_collections WHERE user_id = $1 AND id = $2 FOR UPDATE`, userID, id); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		call func(context.Context) error
	}{
		{"edit", func(ctx context.Context) error {
			_, err := h.UpdatePersonalCollection(ctx, PersonalCollectionUpdateCommand{
				UserID: userID, ProfileID: profileID, CollectionID: id, Request: PersonalCollectionUpdateRequest{Name: new("Renamed")},
			})
			return err
		}},
		{"clear poster", func(ctx context.Context) error {
			return h.DeletePersonalCollectionImage(ctx, userID, profileID, id, collectionImagePoster)
		}},
		{"upload poster", func(ctx context.Context) error {
			_, err := h.UploadPersonalCollectionPoster(ctx, userID, profileID, id, testCollectionPosterJPEG(t))
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tc.call(ctx) }()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.After(10 * time.Second)
			for waiting := false; !waiting; {
				select {
				case err := <-done:
					t.Fatalf("the update finished (%v) while its row was locked", err)
				case <-deadline:
					t.Fatal("the update never waited for its row")
				case <-ticker.C:
					if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`,
						holder.Conn().PgConn().PID()).Scan(&waiting); err != nil {
						t.Fatal(err)
					}
				}
			}
			cancel()
			err := <-done
			if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusInternalServerError {
				t.Errorf("interrupted update = %v, want a 500", err)
			}
		})
	}
	if kept, _, err := store.List(t.Context(), prefix, "", 0); err != nil || len(kept) == 0 {
		t.Errorf("objects after the interrupted upload = %v, %v; want them kept for the collector", kept, err)
	}
}
