package requests

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// The page size decides whether the library's titles without a TMDB ID are
// fewer than the credits a round matches, but not which titles are missing.
// Two library series carry IDs that disagree with TMDB: one an obsolete TVDB
// ID beside a valid IMDb ID, the other the TVDB ID of one credit beside the
// IMDb ID of another. Every page size places both alike.
func TestPersonMissingTitlesSameOnEveryPageSizeDatabase(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	base := 100_000_000 + int(time.Now().UnixNano()%800_000_000)
	tvdb := func(n int) int { return base + n }
	imdb := func(n int) string { return fmt.Sprintf("tt%d", base+n) }
	prefix := fmt.Sprintf("person-page-size-%d-", base)
	var library int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	for _, held := range []struct {
		name, imdb string
		tvdb       int
	}{
		{"obsolete-tvdb", imdb(3), tvdb(900)},
		{"mixed", imdb(6), tvdb(5)},
		{"tvdb-only", "", tvdb(8)},
		{"unrelated-1", "", tvdb(901)},
		{"unrelated-2", "", tvdb(902)},
	} {
		exec(`INSERT INTO media_items (content_id, type, title, tmdb_id, tvdb_id, imdb_id) VALUES ($1, 'series', $1, '', $2, $3)`,
			prefix+held.name, strconv.Itoa(held.tvdb), held.imdb)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, prefix+held.name, library)
	}

	// Credit n is the series TMDB knows by TVDB ID tvdb(n) and IMDb ID imdb(n).
	client := &creditsTMDBClient{byTVDB: map[string]int{}, byIMDb: map[string]int{}}
	client.externalIDsByID = map[int]*tmdb.ExternalIDs{}
	for n := 1; n <= 10; n++ {
		client.credits = append(client.credits, datedCredit(n, "series", fmt.Sprintf("20%02d-01-01", 50-n)))
		client.externalIDsByID[n] = &tmdb.ExternalIDs{TVDBID: tvdb(n), IMDbID: imdb(n)}
		client.byTVDB[strconv.Itoa(tvdb(n))], client.byIMDb[imdb(n)] = n, n
	}
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	service := newPersonTitlesService(store, client, nil)
	service.presence = NewCatalogPresence(catalog.NewItemRepository(pool))

	// The library holds 3 by its IMDb ID, 5 by its TVDB ID (which names a
	// series before the IMDb ID does, so the mixed series is not 6 too) and 8.
	want := []int{1, 2, 4, 6, 7, 9, 10}
	for _, limit := range []int{0, 1, 2, 3, 4, 5, 9, 50} {
		query := PersonTitlesQuery{TMDBPersonID: 1, Limit: limit}
		var got []int
		for {
			page, err := service.PersonMissingTitles(t.Context(), parentViewer, query)
			if err != nil {
				t.Fatalf("limit %d: %v", limit, err)
			}
			for _, title := range page.Titles {
				got = append(got, title.TMDBID)
			}
			if !page.More {
				break
			}
			last := page.Titles[len(page.Titles)-1].Key()
			query.After = &last
		}
		if !slices.Equal(got, want) {
			t.Errorf("limit %d: missing = %v, want %v", limit, got, want)
		}
	}
}
