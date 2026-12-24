package watchlist

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A delete reads the original title. Another request removes the last
// entry and adds the same TMDB ID again before the first delete resumes.
func TestRemoveObservedTitleKeepsReplacementDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	v := Viewer{ProfileID: uuid.NewString()}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username,email,password_hash,role) VALUES ($1,$2,'x','user') RETURNING id`, v.ProfileID, v.ProfileID+"@example.test").Scan(&v.UserID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, v.UserID) })
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id,user_id,name,is_primary) VALUES ($1,$2,'Parent',true)`, v.ProfileID, v.UserID); err != nil {
		t.Fatal(err)
	}
	titles := NewTitles(pool, nil, nil, nil, nil)
	snap := Snapshot{MediaType: "movie", TMDBID: 720000000 + v.UserID, Title: "Movie"}
	t.Cleanup(func() { _, _, _ = titles.Remove(context.Background(), v, snap.MediaType, snap.TMDBID) })
	add := func(viewer Viewer, at time.Time) {
		t.Helper()
		if _, added, err := titles.AddSnapshot(ctx, viewer, snap, at); err != nil || !added {
			t.Fatalf("add = %v, %v", added, err)
		}
	}
	observe := func() *Observation {
		t.Helper()
		entry, err := titles.Observe(ctx, v, snap.MediaType, snap.TMDBID)
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	absent := observe()
	add(v, now)
	if removed, err := titles.RemoveObserved(ctx, v, absent); err != nil || removed {
		t.Fatalf("absent remove = %v, %v", removed, err)
	}
	for _, shared := range []bool{false, true} {
		if shared {
			other := Viewer{UserID: v.UserID, ProfileID: uuid.NewString()}
			add(other, now)
			t.Cleanup(func() { _, _, _ = titles.Remove(context.Background(), other, snap.MediaType, snap.TMDBID) })
		}
		original := observe()
		if removed, err := titles.RemoveObserved(ctx, v, original); err != nil || !removed {
			t.Fatalf("remove = %v, %v", removed, err)
		}
		// An import can preserve the original added_at on a replacement.
		add(v, now)
		if removed, err := titles.RemoveObserved(ctx, v, original); err != nil || removed {
			t.Fatalf("shared %v, stale remove = %v, %v", shared, removed, err)
		}
		if got := observe(); got == nil || got.EntryVersion == "" || got.EntryVersion == original.EntryVersion {
			t.Fatalf("shared %v, replacement = %+v", shared, got)
		}
	}

	// Another profile keeps the title alive. The catalog lookup can outlast
	// both a removal and an import with exactly the same added_at.
	folder, movie := seedLibraryMovie(ctx, t, pool, v.ProfileID, snap.TMDBID, "")
	v.Access = catalog.AccessFilter{UserID: v.UserID, ProfileID: v.ProfileID, AllowedLibraryIDs: []int{folder}}
	titles.catalog = catalog.NewItemRepository(pool)
	for _, replace := range []bool{true, false} {
		original := observe()
		library := memoryWatchlist{}
		titles.storeFor = func(context.Context, int) (promotionStore, error) {
			if removed, err := titles.RemoveObserved(ctx, v, original); err != nil || !removed {
				t.Fatalf("remove during promotion = %v, %v", removed, err)
			}
			if replace {
				add(v, now)
			}
			return library, nil
		}
		moved, err := titles.PromoteItem(ctx, v, movie)
		if err != nil || len(moved) != 0 || len(library) != 0 {
			t.Fatalf("stale promotion (replacement %v) = %v, %v, library %v", replace, moved, err, library)
		}
		current := observe()
		if current == nil || (current.EntryVersion != "") != replace || current.EntryVersion == original.EntryVersion {
			t.Fatalf("unexpected title after promotion: %+v", current)
		}
	}
}

// memoryWatchlist is a library watchlist outside PostgreSQL, as the per-user
// SQLite store keeps it.
type memoryWatchlist map[string]time.Time

func (m memoryWatchlist) AddPromotedWatchlistEntry(_ context.Context, _, mediaItemID string, addedAt time.Time, _ string) (bool, error) {
	if _, ok := m[mediaItemID]; ok {
		return false, nil
	}
	m[mediaItemID] = addedAt
	return true, nil
}

func (m memoryWatchlist) GetWatchlistEntry(_ context.Context, profileID, mediaItemID string) (*userstore.WatchlistEntry, error) {
	at, ok := m[mediaItemID]
	if !ok {
		return nil, nil
	}
	return &userstore.WatchlistEntry{ProfileID: profileID, MediaItemID: mediaItemID, AddedAt: at.UTC().Format(time.RFC3339Nano)}, nil
}

func (m memoryWatchlist) ListWatchlistByMediaItems(_ context.Context, _ string, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, id := range ids {
		_, out[id] = m[id]
	}
	return out, nil
}

// seedLibraryMovie adds a library folder holding one movie with the IDs.
func seedLibraryMovie(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sfx string, tmdbID int, imdbID string) (folder int, movie string) {
	t.Helper()
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movie', $1, true) RETURNING id`, "wlws-"+sfx).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	movie = "wlws-movie-" + sfx
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, movie)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	for _, sql := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO media_items (content_id, type, title, tmdb_id, imdb_id) VALUES ($1, 'movie', 'Movie', $2, $3)`, []any{movie, strconv.Itoa(tmdbID), imdbID}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, []any{movie, folder}},
	} {
		if _, err := pool.Exec(ctx, sql.query, sql.args...); err != nil {
			t.Fatal(err)
		}
	}
	return folder, movie
}
