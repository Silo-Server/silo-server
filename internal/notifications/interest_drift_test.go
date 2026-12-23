package notifications

import (
	"context"
	"fmt"
	"maps"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// The rebuild runs at every start and daily, and nearly every row it checks is
// already right. It must leave those alone and still repair every way a row can
// drift. Each series below but the first starts with rows a check that forgot
// one rule would accept. RecomputeSeries, run on every series afterwards, says
// what the rows should be.
func TestInterestRebuildRepairsOnlyDriftDB(t *testing.T) {
	f := newDriftFixture(t)
	ctx := t.Context()
	e1, e2, e3 := EpisodeKey(1, 1), EpisodeKey(1, 2), EpisodeKey(1, 3)
	finished := time.Now().Add(-time.Hour)
	only := func(ids ...int) []int { return ids }

	f.series("settled", only(f.shown), only(f.shown), e2)
	f.series("missing", only(f.shown), nil, 0)
	f.series("wrong cursor", only(f.shown), only(f.shown), e1)
	f.series("left its library", only(f.shown), only(f.other), e2)
	f.series("leftover library", only(f.shown), only(f.shown, f.other), e2)
	f.series("second library", only(f.shown, f.other), only(f.shown), e2)
	f.series("library not allowed", only(f.denied), only(f.denied), e2)
	f.series("dropped", only(f.shown), only(f.shown), e2)
	f.series("card removed", only(f.shown), only(f.shown), e2)
	f.series("partly watched", only(f.shown), only(f.shown), e3)
	f.series("started, then hidden", only(f.shown), only(f.shown), e2)
	for name := range f.names {
		f.progress(name, 1, true, finished)
	}
	f.series("never watched", only(f.shown), only(f.shown), e2)
	f.series("history only", only(f.shown), nil, 0)

	if err := catalog.NewDroppedSeriesRepo(f.pool).Drop(ctx, f.userID, driftProfile, f.id("dropped")); err != nil {
		t.Fatal(err)
	}
	card := f.id("card removed")
	if err := f.store.UpsertHomeDismissal(ctx, userstore.HomeItemDismissal{
		ProfileID: driftProfile, Surface: userstore.HomeSurfaceNextUp, MediaItemID: card + "-e2",
		SeriesID: &card, DismissedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	f.progress("partly watched", 2, false, finished.Add(time.Minute))
	f.progress("started, then hidden", 2, false, finished.Add(-time.Hour))
	f.exec(`INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, updated_at) VALUES ($1, $2, $3, $4, $4)`,
		f.userID, driftProfile, f.id("started, then hidden")+"-e2", finished.Add(-30*time.Minute))
	if _, err := f.store.AddHistoryIfMissing(ctx, userstore.WatchHistoryEntry{
		ProfileID: driftProfile, MediaItemID: f.id("history only") + "-e1", WatchedAt: finished.UTC().Format(time.RFC3339), Completed: true,
	}); err != nil {
		t.Fatal(err)
	}

	updater := NewInterestUpdater(f.pool, NewInterestRepository(f.pool), f.provider, allowedLibrariesScope{f.shown, f.other})
	system := &System{pool: f.pool, Interests: updater.interests, Interest: updater, logger: updater.logger}
	if err := system.rebuildProfileInterest(ctx, f.store, f.userID, driftProfile); err != nil {
		t.Fatal(err)
	}
	rebuilt := f.stored()
	// Even an upsert that changes nothing locks the row, which sets xmax.
	var touched bool
	if err := f.pool.QueryRow(ctx, `SELECT xmax <> 0 FROM profile_series_interest WHERE user_id = $1 AND series_id = $2`,
		f.userID, f.id("settled")).Scan(&touched); err != nil {
		t.Fatal(err)
	}
	if touched {
		t.Error("the rebuild wrote a row that was already right")
	}
	for name := range f.names {
		if err := updater.RecomputeSeries(ctx, f.userID, driftProfile, f.id(name)); err != nil {
			t.Fatal(err)
		}
	}
	want := f.stored()
	for key := range want {
		if rebuilt[key] != want[key] {
			t.Errorf("%s: row after the rebuild = %q, want %q", key, rebuilt[key], want[key])
		}
	}
	if !maps.Equal(rebuilt, want) {
		t.Errorf("the rebuild left %d rows, want %d: %v", len(rebuilt), len(want), rebuilt)
	}
}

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

// progress records that the profile finished an episode, or is partway in.
func (f *driftFixture) progress(name string, episode int, completed bool, at time.Time) {
	f.t.Helper()
	if _, err := f.store.SetProgressIfNewer(f.t.Context(), driftProfile, fmt.Sprintf("%s-e%d", f.id(name), episode), 600, 1800, completed, at); err != nil {
		f.t.Fatal(err)
	}
}

// stored returns the profile's interest rows by series and library.
func (f *driftFixture) stored() map[string]string {
	f.t.Helper()
	rows, err := f.pool.Query(f.t.Context(), `
		SELECT series_id, library_id, concat_ws(' ', next_up_candidate, last_completed_episode_key, next_expected_episode_key)
		FROM profile_series_interest WHERE user_id = $1`, f.userID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	interest := map[string]string{}
	for rows.Next() {
		var seriesID, row string
		var libraryID int
		if err := rows.Scan(&seriesID, &libraryID, &row); err != nil {
			f.t.Fatal(err)
		}
		interest[fmt.Sprintf("%s in %d", seriesID[len(f.prefix):], libraryID)] = row
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return interest
}

// allowedLibrariesScope lets every profile open just these libraries.
type allowedLibrariesScope []int

func (s allowedLibrariesScope) Resolve(_ context.Context, input access.ResolveInput) (access.Scope, error) {
	return access.Scope{UserID: input.UserID, ProfileID: input.ProfileID, AllowedLibraryIDs: s}, nil
}
