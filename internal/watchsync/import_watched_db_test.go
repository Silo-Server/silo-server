package watchsync

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
)

type statementCounter struct{ n atomic.Int64 }

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (*statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func seedWatchLibrary(t *testing.T, pool *pgxpool.Pool, name string) int {
	t.Helper()
	var folder int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, name).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder) })
	return folder
}

// Providers return the whole watched history on every sync. Reading it again
// takes the same few statements whatever its length and writes nothing, while a
// title watched again since, or whose stored play is gone, is still recorded.
func TestImportWatchedAgainReadBudgetDB(t *testing.T) {
	ctx := t.Context()
	repo, conn, _ := newSyncStateTestConnection(t)
	config := repo.pool.Config()
	counter := &statementCounter{}
	config.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repo.pool = pool

	const titles = 30
	prefix := "import-again-" + uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id,type,title,year,genres,tmdb_id,status)
		SELECT $1||'-'||i,'movie','Movie '||i,2026,'{}',$1||'-'||i,'matched' FROM generate_series(1,$2::int) i`, prefix, titles); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1||'-%'`, prefix)
	})
	folder := seedWatchLibrary(t, pool, prefix)
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id)
		SELECT content_id,$2 FROM media_items WHERE content_id LIKE $1||'-%'`, prefix, folder); err != nil {
		t.Fatal(err)
	}
	watchedAt := time.Date(2026, 9, 6, 3, 21, 0, 0, time.UTC)
	var rows []RemoteWatch
	// The library lacks the last ten titles.
	for i := 1; i <= titles+10; i++ {
		id := fmt.Sprintf("%s-%d", prefix, i)
		rows = append(rows, RemoteWatch{Provider: conn.Provider, ProviderItemKey: "tmdb:" + id, Kind: historyimport.KindMovie,
			Title: "Movie", TMDBID: id, PlayCount: 1, LastWatchedAt: &watchedAt})
	}
	stores := pgstore.NewPostgresProvider(pool)
	service := NewService(repo, NewRegistry()).
		WithMatcher(historyimport.NewMatcher(historyimport.NewRepository(pool, nil))).
		WithUserStoreProvider(stores).
		WithWatchState(watchstate.NewService(stores))
	importAll := func() ImportWatchedResult {
		t.Helper()
		result, err := service.ImportWatched(ctx, conn, ServerConfig{}, watchedImporterStub{
			historyStubBase: historyStubBase{key: conn.Provider, source: userstore.WatchHistorySourceTrakt}, rows: rows,
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.Unmatched != 10 || len(result.Warnings) != 10 {
			t.Fatalf("result = %+v, want ten unmatched titles, each with its reason", result)
		}
		return result
	}
	if got := importAll(); got.Imported != titles {
		t.Fatalf("first import recorded %d plays, want %d", got.Imported, titles)
	}

	before := counter.n.Load()
	if got := importAll(); got.Imported != 0 {
		t.Fatalf("second import recorded %d plays, want none", got.Imported)
	}
	if n := counter.n.Load() - before; n > 20 {
		t.Fatalf("an unchanged history of %d titles took %d statements, want at most 20", len(rows), n)
	}
	var rewritten int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM watch_provider_pending_watches WHERE connection_id=$1 AND (xmax <> 0 OR updated_at <> (
		SELECT min(updated_at) FROM watch_provider_pending_watches WHERE connection_id=$1))`, conn.ID).Scan(&rewritten); err != nil {
		t.Fatal(err)
	}
	if rewritten != 0 {
		t.Fatalf("%d unchanged pending watches were written again", rewritten)
	}

	again := watchedAt.Add(24 * time.Hour)
	rows[0].LastWatchedAt = &again
	if _, err := pool.Exec(ctx, `DELETE FROM user_watch_history WHERE user_id=$1 AND media_item_id=$2`, conn.UserID, prefix+"-2"); err != nil {
		t.Fatal(err)
	}
	if got := importAll(); got.Imported != 2 {
		t.Fatalf("import after a rewatch and a lost play recorded %d plays, want 2", got.Imported)
	}
	var plays int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_watch_history WHERE user_id=$1`, conn.UserID).Scan(&plays); err != nil {
		t.Fatal(err)
	}
	if plays != titles+1 {
		t.Fatalf("stored plays = %d, want %d", plays, titles+1)
	}

	// A pause older than the last regular episode watched, or than a newer pause,
	// would hide the viewer's next episode on Home, so it isn't imported. A
	// special and a pause at the start of an episode say nothing about that.
	show := prefix + "-show"
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id,type,title,year,genres) VALUES ($1,'series','Show',2020,'{}')`, show); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title,tmdb_id)
		SELECT $1||'-'||s||'-'||e,$1,s,e,'Episode',$1||'-'||s||'-'||e FROM (VALUES (0,1),(1,1),(1,2),(1,3),(1,4),(2,1)) v(s,e)`, show); err != nil {
		t.Fatal(err)
	}
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type,name) VALUES ('series',$1) RETURNING id`, prefix).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id=$1`, folder)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id,file_path,content_id,episode_id,duration)
		SELECT $2::int,'/'||content_id,series_id,content_id,2400 FROM episodes WHERE series_id=$1`, show, folder); err != nil {
		t.Fatal(err)
	}
	special := watchedAt.Add(4 * time.Hour)
	for id, at := range map[string]*time.Time{show + "-1-1": &watchedAt, show + "-0-1": &special} {
		rows = append(rows, RemoteWatch{Provider: conn.Provider, ProviderItemKey: "tmdb:" + id, Kind: historyimport.KindEpisode,
			Title: "Episode", TMDBID: id, PlayCount: 1, LastWatchedAt: at})
	}
	importAll()
	pause := func(episode string, percent float64, at time.Time) RemoteProgress {
		return RemoteProgress{Kind: historyimport.KindEpisode, TMDBID: show + episode, ProgressPercent: percent, PausedAt: at}
	}
	for _, points := range [][]RemoteProgress{
		{pause("-2-1", 40, watchedAt.AddDate(-2, 0, 0))},
		{pause("-1-3", 40, watchedAt.Add(time.Hour)), pause("-1-2", 40, watchedAt.Add(2*time.Hour)), pause("-1-4", 0, watchedAt.Add(3*time.Hour))},
	} {
		if _, err := service.ImportProgress(ctx, conn, ServerConfig{}, resumePointImporter{rows: points}); err != nil {
			t.Fatal(err)
		}
	}
	var resumable []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(media_item_id) FROM user_watch_progress WHERE user_id=$1 AND position_seconds > 0`, conn.UserID).Scan(&resumable); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(resumable, []string{show + "-1-2"}) {
		t.Fatalf("resume points saved for %v, want only the newest one, in the second episode", resumable)
	}
}
