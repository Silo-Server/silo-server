package notifications

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

const driftProfile = "viewer"

// driftFixture is one profile and three libraries, the last closed to it.
type driftFixture struct {
	t                    *testing.T
	pool                 *pgxpool.Pool
	provider             userstore.UserStoreProvider
	store                userstore.UserStore
	prefix               string
	userID               int
	shown, other, denied int
	names                map[string]bool
}

func newDriftFixture(t *testing.T) *driftFixture {
	t.Helper()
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
	f := &driftFixture{t: t, pool: pool, prefix: fmt.Sprintf("interest-drift-%d ", time.Now().UnixNano()), names: map[string]bool{}}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, f.prefix).Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	for _, library := range []*int{&f.shown, &f.other, &f.denied} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('series', $1) RETURNING id`, f.prefix).Scan(library); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM profile_series_interest WHERE user_id = $1`, f.userID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_files WHERE media_folder_id = ANY($1)`, []int{f.shown, f.other, f.denied})
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE starts_with(content_id, $1)`, f.prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE name = $1`, f.prefix)
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id = $1`, f.userID)
	})
	f.provider = pgstore.NewPostgresProvider(pool)
	if f.store, err = f.provider.ForUser(ctx, f.userID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateProfile(ctx, userstore.Profile{ID: driftProfile, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *driftFixture) id(name string) string { return f.prefix + name }

func (f *driftFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// series adds a series of three episodes to the libraries, and an interest row
// in each of storedIn: a Next Up candidate that finished S01E01 and waits for
// the episode with the key next.
func (f *driftFixture) series(name string, libraries, storedIn []int, next int) {
	f.t.Helper()
	f.names[name] = true
	id := f.id(name)
	f.exec(`INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'series', $1, '{}')`, id)
	f.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT $1, unnest($2::int[])`, id, libraries)
	f.exec(`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1 || '-s1', $1, 1)`, id)
	f.exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		SELECT $1 || '-e' || n, $1, $1 || '-s1', 1, n, 'E' || n FROM generate_series(1, 3) n`, id)
	f.exec(`INSERT INTO media_files (media_folder_id, file_path, episode_id)
		SELECT $2, '/' || $1 || '/e' || n || '.mkv', $1 || '-e' || n FROM generate_series(1, 3) n`, id, libraries[0])
	f.exec(`INSERT INTO profile_series_interest (user_id, profile_id, library_id, series_id, next_up_candidate, last_completed_episode_key, next_expected_episode_key)
		SELECT $1, $2, unnest($3::int[]), $4, true, $5, $6`, f.userID, driftProfile, storedIn, id, EpisodeKey(1, 1), next)
}
