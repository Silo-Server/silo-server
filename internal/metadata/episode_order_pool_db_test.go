package metadata

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// smallPool returns a pool of size connections, with the first one open so
// that a test's deadline does not cover connecting.
func smallPool(t *testing.T, size int32, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	config := chainBuiltinTestPool(t).Config()
	config.MaxConns = size
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	return pool
}

// lockTries counts the statements that ask for an advisory lock and closes
// enough at the 40th: with 16 waiters, all of them are then trying in turn.
type lockTries struct {
	count  atomic.Int64
	enough chan struct{}
}

func (l *lockTries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "advisory") && l.count.Add(1) == 40 {
		close(l.enough)
	}
	return ctx
}

func (*lockTries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// addToLibrary puts a series in a new library that picks an episode order
// provider, "" for none.
func addToLibrary(t *testing.T, pool *pgxpool.Pool, series, provider string, sortOrder int, enabled bool) int {
	t.Helper()
	folder := insertTestFolder(t, pool, "series")
	if _, err := pool.Exec(t.Context(), `UPDATE media_folders SET episode_order_provider = $2, sort_order = $3, enabled = $4 WHERE id = $1`,
		folder, provider, sortOrder, enabled); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, folder); err != nil {
		t.Fatal(err)
	}
	return folder
}

// A transaction that writes a show's episodes runs on the connection it holds.
// One that asked the pool for another would wait forever once every connection
// is in such a transaction. The order check in it also has to give the answer
// the refresh read before it.
func TestEpisodeOrderTransactionsNeedOneConnectionDB(t *testing.T) {
	admin := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(admin)
	series, _, nonce := insertRenumberTestSeries(t, admin, 610_000_000, "One connection show")
	seedEpisodeRows(t, f, series, "o1", "o2")
	addToLibrary(t, admin, series, "tmdb", 1, false)
	addToLibrary(t, admin, series, "", 2, true)
	addToLibrary(t, admin, series, "tmdb", 4, true)
	folder := addToLibrary(t, admin, series, "tvdb", 3, true)
	root := fmt.Sprintf("/tv/one-connection-%d", nonce)
	if _, err := admin.Exec(t.Context(), `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, folder, root); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(t.Context(), `
		INSERT INTO media_files (media_folder_id, file_path, file_size, content_id) VALUES ($1, $2, 1, $3)`,
		folder, root+"/Show/Season 01/Show - S01E01.mkv", series); err != nil {
		t.Fatal(err)
	}
	follows := func() context.Context {
		provider, err := f.service.seriesEpisodeOrderProvider(t.Context(), series)
		if err != nil || provider != "tvdb" {
			t.Fatalf("the series follows %q (%v), want tvdb", provider, err)
		}
		order := episodeOrderSettings{FollowsLibrary: true}
		order.Provider = provider
		return withEpisodeStructure(t.Context(), episodeStructure{provider: "tvdb", order: order, fileNumbers: true})
	}
	targets := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: map[string]string{"tvdb": "o1"}, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 1},
		{SeasonNumber: 1, EpisodeNumber: 2, ProviderIDs: map[string]string{"tvdb": "o2"}, FileNumbered: true, FileSeasonNumber: 1, FileEpisodeNumber: 2},
	}
	service := newIdentifyLockFixture(smallPool(t, 1, nil)).service
	ctx, cancel := context.WithTimeout(follows(), 20*time.Second)
	defer cancel()

	if err := service.renumberSeriesEpisodes(ctx, series, []SeasonResult{{SeasonNumber: 1}}, targets, "tvdb"); err != nil {
		t.Errorf("renumber: %v", err)
	}
	if err := service.storeEpisodeFileNumbers(ctx, series, targets, true); err != nil {
		t.Errorf("store file numbers: %v", err)
	}
	var linked string
	if err := admin.QueryRow(t.Context(), `SELECT COALESCE(episode_id, '') FROM media_files WHERE content_id = $1`, series).Scan(&linked); err != nil || linked == "" {
		t.Errorf("the file is linked to %q (%v), want its episode", linked, err)
	}
	if err := service.reconcileDefaultOrderListing(ctx, series, defaultOrderListing{}, true); err != nil {
		t.Errorf("listing: %v", err)
	}
	if _, err := admin.Exec(t.Context(), `UPDATE media_folders SET enabled = false WHERE id = $1`, folder); err != nil {
		t.Fatal(err)
	}
	if err := service.checkEpisodeOrderCurrent(ctx, service.dbPool, series); err != errEpisodeOrderSuperseded { //nolint:errorlint // returned as is
		t.Errorf("check after the library changed = %v, want errEpisodeOrderSuperseded", err)
	}
}

// Another session can hold a show's lock for as long as a refresh takes. The
// refreshes, listing passes and saves that wait for it leave the pool to
// others, and a refresh of another show does not wait with them.
func TestEpisodeOrderLockWaitsHoldNoConnectionDB(t *testing.T) {
	busy, _, _ := insertRenumberTestSeries(t, chainBuiltinTestPool(t), 640_000_000, "Busy show")
	holder := smallPool(t, 1, nil)
	if _, err := holder.Exec(t.Context(), `SELECT pg_advisory_lock(hashtextextended($1, 0))`, episodeOrderWritesLock(busy)); err != nil {
		t.Fatal(err)
	}
	tries := &lockTries{enough: make(chan struct{})}
	pool := smallPool(t, 3, tries) // one slot
	service := newIdentifyLockFixture(pool).service
	waiting, stop := context.WithCancel(t.Context())
	var waiters sync.WaitGroup
	for range 4 {
		waiters.Go(func() {
			if release, err := service.lockEpisodeOrderWrites(waiting, busy); err == nil {
				release()
				t.Error("locked a show another session holds")
			}
		})
		waiters.Go(func() {
			if err := service.reconcileDefaultOrderListing(waiting, busy, defaultOrderListing{}, true); err == nil {
				t.Error("listed a show another session holds")
			}
		})
		waiters.Go(func() {
			if _, err := service.SaveEpisodeOrder(waiting, busy, EpisodeOrderSettings{Provider: "tvdb", Layout: episodeLayoutSeasons}, nil, 0); err == nil {
				t.Error("saved the order of a show another session holds")
			}
		})
		waiters.Go(func() {
			save := CustomSeasonsSave{Settings: EpisodeOrderSettings{Provider: "tvdb"}, Seasons: []CustomSeasonsSeason{{Number: 1}}}
			if _, err := service.SaveCustomSeasons(waiting, busy, save, nil, 0); err == nil {
				t.Error("saved the seasons of a show another session holds")
			}
		})
	}
	defer waiters.Wait()
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	select {
	case <-tries.enough:
	case <-ctx.Done():
		t.Fatalf("the waits for a busy show got to try its lock only %d times", tries.count.Load())
	}
	for i := range 5 {
		release, err := service.lockEpisodeOrderWrites(ctx, fmt.Sprintf("other-%d", i))
		if err != nil {
			t.Fatalf("a refresh of another show: %v", err)
		}
		// Its writes need a connection of their own.
		err = pool.Ping(ctx)
		release()
		if err != nil {
			t.Fatalf("no connection left for its writes: %v", err)
		}
	}
}

// Full refreshes of more shows at once than the pool has connections finish.
func TestSeriesRefreshesFinishOnASmallPoolDB(t *testing.T) {
	const workers, shows = 8, 24
	for _, size := range []int32{1, 2, 3} {
		t.Run(strconv.Itoa(int(size)), func(t *testing.T) {
			admin := chainBuiltinTestPool(t)
			service := newIdentifyLockFixture(smallPool(t, size, nil)).service
			folder := insertTestFolder(t, admin, "series")
			type show struct {
				id       string
				provider Provider
			}
			queue := make(chan show, shows)
			base := 1_000_000_000 + time.Now().UnixNano()%1_000_000_000
			for i := range shows {
				tvdb := strconv.FormatInt(base+int64(i), 10)
				id := "series-tvdb-" + tvdb
				if err := catalog.NewItemRepository(admin).Upsert(t.Context(), &models.MediaItem{ContentID: id, Type: "series", Title: "Show " + tvdb,
					Status: "matched", TvdbID: tvdb, DefaultMetadataLanguage: "en", Studios: []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{}}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id) })
				if err := catalog.NewProviderIDRepository(admin).ReplaceByContentID(t.Context(), id, map[string]string{"tvdb": tvdb}); err != nil {
					t.Fatal(err)
				}
				if _, err := admin.Exec(t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, folder); err != nil {
					t.Fatal(err)
				}
				queue <- show{id, &languageTextProvider{slug: "tvdb", types: []string{"series"},
					items:   map[string]*MetadataResult{"en": {Title: "Show " + tvdb, ProviderIDs: map[string]string{"tvdb": tvdb}}},
					seasons: map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season One"}}},
					episodes: map[string][]EpisodeResult{"en": {
						{SeasonNumber: 1, EpisodeNumber: 1, Title: "A", ProviderIDs: map[string]string{"tvdb": tvdb + "1"}},
						{SeasonNumber: 1, EpisodeNumber: 2, Title: "B", ProviderIDs: map[string]string{"tvdb": tvdb + "2"}},
					}}}}
			}
			close(queue)
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			var refreshes sync.WaitGroup
			for range workers {
				refreshes.Go(func() {
					for next := range queue {
						if _, err := service.ProcessWithProviders(ctx, ProcessRequest{ContentID: next.id, Language: "en", Mode: ModeManualRefresh}, []Provider{next.provider}); err != nil {
							t.Errorf("refresh: %v", err)
							return
						}
					}
				})
			}
			refreshes.Wait()
			var episodes int
			if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM episodes e JOIN media_item_libraries l ON l.content_id = e.series_id WHERE l.media_folder_id = $1`,
				folder).Scan(&episodes); err != nil || episodes != 2*shows {
				t.Errorf("%d episodes written (%v), want %d", episodes, err, 2*shows)
			}
		})
	}
}
