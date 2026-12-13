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

// episodeRowsRead counts the episode rows the plan's scans read, including
// those a filter then discarded.
func (p playableTargetPlan) episodeRowsRead() float64 {
	var rows float64
	if p.Relation == "episodes" {
		rows = (p.Rows + p.FilterRows) * p.Loops
	}
	for _, child := range p.Children {
		rows += child.episodeRowsRead()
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

// progressRowsRead counts the progress rows the plan's scans read, including
// those a filter then discarded.
func (p playableTargetPlan) progressRowsRead() float64 {
	var rows float64
	if p.Relation == "user_watch_progress" {
		rows = (p.Rows + p.FilterRows) * p.Loops
	}
	for _, child := range p.Children {
		rows += child.progressRowsRead()
	}
	return rows
}

func (p playableTargetPlan) progressRows() float64 {
	var rows float64
	if p.Relation == "user_watch_progress" {
		rows = p.Rows * p.Loops
	}
	for _, child := range p.Children {
		rows += child.progressRows()
	}
	return rows
}

// explainPlayableTargetPlan runs EXPLAIN ANALYZE on the generic plan the
// resolver keeps for its statement.
func explainPlayableTargetPlan(t *testing.T, pool *pgxpool.Pool, query string, args []any) []byte {
	t.Helper()
	ctx := t.Context()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SET plan_cache_mode = force_generic_plan; SET jit = off; PREPARE playable_target_plan AS "+query); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "DEALLOCATE playable_target_plan; RESET jit; RESET plan_cache_mode")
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
	raw := explainPlayableTargetPlan(t, pool, capture.query, capture.args)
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
			multi_episode_start integer, multi_episode_end integer);
		CREATE INDEX ON media_files (content_id);
		CREATE INDEX ON media_files (episode_id);
		CREATE TEMP TABLE user_watch_progress (user_id integer, profile_id text, media_item_id text,
			position_seconds double precision, completed boolean, updated_at timestamptz,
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

func TestPlayableTargetResolverStaleCompletedProgressPlan(t *testing.T) {
	pool, capture := openPlayableTargetPlanDB(t)
	const episodeCount = 4200
	for _, statement := range []string{
		`INSERT INTO episodes SELECT 'episode-' || n, 'series', 1, n FROM generate_series(1, $1) n`,
		`INSERT INTO media_files SELECT n, 'series', 'episode-' || n, 1, '1080p', NULL FROM generate_series(1, $1) n`,
		`INSERT INTO user_watch_progress SELECT 1, 'profile', 'episode-' || n, 0, TRUE, now() FROM generate_series(1, $1) n`,
	} {
		if _, err := pool.Exec(t.Context(), statement, episodeCount); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(t.Context(), `ANALYZE media_folders; ANALYZE episodes; ANALYZE media_files`); err != nil {
		t.Fatal(err)
	}
	store, err := pgstore.NewPostgresProvider(pool).ForUser(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	input := PlayableTargetInput{ContentID: "series", Type: "series"}
	resolver := NewPlayableTargetResolver(pool)
	query := PlayableTargetQuery{
		UserID: 1, ProfileID: "profile", Items: []PlayableTargetInput{input},
		ProgressStore: store, Access: AccessFilter{AllowedLibraryIDs: []int{1}},
	}
	targets, err := resolver.Resolve(t.Context(), query)
	if err != nil || targets[input.Key()] != "episode-1" {
		t.Fatalf("all-completed target = %#v, err %v; want episode-1", targets, err)
	}
	if capture.query == "" {
		t.Fatal("PostgreSQL winner query was not captured")
	}
	plan, raw := explainOnePlayableTargetPlan(t, pool, capture, "stale")
	comparisons, lookups := plan.work()
	if comparisons > episodeCount*2 || lookups < episodeCount {
		t.Fatalf("stale profile caused %.0f join comparisons and %.0f unique progress lookups; want linear comparisons and at least %d unique lookups\n%s",
			comparisons, lookups, episodeCount, raw)
	}
	t.Logf("stale completed profile: %.0f join comparisons, %.0f unique progress lookups for %d episodes", comparisons, lookups, episodeCount)

	// Ordinary unseen cards should stop near the first indexed episode rather
	// than check progress for every episode merely to sort CASE season order.
	if _, err := pool.Exec(t.Context(), `DELETE FROM user_watch_progress`); err != nil {
		t.Fatal(err)
	}
	targets, err = resolver.Resolve(t.Context(), query)
	if err != nil || targets[input.Key()] != "episode-1" {
		t.Fatalf("unseen target = %#v, err %v; want episode-1", targets, err)
	}
	plan, raw = explainOnePlayableTargetPlan(t, pool, capture, "unseen")
	comparisons, lookups = plan.work()
	if comparisons > episodeCount*2 || lookups < 1 || lookups >= episodeCount/2 {
		t.Fatalf("unseen profile caused %.0f join comparisons and %.0f unique progress lookups; want an early indexed winner\n%s", comparisons, lookups, raw)
	}
	t.Logf("unseen profile: %.0f unique progress lookups for %d episodes", lookups, episodeCount)

	// A page of series cards without anchors reads the profile's resumable
	// progress once per statement, not once per card.
	const cardCount, resumableCount = 60, 500
	for _, statement := range []string{
		`INSERT INTO episodes SELECT 'card-' || s || '-' || e, 'card-' || s, 1, e FROM generate_series(1, $1) s, generate_series(1, 2) e`,
		`INSERT INTO media_files SELECT 100000 + 2 * s + e, 'card-' || s, 'card-' || s || '-' || e, 1, '1080p', NULL FROM generate_series(1, $1) s, generate_series(1, 2) e`,
	} {
		if _, err := pool.Exec(t.Context(), statement, cardCount); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO user_watch_progress
		SELECT 1, 'profile', 'episode-' || n, 60, FALSE, now() - n * interval '1 second' FROM generate_series(1, $1) n
		UNION ALL SELECT 1, 'profile', 'card-7-2', 60, FALSE, now()
	`, resumableCount); err != nil {
		t.Fatal(err)
	}
	query.Items = nil
	for card := 1; card <= cardCount; card++ {
		query.Items = append(query.Items, PlayableTargetInput{ContentID: fmt.Sprintf("card-%d", card), Type: "series"})
	}
	targets, err = resolver.Resolve(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	for _, card := range query.Items {
		want := card.ContentID + "-1"
		if card.ContentID == "card-7" {
			want = "card-7-2"
		}
		if targets[card.Key()] != want {
			t.Fatalf("card %s target = %q, want %q", card.ContentID, targets[card.Key()], want)
		}
	}
	plan, raw = explainOnePlayableTargetPlan(t, pool, capture, "page")
	rows := plan.progressRows()
	if rows > 2*resumableCount {
		t.Fatalf("%d cards read %.0f progress rows; want at most %d, since a pass per card reads %d\n%s",
			cardCount, rows, 2*resumableCount, cardCount*resumableCount, raw)
	}
	t.Logf("%d cards read %.0f progress rows with %d resumable", cardCount, rows, resumableCount)

	checkSeasonCardsReadOwnSeason(t, pool, capture, resolver, query, resumableCount)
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
	// Match the production schema where the read depends on it: content IDs
	// compare bytewise, and the completed-history cursor index, whose leading
	// updated_at cannot bound a media_item_id range, is available.
	if _, err := pool.Exec(t.Context(), `
		ALTER TABLE episodes ALTER COLUMN content_id TYPE text COLLATE "C", ALTER COLUMN series_id TYPE text COLLATE "C";
		ALTER TABLE media_files ALTER COLUMN content_id TYPE text COLLATE "C", ALTER COLUMN episode_id TYPE text COLLATE "C";
		ALTER TABLE user_watch_progress ALTER COLUMN media_item_id TYPE text COLLATE "C";
		ALTER TABLE user_history_hidden_items ALTER COLUMN media_item_id TYPE text COLLATE "C";
		CREATE INDEX user_watch_progress_completed_cursor ON user_watch_progress (user_id, profile_id, updated_at DESC, media_item_id DESC) WHERE completed;
	`); err != nil {
		t.Fatal(err)
	}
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

// checkSeasonCardsReadOwnSeason pins that season cards of a long series each
// read their own season. Only every season's last episode has a file, so each
// card walks its whole season; resumableCount resumable rows already exist.
func checkSeasonCardsReadOwnSeason(t *testing.T, pool *pgxpool.Pool, capture *playableTargetSQLCapture, resolver *PlayableTargetResolver, query PlayableTargetQuery, resumableCount int) {
	t.Helper()
	const seasonCount, seasonLength = 30, 100
	for _, statement := range []string{
		`INSERT INTO episodes SELECT 'long-' || s || '-' || e, 'long', s, e FROM generate_series(1, $1) s, generate_series(1, $2) e`,
		`INSERT INTO media_files SELECT 200000 + s, 'long', 'long-' || s || '-' || $2::integer, 1, '1080p', NULL FROM generate_series(1, $1) s`,
	} {
		if _, err := pool.Exec(t.Context(), statement, seasonCount, seasonLength); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(t.Context(), `ANALYZE episodes; ANALYZE media_files`); err != nil {
		t.Fatal(err)
	}
	query.Items = nil
	for season := 1; season <= seasonCount; season++ {
		query.Items = append(query.Items, PlayableTargetInput{
			ContentID: fmt.Sprintf("long-season-%d", season), Type: "season", SeriesID: "long", SeasonNumber: &season,
		})
	}
	targets, err := resolver.Resolve(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	for _, card := range query.Items {
		if want := fmt.Sprintf("long-%d-%d", *card.SeasonNumber, seasonLength); targets[card.Key()] != want {
			t.Fatalf("season card %s target = %q, want %q", card.ContentID, targets[card.Key()], want)
		}
	}
	plan, raw := explainOnePlayableTargetPlan(t, pool, capture, "season")
	// The resumable pass reads one episode per resumable progress row.
	episodeRows := plan.episodeRowsRead()
	if limit := float64(2*seasonCount*seasonLength + 2*resumableCount); episodeRows > limit {
		t.Fatalf("%d season cards read %.0f episode rows; want at most %.0f, since walking the series per card reads %d\n%s",
			seasonCount, episodeRows, limit, seasonCount*seasonCount*seasonLength, raw)
	}
	t.Logf("%d season cards read %.0f episode rows for %d episodes", seasonCount, episodeRows, seasonCount*seasonLength)
}

// Sparse series with thousands of metadata episodes and only a handful of
// available files (such as long-running sports leagues with local-* IDs) must
// resolve from media_files rather than walking every unavailable episode, both
// when unseen and when every available episode is already completed. When the
// single-row completion fallback runs against stale user_watch_progress stats,
// it must keep using the primary key instead of the completed-cursor index.
func TestPlayableTargetResolverSparseSeriesAndCompletedCursorPlan(t *testing.T) {
	pool, capture := openPlayableTargetPlanDB(t)
	if _, err := pool.Exec(t.Context(), `
		ALTER TABLE episodes ALTER COLUMN content_id TYPE text COLLATE "C", ALTER COLUMN series_id TYPE text COLLATE "C";
		ALTER TABLE media_files ALTER COLUMN content_id TYPE text COLLATE "C", ALTER COLUMN episode_id TYPE text COLLATE "C";
		ALTER TABLE user_watch_progress ALTER COLUMN media_item_id TYPE text COLLATE "C";
		ALTER TABLE user_history_hidden_items ALTER COLUMN media_item_id TYPE text COLLATE "C";
		CREATE INDEX user_watch_progress_completed_cursor ON user_watch_progress (user_id, profile_id, updated_at DESC, media_item_id DESC) WHERE completed;
		ANALYZE user_watch_progress;
	`); err != nil {
		t.Fatal(err)
	}
	// Populate thousands of completed rows AFTER analyzing user_watch_progress
	// while empty, reproducing stale planner stats that tempt PostgreSQL into
	// an index-only scan of user_watch_progress_completed_cursor.
	const otherCompleted = 5000
	const sparseSeasons, sparsePerSeason = 50, 100
	const sparseTotal = sparseSeasons * sparsePerSeason
	const denseCount = 350
	for _, seed := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO user_watch_progress SELECT 1, 'profile', 'other-ep-' || n, 0, TRUE, now() - n * interval '1 second' FROM generate_series(1, $1) n`, []any{otherCompleted}},
		{`INSERT INTO episodes SELECT 'sparse-' || s || '-' || e, 'local-sparse', s, e FROM generate_series(1, $1) s, generate_series(1, $2) e`, []any{sparseSeasons, sparsePerSeason}},
		{`INSERT INTO media_files VALUES (1, 'local-sparse', 'sparse-50-100', 1, '1080p', NULL)`, nil},
		// Dense non-anchored series above sparseSeriesMaxActiveEpisodeFiles to
		// force the fallback single-row completion check on the full walk.
		{`INSERT INTO episodes SELECT 'dense-' || n, 'local-dense', 1, n FROM generate_series(1, $1) n`, []any{denseCount}},
		{`INSERT INTO media_files SELECT 1000 + n, 'local-dense', 'dense-' || n, 1, '1080p', NULL FROM generate_series(1, $1) n`, []any{denseCount}},
		{`INSERT INTO user_watch_progress SELECT 1, 'profile', 'dense-' || n, 0, TRUE, now() FROM generate_series(1, $1) n`, []any{denseCount}},
	} {
		if _, err := pool.Exec(t.Context(), seed.sql, seed.args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(t.Context(), `ANALYZE media_folders; ANALYZE episodes; ANALYZE media_files`); err != nil {
		t.Fatal(err)
	}

	store, err := pgstore.NewPostgresProvider(pool).ForUser(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	resolver := NewPlayableTargetResolver(pool)
	sparseInput := PlayableTargetInput{ContentID: "local-sparse", Type: "series"}
	sparseQuery := PlayableTargetQuery{
		UserID: 1, ProfileID: "profile", Items: []PlayableTargetInput{sparseInput},
		ProgressStore: store, Access: AccessFilter{AllowedLibraryIDs: []int{1}},
	}

	checkSparse := func(label string, maxEpisodeRows float64) {
		t.Helper()
		targets, err := resolver.Resolve(t.Context(), sparseQuery)
		if err != nil || targets[sparseInput.Key()] != "sparse-50-100" {
			t.Fatalf("%s: target = %#v, err %v; want sparse-50-100", label, targets, err)
		}
		plan, raw := explainOnePlayableTargetPlan(t, pool, capture, label)
		if plan.usesIndex("user_watch_progress_completed_cursor") {
			t.Fatalf("%s: used user_watch_progress_completed_cursor\n%s", label, raw)
		}
		if rows := plan.episodeRowsRead(); rows > maxEpisodeRows {
			t.Fatalf("%s: read %.0f episode rows for %d-episode sparse series; want <= %.0f\n%s",
				label, rows, sparseTotal, maxEpisodeRows, raw)
		}
		t.Logf("%s: read %.0f episode rows and %.0f progress rows for %d-episode sparse series",
			label, plan.episodeRowsRead(), plan.progressRowsRead(), sparseTotal)
	}

	checkSparse("sparse unseen", 100)

	// Marking the lone available episode completed makes unwatchedSQL return
	// NULL and fall back to availableSQL; neither pass may walk all 5,000 rows.
	if _, err := pool.Exec(t.Context(), `INSERT INTO user_watch_progress VALUES (1, 'profile', 'sparse-50-100', 0, TRUE, now())`); err != nil {
		t.Fatal(err)
	}
	checkSparse("sparse all-completed", 200)

	// Dense local-* series with stale progress stats: every episode is watched,
	// forcing the full episodes walk and single-row completion check. Pin that
	// it never picks user_watch_progress_completed_cursor.
	denseInput := PlayableTargetInput{ContentID: "local-dense", Type: "series"}
	denseQuery := PlayableTargetQuery{
		UserID: 1, ProfileID: "profile", Items: []PlayableTargetInput{denseInput},
		ProgressStore: store, Access: AccessFilter{AllowedLibraryIDs: []int{1}},
	}
	targets, err := resolver.Resolve(t.Context(), denseQuery)
	if err != nil || targets[denseInput.Key()] != "dense-1" {
		t.Fatalf("dense all-completed target = %#v, err %v; want dense-1", targets, err)
	}
	plan, raw := explainOnePlayableTargetPlan(t, pool, capture, "dense local stale stats")
	if plan.usesIndex("user_watch_progress_completed_cursor") {
		t.Fatalf("dense local stale stats: used user_watch_progress_completed_cursor\n%s", raw)
	}
	if rows := plan.progressRowsRead(); rows > float64(denseCount*3) {
		t.Fatalf("dense local stale stats: read %.0f progress rows; want linear <= %d (not rescanning %d completed rows)\n%s",
			rows, denseCount*3, otherCompleted, raw)
	}
	t.Logf("dense local stale stats: read %.0f progress rows for %d episodes (%d other completed rows)",
		plan.progressRowsRead(), denseCount, otherCompleted)
}
