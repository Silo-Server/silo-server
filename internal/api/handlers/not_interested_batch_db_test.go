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
)

type niBatchFixture struct {
	h        *PersonalDataHandler
	store    userstore.UserStore
	viewer   PersonalListViewer
	movieID  string
	seriesID string
	bookID   string
	epID     string
}

func seedNIBatchFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) niBatchFixture {
	t.Helper()
	prefix := fmt.Sprintf("ni-batch-%d", time.Now().UnixNano())
	movieID, bookID := prefix+"-movie", prefix+"-book"
	seriesID, seasonID, epID := prefix+"-series", prefix+"-s1", prefix+"-s1e1"

	var moviesLib, tvLib, bookLib int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, prefix+"-m").Scan(&moviesLib); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('tv',$1) RETURNING id`, prefix+"-tv").Scan(&tvLib); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('ebooks',$1) RETURNING id`, prefix+"-eb").Scan(&bookLib); err != nil {
		t.Fatal(err)
	}
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM user_not_interested WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM user_profiles WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM episode_libraries WHERE episode_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM seasons WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_item_libraries WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN ($1,$2,$3)`, moviesLib, tvLib, bookLib)
	})

	for _, row := range []struct {
		id, kind string
		lib      int
	}{
		{movieID, "movie", moviesLib},
		{seriesID, "series", tvLib},
		{bookID, "ebook", bookLib},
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
	const profileID = "p-ni"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "NI"}); err != nil {
		t.Fatal(err)
	}
	h := NewPersonalDataHandler(provider, catalog.NewItemRepository(pool))
	h.SetEpisodeRepo(episodes)
	h.SetSeasonRepo(seasons)
	return niBatchFixture{
		h:        h,
		store:    store,
		viewer:   PersonalListViewer{UserID: userID, ProfileID: profileID, Access: catalog.AccessFilter{AllowedLibraryIDs: []int{moviesLib, tvLib, bookLib}}},
		movieID:  movieID,
		seriesID: seriesID,
		bookID:   bookID,
		epID:     epID,
	}
}

func TestPatchNotInterestedDB(t *testing.T) {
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

	f := seedNIBatchFixture(t, ctx, pool)

	var apiErr *APIError
	if err := f.h.PatchNotInterested(ctx, f.viewer, []string{f.movieID, f.epID}, nil); !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("episode add err = %v, want 422", err)
	}
	if err := f.h.PatchNotInterested(ctx, f.viewer, []string{f.movieID, f.bookID}, nil); !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("book add err = %v, want 422", err)
	}
	if err := f.h.PatchNotInterested(ctx, f.viewer, []string{f.movieID, f.seriesID}, nil); err != nil {
		t.Fatalf("PatchNotInterested valid: %v", err)
	}
	m, _ := f.store.GetNotInterested(ctx, f.viewer.ProfileID, f.movieID)
	s, _ := f.store.GetNotInterested(ctx, f.viewer.ProfileID, f.seriesID)
	if m == nil || s == nil {
		t.Fatalf("expected both marked, got movie=%v series=%v", m, s)
	}
	restricted := f.viewer
	restricted.Access = catalog.AccessFilter{AllowedLibraryIDs: []int{}}
	if err := f.h.PatchNotInterested(ctx, restricted, nil, []string{f.movieID}); err != nil {
		t.Fatalf("access-independent remove: %v", err)
	}
	if m, _ := f.store.GetNotInterested(ctx, f.viewer.ProfileID, f.movieID); m != nil {
		t.Fatalf("expected movieID unmarked, got %+v", m)
	}
}
