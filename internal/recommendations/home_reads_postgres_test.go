package recommendations

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// homeRecommendationStatements is how many statements Home's For You and
// Because You Watched rows send for one profile: its taste profile, clusters,
// global rows and personal rows, the latest completions, marks and ratings
// for choosing an anchor, the anchor's row, and one exclusion and one access
// read per row.
const homeRecommendationStatements = 12

// The two rows must exclude the same titles with a short or a long history,
// and read all the profile's taste clusters together.
func TestHomeRecommendationRowsShareTheirReadsPostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	prefix := "home-reads-" + uuid.NewString()[:8] + "-"
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	cleanupRecoMediaItems(t, pool, prefix)
	profile := uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, profile, userID)
	ids := map[string]string{}
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library) })
	for _, name := range []string{"watched", "favorite", "marked", "rated", "main", "cluster", "because"} {
		ids[name] = prefix + name
		seedRecoMediaItem(t, pool, ids[name], "movie", "matched")
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, ids[name], library)
	}
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed, updated_at) VALUES ($1, $2, $3, true, NOW())`, userID, profile, ids["watched"])
	exec(`INSERT INTO user_favorites (user_id, profile_id, media_item_id) VALUES ($1, $2, $3)`, userID, profile, ids["favorite"])
	exec(`INSERT INTO user_not_interested (user_id, profile_id, media_item_id) VALUES ($1, $2, $3)`, userID, profile, ids["marked"])
	exec(`INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating) VALUES ($1, $2, $3, 8)`, userID, profile, ids["rated"])
	// Episode activity belongs to the current parent, even if the ID
	// predates a match. A hidden or less than half watched episode leaves
	// its series eligible.
	for _, name := range []string{"half", "hidden", "partial", "liked", "judged"} {
		ids[name] = prefix + name
		seedRecoMediaItem(t, pool, ids[name], "series", "matched")
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, ids[name], library)
		exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
			VALUES ($1, $2, 1, 1, 'Pilot')`, ids[name]+"-ep", ids[name])
	}
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		VALUES ($1,$2,$3,50,100,false,now()), ($1,$2,$4,49,100,false,now()), ($1,$2,$5,90,100,false,now())`,
		userID, profile, ids["half"]+"-ep", ids["partial"]+"-ep", ids["hidden"]+"-ep")
	exec(`INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before)
		VALUES ($1,$2,$3,now())`, userID, profile, ids["hidden"]+"-ep")
	exec(`INSERT INTO user_favorites (user_id, profile_id, media_item_id) VALUES ($1,$2,$3)`, userID, profile, ids["liked"]+"-ep")
	exec(`INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating) VALUES ($1,$2,$3,9)`, userID, profile, ids["judged"]+"-ep")
	// Enough liked titles for personal rows to come before the global ones.
	exec(`INSERT INTO user_taste_profiles (user_id, profile_id, signal_counts) VALUES ($1, $2, jsonb_build_object($3::text, 50))`, userID, profile, signalCountPositiveTitles)
	repo := NewRepo(pool)
	cache := func(recType, source string, names ...string) {
		t.Helper()
		var items []ScoredItem
		for _, name := range names {
			items = append(items, ScoredItem{MediaItemID: ids[name], Score: 1})
		}
		if err := repo.UpsertRecommendationCache(ctx, userID, profile, recType, source, items, "2999-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	cache(RecTypeForYouMain, "", "watched", "favorite", "marked", "rated", "main")
	cache(RecTypeBecauseWatched, ids["watched"], "watched", "favorite", "marked", "rated", "because", "half", "hidden", "partial", "liked", "judged")
	for i := range 4 {
		exec(`INSERT INTO user_taste_clusters (user_id, profile_id, cluster_idx, embedding, dominant_genres, label, member_count, total_weight)
			VALUES ($1, $2, $3, (SELECT array_agg(0.0::real) FROM generate_series(1, 3072))::vector, '["Drama"]', 'Drama', 3, 1)`, userID, profile, i)
		cache(RecTypeForYouClusterPrefix+itoa(i), "", "cluster")
	}

	cfg := pool.Config()
	log := &statementLog{}
	log.install(cfg)
	counted, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(counted.Close)
	reader := NewReader(NewRepo(counted), catalog.NewRatingsRepo(counted), nil, nil)

	check := func() {
		t.Helper()
		log.statements = nil
		log.on.Store(true)
		home := WithSignalMemo(ctx)
		forYou, err := reader.SectionForYouMain(home, userID, profile, catalog.AccessFilter{})
		if err != nil || forYou == nil {
			t.Fatalf("For You row = %v, %v", forYou, err)
		}
		because, anchor, err := reader.SectionBecauseYouWatched(home, userID, profile, "", nil, catalog.AccessFilter{})
		if err != nil {
			t.Fatal(err)
		}
		log.on.Store(false)

		served := func(items []ScoredItem) []string {
			var got []string
			for _, item := range items {
				got = append(got, strings.TrimPrefix(item.MediaItemID, prefix))
			}
			return got
		}
		if got := served(forYou.Items); !slices.Equal(got, []string{"main"}) {
			t.Errorf("For You serves %v, want only the title the profile has not watched, favorited, marked or rated", got)
		}
		if got := served(because); !slices.Equal(got, []string{"because", "hidden", "partial"}) || anchor != ids["watched"] {
			t.Errorf("Because You Watched %s serves %v, want the unseen movie and two eligible series", anchor, got)
		}
		if got := len(log.statements); got != homeRecommendationStatements {
			t.Errorf("the two rows sent %d statements, want %d:\n%s", got, homeRecommendationStatements, strings.Join(log.statements, "\n"))
		}
	}
	check()
	// More than a page of unrelated activity switches the exclusion query
	// from the profile's own IDs to the episodes of each candidate.
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed, updated_at)
		SELECT $1, $2, 'other-' || n, false, NOW() - interval '1 day'
		FROM generate_series(1, $3::int) n`, userID, profile, signalPageSize+1)
	check()
}

// statementLog records the statements a pool sends while it is on, each
// statement of a batch on its own. It leaves out those that set up a new
// connection, since how many a run opens varies, and those readtx pipelines
// around a query, since they cost no round trip.
type statementLog struct {
	on         atomic.Bool
	connecting sync.Map // *pgx.Conn in AfterConnect
	mu         sync.Mutex
	statements []string
	// sent keeps each statement as it was sent, for EXPLAIN.
	sent []sentStatement
	// settings are the SET LOCAL statements readtx sent with them.
	settings []string
}

type sentStatement struct {
	sql  string
	args []any
}

// install makes l cfg's tracer.
func (l *statementLog) install(cfg *pgxpool.Config) {
	cfg.ConnConfig.Tracer = l
	setup := cfg.AfterConnect
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if setup == nil {
			return nil
		}
		l.connecting.Store(conn, true)
		defer l.connecting.Delete(conn)
		return setup(ctx, conn)
	}
}

func (l *statementLog) record(conn *pgx.Conn, sql string, args []any) {
	if _, ok := l.connecting.Load(conn); ok || !l.on.Load() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.statements = append(l.statements, strings.Join(strings.Fields(sql), " "))
	l.sent = append(l.sent, sentStatement{sql, args})
}

func (l *statementLog) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	l.record(conn, data.SQL, data.Args)
	return ctx
}

func (*statementLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (*statementLog) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (l *statementLog) TraceBatchQuery(_ context.Context, conn *pgx.Conn, data pgx.TraceBatchQueryData) {
	switch verb, _, _ := strings.Cut(data.SQL, " "); verb {
	case "BEGIN", "COMMIT":
		return
	case "SET":
		l.mu.Lock()
		defer l.mu.Unlock()
		l.settings = append(l.settings, data.SQL)
		return
	}
	l.record(conn, data.SQL, data.Args)
}

func (*statementLog) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// A profile with years of activity checks each cached candidate by its own
// marks. Listing every episode of a daily show costs thousands of rows.
func TestCachedRowExclusionsSkipLongShowEpisodesPostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	key := uuid.NewString()[:8]
	prefix := "series-tvdb-" + key
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	cleanupRecoMediaItems(t, pool, prefix)
	profile := uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, profile, userID)
	const episodes = 2000
	seen, legacy, unseen, liked, rated := prefix+"1", prefix+"2", prefix+"3", prefix+"4", prefix+"5"
	ids := []string{seen, legacy, unseen, liked, rated}
	for i, id := range ids {
		seedRecoMediaItem(t, pool, id, "series", "matched")
		exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
			SELECT 'episode-tvdb-' || $1::text || '-1-' || n, $2, 1, n, 'Daily' FROM generate_series(1, $3::int) n`,
			key+itoa(i+1), id, episodes)
	}
	// The second show was watched under an episode ID from before its match.
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 2, 1, 'Legacy')`, key+"-legacy", legacy)
	// Import a history that is too small a share of the table to have its
	// statistics refreshed.
	const imported = 5000
	for i := range 10 {
		other := uuid.NewString()
		exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $3)`, other, userID, "Other "+itoa(i))
		exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed, updated_at)
			SELECT $1, $2, 'other-' || n, true, NOW() FROM generate_series(1, $3::int) n`, userID, other, imported)
	}
	exec(`ANALYZE user_watch_progress`)
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed, updated_at)
		SELECT $1::int, $2::text, id, true, NOW() FROM unnest($3::text[]) id
		UNION ALL SELECT $1::int, $2::text, 'other-' || n, true, NOW() FROM generate_series(1, $4::int) n`,
		userID, profile, []string{"episode-tvdb-" + key + "1-1-7", key + "-legacy"}, imported)
	// Hundreds of marks, two of them on candidates' episodes.
	exec(`INSERT INTO user_favorites (user_id, profile_id, media_item_id)
		SELECT $1::int, $2::text, 'liked-' || n FROM generate_series(1, 1000) n UNION ALL SELECT $1::int, $2::text, $3`,
		userID, profile, "episode-tvdb-"+key+"4-1-9")
	exec(`INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating)
		SELECT $1::int, $2::text, 'rated-' || n, 8 FROM generate_series(1, 1000) n UNION ALL SELECT $1::int, $2::text, $3, 9`,
		userID, profile, "episode-tvdb-"+key+"5-1-9")
	exec(`ANALYZE user_favorites`)
	exec(`ANALYZE user_ratings`)
	// Other tests leave this index with hundreds of empty pages, which price
	// it out of the plan. The migration builds it compact.
	exec(`REINDEX INDEX CONCURRENTLY idx_episodes_series_unanchored_id`)
	exec(`ANALYZE episodes`)

	cfg := pool.Config()
	cfg.MaxConns = 1
	log := &statementLog{}
	log.install(cfg)
	counted, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(counted.Close)
	if _, err := counted.Exec(ctx, "SET jit=off"); err != nil {
		t.Fatal(err)
	}
	log.on.Store(true)
	excluded, err := NewRepo(counted).cachedRowExclusions(ctx, userID, profile, ids, true)
	log.on.Store(false)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(excluded))
	for id := range excluded {
		if strings.HasPrefix(id, prefix) {
			got = append(got, id)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{seen, legacy, liked, rated}) {
		t.Fatalf("excluded %v, want the four shows with a watched, liked or rated episode", got)
	}
	read := map[string]float64{"episodes": 0, "user_watch_progress": 0}
	tx, err := counted.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, setting := range log.settings {
		if _, err := tx.Exec(ctx, setting); err != nil {
			t.Fatal(err)
		}
	}
	for i, sent := range log.sent {
		// EXPLAIN alone always plans for the values. A prepared statement
		// follows the settings.
		name := "sent_" + itoa(i)
		if _, err := tx.Exec(ctx, "PREPARE "+name+" AS "+sent.sql); err != nil {
			t.Fatal(err)
		}
		params := make([]string, len(sent.args))
		for n := range params {
			params[n] = "$" + itoa(n+1)
		}
		var plan []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) EXECUTE "+name+"("+strings.Join(params, ", ")+")",
			append([]any{pgx.QueryExecModeSimpleProtocol}, sent.args...)...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		for table := range read {
			var rows float64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM((
					(node->>'Actual Rows')::float8 + COALESCE((node->>'Rows Removed by Filter')::float8, 0)
				) * (node->>'Actual Loops')::float8), 0)
				FROM jsonb_path_query($1::jsonb, 'strict $.** ? (@."Relation Name" == $table)', jsonb_build_object('table', $2::text)) node`, plan, table).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			read[table] += rows
		}
	}
	if len(log.sent) == 0 || read["episodes"] >= episodes/10 {
		t.Fatalf("%d statements read %.0f episodes for five shows with %d each", len(log.sent), read["episodes"], episodes)
	}
	// The history probe stops past signalPageSize rows. The rest of the
	// import must not be read.
	if read["user_watch_progress"] >= imported/2 {
		t.Fatalf("read %.0f progress rows of %d for five shows", read["user_watch_progress"], imported)
	}
}
