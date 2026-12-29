package catalog

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestSupersededEpisodesBothStoresDB runs one watch history through both
// progress backends. Only a later episode of the same kind that the same
// profile finished afterwards hides an episode in progress, however much the
// profile finished since (#5090).
func TestSupersededEpisodesBothStoresDB(t *testing.T) {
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
	cleanup := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE username = 'superseded-test'`)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE 'series-superseded-%'`)
	}
	cleanup()
	t.Cleanup(cleanup)

	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES('superseded-test','user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	// Every series has two specials and three regular episodes. The local
	// series' episode IDs do not carry its ID, as for unmatched series.
	series := []string{"later", "earlier", "special", "restarted", "both-started", "hidden", "other-profile", "local"}
	episode := func(name string, season, number int) string {
		if name == "local" {
			return fmt.Sprintf("superseded-local-%d-%d", season, number)
		}
		return fmt.Sprintf("episode-superseded-%s-%d-%d", name, season, number)
	}
	for _, name := range series {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title) VALUES($1,'series',$1)`, "series-superseded-"+name); err != nil {
			t.Fatal(err)
		}
		for _, place := range [][2]int{{0, 1}, {0, 2}, {1, 1}, {1, 2}, {1, 3}} {
			if _, err := pool.Exec(ctx, `INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,$3,$4,$1)`,
				episode(name, place[0], place[1]), "series-superseded-"+name, place[0], place[1]); err != nil {
				t.Fatal(err)
			}
		}
	}

	pgStore, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	sqlite, err := userdb.NewUserDB(filepath.Join(t.TempDir(), "user.db"), userID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlite.DB.Close() })

	for _, backend := range []struct {
		name  string
		store userstore.UserStore
		hide  func(profileID, id string, before time.Time) error
	}{
		{"postgres", pgStore, func(profileID, id string, before time.Time) error {
			_, err := pool.Exec(ctx, `INSERT INTO user_history_hidden_items(user_id,profile_id,media_item_id,hidden_before) VALUES($1,$2,$3,$4)`, userID, profileID, id, before)
			return err
		}},
		{"sqlite", userdb.NewSQLiteUserStore(sqlite.DB), func(profileID, id string, before time.Time) error {
			_, err := sqlite.DB.Exec(`INSERT INTO hidden_history_items(profile_id,media_item_id,hidden_before,updated_at) VALUES(?,?,?,?)`,
				profileID, id, before.Format(time.RFC3339), before.Format(time.RFC3339))
			return err
		}},
	} {
		t.Run(backend.name, func(t *testing.T) {
			store := backend.store
			const profile, other = "superseded-a", "superseded-b"
			for _, id := range []string{profile, other} {
				if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Date(2023, 9, 20, 12, 0, 0, 0, time.UTC)
			for _, row := range []struct {
				profile, id string
				completed   bool
				after       time.Duration
			}{
				{profile, episode("later", 1, 1), false, 0},
				{profile, episode("later", 1, 2), true, time.Hour},
				{profile, episode("later", 1, 3), false, 2 * time.Hour},
				{profile, episode("earlier", 1, 2), false, 0},
				{profile, episode("earlier", 1, 1), true, time.Hour},
				{profile, episode("special", 0, 1), false, 0},
				{profile, episode("special", 0, 2), true, time.Hour},
				{profile, episode("hidden", 1, 1), false, 0},
				{profile, episode("hidden", 1, 2), true, time.Hour},
				{profile, episode("restarted", 0, 1), false, 0},
				{profile, episode("restarted", 1, 1), false, 2 * time.Hour},
				{profile, episode("restarted", 1, 2), true, time.Hour},
				{profile, episode("both-started", 1, 1), false, 0},
				{profile, episode("both-started", 1, 2), false, time.Hour},
				{profile, episode("other-profile", 1, 1), false, 0},
				{other, episode("other-profile", 1, 2), true, time.Hour},
				{profile, episode("local", 1, 1), false, 0},
				{profile, episode("local", 1, 2), true, time.Hour},
			} {
				if err := store.SetProgressAt(ctx, row.profile, row.id, 600, 2400, row.completed, start.Add(row.after)); err != nil {
					t.Fatal(err)
				}
			}
			if err := backend.hide(profile, episode("hidden", 1, 2), start.Add(2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			// More newer completions than the 2,500 the filter once read.
			newer := make([]string, 2600)
			for i := range newer {
				newer[i] = fmt.Sprintf("superseded-newer-%d", i)
			}
			if err := store.MarkProgressBatch(ctx, profile, newer, start.Add(24*time.Hour)); err != nil {
				t.Fatal(err)
			}

			entries, err := store.ListProgress(ctx, profile, "in_progress", 100, 0)
			if err != nil {
				t.Fatal(err)
			}
			superseded, err := NewContinueWatchingProgressFilter(pool).SupersededEpisodeProgressIDs(ctx, store, profile, entries)
			if err != nil {
				t.Fatal(err)
			}
			got := slices.Sorted(maps.Keys(superseded))
			want := []string{episode("later", 1, 1), episode("special", 0, 1), episode("local", 1, 1)}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("superseded = %v, want %v", got, want)
			}

			if backend.name == "sqlite" {
				filter := NewContinueWatchingProgressFilter(pool)
				for _, tc := range []struct {
					name       string
					resume     string
					candidates []string
				}{
					{"no later episode", episode("later", 1, 3), nil},
					{"later episodes only", episode("later", 1, 1), []string{episode("later", 1, 2), episode("later", 1, 3)}},
				} {
					t.Run(tc.name, func(t *testing.T) {
						lookup := &recordingResumeProgressStore{UserStore: store}
						resume := []userstore.WatchProgress{{MediaItemID: tc.resume, UpdatedAt: start.Format(time.RFC3339)}}
						if _, err := filter.SupersededEpisodeProgressIDs(ctx, lookup, profile, resume); err != nil {
							t.Fatal(err)
						}
						if lookup.fullReads != 0 {
							t.Errorf("read the profile's entire progress history %d times", lookup.fullReads)
						}
						slices.Sort(lookup.itemIDs)
						if !slices.Equal(lookup.itemIDs, tc.candidates) {
							t.Errorf("looked up %v, want %v", lookup.itemIDs, tc.candidates)
						}
					})
				}
			}
		})
	}
}

type recordingResumeProgressStore struct {
	userstore.UserStore
	fullReads int
	itemIDs   []string
}

func (s *recordingResumeProgressStore) ListProgressItemIDs(ctx context.Context, profileID string) ([]string, error) {
	s.fullReads++
	return s.UserStore.ListProgressItemIDs(ctx, profileID)
}

func (s *recordingResumeProgressStore) ListProgressByMediaItems(ctx context.Context, profileID string, itemIDs []string) (map[string]userstore.WatchProgress, error) {
	s.itemIDs = append(s.itemIDs, itemIDs...)
	return s.UserStore.ListProgressByMediaItems(ctx, profileID, itemIDs)
}
