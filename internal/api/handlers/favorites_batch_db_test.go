package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

type recordingListDispatcher struct {
	events []watchsync.LocalListEvent
}

func (d *recordingListDispatcher) HandleLocalListEvent(_ context.Context, event watchsync.LocalListEvent) error {
	d.events = append(d.events, event)
	return nil
}

type recordingSignalsNotifier struct {
	calls int
}

func (n *recordingSignalsNotifier) NotifySignalsChanged(_ context.Context, _ int, _ string) {
	n.calls++
}

type favBatchFixture struct {
	h             *PersonalDataHandler
	store         userstore.UserStore
	dispatcher    *recordingListDispatcher
	signals       *recordingSignalsNotifier
	viewer        PersonalListViewer
	movieID       string
	hiddenMovieID string
	epID          string
}

func seedFavBatchFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) favBatchFixture {
	t.Helper()
	prefix := fmt.Sprintf("fav-batch-%d", time.Now().UnixNano())
	movieID, hiddenMovieID := prefix+"-movie", prefix+"-hidden"
	seriesID, seasonID, epID := prefix+"-series", prefix+"-s1", prefix+"-s1e1"

	var moviesLib, tvLib, hiddenLib int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, prefix+"-m").Scan(&moviesLib); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('tv',$1) RETURNING id`, prefix+"-tv").Scan(&tvLib); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, prefix+"-hid").Scan(&hiddenLib); err != nil {
		t.Fatal(err)
	}
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM user_favorites WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM user_profiles WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM episode_libraries WHERE episode_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM seasons WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_item_libraries WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN ($1,$2,$3)`, moviesLib, tvLib, hiddenLib)
	})

	for _, row := range []struct {
		id, kind string
		lib      int
	}{
		{movieID, "movie", moviesLib},
		{hiddenMovieID, "movie", hiddenLib},
		{seriesID, "series", tvLib},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,genres,default_metadata_language) VALUES($1,$2,'Title','{}','en')`, row.id, row.kind); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, row.id, row.lib); err != nil {
			t.Fatal(err)
		}
	}
	seasons, episodes := catalog.NewSeasonRepository(pool), catalog.NewEpisodeRepository(pool)
	if err := seasons.Upsert(ctx, &models.Season{ContentID: seasonID, SeriesID: seriesID, SeasonNumber: 1, Title: "S1", DefaultMetadataLanguage: "en"}); err != nil {
		t.Fatal(err)
	}
	if err := episodes.Upsert(ctx, &models.Episode{ContentID: epID, SeriesID: seriesID, SeasonID: seasonID, SeasonNumber: 1, EpisodeNumber: 1, Title: "E1", DefaultMetadataLanguage: "en"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2)`, epID, tvLib); err != nil {
		t.Fatal(err)
	}

	provider := pgstore.NewPostgresProvider(pool)
	store, err := provider.ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	const profileID = "p-fav"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Fav"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddFavorite(ctx, profileID, hiddenMovieID); err != nil {
		t.Fatal(err)
	}

	dispatcher := &recordingListDispatcher{}
	signals := &recordingSignalsNotifier{}
	h := NewPersonalDataHandler(provider, catalog.NewItemRepository(pool))
	h.SetEpisodeRepo(episodes)
	h.SetLocalListEventDispatcher(dispatcher)
	h.SetSignalsChangedNotifier(signals)
	return favBatchFixture{
		h:             h,
		store:         store,
		dispatcher:    dispatcher,
		signals:       signals,
		viewer:        PersonalListViewer{UserID: userID, ProfileID: profileID, Access: catalog.AccessFilter{AllowedLibraryIDs: []int{moviesLib, tvLib}}},
		movieID:       movieID,
		hiddenMovieID: hiddenMovieID,
		epID:          epID,
	}
}

func TestPatchFavoritesDB(t *testing.T) {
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

	f := seedFavBatchFixture(t, ctx, pool)

	// Atomic 404 when any add target is hidden; nothing written.
	err = f.h.PatchFavorites(ctx, f.viewer, []string{f.movieID, f.hiddenMovieID}, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("hidden add err = %v, want 404", err)
	}
	if ok, _ := f.store.IsFavorite(ctx, f.viewer.ProfileID, f.movieID); ok {
		t.Fatal("movieID should not have been added when batch failed atomically")
	}

	// Add movie + episode (authorized via parent series) while removing hiddenMovieID.
	if err := f.h.PatchFavorites(ctx, f.viewer, []string{f.movieID, f.epID}, []string{f.hiddenMovieID, "nonexistent-id"}); err != nil {
		t.Fatalf("PatchFavorites mixed: %v", err)
	}
	for _, id := range []string{f.movieID, f.epID} {
		if ok, _ := f.store.IsFavorite(ctx, f.viewer.ProfileID, id); !ok {
			t.Fatalf("expected %s to be favorited", id)
		}
	}
	if ok, _ := f.store.IsFavorite(ctx, f.viewer.ProfileID, f.hiddenMovieID); ok {
		t.Fatal("expected hiddenMovieID to be removed without access check")
	}
	if f.signals.calls != 1 {
		t.Fatalf("signals.calls = %d, want 1 coalesced refresh", f.signals.calls)
	}
	if len(f.dispatcher.events) != 2 {
		t.Fatalf("dispatcher events = %d, want 2 (grouped add + grouped remove)", len(f.dispatcher.events))
	}
}
