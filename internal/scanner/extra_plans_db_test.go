package scanner

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A first scan looks up the owner of each new extra by itself. Postgres plans
// such a lookup again each time unless a plan that fits any values looks as
// cheap as one for these, and then planning costs more than running it.
func TestExtraOwnerLookupsKeepTheirPlanDB(t *testing.T) {
	const films = 1000
	shared := newScannerTestPool(t)
	ctx := t.Context()
	// One connection, because each keeps its own plans.
	cfg := shared.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	// Postgres adds the cost of planning to a plan for given values. In a large
	// table that no longer tips the scales. This does the same to a small one.
	cfg.ConnConfig.RuntimeParams["cpu_operator_cost"] = "0.00001"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	root := fmt.Sprintf("/test/extra-plans-%d", time.Now().UnixNano())
	folderID := seedDeadRootTestFolder(t, shared, "movies", root)
	t.Cleanup(func() {
		_, _ = shared.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, root)
	})
	for _, seed := range []string{
		`INSERT INTO media_items (content_id, type, title, status) SELECT $2 || n, 'movie', 'Film', 'matched' FROM generate_series(1, $3::int) n WHERE $1::int > 0`,
		`INSERT INTO media_files (media_folder_id, file_path, base_type, file_size, content_id)
			SELECT $1::int, format('%s/Film %s (2020)/Film %s (2020).mkv', $2::text, n, n), 'movie', n, $2 || n FROM generate_series(1, $3::int) n`,
	} {
		if _, err := shared.Exec(ctx, seed, folderID, root, films); err != nil {
			t.Fatalf("%s: %v", seed, err)
		}
	}
	if _, err := shared.Exec(ctx, `ANALYZE media_files, media_items, media_folders, movie_match_queue, episodes`); err != nil {
		t.Fatal(err)
	}
	// Postgres considers keeping a plan after five for given values. It starts
	// over when another test analyzes a table, so leave room for that.
	for n := 1; n <= 30; n++ {
		film := fmt.Sprintf("%s/Film %d (2020)", root, n)
		for _, name := range []string{fmt.Sprintf("Film %d (2020)-trailer.mkv", n), "Interview-featurette.mkv"} {
			lookup := extraParentLookup{folderID: folderID, candidate: extraCandidate{Path: film + "/" + name}}
			owner, err := lookup.resolve(ctx, pool)
			if want := fmt.Sprint(root, n); err != nil || owner.id != want {
				t.Fatalf("owner of %s = %+v, %v; want %s", lookup.candidate.Path, owner, err, want)
			}
		}
	}
	for name, statement := range map[string]string{
		"by name":   `%strpos(suffix, '/')%`,
		"by folder": `%SELECT DISTINCT%LIMIT 3%`,
	} {
		var kept, own int
		if err := pool.QueryRow(ctx, `SELECT COALESCE(sum(generic_plans), 0), COALESCE(sum(custom_plans), 0) FROM pg_prepared_statements
			WHERE statement LIKE $1 AND statement NOT LIKE '%pg_prepared_statements%'`, statement).Scan(&kept, &own); err != nil {
			t.Fatal(err)
		}
		if kept == 0 {
			t.Errorf("the lookup %s was planned again each time (%d plans)", name, own)
		}
	}
}
