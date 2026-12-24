package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
)

// A watched episode whose file was deleted has no library membership, so the
// episode listings leave it out. Marking its series or season unwatched must
// still clear it: its completed progress otherwise keeps anchoring Next Up on
// the series. File-less episodes nobody watched stay out of the unwatch.
func TestParentUnwatchClearsEpisodesWithoutLibraryFilePostgres(t *testing.T) {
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

	for _, parent := range []string{watchstate.ParentSeries, watchstate.ParentSeason} {
		t.Run(parent, func(t *testing.T) {
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			prefix := fmt.Sprintf("parent-unwatch-%s-%d", parent, time.Now().UnixNano())
			series := prefix + "-series"
			season := prefix + "-season-1"
			deleted1, deleted2, onDisk, neverWatched := prefix+"-s01e01", prefix+"-s01e02", prefix+"-s01e03", prefix+"-s01e04"
			var folder, userID int
			if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type,name,enabled) VALUES ('series',$1,true) RETURNING id`, prefix).Scan(&folder); err != nil {
				t.Fatal(err)
			}
			if err := pool.QueryRow(ctx, `INSERT INTO users (username,role) VALUES ($1,'user') RETURNING id`, prefix).Scan(&userID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, userID)
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id=$1`, folder)
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, series)
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder)
			})
			exec(`INSERT INTO media_items (content_id,type,title) VALUES ($1,'series','Unwatch Series')`, series)
			exec(`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)`, series, folder)
			if err := catalog.NewSeasonRepository(pool).Upsert(ctx, &models.Season{ContentID: season, SeriesID: series, SeasonNumber: 1, Title: "Season 1", DefaultMetadataLanguage: "en"}); err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO episodes (content_id,series_id,season_id,season_number,episode_number,title) VALUES
				($1,$5,$6,1,1,'Deleted one'), ($2,$5,$6,1,2,'Deleted two'), ($3,$5,$6,1,3,'On disk'), ($4,$5,$6,1,4,'Never watched')`,
				deleted1, deleted2, onDisk, neverWatched, series, season)
			exec(`INSERT INTO episode_libraries (episode_id,media_folder_id) VALUES ($1,$2)`, onDisk, folder)
			exec(`INSERT INTO media_files (episode_id,media_folder_id,file_path) VALUES ($1,$2,$3)`, onDisk, folder, "/"+onDisk)
			profileID := fmt.Sprintf("00000000-0000-4000-8000-%012d", time.Now().UnixNano()%1_000_000_000_000)
			exec(`INSERT INTO user_profiles (id,user_id,name) VALUES ($1,$2,'Unwatch fixture')`, profileID, userID)

			provider := pgstore.NewPostgresProvider(pool)
			episodes := catalog.NewEpisodeRepository(pool)
			hub := evt.NewHub("test", nil)
			events, unsubscribe := hub.Subscribe()
			t.Cleanup(unsubscribe)
			handler := &ItemsHandler{
				itemRepo:    catalog.NewItemRepository(pool),
				seasonRepo:  catalog.NewSeasonRepository(pool),
				episodeRepo: episodes,
				watchState:  watchstate.NewService(provider),
			}
			handler.EventsHub = hub
			// The watched event names a season's or episode's series, so a
			// client that hasn't cached the item can refresh the series (#796).
			eventSeries := func() string {
				t.Helper()
				select {
				case env := <-events:
					var p userStateEventPayload
					if err := json.Unmarshal(env.Data, &p); err != nil {
						t.Fatal(err)
					}
					return p.SeriesID
				default:
					t.Fatal("no watched event")
					return ""
				}
			}
			nextUp := catalog.NewNextUpRepository(pool, provider)
			listNextUp := func() []catalog.NextUpResult {
				t.Helper()
				results, err := nextUp.ListNextUp(ctx, catalog.NextUpQuery{UserID: userID, ProfileID: profileID, SeriesID: series, Limit: 5})
				if err != nil {
					t.Fatal(err)
				}
				return results
			}

			// The two episodes were watched while their files existed; the
			// scanner then dropped their library membership.
			if err := handler.markLeafTargetsWatched(ctx, userID, profileID, []watchedLeafTarget{{ContentID: deleted1}, {ContentID: deleted2}}, false); err != nil {
				t.Fatal(err)
			}
			if got := listNextUp(); len(got) != 1 || got[0].ContentID != onDisk {
				t.Fatalf("next up before unwatch = %+v, want %s", got, onDisk)
			}

			target := series
			if parent == watchstate.ParentSeason {
				target = season
			}
			view, err := handler.SetWatchedState(ctx, userID, profileID, target, false, false, catalog.AccessFilter{})
			if err != nil {
				t.Fatalf("SetWatchedState: %v", err)
			}
			if view.Type != parent || view.AffectedCount != 3 {
				t.Fatalf("view = %+v, want %s with the on-disk episode and the two watched deleted ones", view, parent)
			}
			wantSeries := series // a season names its series
			if parent == watchstate.ParentSeries {
				wantSeries = "" // the event's item is the series itself
			}
			if got := eventSeries(); got != wantSeries {
				t.Fatalf("watched event series = %q, want %q", got, wantSeries)
			}
			if got := listNextUp(); len(got) != 0 {
				t.Fatalf("next up after unwatch = %+v, want the series gone", got)
			}
			store, err := provider.ForUser(ctx, userID)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{deleted1, deleted2} {
				progress, err := store.GetProgress(ctx, profileID, id)
				if err != nil {
					t.Fatal(err)
				}
				if progress != nil {
					t.Fatalf("%s progress after unwatch = %+v, want cleared", id, progress)
				}
			}
			var hiddenNeverWatched int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_history_hidden_items WHERE user_id=$1 AND media_item_id=$2`, userID, neverWatched).Scan(&hiddenNeverWatched); err != nil {
				t.Fatal(err)
			}
			if hiddenNeverWatched != 0 {
				t.Fatal("unwatch hid the never-watched file-less episode; want it left out")
			}
			if _, err := handler.SetWatchedState(ctx, userID, profileID, onDisk, true, false, catalog.AccessFilter{}); err != nil {
				t.Fatalf("mark episode watched: %v", err)
			}
			if got := eventSeries(); got != series {
				t.Fatalf("episode watched event series = %q, want %q", got, series)
			}
		})
	}
}

// A season list shows a multi-episode file's later episodes inside its first
// episode's row, so marking that row watched or unwatched covers them too:
// otherwise Next Up offers an episode the list no longer shows, playing the
// same video again.
func TestMarkingMultiEpisodeRowCoversItsFoldedEpisodesPostgres(t *testing.T) {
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
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	prefix := fmt.Sprintf("multi-episode-mark-%d", time.Now().UnixNano())
	series := prefix + "-series"
	e1, e2, e3 := prefix+"-s01e01", prefix+"-s01e02", prefix+"-s01e03"
	var folder, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type,name,enabled) VALUES ('series',$1,true) RETURNING id`, prefix).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username,role) VALUES ($1,'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id=$1`, folder)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, series)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder)
	})
	exec(`INSERT INTO media_items (content_id,type,title) VALUES ($1,'series','Multi-episode Series')`, series)
	exec(`INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2)`, series, folder)
	exec(`INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES
		($1,$4,1,1,'Part one'), ($2,$4,1,2,'Part two'), ($3,$4,1,3,'Next')`, e1, e2, e3, series)
	exec(`INSERT INTO episode_libraries (episode_id,media_folder_id) VALUES ($1,$4), ($2,$4), ($3,$4)`, e1, e2, e3, folder)
	exec(`INSERT INTO media_files (episode_id,media_folder_id,file_path,file_size,duration,multi_episode_start,multi_episode_end) VALUES ($1,$2,$3,1,2640,1,2)`, e1, folder, "/"+e1)
	exec(`INSERT INTO media_files (episode_id,media_folder_id,file_path,file_size,duration) VALUES ($1,$2,$3,1,1320)`, e3, folder, "/"+e3)
	profileID := fmt.Sprintf("00000000-0000-4000-8000-%012d", time.Now().UnixNano()%1_000_000_000_000)
	exec(`INSERT INTO user_profiles (id,user_id,name) VALUES ($1,$2,'Multi-episode fixture')`, profileID, userID)

	provider := pgstore.NewPostgresProvider(pool)
	watch := watchstate.NewService(provider)
	handler := &ItemsHandler{
		itemRepo:    catalog.NewItemRepository(pool),
		seasonRepo:  catalog.NewSeasonRepository(pool),
		episodeRepo: catalog.NewEpisodeRepository(pool),
		fileRepo:    scanner.NewFileRepository(pool),
		watchState:  watch,
	}
	completed := func(id string) bool {
		t.Helper()
		progress, err := watch.Progress(ctx, userID, profileID, id)
		if err != nil {
			t.Fatal(err)
		}
		return progress != nil && progress.Completed
	}
	nextUp := catalog.NewNextUpRepository(pool, provider)

	view, err := handler.SetWatchedState(ctx, userID, profileID, e1, true, false, catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("mark watched: %v", err)
	}
	if !completed(e1) || !completed(e2) || completed(e3) || view.AffectedCount != 2 {
		t.Fatalf("after marking the E1-E2 row watched: e1=%v e2=%v e3=%v affected=%d, want E1 and E2 only", completed(e1), completed(e2), completed(e3), view.AffectedCount)
	}
	results, err := nextUp.ListNextUp(ctx, catalog.NextUpQuery{UserID: userID, ProfileID: profileID, SeriesID: series, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].ContentID != e3 {
		t.Fatalf("next up = %+v, want %s", results, e3)
	}

	if _, err := handler.SetWatchedState(ctx, userID, profileID, e1, false, false, catalog.AccessFilter{}); err != nil {
		t.Fatalf("mark unwatched: %v", err)
	}
	if completed(e1) || completed(e2) {
		t.Fatalf("after marking the E1-E2 row unwatched: e1=%v e2=%v, want neither", completed(e1), completed(e2))
	}
}
