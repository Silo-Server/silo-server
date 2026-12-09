package catalog

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type previewCountTracer struct{ counts int }

func (tracer *previewCountTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "SELECT COUNT(*) FROM (") {
		tracer.counts++
	}
	return ctx
}

func (*previewCountTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestQueryExecutorTerminalPageTotals(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	tracer := &previewCountTracer{}
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ids := make([]string, 23)
	for i := range ids {
		ids[i] = fmt.Sprintf("preview-total-%d-%02d", time.Now().UnixNano(), i)
	}
	var library int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, ids[0]).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, ids)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})
	_, err = pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status, genres)
		SELECT id, 'movie', id, 'matched', '{}'::text[] FROM unnest($1::text[]) id`, ids)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT id, $2 FROM unnest($1::text[]) id`, ids, library); err != nil {
		t.Fatal(err)
	}
	executor := &QueryExecutor{Pool: pool}
	for _, tc := range []struct {
		name                            string
		limit, offset, cap, total, size int
		counts                          int
		empty, hasMore, skipTotal       bool
	}{
		{name: "full first page counts", limit: 20, total: 23, size: 20, counts: 1, hasMore: true},
		{name: "short first page", limit: 30, total: 23, size: 23},
		{name: "short final page", limit: 20, offset: 20, total: 23, size: 3},
		{name: "exactly full final page has no extra row", limit: 23, total: 23, size: 23},
		{name: "empty first page", limit: 20, empty: true},
		{name: "empty deep page counts", limit: 20, offset: 40, total: 23, counts: 1},
		{name: "empty exact end counts", limit: 20, offset: 23, total: 23, counts: 1},
		{name: "cap on first page", limit: 20, cap: 5, total: 5, size: 5},
		{name: "cap on later page", limit: 20, offset: 20, cap: 22, total: 22, size: 2},
		{name: "terminal before cap", limit: 20, offset: 20, cap: 25, total: 23, size: 3},
		{name: "offset at cap counts", limit: 20, offset: 5, cap: 5, total: 5, counts: 1},
		{name: "offset beyond cap counts", limit: 20, offset: 30, cap: 5, total: 5, counts: 1},
		{name: "short catalog before cap counts beyond end", limit: 20, offset: 25, cap: 30, total: 23, counts: 1},
		{name: "skip total with extra row", limit: 20, size: 20, hasMore: true, skipTotal: true},
		{name: "skip total final page", limit: 20, offset: 20, size: 3, skipTotal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			definition := QueryDefinition{Sort: QuerySort{Field: "title", Order: "asc"}}
			if tc.cap > 0 {
				definition.Limit = new(tc.cap)
			}
			access := AccessFilter{AllowedContentIDs: ids}
			if tc.empty {
				access.AllowedContentIDs = []string{}
			}
			tracer.counts = 0
			items, total, hasMore, err := executor.PreviewPage(t.Context(), definition, access, tc.limit, tc.offset, !tc.skipTotal)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != tc.size || total != tc.total || hasMore != tc.hasMore {
				t.Fatalf("page = (size %d, total %d, hasMore %v), want (%d, %d, %v)", len(items), total, hasMore, tc.size, tc.total, tc.hasMore)
			}
			if tracer.counts != tc.counts {
				t.Fatalf("COUNT queries = %d, want %d", tracer.counts, tc.counts)
			}
		})
	}
	testCursorPageTotals(t, executor, tracer, ids)
}

// testCursorPageTotals checks the cursor pager's totals over the 23 ids: only
// a first page that reached the end knows its total without counting; a later
// page counts live rows.
func testCursorPageTotals(t *testing.T, executor *QueryExecutor, tracer *previewCountTracer, ids []string) {
	t.Helper()
	for _, tc := range []struct {
		name                          string
		limit, skip, cap, total, size int
		counts                        int
		empty, hasMore                bool
	}{
		{name: "cursor full first page counts", limit: 20, total: 23, size: 20, counts: 1, hasMore: true},
		{name: "cursor short first page", limit: 30, total: 23, size: 23},
		// The page reads limit+1 rows, so an exact fit finds no row past it.
		{name: "cursor exactly full first page has no extra row", limit: 23, total: 23, size: 23},
		{name: "cursor empty first page", limit: 20, empty: true},
		{name: "cursor cap on first page", limit: 20, cap: 5, total: 5, size: 5},
		{name: "cursor short later page counts", limit: 20, skip: 20, total: 23, size: 3, counts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			definition := QueryDefinition{Sort: QuerySort{Field: "title", Order: "asc"}}
			if tc.cap > 0 {
				definition.Limit = new(tc.cap)
			}
			access := AccessFilter{AllowedContentIDs: ids}
			if tc.empty {
				access.AllowedContentIDs = []string{}
			}
			var after *QueryCursor
			if tc.skip > 0 {
				skipped, err := executor.PreviewCursorPage(t.Context(), definition, access, tc.skip, nil, false)
				if err != nil {
					t.Fatal(err)
				}
				after = skipped.Next
			}
			tracer.counts = 0
			page, err := executor.PreviewCursorPage(t.Context(), definition, access, tc.limit, after, true)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Items) != tc.size || page.Total != tc.total || !page.TotalExact || page.HasMore != tc.hasMore {
				t.Fatalf("page = (size %d, total %d, exact %v, hasMore %v), want (%d, %d, true, %v)", len(page.Items), page.Total, page.TotalExact, page.HasMore, tc.size, tc.total, tc.hasMore)
			}
			if tracer.counts != tc.counts {
				t.Fatalf("COUNT queries = %d, want %d", tracer.counts, tc.counts)
			}
		})
	}
}

// TestCatalogVideoAddedCursorPagesDB pages movies and series newest and
// oldest first, which the pager merges from one page per type: ties on
// created_at across the types keep the title order, the first page's total is
// what the pages list, and a title added after the first page stays out of the
// later ones, which carry the cutoff that page reported.
func TestCatalogVideoAddedCursorPagesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	prefix := fmt.Sprintf("video-added-%d", time.Now().UnixNano())
	var library int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	type row struct {
		kind, title string
		age         time.Duration
	}
	// Listed newest first, ties in title order.
	rows := []row{
		{"series", "alpha", 0}, {"movie", "bravo", 0}, {"series", "charlie", 0}, {"movie", "delta", 0},
		{"movie", "echo", time.Minute},
		{"series", "foxtrot", 2 * time.Minute},
		{"movie", "golf", 3 * time.Minute}, {"series", "hotel", 3 * time.Minute},
	}
	var ids []string
	for i, r := range rows {
		id := fmt.Sprintf("%s-%d", prefix, i)
		ids = append(ids, id)
		if _, err := pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status, genres, created_at) VALUES ($1, $2, $3, 'matched', '{}', $4)`, id, r.kind, r.title, base.Add(-r.age)); err != nil {
			t.Fatal(err)
		}
	}
	newcomers := []string{prefix + "-new-desc", prefix + "-new-asc"}
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT id, $2 FROM unnest($1::text[]) id`, ids, library); err != nil {
		t.Fatal(err)
	}
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	for i, order := range []string{"desc", "asc"} {
		t.Run(order, func(t *testing.T) {
			access := AccessFilter{AllowedContentIDs: append(slices.Clone(ids), newcomers[i])}
			want := make([]string, len(rows))
			for j, r := range rows {
				want[j] = r.title
			}
			if order == "asc" {
				// Oldest first; ties still in title order.
				want = []string{"golf", "hotel", "foxtrot", "echo", "alpha", "bravo", "charlie", "delta"}
			}
			req := CatalogRequest{
				Source:       CatalogSourceQuery,
				Query:        QueryDefinition{MediaScope: MediaScopeVideo, Sort: QuerySort{Field: defaultSortField, Order: order}},
				CursorPaging: true,
				Limit:        3,
			}
			var got []string
			for page := 0; ; page++ {
				result, err := resolver.Resolve(t.Context(), req, access)
				if err != nil {
					t.Fatal(err)
				}
				if result.Total != len(rows) || !result.TotalExact {
					t.Fatalf("page %d total = %d (exact %v), want %d", page, result.Total, result.TotalExact, len(rows))
				}
				for _, item := range result.Items {
					got = append(got, item.Title)
				}
				if page == 0 {
					// Added after the snapshot the first page reported.
					if _, err := pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status, genres, created_at) VALUES ($1, 'movie', 'zulu', 'matched', '{}', $2)`, newcomers[i], result.SnapshotAt.Add(time.Minute)); err != nil {
						t.Fatal(err)
					}
					if _, err := pool.Exec(t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, newcomers[i], library); err != nil {
						t.Fatal(err)
					}
					req.SnapshotAt = new(result.SnapshotAt)
				}
				if !result.HasMore || page > len(rows) {
					break
				}
				req.After = result.Next
			}
			if !slices.Equal(got, want) {
				t.Fatalf("pages listed %v, want %v", got, want)
			}
		})
	}
}
