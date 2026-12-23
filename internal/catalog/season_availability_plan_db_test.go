package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type seasonAvailabilitySQLCapture struct {
	query string
	args  []any
}

func (c *seasonAvailabilitySQLCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(strings.TrimSpace(data.SQL), "WITH eps AS MATERIALIZED") {
		c.query, c.args = data.SQL, slices.Clone(data.Args)
	}
	return ctx
}

func (*seasonAvailabilitySQLCapture) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

type seasonAvailabilityPlan struct {
	Relation   string                   `json:"Relation Name"`
	CTE        string                   `json:"CTE Name"`
	Rows       float64                  `json:"Actual Rows"`
	Loops      float64                  `json:"Actual Loops"`
	FilterRows float64                  `json:"Rows Removed by Filter"`
	Children   []seasonAvailabilityPlan `json:"Plans"`
}

// episodeRowsRead counts the episode rows the plan reads from the episodes
// table and from the eps CTE, including those a filter then discarded.
func (p seasonAvailabilityPlan) episodeRowsRead() float64 {
	var rows float64
	if p.Relation == "episodes" || p.CTE == "eps" {
		rows = (p.Rows + p.FilterRows) * p.Loops
	}
	for _, child := range p.Children {
		rows += child.episodeRowsRead()
	}
	return rows
}

// Home asks for the season badges of a few hundred series at once, and many
// of their episodes can be parked (unlisted) rows a reordering left behind.
// Whether a parked row spanned by a multi-episode file is held depends on a
// listed twin at its file place. Pin that this check costs a bounded number
// of reads per spanned row instead of a pass over every requested episode per
// parked row, under a generic plan, with statistics taken before or after the
// rows were parked.
func TestSeriesSeasonAvailabilityParkedRowsPlanDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	capture := &seasonAvailabilitySQLCapture{}
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := t.Context()

	// Each series lists 75 episodes and holds a file for each; one of them
	// spans E01-E03. Each regime below parks 75 more rows per series at the
	// file places the listed ones hold.
	const seriesCount, listed = 20, 75
	const episodeCount = seriesCount * listed * 2
	for _, seed := range []string{`
		CREATE TEMP TABLE media_folders (id integer PRIMARY KEY, enabled boolean);
		CREATE TEMP TABLE episodes (content_id text PRIMARY KEY, series_id text, season_number integer, episode_number integer,
			file_season_number integer, file_episode_number integer, air_date date,
			unlisted boolean NOT NULL DEFAULT false, metadata_source text NOT NULL DEFAULT 'provider');
		CREATE INDEX ON episodes (series_id, season_number, episode_number);
		CREATE INDEX ON episodes (series_id, (COALESCE(file_season_number, season_number)), (COALESCE(file_episode_number, episode_number)));
		CREATE TEMP TABLE media_files (id integer PRIMARY KEY, episode_id text, media_folder_id integer, resolution text,
			missing_since timestamptz, multi_episode_start integer, multi_episode_end integer);
		CREATE INDEX ON media_files (episode_id);
		CREATE TEMP TABLE episode_libraries (episode_id text, media_folder_id integer, PRIMARY KEY (episode_id, media_folder_id));
		INSERT INTO media_folders VALUES (1, TRUE)`,
		`INSERT INTO episodes (content_id, series_id, season_number, episode_number, air_date)
		SELECT 'ep-' || s || '-' || e, 'series-' || s, 1, e, DATE '2024-01-01'
		FROM generate_series(1, $1::integer) s, generate_series(1, 2 * $2::integer) e`,
		`INSERT INTO media_files (id, episode_id, media_folder_id, resolution, multi_episode_start, multi_episode_end)
		SELECT row_number() OVER (), 'ep-' || s || '-' || e, 1, '1080p',
		       CASE WHEN e = 1 THEN 1 END, CASE WHEN e = 1 THEN 3 END
		FROM generate_series(1, $1::integer) s, generate_series(1, $2::integer) e`,
		`INSERT INTO episode_libraries SELECT episode_id, 1 FROM media_files`,
	} {
		var args []any
		if strings.Contains(seed, "$1") {
			args = []any{seriesCount, listed}
		}
		if _, err := pool.Exec(ctx, seed, args...); err != nil {
			t.Fatal(err)
		}
	}
	ids := make([]string, seriesCount)
	for s := range ids {
		ids[s] = fmt.Sprintf("series-%d", s+1)
	}
	repo := NewItemRepository(pool)
	filter := AccessFilter{AllowedLibraryIDs: []int{1}}

	const analyze = `ANALYZE media_folders; ANALYZE episodes; ANALYZE media_files; ANALYZE episode_libraries`
	for _, regime := range []struct {
		name, before, after string
	}{
		// Statistics taken while no row was parked yet, as right after a
		// reordering parks them.
		{name: "stale statistics", before: analyze},
		{name: "fresh statistics", after: analyze},
	} {
		statements := []string{
			regime.before,
			// Park E76-E150 at the file places of E01-E75.
			fmt.Sprintf(`UPDATE episodes SET unlisted = true, file_season_number = 1, file_episode_number = episode_number - %[1]d
				WHERE episode_number > %[1]d`, listed),
			regime.after,
		}
		for _, statement := range statements {
			if statement == "" {
				continue
			}
			if _, err := pool.Exec(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
		got, err := repo.SeriesSeasonAvailability(ctx, ids, filter)
		if err != nil {
			t.Fatal(err)
		}
		if want := (SeasonAvailability{Aired: listed, Total: listed, Have: listed, HaveAired: listed}); got["series-1"][1] != want {
			t.Fatalf("%s: series-1 season 1 = %+v, want %+v", regime.name, got["series-1"][1], want)
		}
		if capture.query == "" {
			t.Fatal("season availability query was not captured")
		}
		plan, raw, elapsed := explainSeasonAvailabilityGenericPlan(t, pool, capture)
		// The parked check reads a few episodes per spanned row; the rest
		// is a constant number of passes over the requested episodes.
		if rows, limit := plan.episodeRowsRead(), float64(6*episodeCount); rows > limit {
			t.Fatalf("%s: %d episodes read %.0f episode rows; want at most %.0f\n%s", regime.name, episodeCount, rows, limit, raw)
		}
		t.Logf("%s: %d episodes read %.0f episode rows in %.1f ms", regime.name, episodeCount, plan.episodeRowsRead(), elapsed)
		if _, err := pool.Exec(ctx, `UPDATE episodes SET unlisted = false, file_season_number = NULL, file_episode_number = NULL`); err != nil {
			t.Fatal(err)
		}
	}
}

// explainSeasonAvailabilityGenericPlan runs EXPLAIN ANALYZE on the generic
// plan of the captured statement and returns it with its execution time.
func explainSeasonAvailabilityGenericPlan(t *testing.T, pool *pgxpool.Pool, capture *seasonAvailabilitySQLCapture) (seasonAvailabilityPlan, []byte, float64) {
	t.Helper()
	ctx := t.Context()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SET plan_cache_mode = force_generic_plan; PREPARE season_availability_plan AS "+capture.query); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "DEALLOCATE season_availability_plan; RESET plan_cache_mode")
	}()
	params := make([]string, len(capture.args))
	for i := range capture.args {
		params[i] = fmt.Sprintf("$%d", i+1)
	}
	// EXECUTE takes its arguments as SQL text, so pgx interpolates them.
	var raw []byte
	explain := "EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE season_availability_plan(" + strings.Join(params, ", ") + ")"
	if err := conn.QueryRow(ctx, explain, append([]any{pgx.QueryExecModeSimpleProtocol}, capture.args...)...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var documents []struct {
		Plan          seasonAvailabilityPlan `json:"Plan"`
		ExecutionTime float64                `json:"Execution Time"`
	}
	if err := json.Unmarshal(raw, &documents); err != nil {
		t.Fatal(err)
	}
	if len(documents) != 1 {
		t.Fatalf("expected one season availability plan, got %d", len(documents))
	}
	return documents[0].Plan, raw, documents[0].ExecutionTime
}
