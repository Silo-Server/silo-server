package recommendations

import (
	"context"
	"reflect"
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

	// A Discover request checks the live rows and then its upcoming
	// premieres. Unrelated completions must not change either result or
	// make the second read return the profile's entire watched set.
	filter := catalog.AccessFilter{UserID: userID, ProfileID: profile, AllowedLibraryIDs: []int{library}}
	before, err := reader.GetDiscoverRows(ctx, userID, profile, 20, filter)
	if err != nil || len(before) == 0 {
		t.Fatalf("discover before unrelated activity = %v, %v", before, err)
	}
	exec(`INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,completed)
 SELECT $1,$2,'old-'||n,true FROM generate_series(1,9000)n`, userID, profile)
	discover := WithSignalMemo(ctx)
	rows, err := reader.GetDiscoverRows(discover, userID, profile, 20, filter)
	if err != nil || !reflect.DeepEqual(before, rows) {
		t.Fatalf("discover after unrelated activity = %v, %v, want %v", rows, err, before)
	}
	// A favorite or a high rating can promote a premiere. Neither means
	// the viewer watched it, unlike a half-watched episode of a series.
	watched, err := reader.signals.WatchedForTitles(discover, userID, profile, []string{ids["watched"], ids["half"], ids["liked"], ids["judged"], ids["partial"], ids["hidden"]})
	if err != nil || len(watched) != 2 {
		t.Fatalf("premieres read %d watched titles, want 2: %v", len(watched), err)
	}
	for _, id := range []string{ids["watched"], ids["half"]} {
		if _, ok := watched[id]; !ok {
			t.Errorf("missing watched premiere %s", id)
		}
	}
	all, err := reader.signals.WatchedItemIDSet(discover, userID, profile)
	if _, ok := all["old-1"]; err != nil || !ok {
		t.Fatalf("a scoped premiere read replaced the complete watched set: %v", err)
	}
}

// statementLog records the statements a pool sends while it is on, each
// statement of a batch on its own, leaving out those that set up a new
// connection: how many connections a run opens varies.
type statementLog struct {
	on         atomic.Bool
	connecting sync.Map // *pgx.Conn in AfterConnect
	mu         sync.Mutex
	statements []string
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

func (l *statementLog) record(conn *pgx.Conn, sql string) {
	if _, ok := l.connecting.Load(conn); ok || !l.on.Load() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.statements = append(l.statements, strings.Join(strings.Fields(sql), " "))
}

func (l *statementLog) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	l.record(conn, data.SQL)
	return ctx
}

func (*statementLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (*statementLog) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (l *statementLog) TraceBatchQuery(_ context.Context, conn *pgx.Conn, data pgx.TraceBatchQueryData) {
	l.record(conn, data.SQL)
}

func (*statementLog) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}
