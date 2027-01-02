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

	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

type playableTargetSQLCapture struct {
	query string
	args  []any
}

func (*playableTargetSQLCapture) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (*playableTargetSQLCapture) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (*playableTargetSQLCapture) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

// The resolver sends its statement inside a batch with the JIT guard.
func (c *playableTargetSQLCapture) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	if strings.HasPrefix(strings.TrimSpace(data.SQL), "WITH requested AS") && strings.Contains(data.SQL, "SELECT COALESCE(") {
		c.query, c.args = data.SQL, slices.Clone(data.Args)
	}
}

func (*playableTargetSQLCapture) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

type playableTargetPlan struct {
	Relation       string               `json:"Relation Name"`
	Index          string               `json:"Index Name"`
	Rows           float64              `json:"Actual Rows"`
	Loops          float64              `json:"Actual Loops"`
	JoinFilterRows float64              `json:"Rows Removed by Join Filter"`
	FilterRows     float64              `json:"Rows Removed by Filter"`
	Children       []playableTargetPlan `json:"Plans"`
}

// relationRowsRead counts the rows the plan's scans of one table read,
// including those a filter then discarded.
func (p playableTargetPlan) relationRowsRead(relation string) float64 {
	var rows float64
	if p.Relation == relation {
		rows = (p.Rows + p.FilterRows) * p.Loops
	}
	for _, child := range p.Children {
		rows += child.relationRowsRead(relation)
	}
	return rows
}

func (p playableTargetPlan) work() (joinComparisons, progressLookupLoops float64) {
	joinComparisons = p.JoinFilterRows * p.Loops
	if p.Relation == "user_watch_progress" && strings.HasSuffix(p.Index, "_pkey") && p.Rows <= 1 {
		progressLookupLoops = p.Loops
	}
	for _, child := range p.Children {
		joins, lookups := child.work()
		joinComparisons += joins
		progressLookupLoops += lookups
	}
	return joinComparisons, progressLookupLoops
}

func (p playableTargetPlan) usesIndex(name string) bool {
	if p.Index == name {
		return true
	}
	return slices.ContainsFunc(p.Children, func(child playableTargetPlan) bool { return child.usesIndex(name) })
}

// progressRowsRead counts the progress rows the plan's scans read.
func (p playableTargetPlan) progressRowsRead() float64 {
	return p.relationRowsRead("user_watch_progress")
}

// progressScans counts how often the plan starts a scan of the progress rows.
func (p playableTargetPlan) progressScans() float64 {
	var scans float64
	if p.Relation == "user_watch_progress" {
		scans = p.Loops
	}
	for _, child := range p.Children {
		scans += child.progressScans()
	}
	return scans
}

// explainPlayableTargetPlan runs EXPLAIN ANALYZE on the generic plan the
// resolver keeps for its statement.
func explainPlayableTargetPlan(t *testing.T, conn *pgx.Conn, query string, args []any) []byte {
	t.Helper()
	ctx := t.Context()
	if _, err := conn.Exec(ctx, "SET plan_cache_mode = force_generic_plan; PREPARE playable_target_plan AS "+query); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "DEALLOCATE playable_target_plan; RESET plan_cache_mode")
	}()
	params := make([]string, len(args))
	for i := range args {
		params[i] = fmt.Sprintf("$%d", i+1)
	}
	// EXECUTE takes its arguments as SQL text, so pgx interpolates them.
	var raw []byte
	explain := "EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE playable_target_plan(" + strings.Join(params, ", ") + ")"
	if err := conn.QueryRow(ctx, explain, append([]any{pgx.QueryExecModeSimpleProtocol}, args...)...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

// Statistics can briefly describe an empty profile after a bulk history import.
// Ensure completed membership remains a unique-key lookup instead of comparing
// every requested episode with every materialized profile progress row.
// explainOnePlayableTargetPlan explains the captured statement and decodes
// its single plan.
func explainOnePlayableTargetPlan(t *testing.T, pool *pgxpool.Pool, capture *playableTargetSQLCapture, label string) (playableTargetPlan, []byte) {
	t.Helper()
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	raw := explainPlayableTargetPlan(t, conn.Conn(), capture.query, capture.args)
	var documents []struct {
		Plan playableTargetPlan `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &documents); err != nil {
		t.Fatal(err)
	}
	if len(documents) != 1 {
		t.Fatalf("expected one %s query plan, got %d", label, len(documents))
	}
	return documents[0].Plan, raw
}

// openPlayableTargetPlanDB opens a one-connection pool over temporary tables
// shaped like the play-target query's inputs, with a tracer that captures the
// resolver's statement for EXPLAIN.
func openPlayableTargetPlanDB(t *testing.T) (*pgxpool.Pool, *playableTargetSQLCapture) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	capture := &playableTargetSQLCapture{}
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `
		CREATE TEMP TABLE media_folders (id integer PRIMARY KEY, enabled boolean);
		CREATE TEMP TABLE episodes (content_id text PRIMARY KEY, series_id text, season_number integer, episode_number integer,
			file_season_number integer, file_episode_number integer,
			unlisted boolean NOT NULL DEFAULT false, metadata_source text NOT NULL DEFAULT 'provider');
		CREATE INDEX ON episodes (series_id, season_number, episode_number);
		CREATE INDEX ON episodes (series_id, (COALESCE(file_season_number, season_number)), (COALESCE(file_episode_number, episode_number)));
		CREATE TEMP TABLE seasons (content_id text, series_id text, season_number integer);
		CREATE TEMP TABLE media_files (id integer PRIMARY KEY, content_id text, episode_id text, media_folder_id integer, resolution text, missing_since timestamptz,
			multi_episode_start integer, multi_episode_end integer, shared_library_ids integer[] NOT NULL DEFAULT '{}');
		CREATE INDEX ON media_files (content_id);
		CREATE INDEX ON media_files (episode_id);
		CREATE TEMP TABLE user_watch_progress (user_id integer, profile_id text, media_item_id text,
			position_seconds double precision, completed boolean, updated_at timestamptz, event_at timestamptz,
			PRIMARY KEY (user_id, profile_id, media_item_id));
		CREATE INDEX ON user_watch_progress (user_id, profile_id, updated_at DESC) WHERE position_seconds > 0;
		CREATE TEMP TABLE user_history_hidden_items (user_id integer, profile_id text, media_item_id text,
			hidden_before timestamptz, PRIMARY KEY (user_id, profile_id, media_item_id));
		INSERT INTO media_folders VALUES (1, TRUE);
		ANALYZE user_watch_progress; ANALYZE user_history_hidden_items;
	`)
	if err != nil {
		t.Fatal(err)
	}
	return pool, capture
}

// A provider-anchored series' completed episodes are read as one primary-key
// range per requested series. Pin that the read never scans the profile's
// other history or its completed-cursor index (which cannot bound the range,
// so each series would rescan every completed row), that completion
// membership is a hashed set while the set fits the server's hash memory, and
// that a set too large for it falls back to one key lookup per walked episode
// instead of an unbounded hash.
func TestPlayableTargetResolverAnchoredCompletedRangePlan(t *testing.T) {
	pool, capture := openPlayableTargetPlanDB(t)
	matchProductionProgressSchema(t, pool)
	const seriesCount, seriesLength, watched, otherHistory = 20, 200, 190, 20000
	for _, seed := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO episodes SELECT 'episode-tvdb-' || s || '-1-' || e, 'series-tvdb-' || s, 1, e FROM generate_series(1, $1) s, generate_series(1, $2) e`, []any{seriesCount, seriesLength}},
		{`INSERT INTO media_files SELECT row_number() OVER (), 'series-tvdb-' || s, 'episode-tvdb-' || s || '-1-' || e, 1, '1080p', NULL FROM generate_series(1, $1) s, generate_series(1, $2) e`, []any{seriesCount, seriesLength}},
		{`INSERT INTO user_watch_progress SELECT 1, 'profile', 'episode-tvdb-' || s || '-1-' || e, 0, TRUE, now() FROM generate_series(1, $1) s, generate_series(1, $2) e`, []any{seriesCount, watched}},
		// History outside the requested series, which the read must not touch.
		{`INSERT INTO user_watch_progress SELECT 1, 'profile', 'episode-tvdb-9' || n || '-1-1', 0, TRUE, now() FROM generate_series(1, $1) n`, []any{otherHistory}},
	} {
		if _, err := pool.Exec(t.Context(), seed.sql, seed.args...); err != nil {
			t.Fatal(err)
		}
	}
	// VACUUM sets the visibility map, as autovacuum does in production, so an
	// index-only scan of the cursor index is costed as cheap as it really is.
	for _, statement := range []string{`VACUUM ANALYZE user_watch_progress`, `ANALYZE episodes; ANALYZE media_files; SET work_mem = '256kB'; SET hash_mem_multiplier = 2`} {
		if _, err := pool.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	store, err := pgstore.NewPostgresProvider(pool).ForUser(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	query := PlayableTargetQuery{
		UserID: 1, ProfileID: "profile", ProgressStore: store, Access: AccessFilter{AllowedLibraryIDs: []int{1}},
	}
	for s := 1; s <= seriesCount; s++ {
		query.Items = append(query.Items, PlayableTargetInput{ContentID: fmt.Sprintf("series-tvdb-%d", s), Type: "series"})
	}
	resolver := NewPlayableTargetResolver(pool)
	resolveAnchored := func(label string) (playableTargetPlan, []byte) {
		t.Helper()
		targets, err := resolver.Resolve(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		for s, card := range query.Items {
			if want := fmt.Sprintf("episode-tvdb-%d-1-%d", s+1, watched+1); targets[card.Key()] != want {
				t.Fatalf("%s: card %s target = %q, want %q", label, card.ContentID, targets[card.Key()], want)
			}
		}
		plan, raw := explainOnePlayableTargetPlan(t, pool, capture, label)
		if plan.usesIndex("user_watch_progress_completed_cursor") {
			t.Fatalf("%s: completed progress read the completed-cursor index, which rescans the profile's completed history per series\n%s", label, raw)
		}
		return plan, raw
	}

	// The cap reads both settings, so the test fixes both: 256kB at a
	// multiplier of 2 grants a hash 512kB, which holds the set's IDs.
	plan, raw := resolveAnchored("fitting set")
	// The requested series' completed rows, plus one row per series of slack.
	// Filtered rows count too: a scan that reads the profile and filters it
	// down to the range returns few rows but reads them all.
	if rows, limit := plan.progressRowsRead(), seriesCount*(watched+1); rows > float64(limit) {
		t.Fatalf("%d series cards read %.0f progress rows; want at most %d, the requested series' rows\n%s",
			seriesCount, rows, limit, raw)
	}
	if _, lookups := plan.work(); !strings.Contains(string(raw), "content_id = (hashed SubPlan") || lookups > seriesCount {
		t.Fatalf("a fitting set made %.0f key lookups; want membership in the hashed set\n%s", lookups, raw)
	}

	// At 64kB (a 128kB hash) the set no longer fits: one key lookup per
	// walked episode.
	if _, err := pool.Exec(t.Context(), `SET work_mem = '64kB'`); err != nil {
		t.Fatal(err)
	}
	plan, raw = resolveAnchored("oversized set")
	if _, lookups := plan.work(); lookups < seriesCount*watched {
		t.Fatalf("an oversized set made %.0f key lookups; want one per walked episode (%d) instead of hashing it\n%s",
			lookups, seriesCount*watched, raw)
	}
}

// A sparse series can have years of metadata before its first playable file.
// IDs interleave with other series, and a file can precede library membership.
func TestPlayableTargetSparseSeriesDB(t *testing.T) {
	pool, capture := openPlayableTargetPlanDB(t)
	matchProductionProgressSchema(t, pool)
	if _, err := pool.Exec(t.Context(), `
		CREATE INDEX ON episodes (series_id, content_id)
			WHERE NOT starts_with(series_id, 'series-')
			   OR NOT starts_with(content_id, 'episode-' || substr(series_id, 8) || '-');
		INSERT INTO episodes SELECT 'id-' || lpad(n::text, 5, '0'), 'local-sparse', 1, n
			FROM generate_series(1, 4000) n;
		INSERT INTO episodes VALUES ('id-00010-other', 'other', 1, 1), ('id-00100-special', 'local-sparse', 0, 1);
		INSERT INTO media_folders VALUES (2, TRUE);
		INSERT INTO media_files (id, episode_id, media_folder_id, missing_since) VALUES
			(1, 'id-00010-other', 1, NULL), (2, 'id-00100-special', 1, NULL),
			(3, 'id-02000', 2, NULL), (4, 'id-03000', 1, now()),
			(5, 'id-03999', 1, NULL), (6, 'id-04000', 1, NULL);
		INSERT INTO user_watch_progress VALUES (1, 'p', 'id-03999', 0, TRUE, now());
		ANALYZE episodes; ANALYZE media_files; ANALYZE user_watch_progress`); err != nil {
		t.Fatal(err)
	}
	store, err := pgstore.NewPostgresProvider(pool).ForUser(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	card := PlayableTargetInput{ContentID: "local-sparse", Type: "series"}
	query := PlayableTargetQuery{UserID: 1, ProfileID: "p", ProgressStore: store,
		Access: AccessFilter{AllowedLibraryIDs: []int{1}}, Items: []PlayableTargetInput{card}}
	resolver := NewPlayableTargetResolver(pool)
	check := func(want string) {
		t.Helper()
		got, err := resolver.Resolve(t.Context(), query)
		if err != nil || got[card.Key()] != want {
			t.Fatalf("sparse target = %v, %v, want %s", got, err, want)
		}
	}
	check("id-04000")
	plan, _ := explainOnePlayableTargetPlan(t, pool, capture, "sparse")
	var probes float64
	var countProbes func(playableTargetPlan)
	countProbes = func(p playableTargetPlan) {
		if p.Relation == "user_watch_progress" {
			probes += p.Loops
		}
		for _, c := range p.Children {
			countProbes(c)
		}
	}
	countProbes(plan)
	if probes > 32 {
		t.Fatalf("checked progress %.0f times for six files", probes)
	}
	// An overfull ID range must never cut off the winning file.
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO media_files (id, episode_id, media_folder_id)
		SELECT n+10, 'id-00010-other', 1 FROM generate_series(1, 300) n`); err != nil {
		t.Fatal(err)
	}
	check("id-04000")
}

// matchProductionProgressSchema gives the plan fixture the production schema
// where these plans depend on it: content IDs compare bytewise, completed is
// NOT NULL, progress has the extended user and profile statistics, and the
// completed-history cursor index, whose leading updated_at can neither bound
// a media_item_id range nor seek one ID, is available.
func matchProductionProgressSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `
		ALTER TABLE episodes ALTER COLUMN content_id TYPE text COLLATE "C", ALTER COLUMN series_id TYPE text COLLATE "C";
		ALTER TABLE media_files ALTER COLUMN content_id TYPE text COLLATE "C", ALTER COLUMN episode_id TYPE text COLLATE "C";
		ALTER TABLE user_watch_progress ALTER COLUMN media_item_id TYPE text COLLATE "C", ALTER COLUMN completed SET NOT NULL;
		ALTER TABLE user_history_hidden_items ALTER COLUMN media_item_id TYPE text COLLATE "C";
		CREATE INDEX user_watch_progress_completed_cursor ON user_watch_progress (user_id, profile_id, updated_at DESC, media_item_id DESC) WHERE completed;
		CREATE STATISTICS (dependencies, ndistinct) ON user_id, profile_id FROM user_watch_progress;
	`); err != nil {
		t.Fatal(err)
	}
}
