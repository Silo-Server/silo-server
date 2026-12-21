package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
)

// Commit a competing edit on a different connection immediately before
// the batch begins its transaction, without depending on goroutine timing.
type beforeBatchBegin struct {
	edit func()
}

func (b *beforeBatchBegin) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if b.edit != nil && strings.HasPrefix(strings.ToLower(data.SQL), "begin") {
		edit := b.edit
		b.edit = nil
		edit()
	}
	return ctx
}

func (*beforeBatchBegin) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func interleavedBatchPool(t *testing.T, pool *pgxpool.Pool, edit func()) *pgxpool.Pool {
	t.Helper()
	config := pool.Config()
	config.MaxConns = 1
	config.ConnConfig.Tracer = &beforeBatchBegin{edit: edit}
	traced, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	return traced
}

type watchedBatchFixture struct {
	h          *ItemsHandler
	store      userstore.UserStore
	userID     int
	profileID  string
	movie1     string
	movie2     string
	seriesID   string
	seasonID   string
	ep1        string
	ep2        string
	ebookID    string
	allFilter  catalog.AccessFilter
	moviesOnly catalog.AccessFilter
}

func seedWatchedBatchFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) watchedBatchFixture {
	t.Helper()
	prefix := fmt.Sprintf("watched-batch-%d", time.Now().UnixNano())
	f := watchedBatchFixture{
		profileID: "profile-batch",
		movie1:    prefix + "-movie-1",
		movie2:    prefix + "-movie-2",
		seriesID:  prefix + "-series",
		seasonID:  prefix + "-s1",
		ep1:       prefix + "-s1e1",
		ep2:       prefix + "-s1e2",
		ebookID:   prefix + "-ebook",
	}

	libraries := map[string]int{}
	for _, kind := range []string{"movies", "tv", "ebooks"} {
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES($1,$2) RETURNING id`, kind, prefix+"-"+kind).Scan(&id); err != nil {
			t.Fatal(err)
		}
		libraries[kind] = id
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM user_watch_history WHERE user_id = $1`, f.userID)
		_, _ = pool.Exec(bg, `DELETE FROM user_history_hidden_items WHERE user_id = $1`, f.userID)
		_, _ = pool.Exec(bg, `DELETE FROM user_watch_progress WHERE user_id = $1`, f.userID)
		_, _ = pool.Exec(bg, `DELETE FROM user_profiles WHERE user_id = $1`, f.userID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, f.userID)
		_, _ = pool.Exec(bg, `DELETE FROM episode_libraries WHERE episode_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM seasons WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_item_libraries WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		for _, id := range libraries {
			_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, id)
		}
	})

	for _, item := range []struct{ id, kind, lib string }{
		{f.movie1, "movie", "movies"},
		{f.movie2, "movie", "movies"},
		{f.seriesID, "series", "tv"},
		{f.ebookID, "ebook", "ebooks"},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,genres,default_metadata_language,runtime) VALUES($1,$2,'Synthetic','{}','en',100)`, item.id, item.kind); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, item.id, libraries[item.lib]); err != nil {
			t.Fatal(err)
		}
	}
	seasons, episodes := catalog.NewSeasonRepository(pool), catalog.NewEpisodeRepository(pool)
	if err := seasons.Upsert(ctx, &models.Season{ContentID: f.seasonID, SeriesID: f.seriesID, SeasonNumber: 1, Title: "Season 1", DefaultMetadataLanguage: "en"}); err != nil {
		t.Fatal(err)
	}
	for i, epID := range []string{f.ep1, f.ep2} {
		if err := episodes.Upsert(ctx, &models.Episode{ContentID: epID, SeriesID: f.seriesID, SeasonID: f.seasonID, SeasonNumber: 1, EpisodeNumber: i + 1, Title: "Ep", DefaultMetadataLanguage: "en"}); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2)`, epID, libraries["tv"]); err != nil {
			t.Fatal(err)
		}
	}

	provider := pgstore.NewPostgresProvider(pool)
	var err error
	f.store, err = provider.ForUser(ctx, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateProfile(ctx, userstore.Profile{ID: f.profileID, Name: "Batch"}); err != nil {
		t.Fatal(err)
	}
	f.h = &ItemsHandler{
		itemRepo:    catalog.NewItemRepository(pool),
		seasonRepo:  seasons,
		episodeRepo: episodes,
		watchState:  watchstate.NewService(provider),
	}
	f.allFilter = catalog.AccessFilter{AllowedLibraryIDs: []int{libraries["movies"], libraries["tv"], libraries["ebooks"]}}
	f.moviesOnly = catalog.AccessFilter{AllowedLibraryIDs: []int{libraries["movies"]}}
	return f
}

func assertWatchedProgressState(t *testing.T, ctx context.Context, store userstore.UserStore, profileID string, watched, unwatched []string) {
	t.Helper()
	for _, id := range watched {
		p, err := store.GetProgress(ctx, profileID, id)
		if err != nil || p == nil || !p.Completed {
			t.Fatalf("%s progress = %+v, err=%v; want completed", id, p, err)
		}
	}
	for _, id := range unwatched {
		if p, err := store.GetProgress(ctx, profileID, id); err != nil || p != nil {
			t.Fatalf("%s progress = %+v, err=%v; want nil", id, p, err)
		}
	}
}

func TestApplyWatchedBatchDB(t *testing.T) {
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

	f := seedWatchedBatchFixture(t, ctx, pool)

	var apiErr *APIError
	// 1. Ebook rejected with 422 before any write.
	err = f.h.ApplyWatchedBatch(ctx, f.userID, f.profileID, []string{f.movie1, f.ebookID}, nil, f.allFilter)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("ebook batch err = %v, want 422", err)
	}
	assertWatchedProgressState(t, ctx, f.store, f.profileID, nil, []string{f.movie1})

	// 2. Expanded overlap rejected with 422 before any write.
	err = f.h.ApplyWatchedBatch(ctx, f.userID, f.profileID, []string{f.seriesID}, []string{f.ep1}, f.allFilter)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("expanded overlap err = %v, want 422", err)
	}
	assertWatchedProgressState(t, ctx, f.store, f.profileID, nil, []string{f.ep2})

	// 3. Inaccessible item rejected with 404 atomically.
	err = f.h.ApplyWatchedBatch(ctx, f.userID, f.profileID, []string{f.movie1, f.ep1}, nil, f.moviesOnly)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("inaccessible episode err = %v, want 404", err)
	}
	assertWatchedProgressState(t, ctx, f.store, f.profileID, nil, []string{f.movie1})

	// 4. Seed movie2 watched, then atomically watch movie1 + seasonID and unwatch movie2.
	if _, err := f.h.SetWatchedState(ctx, f.userID, f.profileID, f.movie2, true, true, f.allFilter); err != nil {
		t.Fatalf("seed movie2 watched: %v", err)
	}
	if err := f.h.ApplyWatchedBatch(ctx, f.userID, f.profileID, []string{f.movie1, f.seasonID}, []string{f.movie2}, f.allFilter); err != nil {
		t.Fatalf("ApplyWatchedBatch mixed: %v", err)
	}
	assertWatchedProgressState(t, ctx, f.store, f.profileID, []string{f.movie1, f.ep1, f.ep2}, []string{f.movie2})

	// A watched episode without a file can occur both directly and under
	// its series. Two distinct episodes must fit a two-episode budget.
	if _, err := pool.Exec(ctx, "DELETE FROM episode_libraries WHERE episode_id=$1", f.ep1); err != nil {
		t.Fatal(err)
	}
	ids := []string{f.ep1, f.seriesID}
	targets, err := f.h.lookupWatchedTargetsBatch(ctx, ids, f.allFilter)
	if err != nil {
		t.Fatal(err)
	}
	resolve, err := f.h.prepareUnwatchedBatch(ctx, f.profileID, ids, targets, f.allFilter, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	leaves, err := resolve(f.store)
	if err != nil || len(leaves) != 2 {
		t.Errorf("unwatch leaves=%v, err=%v", leaves, err)
	}

	// Unwatching the series also clears the historical episode.
	if err := f.h.ApplyWatchedBatch(ctx, f.userID, f.profileID, []string{f.movie2}, []string{f.seriesID}, f.allFilter); err != nil {
		t.Fatalf("ApplyWatchedBatch unwatch series: %v", err)
	}
	assertWatchedProgressState(t, ctx, f.store, f.profileID, []string{f.movie2}, []string{f.ep1, f.ep2})

	t.Run("series clear includes a concurrent mark without a file", func(t *testing.T) {
		// Use an episode with no history so it qualifies only after the competing edit.
		f := seedWatchedBatchFixture(t, ctx, pool)
		if _, err := pool.Exec(ctx, "DELETE FROM episode_libraries WHERE episode_id=$1", f.ep1); err != nil {
			t.Fatal(err)
		}
		traced := interleavedBatchPool(t, pool, func() {
			if err := f.h.ApplyWatchedBatch(ctx, f.userID, f.profileID, []string{f.ep1}, []string{f.movie1}, f.allFilter); err != nil {
				t.Fatal(err)
			}
		})
		last := &ItemsHandler{itemRepo: catalog.NewItemRepository(traced), episodeRepo: catalog.NewEpisodeRepository(traced), watchState: watchstate.NewService(pgstore.NewPostgresProvider(traced))}
		if err := last.ApplyWatchedBatch(ctx, f.userID, f.profileID, []string{f.movie1}, []string{f.seriesID}, f.allFilter); err != nil {
			t.Fatal(err)
		}
		assertWatchedProgressState(t, ctx, f.store, f.profileID, []string{f.movie1}, []string{f.ep1})
	})

	t.Run("limit episode candidates before locking the profile", func(t *testing.T) {
		checkUnwatchCandidateLimit(t, pool)
	})
}

func checkUnwatchCandidateLimit(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	f := seedWatchedBatchFixture(t, ctx, pool)
	// Only the first two episodes have files. The others have no history
	// and do not count against the separate limit on actual changes.
	if _, err := pool.Exec(ctx, `INSERT INTO episodes(content_id,series_id,season_id,season_number,episode_number,title)
		SELECT $1::text || '-extra-' || n, $1, $2, 1, n, 'Episode'
		FROM generate_series(3,10001) n`, f.seriesID, f.seasonID); err != nil {
		t.Fatal(err)
	}
	began := false
	traced := interleavedBatchPool(t, pool, func() { began = true })
	h := &ItemsHandler{
		itemRepo:    catalog.NewItemRepository(traced),
		episodeRepo: catalog.NewEpisodeRepository(traced),
		seasonRepo:  catalog.NewSeasonRepository(traced),
		watchState:  watchstate.NewService(pgstore.NewPostgresProvider(traced)),
	}
	apply := func() error {
		return h.ApplyWatchedBatch(ctx, f.userID, f.profileID, []string{f.movie1}, []string{f.seriesID, f.seasonID}, f.allFilter)
	}
	var problem *APIError
	if err := apply(); !errors.As(err, &problem) || problem.Status != http.StatusUnprocessableEntity || began {
		t.Fatalf("10,001 candidates: err=%v, transaction started=%v, want 422 before transaction", err, began)
	}
	assertWatchedProgressState(t, ctx, f.store, f.profileID, nil, []string{f.movie1})
	if _, err := pool.Exec(ctx, "DELETE FROM episodes WHERE content_id=$1", f.seriesID+"-extra-10001"); err != nil {
		t.Fatal(err)
	}
	if err := apply(); err != nil {
		t.Fatalf("10,000 candidates under overlapping parents: %v", err)
	}
	assertWatchedProgressState(t, ctx, f.store, f.profileID, []string{f.movie1}, nil)
}
