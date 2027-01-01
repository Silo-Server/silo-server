package catalog

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// windowTracer records the statements that read a page of titles.
type windowTracer struct{ pages []string }

func (tracer *windowTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "FROM media_items mi") {
		tracer.pages = append(tracer.pages, data.SQL)
	}
	return ctx
}

func (*windowTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A page answered from a sort window must be the page the full query returns.
// A window that ends among equal values, or passes over a title without one or
// of another type, would drop titles from the list or list them twice. A page
// of an ordinary library must also come from a window, or a large library is
// slow to scroll again.
//
// It takes a few seconds: only reading every page of a list shows a title lost
// between two of them.
func TestSortWindowPagesMatchFullQueryDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	tracer := &windowTracer{}
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, config)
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
	var library, tvLibrary int
	if err := tx.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('tvshows',$1,true) RETURNING id`, prefix).Scan(&tvLibrary); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"-%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{library, tvLibrary})
	})
	// A page of 3 has a window of 32. Runs of 20 movies share a runtime, a date
	// and a rating, a run has none, and Far holds only the last of each order.
	// No other test's movies come before them in descending order, so those
	// pages can come from a window. Three of the movies without a release date
	// sort by a first_air_date. One is not a date, and a page ends at one that
	// PostgreSQL can't read. A show is in the movie library too. The other titles
	// make the libraries large enough for a window and end windows by release date:
	// the shows among them before the movies of 9000-01-03, the movies before Late's
	// last titles.
	const movies = 80
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items(content_id,type,title,sort_title,year,runtime,release_date,first_air_date,rating_imdb,genres,content_rating,content_rating_age)
			SELECT $1::text || '-' || n, 'movie', 'Movie ' || n % 7, '', 2000, 100000 + n / 20, CASE WHEN n >= 20 THEN DATE '9000-01-01' + n / 20 END,
				CASE n WHEN 14 THEN ' 9000-01-03 ' WHEN 6 THEN 'soon' WHEN 8 THEN '0000-01-01' END, CASE WHEN n >= 20 THEN 1000 + (n / 20) / 10.0 END,
				CASE WHEN n % 2 = 0 THEN ARRAY['Listed','Even'] WHEN n < 30 THEN ARRAY['Listed','Far'] ELSE ARRAY['Listed'] END,
				CASE WHEN n % 3 = 0 THEN 'G' ELSE 'R' END, CASE WHEN n % 3 = 0 THEN 0 ELSE 17 END
			FROM generate_series(0, $2::int - 1) n`, []any{prefix, movies}},
		{`INSERT INTO media_items(content_id,type,title,sort_title,year,runtime,first_air_date,rating_imdb,genres,content_rating,content_rating_age)
			VALUES($1::text || '-show', 'series', 'Show', '', 2000, 100002, '9000-01-03', 1000.2, ARRAY['Listed','Even'], 'G', 0)`, []any{prefix}},
		{`INSERT INTO media_items(content_id,type,title,sort_title,year,runtime,genres,rating_imdb,release_date,first_air_date)
			SELECT $1::text || '-' || type || n, type, 'Other', '', 2000, 1, '{}', CASE type WHEN 'series' THEN 1000.3 END,
				CASE type WHEN 'movie' THEN DATE '8999-12-31' END, CASE type WHEN 'series' THEN '9000-01-04' END
			FROM generate_series(0, $2::int) n, unnest(ARRAY['movie','series']) type`, []any{prefix, sortWindowMinTitles}},
		{`INSERT INTO media_items(content_id,type,title,sort_title,year,runtime,genres,release_date,first_air_date)
			SELECT $1::text || '-late' || n, 'movie', 'Late', '', 2000, 1, ARRAY['Late'],
				CASE WHEN n < 3 THEN DATE '9000-01-02' WHEN n = 3 THEN DATE '8000-01-01' END, CASE WHEN n > 3 THEN '7000-01-01' END
			FROM generate_series(0, 7) n`, []any{prefix}},
		{`INSERT INTO media_item_libraries(content_id,media_folder_id)
			SELECT content_id, CASE WHEN type = 'movie' OR title = 'Show' THEN $2::int ELSE $3::int END FROM media_items WHERE content_id LIKE $1`, []any{prefix + "-%", library, tvLibrary}},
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
		// want counts the movies, and shows the shows among them.
		want, shows int
	}{
		{name: "every title", groups: genre("Listed"), want: movies, shows: 1},
		{name: "half the titles", groups: genre("Even"), want: movies / 2, shows: 1},
		{name: "titles at one end", groups: genre("Far"), want: 15},
		{name: "both dates past a window", groups: genre("Late"), want: 8},
		{name: "list with a limit", groups: genre("Far"), limit: new(8), want: 8},
		{name: "rating limit", groups: genre("Listed"), access: AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}, want: 27, shows: 1},
	}
	windowed := 0
	comparePages := func(t *testing.T, scope, field string) {
		for _, list := range lists {
			want := list.want
			if scope == "" {
				want += list.shows
			}
			for _, order := range []string{"desc", "asc"} {
				def := QueryDefinition{MediaScope: scope, LibraryIDs: []int{library}, Match: "all", Groups: list.groups, Limit: list.limit, Sort: QuerySort{Field: field, Order: order}}
				executor := newScopeQueryExecutor(pool, def.MediaScope, nil)
				listed := 0
				var after *QueryCursor
				for more := true; more; {
					tracer.pages = nil
					page, err := executor.previewSortedPage(ctx, def, list.access, 3, after, after == nil)
					if err != nil {
						t.Fatal(err)
					}
					if last := tracer.pages[len(tracer.pages)-1]; strings.Contains(last, "media_items win") {
						windowed++
					}
					full, err := executor.PreviewCursorIDs(ctx, def, list.access, 3, after)
					if err != nil {
						t.Fatal(err)
					}
					if got := contentIDs(page.Items); !slices.Equal(got, full.IDs) || !reflect.DeepEqual(page.Next, full.Next) {
						t.Fatalf("%s %s %s: page after %d titles is %v, want %v", list.name, field, order, listed, got, full.IDs)
					}
					if after == nil && page.Total != want {
						t.Fatalf("%s %s %s: total %d, want %d", list.name, field, order, page.Total, want)
					}
					listed += len(page.Items)
					after, more = page.Next, page.HasMore
				}
				if listed != want {
					t.Fatalf("%s %s %s: listed %d titles, want %d", list.name, field, order, listed, want)
				}
			}
		}
	}
	for _, field := range []string{querySortReleaseDate, querySortRuntime, querySortRatingIMDb} {
		t.Run(field, func(t *testing.T) { comparePages(t, playableTypeMovie, field) })
		t.Run(field+" without a type", func(t *testing.T) { comparePages(t, "", field) })
	}
	if windowed == 0 {
		t.Error("no page came from a window, so nothing above tested one")
	}

	// The requests the clients send: Android TV and Roku name the type, the web
	// app and the phone apps do not.
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	for _, tc := range []struct {
		name, scope, field string
		library            int
	}{
		{"movies by release date", "", querySortReleaseDate, library},
		{"movies by runtime", "", querySortRuntime, library},
		{"movies by rating", "", querySortRatingIMDb, library},
		{"movies by release date with a type", playableTypeMovie, querySortReleaseDate, library},
		{"shows by rating", "", querySortRatingIMDb, tvLibrary},
	} {
		t.Run(tc.name+" use a window", func(t *testing.T) {
			tracer.pages = nil
			result, err := resolver.Resolve(ctx, CatalogRequest{
				Source: CatalogSourceQuery, CursorPaging: true, SkipTotal: true, Limit: 3,
				Query: QueryDefinition{MediaScope: tc.scope, LibraryIDs: []int{tc.library}, Sort: QuerySort{Field: tc.field, Order: "desc"}},
			}, AccessFilter{})
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Items) != 3 || len(tracer.pages) != 1 || !strings.Contains(tracer.pages[0], "media_items win") {
				t.Errorf("page of %d titles came from %d statements, want 3 titles from one that reads a window: %v", len(result.Items), len(tracer.pages), tracer.pages)
			}
		})
	}
}
