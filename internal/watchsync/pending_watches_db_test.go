package watchsync

import (
	"context"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A provider watch of a title the library lacks is kept, and imported on a
// later sync once the title is added, even though the provider's incremental
// read never returns it again. A watch kept for one provider account never
// imports after the connection moves to another account.
func TestImportWatchedRetriesPendingWatchesDB(t *testing.T) {
	ctx := t.Context()
	repo, conn, _ := newSyncStateTestConnection(t)
	pool := repo.pool
	watchedAt := time.Date(2026, 9, 6, 3, 21, 0, 0, time.UTC)
	tmdbID := strconv.Itoa(900_000_000 + rand.IntN(99_999_999))
	otherTMDBID := strconv.Itoa(800_000_000 + rand.IntN(99_999_999))
	movie, otherMovie := "movie-tmdb-"+tmdbID, "movie-tmdb-"+otherTMDBID
	watch := func(id string) RemoteWatch {
		return RemoteWatch{
			Provider: conn.Provider, ProviderItemKey: "tmdb:" + id, Kind: historyimport.KindMovie,
			Title: "The Odyssey", Year: 2026, TMDBID: id, PlayCount: 1, LastWatchedAt: &watchedAt,
		}
	}
	watchState := &recordingWatchState{}
	service := NewService(repo, NewRegistry()).
		WithMatcher(historyimport.NewMatcherOn(pool)).
		WithWatchState(watchState)
	sync := func(c Connection, rows ...RemoteWatch) ImportWatchedResult {
		t.Helper()
		result, err := service.ImportWatched(ctx, c, ServerConfig{}, watchedImporterStub{
			historyStubBase: historyStubBase{key: conn.Provider, source: userstore.WatchHistorySourceTrakt},
			rows:            rows,
		})
		if err != nil {
			t.Fatalf("ImportWatched: %v", err)
		}
		return result
	}

	// Neither title is in the library yet.
	if got := sync(conn, watch(tmdbID), watch(otherTMDBID)); got.Found != 2 || got.Unmatched != 2 || got.Imported != 0 {
		t.Fatalf("first sync = %+v, want two unmatched", got)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id,type,title,year,genres,tmdb_id,status)
		VALUES ($1,'movie','The Odyssey',2026,'{}',$2,'matched'),($3,'movie','Other',2026,'{}',$4,'matched')`,
		movie, tmdbID, otherMovie, otherTMDBID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1,$2)`, movie, otherMovie)
	})

	folderID := seedWatchLibrary(t, pool, movie)
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ($1,$3),($2,$3)`, movie, otherMovie, folderID); err != nil {
		t.Fatal(err)
	}

	// The provider's read now returns nothing new; the kept watch imports.
	if got := sync(conn); got.Found != 0 || got.Unmatched != 0 || got.Imported != 2 {
		t.Fatalf("sync after the titles arrive = %+v, want both kept watches imported", got)
	}
	if !reflect.DeepEqual(watchState.targetIDs, []string{otherMovie, movie}) &&
		!reflect.DeepEqual(watchState.targetIDs, []string{movie, otherMovie}) {
		t.Fatalf("recorded target ids = %v", watchState.targetIDs)
	}
	for _, at := range watchState.watchedAt {
		if at == nil || !at.Equal(watchedAt) {
			t.Fatalf("recorded watched_at = %v, want the provider's %v", at, watchedAt)
		}
	}
	// Imported watches leave the store.
	if got := sync(conn); got.Imported != 0 {
		t.Fatalf("third sync = %+v, want nothing left to import", got)
	}

	// The connection is rebound to another provider account: a watch kept for
	// the previous one never imports.
	setLibrary := func(present bool) {
		t.Helper()
		query := `DELETE FROM media_item_libraries WHERE content_id=$1 AND media_folder_id=$2`
		if present {
			query = `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ($1,$2)`
		}
		if _, err := pool.Exec(ctx, query, otherMovie, folderID); err != nil {
			t.Fatal(err)
		}
	}
	setLibrary(false)
	sync(conn, watch(otherTMDBID))
	setLibrary(true)
	rebound := conn
	rebound.ProviderAccountID = "another-account"
	if _, err := pool.Exec(ctx, `UPDATE watch_provider_connections SET provider_account_id=$2 WHERE id=$1`, conn.ID, rebound.ProviderAccountID); err != nil {
		t.Fatal(err)
	}
	if got := sync(rebound); got.Imported != 0 {
		t.Fatalf("sync after rebinding = %+v, want the previous account's watch dropped", got)
	}
	// A sync of the previous account still running neither imports its old
	// watch nor replaces or drops the new account's.
	if got := sync(conn); got.Imported != 0 {
		t.Fatalf("stale sync of the previous account = %+v, want nothing imported", got)
	}
	setLibrary(false)
	sync(rebound, watch(otherTMDBID))
	sync(conn, watch(otherTMDBID))
	setLibrary(true)
	if got := sync(rebound); got.Imported != 1 {
		t.Fatalf("sync of the new account = %+v, want its kept watch imported", got)
	}
}

// A whole-series marker marks only episodes the profile may open: in the
// libraries it may see, of a series within its maturity limits, on its first
// sync and when a kept marker is applied again.
func TestImportWatchedSeriesMarkerStaysInTheProfilesLibrariesDB(t *testing.T) {
	ctx := t.Context()
	repo, conn, _ := newSyncStateTestConnection(t)
	pool := repo.pool
	finishedAt := time.Date(2021, 9, 19, 5, 17, 0, 0, time.UTC)
	tvdbID := strconv.Itoa(900_000_000 + rand.IntN(99_999_999))
	series := "series-tvdb-" + tvdbID
	visible, hidden, later := series+"-s1e1", series+"-s1e2", series+"-s1e3"
	matureTVDBID := strconv.Itoa(800_000_000 + rand.IntN(99_999_999))
	mature := "series-tvdb-" + matureTVDBID
	matureEpisode := mature + "-s1e1"
	folder := func(name string) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('tv',$1) RETURNING id`, name+"-"+tvdbID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, id) })
		return id
	}
	allowed, other := folder("allowed"), folder("other")
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id,type,title,year,genres,tvdb_id,status,content_rating,content_rating_age)
		VALUES ($1,'series','Brooklyn Nine-Nine',2013,'{}',$2,'matched','TV-14',14),($3,'series','A mature show',2015,'{}',$4,'matched','TV-MA',17)`,
		series, tvdbID, mature, matureTVDBID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1,$2)`, series, mature)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$3),($1,$4),($2,$3)`,
		series, mature, allowed, other); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title,air_date) VALUES
		($2,$1,1,1,'Pilot','2013-09-17'),($3,$1,1,2,'Two','2013-09-24'),($4,$1,1,3,'Three','2013-10-01'),
		($6,$5,1,1,'Mature pilot','2015-01-01')`,
		series, visible, hidden, later, mature, matureEpisode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM episodes WHERE content_id IN ($1,$2,$3,$4)`, visible, hidden, later, matureEpisode)
	})
	inLibrary := func(episode string, folder int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id,media_folder_id) VALUES ($1,$2)`, episode, folder); err != nil {
			t.Fatal(err)
		}
	}
	inLibrary(visible, allowed)
	inLibrary(hidden, other)
	inLibrary(matureEpisode, allowed)

	watchState := &recordingWatchState{}
	service := NewService(repo, NewRegistry()).
		WithMatcher(historyimport.NewMatcherOn(pool)).
		WithWatchState(watchState).
		WithProfileAccess(func(context.Context, int, string) (ProfileAccess, error) {
			libraries := []int{allowed}
			limits := access.MaturityLimits{MaxContentRating: "TV-14"}
			return ProfileAccess{
				AllowedLibraryIDs: libraries,
				Accessible: func(ctx context.Context, ids []string) (map[string]bool, error) {
					return catalog.NewLibraryItemRepository(pool).FilterAccessibleContentIDs(ctx, ids, libraries, nil, limits)
				},
			}, nil
		})
	sync := func(rows ...RemoteWatch) {
		t.Helper()
		if _, err := service.ImportWatched(ctx, conn, ServerConfig{}, watchedImporterStub{
			historyStubBase: historyStubBase{key: conn.Provider, source: userstore.WatchHistorySourceTrakt},
			rows:            rows,
		}); err != nil {
			t.Fatalf("ImportWatched: %v", err)
		}
	}
	sync(RemoteWatch{
		Provider: conn.Provider, ProviderItemKey: "tvdb:" + tvdbID, Kind: historyimport.KindSeries,
		Title: "Brooklyn Nine-Nine", Year: 2013, TVDBID: tvdbID, PlayCount: 1, LastWatchedAt: &finishedAt,
	}, RemoteWatch{
		Provider: conn.Provider, ProviderItemKey: "tvdb:" + matureTVDBID, Kind: historyimport.KindSeries,
		Title: "A mature show", Year: 2015, TVDBID: matureTVDBID, PlayCount: 1, LastWatchedAt: &finishedAt,
	})
	if !reflect.DeepEqual(watchState.targetIDs, []string{visible}) {
		t.Fatalf("marked %v, want only %s: in the profile's library and within its maturity limits", watchState.targetIDs, visible)
	}
	// Episodes reach both libraries; the kept marker marks only the allowed one.
	inLibrary(later, other)
	sync()
	inLibrary(later, allowed)
	sync()
	if slices.Contains(watchState.targetIDs, hidden) || slices.Contains(watchState.targetIDs, matureEpisode) ||
		!slices.Contains(watchState.targetIDs, later) {
		t.Fatalf("marked %v, want %s and never %s or %s", watchState.targetIDs, later, hidden, matureEpisode)
	}
}
