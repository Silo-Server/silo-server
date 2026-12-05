package sections

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// Continue Reading shows one card per manga and still fills its row: three
// recently read chapters of one manga take a single slot, so an older book
// takes the second.
func TestContinueReadingFillsTheRowAfterCollapsingMangaChaptersPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "continue-reading-" + uuid.NewString()[:8] + "-"
	manga, book := prefix+"manga", prefix+"book"
	chapters := []string{prefix + "ch1", prefix + "ch2", prefix + "ch3"}
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, '', 'user') RETURNING id`, prefix+"user", prefix+"user@example.test").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id = $1`, library)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})

	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'manga', 'Manga', 'matched')`, manga); err != nil {
		t.Fatalf("seed manga: %v", err)
	}
	// Newest first: the three chapters, then the book read before them.
	readers := append(slices.Clone(chapters), book)
	now := time.Now().UTC()
	for i, id := range readers {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'ebook', $1, 'matched')`, id); err != nil {
			t.Fatalf("seed ebook: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, id, library, now); err != nil {
			t.Fatalf("seed membership: %v", err)
		}
		var fileID int
		if err := pool.QueryRow(ctx, `INSERT INTO media_files (content_id, media_folder_id, file_path) VALUES ($1, $2, $3) RETURNING id`, id, library, "/"+id+".cbz").Scan(&fileID); err != nil {
			t.Fatalf("seed file: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at) VALUES ($1, 'p1', $2, $3, 'loc', 0.5, $4)`,
			userID, id, fileID, now.Add(-time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("seed progress: %v", err)
		}
	}
	for _, id := range chapters {
		if _, err := pool.Exec(ctx, `INSERT INTO manga_chapters (chapter_content_id, series_content_id) VALUES ($1, $2)`, id, manga); err != nil {
			t.Fatalf("seed chapter: %v", err)
		}
	}

	fetcher := NewFetcher(pool)
	fetcher.StoreProvider = pgstore.NewPostgresProvider(pool)
	got, err := fetcher.FetchOne(ctx, ResolvedSection{
		ID:          "continue-reading",
		SectionType: SectionContinueWatching,
		Title:       "Continue Reading",
		ItemLimit:   2,
		Config:      []byte(`{"continue_type":"reading"}`),
	}, nil, nil, userID, "p1", catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("FetchOne: %v", err)
	}
	if ids, want := contentIDs(got.Items), []string{chapters[0], book}; !slices.Equal(ids, want) || got.TotalCount != len(want) {
		t.Fatalf("row = %v (total %d), want %v", ids, got.TotalCount, want)
	}
}

// Continue Watching drops an episode once every file of it is gone: the scan
// keeps the episode in the catalog with its files marked missing, and a card
// for it would fail to play. An episode with a present file keeps its card.
func TestContinueWatchingSkipsEpisodesWithNoPresentFilePostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "continue-missing-" + uuid.NewString()[:8] + "-"
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, '', 'user') RETURNING id`, prefix+"user", prefix+"user@example.test").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, library)
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	// Two shows, so the row's one-card-per-series collapse plays no part.
	// The deleted episode was watched last and would lead the row.
	present, deleted := prefix+"present-e1", prefix+"deleted-e1"
	now := time.Now().UTC()
	for i, ep := range []struct {
		id      string
		missing bool
	}{{present, false}, {deleted, true}} {
		series := ep.id + "-series"
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', $1, 'matched')`, series)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, now())`, series, library)
		exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, rating_imdb) VALUES ($1, $2, 1, 1, 'Episode', '', 0, 0)`, ep.id, series)
		var missingSince *time.Time
		if ep.missing {
			missingSince = &now
		}
		exec(`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, missing_since) VALUES ($1, $2, $3, $4, $5)`, series, ep.id, library, "/"+ep.id+".mkv", missingSince)
		exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, updated_at) VALUES ($1, 'p1', $2, 50, 120, $3)`,
			userID, ep.id, now.Add(time.Duration(i)*time.Minute))
	}

	fetcher := NewFetcher(pool)
	fetcher.StoreProvider = pgstore.NewPostgresProvider(pool)
	got, err := fetcher.FetchOne(ctx, ResolvedSection{
		ID:          "continue-watching",
		SectionType: SectionContinueWatching,
		Title:       "Continue Watching",
		ItemLimit:   10,
	}, nil, nil, userID, "p1", catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("FetchOne: %v", err)
	}
	if ids, want := contentIDs(got.Items), []string{present}; !slices.Equal(ids, want) {
		t.Fatalf("row = %v, want %v", ids, want)
	}
}
