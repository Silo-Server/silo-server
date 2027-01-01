package catalog

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// A page answered from a sort window must be the page the full query returns.
// A window that ends among equal values, or passes over a title without one,
// would drop titles from the list or list them twice.
//
// It takes about two seconds: only reading every page of a list shows a title
// lost between two of them.
func TestSortWindowPagesMatchFullQueryDB(t *testing.T) {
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
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	prefix := fmt.Sprintf("sort-window-%d", time.Now().UnixNano())
	var library int
	if err := tx.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"-%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})
	// A page of 3 has a window of 32. Runs of 20 movies share a runtime, a date
	// and a rating, a run has none, and Far holds only the last of each order.
	// No other test's movies come before them in descending order, so those
	// pages can come from a window.
	const movies = 80
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items(content_id,type,title,sort_title,year,runtime,release_date,rating_imdb,genres,content_rating,content_rating_age)
			SELECT $1::text || '-' || n, 'movie', 'Movie ' || n % 7, '', 2000, 100000 + n / 20, CASE WHEN n >= 20 THEN DATE '9000-01-01' + n / 20 END,
				CASE WHEN n >= 20 THEN 1000 + (n / 20) / 10.0 END,
				CASE WHEN n % 2 = 0 THEN ARRAY['Even'] WHEN n < 30 THEN ARRAY['Far'] ELSE '{}'::text[] END,
				CASE WHEN n % 3 = 0 THEN 'G' ELSE 'R' END, CASE WHEN n % 3 = 0 THEN 0 ELSE 17 END
			FROM generate_series(0, $2::int - 1) n`, []any{prefix, movies}},
		{`INSERT INTO media_item_libraries(content_id,media_folder_id) SELECT content_id, $2::int FROM media_items WHERE content_id LIKE $1`, []any{prefix + "-%", library}},
	} {
		if _, err := tx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	genre := func(name string) []QueryGroup {
		return []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "genre", Op: "is", Value: name}}}}
	}
	lists := []struct {
		name   string
		groups []QueryGroup
		limit  *int
		access AccessFilter
		want   int
	}{
		{name: "whole library", want: movies},
		{name: "half the titles", groups: genre("Even"), want: movies / 2},
		{name: "titles at one end", groups: genre("Far"), want: 15},
		{name: "list with a limit", groups: genre("Far"), limit: new(8), want: 8},
		{name: "rating limit", access: AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}, want: 27},
	}
	windowed := 0
	comparePages := func(t *testing.T, field string) {
		for _, list := range lists {
			for _, order := range []string{"desc", "asc"} {
				def := QueryDefinition{MediaScope: "movie", LibraryIDs: []int{library}, Match: "all", Groups: list.groups, Limit: list.limit, Sort: QuerySort{Field: field, Order: order}}
				executor := newScopeQueryExecutor(pool, def.MediaScope, nil)
				listed := 0
				var after *QueryCursor
				for more := true; more; {
					page, err := executor.previewSortedPage(ctx, def, list.access, 3, after, after == nil)
					if err != nil {
						t.Fatal(err)
					}
					full, err := executor.PreviewCursorIDs(ctx, def, list.access, 3, after)
					if err != nil {
						t.Fatal(err)
					}
					if got := contentIDs(page.Items); !slices.Equal(got, full.IDs) || !reflect.DeepEqual(page.Next, full.Next) {
						t.Fatalf("%s %s %s: page after %d titles is %v, want %v", list.name, field, order, listed, got, full.IDs)
					}
					if after == nil && page.Total != list.want {
						t.Fatalf("%s %s %s: total %d, want %d", list.name, field, order, page.Total, list.want)
					}
					narrow := *executor
					if narrow.sortWindow = executor.sortWindowFor(def, 3, after); narrow.sortWindow != nil {
						if inside, err := narrow.PreviewCursorPage(ctx, def, list.access, 3, after, false); err != nil {
							t.Fatal(err)
						} else if inside.HasMore {
							windowed++
						}
					}
					listed += len(page.Items)
					after, more = page.Next, page.HasMore
				}
				if listed != list.want {
					t.Fatalf("%s %s %s: listed %d titles, want %d", list.name, field, order, listed, list.want)
				}
			}
		}
	}
	for _, field := range []string{querySortReleaseDate, querySortRuntime, querySortRatingIMDb} {
		t.Run(field, func(t *testing.T) { comparePages(t, field) })
	}
	if windowed == 0 {
		t.Error("no page came from a window, so nothing above tested one")
	}
}
