package handlers

import (
	"context"
	"errors"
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
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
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
		var userID int
		if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, "poster-race-"+suffix).Scan(&userID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
		provider := pgstore.NewPostgresProvider(pool)
		users, err := provider.ForUser(ctx, userID)
		if err != nil {
			t.Fatal(err)
		}
		profileID := "poster-race-" + suffix
		if err := users.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Race"}); err != nil {
			t.Fatal(err)
		}
		c, err := users.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: profileID, Name: "Race", CollectionType: userstore.CollectionTypeManual})
		if err != nil {
			t.Fatal(err)
		}
		store := &secondPutStore{Memory: blobstoretest.New()}
		h := NewCollectionHandler(provider)
		h.ArtworkStore = store
		h.ArtworkReservations = reservations

		err = run(t, store, userCollectionImagePrefix, c.ID, func() error {
			_, err := h.UploadPersonalCollectionPoster(ctx, userID, profileID, c.ID, testCollectionPosterJPEG(t))
			return err
		}, func() error { return h.DeletePersonalCollection(ctx, userID, profileID, c.ID) })
		if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusNotFound {
			t.Errorf("upload error = %v, want a 404", err)
		}
	})

	t.Run("server backdrop", func(t *testing.T) {
		var libraryID int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`, "poster-race-"+suffix).Scan(&libraryID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, libraryID) })
		id := "poster-race-" + suffix
		if _, err := pool.Exec(ctx, `INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, id, libraryID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM library_collections WHERE id = $1`, id) })
		store := &secondPutStore{Memory: blobstoretest.New()}
		h := &LibraryCollectionHandler{repo: catalog.NewLibraryCollectionRepository(pool), ArtworkStore: store, ArtworkReservations: reservations}

		err := run(t, store, adminCollectionImagePrefix, id, func() error {
			return h.UploadAdminCollectionArtwork(ctx, id, adminCollectionBackdrop, testCollectionPosterJPEG(t))
		}, func() error { return h.deleteServerCollection(ctx, id) })
		if !errors.Is(err, catalog.ErrLibraryCollectionNotFound) {
			t.Errorf("upload error = %v, want ErrLibraryCollectionNotFound", err)
		}
	})
}
