package historyimport

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type countingQuerier struct {
	q lookupQuerier
	n int
}

func (c *countingQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.n++
	return c.q.Query(ctx, sql, args...) //nolint:rowserrcheck // the caller checks the rows
}

func (c *countingQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.n++
	return c.q.QueryRow(ctx, sql, args...)
}

// TestMatchAllAgreesWithMatchDB: MatchAllOn finds what Match finds for
// each record, by every lookup the matcher makes (a movie by its ids, an
// ambiguous one, a series, an episode by its own ids, by its series' ids
// and numbers, and by its series' match), and misses what Match misses,
// in a bounded number of reads whatever the number of records.
func TestMatchAllAgreesWithMatchDB(t *testing.T) {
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
	sfx := strconv.FormatInt(time.Now().UnixNano(), 10)
	exec := func(sql string, args ...any) pgconn.CommandTag {
		t.Helper()
		tag, err := tx.Exec(ctx, sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		return tag
	}
	id := func(s string) string { return s + "-" + sfx }
	exec(`INSERT INTO media_items (content_id, type, title, year, tmdb_id, imdb_id, status) VALUES
		($1, 'movie', 'One', 2001, $2, $3, 'matched'), ($4, 'movie', 'Twin A', 2002, $5, '', 'matched'), ($6, 'movie', 'Twin B', 2002, $5, '', 'matched')`,
		id("movie"), id("tmdb-1"), id("tt-1"), id("twin-a"), id("tmdb-twin"), id("twin-b"))
	exec(`INSERT INTO media_items (content_id, type, title, year, tvdb_id, tmdb_id, status) VALUES ($1, 'series', 'Show', 2010, $2, $3, 'matched')`,
		id("series"), id("tvdb-s"), id("tmdb-s"))
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, tvdb_id) VALUES
		($1, $2, 1, 1, 'Pilot', $3), ($4, $2, 1, 2, 'Second', '')`, id("ep1"), id("series"), id("tvdb-e1"), id("ep2"))
	// Season 2 is shown in another order: sources number episodes in the
	// provider's default order (provider_*), and a parked row matches nothing.
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, provider_season_number, provider_episode_number, unlisted, title) VALUES
		($1, $2, 2, 3, 2, 2, false, 'Default 2x2'), ($3, $2, 2, 2, 2, 3, false, 'Default 2x3'), ($4, $2, 2, 7, 2, 7, true, 'Parked')`,
		id("ep-2x2"), id("series"), id("ep-2x3"), id("ep-parked"))

	exec(`WITH folder AS (INSERT INTO media_folders(type,name) VALUES('mixed',$1) RETURNING id)
		INSERT INTO media_item_libraries(content_id,media_folder_id) SELECT unnest($2::text[]),id FROM folder`,
		id("folder"), []string{id("movie"), id("twin-a"), id("twin-b"), id("series")})
	records := []Record{
		{Kind: KindMovie, TMDBID: id("tmdb-1")},
		{Kind: KindMovie, TMDBID: id("missing"), IMDbID: id("tt-1")},
		{Kind: KindMovie, TMDBID: id("tmdb-twin")},
		{Kind: KindSeries, TVDBID: id("tvdb-s")},
		{Kind: KindSeries, TVDBID: id("missing"), TMDBID: id("tmdb-s"), PreferTMDB: true},
		{Kind: KindEpisode, TVDBID: id("tvdb-e1")},
		{Kind: KindEpisode, SeriesTVDBID: id("tvdb-s"), SeasonNumber: 1, EpisodeNumber: 2},
		{Kind: KindEpisode, SeriesTMDBID: id("tmdb-s"), SeasonNumber: 1, EpisodeNumber: 1},
		{Kind: KindEpisode, SeriesTVDBID: id("tvdb-s"), SeasonNumber: 3, EpisodeNumber: 9},
		{Kind: KindEpisode, TVDBID: id("missing"), SeasonNumber: 1, EpisodeNumber: 1},
		{Kind: KindEpisode, SeriesTVDBID: id("tvdb-s"), SeasonNumber: 2, EpisodeNumber: 2},
		{Kind: KindEpisode, SeriesTMDBID: id("tmdb-s"), SeasonNumber: 2, EpisodeNumber: 3},
		{Kind: KindEpisode, SeriesTVDBID: id("tvdb-s"), SeasonNumber: 2, EpisodeNumber: 7},
	}
	byProviderNumber := map[int]string{10: id("ep-2x2"), 11: id("ep-2x3"), 12: ""}
	for i := range 5000 {
		records = append(records, Record{Kind: KindMovie, TMDBID: fmt.Sprintf("none-%d-%s", i, sfx)},
			Record{Kind: KindEpisode, TVDBID: fmt.Sprintf("none-e-%d", i), SeriesTVDBID: fmt.Sprintf("none-s-%d", i), SeasonNumber: 1, EpisodeNumber: i + 1})
	}
	counted := &countingQuerier{q: tx}
	all, err := MatchAllOn(ctx, counted, records)
	if err != nil {
		t.Fatal(err)
	}
	if counted.n > 24 {
		t.Fatalf("%d records read %d times", len(records), counted.n)
	}
	one := NewMatcherOn(tx)
	for i, r := range records {
		want, _, err := one.Match(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		if (want == nil) != (all[i] == nil) || want != nil && *want != *all[i] {
			t.Errorf("record %d (%+v): MatchAllOn = %+v, Match = %+v", i, r, all[i], want)
		}
		if wantID, ok := byProviderNumber[i]; ok {
			got := ""
			if all[i] != nil {
				got = all[i].MediaItemID
			}
			if got != wantID {
				t.Errorf("record %d (%+v) matched %q, want %q (provider numbers)", i, r, got, wantID)
			}
		}
		if i < 8 && (i == 2) != (want == nil) {
			t.Errorf("record %d (%+v): fixture expects a match only where one row has its id, got %+v", i, r, want)
		}
	}
	// Removed candidates must not create an ambiguity or authorize imports.
	exec(`DELETE FROM media_item_libraries WHERE content_id=ANY($1)`, []string{id("movie"), id("twin-b"), id("series")})
	removed := records[:8]
	found, err := MatchAllOn(ctx, tx, removed)
	if err != nil {
		t.Fatal(err)
	}
	for i, record := range removed {
		single, _, err := one.Match(ctx, record)
		if err != nil {
			t.Fatal(err)
		}
		for _, got := range []*Match{single, found[i]} {
			if i == 2 {
				if got == nil || got.MediaItemID != id("twin-a") {
					t.Errorf("listed twin: got %+v", got)
				}
			} else if got != nil {
				t.Errorf("removed record %d matched %+v", i, got)
			}
		}
	}
}

// A batch can use one statement and still read the entire series per play.
// Count tuples in this transaction so the budget is independent of timing.
func TestMatchAllEpisodeReadBudget(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, `
		SET LOCAL plan_cache_mode = force_generic_plan;
		-- A bitmap OR can mask the full-series scan on small fixtures.
		-- Exercise the ordinary index scans used on large libraries.
		SET LOCAL enable_bitmapscan = off;
		INSERT INTO media_items (content_id, type, title, tvdb_id, status)
		VALUES ('budget-series', 'series', 'Long series', 'budget-tvdb', 'matched');
		WITH folder AS (INSERT INTO media_folders(type,name) VALUES ('series','budget-series') RETURNING id)
		INSERT INTO media_item_libraries(content_id,media_folder_id) SELECT 'budget-series',id FROM folder;
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT 'budget-' || n, 'budget-series', 1, n, 'Episode'
		FROM generate_series(1, 2000) n;
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, provider_season_number, provider_episode_number)
		VALUES ('provider', 'budget-series', 2, 1, 'Reordered', 1, 1);
		ANALYZE episodes;
		ANALYZE media_items;
	`)
	if err != nil {
		t.Fatal(err)
	}
	reads := func() int {
		t.Helper()
		var n int
		if err := tx.QueryRow(ctx, `SELECT seq_tup_read + idx_tup_fetch FROM pg_stat_xact_user_tables WHERE relid = 'episodes'::regclass`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	records := make([]Record, 100)
	for i := range records {
		records[i] = Record{Kind: KindEpisode, SeriesTVDBID: "budget-tvdb", SeasonNumber: 1, EpisodeNumber: i + 1}
	}
	before := reads()
	matches, err := MatchAllOn(ctx, tx, records)
	if err != nil {
		t.Fatal(err)
	}
	if matches[0] == nil || matches[0].MediaItemID != "provider" {
		t.Fatalf("provider number should win over displayed number, got %+v", matches[0])
	}
	if got := reads() - before; got > 10*len(records) {
		t.Fatalf("read %d episode rows for %d plays", got, len(records))
	}
}
