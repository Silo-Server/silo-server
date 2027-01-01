package watchlist

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// newTitleWriteDB returns a pool on a private copy of the watchlist title
// tables. Its sessions default to repeatable read, so a write that relies on
// read committed has to ask for it.
func newTitleWriteDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	admin, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "title_writes_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(t.Context(), `CREATE SCHEMA `+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA `+quoted+` CASCADE`) })

	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	config.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// LIKE leaves foreign keys out, and a merge relies on the cascade to drop
	// the losing title's entries.
	if _, err := pool.Exec(t.Context(), `
		CREATE TABLE watchlist_titles (LIKE public.watchlist_titles INCLUDING ALL);
		CREATE TABLE watchlist_title_aliases (LIKE public.watchlist_title_aliases INCLUDING ALL,
			FOREIGN KEY (title_id) REFERENCES watchlist_titles (id) ON DELETE CASCADE);
		CREATE TABLE user_watchlist_titles (LIKE public.user_watchlist_titles INCLUDING ALL,
			FOREIGN KEY (title_id) REFERENCES watchlist_titles (id) ON DELETE CASCADE)`); err != nil {
		t.Fatal(err)
	}
	return pool
}

// observeTitleWrites records, for every row written to the title tables from
// now on, the writing transaction's isolation level and which of the TMDB IDs'
// request locks it does not hold exclusively. The key is spelled out here, not
// taken from titlelock, because request creation has to compute the same one.
func observeTitleWrites(t *testing.T, pool *pgxpool.Pool, mediaType string, tmdbIDs []int) {
	t.Helper()
	ids := strings.Trim(strings.ReplaceAll(fmt.Sprint(tmdbIDs), " ", ","), "[]")
	sql := `
		CREATE TABLE observed_writes (write text NOT NULL, isolation text NOT NULL, unlocked int[] NOT NULL);
		CREATE FUNCTION observe_title_write() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			INSERT INTO observed_writes
			SELECT TG_OP || ' ' || TG_TABLE_NAME, current_setting('transaction_isolation'), ARRAY(
				SELECT id FROM unnest(TG_ARGV[1]::int[]) id
				WHERE NOT EXISTS (
					SELECT 1 FROM pg_locks
					WHERE locktype = 'advisory' AND granted AND mode = 'ExclusiveLock' AND pid = pg_backend_pid()
					  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
					  AND objsubid = 1
					  AND (classid::bigint << 32) | objid::bigint =
					      hashtextextended('request-title:' || TG_ARGV[0] || ':' || id, 0))
				ORDER BY id);
			RETURN COALESCE(NEW, OLD);
		END $$;`
	for _, table := range []string{"watchlist_titles", "watchlist_title_aliases", "user_watchlist_titles"} {
		sql += fmt.Sprintf(`
		CREATE TRIGGER observe BEFORE INSERT OR UPDATE OR DELETE ON %s
			FOR EACH ROW EXECUTE FUNCTION observe_title_write('%s', '{%s}');`, table, mediaType, ids)
	}
	if _, err := pool.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}

// Giving a title another TMDB ID changes which requests cover it. Request
// creation relies on both ways of doing that, a repoint and a merge, writing
// only at read committed and only while holding the request lock of every TMDB
// ID involved, former ones included.
func TestTitleIDReplacementHoldsRequestLocksDB(t *testing.T) {
	const (
		title, other                     = int64(1), int64(2)
		former, current                  = 910000003, 910000002
		replacement, replacementOldAlias = 910000001, 910000004
	)
	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := early.Add(time.Hour)

	for _, tc := range []struct {
		name      string
		mediaType string
		// merged has another title hold the replacement ID already.
		merged   bool
		survivor int64
		tmdbIDs  []int
		writes   []string
	}{
		{
			name: "repoint", mediaType: "movie", survivor: title,
			tmdbIDs: []int{replacement, current, former},
			writes:  []string{"INSERT watchlist_title_aliases", "UPDATE watchlist_titles"},
		},
		{
			name: "merge", mediaType: "series", merged: true, survivor: other,
			tmdbIDs: []int{replacement, current, former, replacementOldAlias},
			writes:  []string{"INSERT user_watchlist_titles", "UPDATE watchlist_title_aliases", "DELETE watchlist_titles"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newTitleWriteDB(t)
			ctx := t.Context()
			seed := func(id int64, tmdbID, formerID int, addedAt time.Time) {
				t.Helper()
				for _, stmt := range []struct {
					sql  string
					args []any
				}{
					{`INSERT INTO watchlist_titles (id, media_type, tmdb_id, title) VALUES ($1, $2, $3, 'Fixture')`, []any{id, tc.mediaType, tmdbID}},
					{`INSERT INTO watchlist_title_aliases (title_id, media_type, provider, provider_id)
						SELECT $1, $2, 'tmdb', unnest($3::int[])::text`, []any{id, tc.mediaType, []int{tmdbID, formerID}}},
					{`INSERT INTO user_watchlist_titles (user_id, profile_id, title_id, added_at) VALUES (1, 'p', $1, $2)`, []any{id, addedAt}},
				} {
					if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
						t.Fatal(err)
					}
				}
			}
			seed(title, current, former, early)
			if tc.merged {
				seed(other, replacement, replacementOldAlias, late)
			}
			observeTitleWrites(t, pool, tc.mediaType, tc.tmdbIDs)

			repo := &titlesRepo{pool: pool}
			survivor, err := repo.repoint(ctx, title, current, replacement, late)
			if err != nil || survivor != tc.survivor {
				t.Fatalf("repoint = %d, %v, want title %d", survivor, err, tc.survivor)
			}

			rows, err := pool.Query(ctx, `SELECT write, isolation, unlocked FROM observed_writes`)
			if err != nil {
				t.Fatal(err)
			}
			type observedWrite struct {
				Write     string
				Isolation string
				Unlocked  []int
			}
			observed, err := pgx.CollectRows(rows, pgx.RowToStructByPos[observedWrite])
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range observed {
				if w.Isolation != "read committed" {
					t.Errorf("%s ran at %s, want read committed", w.Write, w.Isolation)
				}
				if len(w.Unlocked) != 0 {
					t.Errorf("%s ran without the request locks of TMDB IDs %v", w.Write, w.Unlocked)
				}
			}
			for _, want := range tc.writes {
				if !slices.ContainsFunc(observed, func(w observedWrite) bool { return w.Write == want }) {
					t.Errorf("no %s observed in %+v", want, observed)
				}
			}

			// The surviving title is known under every ID and keeps the
			// earliest entry; no other title is left.
			var titles, tmdbID int
			var aliases []int
			var addedAt time.Time
			if err := pool.QueryRow(ctx, `
				SELECT (SELECT count(*) FROM watchlist_titles), t.tmdb_id,
				       ARRAY(SELECT provider_id::int FROM watchlist_title_aliases WHERE title_id = t.id ORDER BY 1),
				       (SELECT added_at FROM user_watchlist_titles WHERE title_id = t.id)
				FROM watchlist_titles t WHERE t.id = $1`, tc.survivor).Scan(&titles, &tmdbID, &aliases, &addedAt); err != nil {
				t.Fatal(err)
			}
			if titles != 1 || tmdbID != replacement || !slices.Equal(aliases, slices.Sorted(slices.Values(tc.tmdbIDs))) || !addedAt.Equal(early) {
				t.Errorf("after = %d titles, tmdb %d, aliases %v, added %v", titles, tmdbID, aliases, addedAt)
			}
		})
	}
}
