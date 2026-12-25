package handlers

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore/pgstoretest"
)

// playbackDB is one account's playback on the test database: the progress and
// history of profile-1, and the attempts they depend on. The user store saves a
// live report only while the attempt it came from is there and current, so a
// test of saved progress keeps both where a server does.
type playbackDB struct {
	pool   *pgxpool.Pool
	userID int
	store  userstore.UserStore
	plans  *planstore.Postgres
	folder int
}

func newPlaybackDB(t *testing.T) *playbackDB {
	t.Helper()
	pool := pgstoretest.Pool(t)
	db := &playbackDB{pool: pool, plans: planstore.NewPostgres(pool)}
	db.userID, db.store = pgstoretest.Account(t, pool)
	if err := db.store.CreateProfile(t.Context(), userstore.Profile{ID: "profile-1", Name: "Main"}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, "playback-"+uuid.NewString()).Scan(&db.folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, db.folder); err != nil {
			t.Errorf("delete media folder: %v", err)
		}
	})
	return db
}

// addFile gives an attempt at the file a row to refer to. Tests name their
// files with small fixed IDs, so the ones the database hands out start higher.
func (db *playbackDB) addFile(t *testing.T, id int) {
	t.Helper()
	if _, err := db.pool.Exec(t.Context(), `SELECT setval('media_files_id_seq', 1000) FROM media_files_id_seq WHERE last_value < 1000`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(t.Context(), `INSERT INTO media_files (id, media_folder_id, file_path) VALUES ($1, $2, $3) ON CONFLICT (id) DO NOTHING`,
		id, db.folder, "/playback/"+uuid.NewString()); err != nil {
		t.Fatal(err)
	}
}

// fixture is newPlaybackServiceFixture playing an hour-long movie, contentID,
// with the play and what it saves kept in db.
func (db *playbackDB) fixture(t *testing.T, contentID string) *playbackServiceFixture {
	t.Helper()
	db.addFile(t, 100)
	f := newPlaybackServiceFixtureFor(t, db.userID, db.plans)
	f.handler.StoreProvider = testUserStoreProvider{store: db.store}
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: contentID, Duration: 3600}}
	return f
}
