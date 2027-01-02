package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// pageTracer keeps how many rows the last page statement skipped, and runs
// afterRead once, when the next page's rows are read and its request goes on.
type pageTracer struct {
	skipped   int
	afterRead func()
}

type pageTracerKey struct{}

func (t *pageTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, " OFFSET $") {
		return ctx
	}
	t.skipped, _ = data.Args[len(data.Args)-1].(int)
	afterRead := t.afterRead
	t.afterRead = nil
	return context.WithValue(ctx, pageTracerKey{}, afterRead)
}

func (*pageTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if afterRead, _ := ctx.Value(pageTracerKey{}).(func()); afterRead != nil {
		afterRead()
	}
}

// TestPageBookmarksReadTheListDB reads movie and episode lists two rows at a
// time with bookmarks. Every sort has ties, and NULLs where its column allows
// them. The pages must add up to the list one large page returns without
// bookmarks, and must stay right when the viewer's access or the list changes
// between them. It takes over a second because every sort is read page by page.
func TestPageBookmarksReadTheListDB(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	prefix := "bookmarks-" + uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed fixture: %v", err)
		}
	}
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('mixed',$1,true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id=$1`, library)
	})
	// i runs over 12 movies and 3 series of 4 episodes. i/3 makes ties of three,
	// and the last ties are NULL.
	exec(`INSERT INTO media_items(content_id,type,title,sort_title,status,genres,year,release_date,rating_imdb,rating_rt_critic,latest_episode_added_at,created_at,content_rating,content_rating_age)
		SELECT $1||'-m'||i,'movie','Title '||i%2,'Sort '||i/3,'released','{}',2000+i/3,
			CASE WHEN i<9 THEN DATE '2001-01-01'+i/3 END, CASE WHEN i<9 THEN 5.1+i/3 END, CASE WHEN i<9 THEN 50+i/3 END,
			CASE WHEN i<9 THEN TIMESTAMPTZ '2001-01-01'+i/3*INTERVAL '1.000001 s' END, TIMESTAMPTZ '2001-01-01'+i/3*INTERVAL '1.000001 s',
			CASE i%2 WHEN 0 THEN 'G' ELSE 'R' END, CASE i%2 WHEN 0 THEN 0 ELSE 17 END
		FROM generate_series(0,11) i`, prefix)
	exec(`INSERT INTO media_items(content_id,type,title,status,genres,created_at) SELECT $1||'-s'||i,'series','Series '||i/2,'released','{}',NOW() FROM generate_series(0,2) i`, prefix)
	exec(`INSERT INTO media_item_libraries(content_id,media_folder_id,first_seen_at)
		SELECT content_id,$2,created_at FROM media_items WHERE content_id LIKE $1`, prefix+"%", library)
	exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title,air_date,rating_imdb,created_at)
		SELECT $1||'-e'||i,$1||'-s'||i/4,1+i%4/2,i%4,'Episode '||i/3,
			CASE WHEN i<9 THEN DATE '2001-12-30'+i/3 END, CASE WHEN i<9 THEN 5.1+i/3 END, TIMESTAMPTZ '2001-01-01'+i/3*INTERVAL '1.000001 s'
		FROM generate_series(0,11) i`, prefix)
	exec(`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at) SELECT content_id,$2,created_at FROM episodes WHERE content_id LIKE $1`, prefix+"%", library)

	tracer := &pageTracer{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	bookmarks := NewPageBookmarks()
	movies, episodes := NewBrowseRepository(traced).WithPageBookmarks(bookmarks), NewEpisodeRepository(traced).WithPageBookmarks(bookmarks)
	// page returns the IDs on filters' page and the total it reports. Unless
	// counted, episode pages are read without one, and walk the date indexes.
	counted := true
	page := func(movies *BrowseRepository, episodes *EpisodeRepository, filters BrowseFilters) ([]string, int) {
		t.Helper()
		ids := []string{}
		if filters.Type == browseTypeEpisode {
			items, total, err := episodes.BrowseEpisodes(ctx, "", "", nil, "", filters, AccessFilter{MaturityLimits: filters.MaturityLimits}, counted)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				ids = append(ids, strings.TrimPrefix(item.ContentID, prefix+"-"))
			}
			return ids, total
		}
		result, err := movies.BrowsePage(ctx, filters, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range result.Items {
			ids = append(ids, strings.TrimPrefix(item.ContentID, prefix+"-"))
		}
		return ids, result.Total
	}
	plainMovies, plainEpisodes := NewBrowseRepository(pool), NewEpisodeRepository(pool)
	list := func(kind, sort, order string) BrowseFilters {
		return BrowseFilters{UserID: 1, ProfileID: "viewer", Type: kind, LibraryID: library, Sort: sort, Order: order, Limit: 2}
	}

	sorts := map[string][]string{
		"movie":           {BrowseSortTitle, BrowseSortCreatedAt, BrowseSortReleaseDate, BrowseSortYear, BrowseSortRatingIMDB, BrowseSortRatingRTCritic, "latest_episode_added", browseSortRecentlyAdded},
		"movie,series":    {BrowseSortReleaseDate},
		browseTypeEpisode: {"", BrowseSortTitle, BrowseSortCreatedAt, BrowseSortReleaseDate, BrowseSortYear, BrowseSortRatingIMDB},
	}
	const uncounted = browseTypeEpisode + " without a total"
	sorts[uncounted] = []string{BrowseSortCreatedAt, BrowseSortReleaseDate}
	for kind, kindSorts := range sorts {
		for _, sort := range kindSorts {
			for _, order := range []string{"asc", BrowseOrderDescending} {
				t.Run(fmt.Sprintf("%s by %q %s", kind, sort, order), func(t *testing.T) {
					kind := kind
					if kind == uncounted {
						kind, counted = browseTypeEpisode, false
						defer func() { counted = true }()
					}
					filters := list(kind, sort, order)
					filters.Limit = 100
					want, wantTotal := page(plainMovies, plainEpisodes, filters)
					filters.Limit = 2
					var got []string
					resumed := 0
					for {
						filters.Offset = len(got)
						ids, total := page(movies, episodes, filters)
						if len(ids) == 0 {
							break
						}
						if total != wantTotal {
							t.Fatalf("total at %d = %d, want %d", filters.Offset, total, wantTotal)
						}
						if filters.Offset > 0 && tracer.skipped == 0 {
							resumed++
						}
						got = append(got, ids...)
					}
					if !slices.Equal(got, want) {
						t.Fatalf("pages = %v\nwant    %v", got, want)
					}
					// The page that reaches the NULLs and the last one may skip rows.
					if pages := len(want)/2 - 1; resumed < pages-2 {
						t.Fatalf("%d of %d later pages started at a bookmark", resumed, pages)
					}
				})
			}
		}
	}

	exec(`UPDATE media_items SET content_rating='R', content_rating_age=17 WHERE content_id=$1`, prefix+"-s0")
	exec(`UPDATE media_items SET content_rating='G', content_rating_age=0 WHERE content_id IN ($1,$2)`, prefix+"-s1", prefix+"-s2")
	for _, kind := range []string{"movie", browseTypeEpisode} {
		t.Run(kind+" rating limit changes", func(t *testing.T) {
			filters := list(kind, "", "asc")
			filters.MaturityLimits = access.MaturityLimits{MaxContentRating: "R"}
			page(movies, episodes, filters)
			filters.MaxContentRating = "PG"
			filters.Offset = 2
			got, total := page(movies, episodes, filters)
			want, wantTotal := page(plainMovies, plainEpisodes, filters)
			if len(want) != 2 || !slices.Equal(got, want) || total != wantTotal {
				t.Fatalf("page under the new limit = %v (%d), want %v (%d)", got, total, want, wantTotal)
			}
		})
		t.Run(kind+" list changes", func(t *testing.T) {
			clock := time.Now()
			bookmarks.lists.now = func() time.Time { return clock }
			filters := list(kind, BrowseSortCreatedAt, "asc")
			at := func(filters BrowseFilters, offset int) []string {
				t.Helper()
				filters.Offset = offset
				ids, _ := page(movies, episodes, filters)
				return ids
			}
			expect := func(label string, got, want []string) {
				t.Helper()
				if !slices.Equal(got, want) {
					t.Fatalf("%s = %v, want %v", label, got, want)
				}
			}
			remove := func(ids ...string) {
				t.Helper()
				for _, id := range ids {
					exec(`DELETE FROM media_item_libraries WHERE content_id=$1`, prefix+"-"+id)
					exec(`DELETE FROM episode_libraries WHERE episode_id=$1`, prefix+"-"+id)
				}
			}
			all := filters
			all.Limit = 100
			before, _ := page(plainMovies, plainEpisodes, all)
			at(filters, 0)
			remove(before[0])
			after := before[1:]

			// OFFSET would skip a row here.
			expect("the next page", at(filters, 2), before[2:4])
			other := filters
			other.ProfileID = "other"
			expect("another viewer's page", at(other, 2), after[2:4])
			expect("the third page", at(filters, 4), before[4:6])
			clock = clock.Add(pageBookmarkTTL)
			expect("the fourth page after a pause", at(filters, 6), after[6:8])

			// A new pass must not take up the last one's positions, from its
			// first page or from the middle.
			remove(after[0])
			after = after[1:]
			at(filters, 0)
			expect("a new pass's fifth page", at(filters, 8), after[8:10])
			at(filters, 2)
			at(filters, 4)
			remove(after[0])
			after = after[1:]
			expect("the third page again", at(filters, 4), after[4:6])

			// Nor may a request of the last pass that ends after the new one began.
			tracer.afterRead = func() {
				remove(after[0])
				at(filters, 0)
				at(filters, 2)
			}
			at(filters, 2)
			expect("the page after a late request", at(filters, 4), after[5:7])
			after = after[1:]

			// A total remembered from before the end moved would keep a client
			// asking for rows that are gone.
			at(filters, 0)
			at(filters, 2)
			remove(after[5:]...)
			for _, offset := range []int{4, 6} {
				filters.Offset = offset
				got, total := page(movies, episodes, filters)
				if want := after[min(offset, 5):5]; !slices.Equal(got, want) || total != 5 {
					t.Fatalf("shortened list at %d = %v (%d), want %v (5)", offset, got, total, want)
				}
			}
			remove(after[0])
			filters.Offset = 4
			if got, total := page(movies, episodes, filters); len(got) != 0 || total != 4 {
				t.Fatalf("the last page again = %v (%d), want none (4)", got, total)
			}
		})
	}
}
