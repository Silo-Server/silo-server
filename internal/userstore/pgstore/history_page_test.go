package pgstore

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Walking a history page by page returns every visible play once, newest
// second first and by ID within a second, whatever the page size. The plays
// share seconds across page edges, sit apart by less than a second, and
// include removed ones that would otherwise fall inside a page's bounds.
func TestListHistoryPageWalksEveryVisiblePlayDB(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	userID := seedTestUser(t, pool, "history-page")
	store := newStore(pool, userID)
	const profileID = "p1"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	// A removal deletes the plays it finds, so it comes first here: the listing
	// must hide the ones a restore or an older version left behind.
	if err := store.RemoveHistoryItems(ctx, profileID, []string{"removed"}, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	type play struct {
		id     string
		second int64
	}
	var want []play
	for i := range 60 {
		// Seven plays to a second, out of ID order, at mixed fractions.
		at := base.Add(time.Duration(i/7)*time.Second + time.Duration(i*37%10)*100*time.Millisecond)
		id, item := fmt.Sprintf("play-%02d-%d", i*17%60, userID), fmt.Sprintf("item-%d", i)
		if i%5 == 0 {
			item = "removed"
		}
		if _, err := pool.Exec(ctx, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds, completed)
			VALUES ($1, $2, $3, $4, $5, 60, true)`, id, userID, profileID, item, at); err != nil {
			t.Fatal(err)
		}
		if item != "removed" {
			want = append(want, play{id, at.Unix()})
		}
	}
	slices.SortFunc(want, func(a, b play) int {
		if a.second != b.second {
			return int(b.second - a.second)
		}
		return strings.Compare(b.id, a.id)
	})
	wantIDs := make([]string, len(want))
	for i, p := range want {
		wantIDs[i] = p.id
	}
	for _, limit := range []int{1, 3, 7, 10, len(want), 200} {
		var got []string
		var after *userstore.HistoryKey
		for range len(want) + 2 {
			page, err := store.ListHistoryPage(ctx, profileID, after, limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) == 0 {
				break
			}
			for _, e := range page {
				got = append(got, e.ID)
			}
			last := page[len(page)-1]
			after = &userstore.HistoryKey{WatchedAt: last.WatchedAt, ID: last.ID}
		}
		if !slices.Equal(got, wantIDs) {
			t.Errorf("pages of %d = %v\nwant %v", limit, got, wantIDs)
		}
	}
}

// A page reads its own plays from the profile's history index and leaves the
// rest of a long history unread, at the start and far down. The generic plan is
// the one to pin: it prices the page for the average profile.
func TestListHistoryPageReadsOnlyThePageDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// One connection keeps the temporary tables below in scope.
	cfg.MaxConns = 1
	capture := &rollupCapture{match: "ORDER BY date_trunc('second', h.watched_at) DESC"}
	cfg.ConnConfig.Tracer = capture
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const limit = 50
	if _, err := pool.Exec(t.Context(), `
		CREATE TEMP TABLE user_watch_history (LIKE public.user_watch_history INCLUDING ALL);
		CREATE TEMP TABLE user_history_hidden_items (LIKE public.user_history_hidden_items INCLUDING ALL);
		INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds)
			SELECT 'heavy-' || n, 1, 'heavy', 'movie-' || n, '2026-01-01 00:00:00+00'::timestamptz - n * interval '1 minute', 60 FROM generate_series(1, 20000) n;
		INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds)
			SELECT 'light-' || p || '-' || n, 1, 'light-' || p, 'movie-' || n, '2026-01-01 00:00:00+00'::timestamptz - n * interval '1 minute', 60
			FROM generate_series(1, 100) p, generate_series(1, 100) n;
		ANALYZE user_watch_history; ANALYZE user_history_hidden_items;
	`); err != nil {
		t.Fatal(err)
	}
	store := newStore(pool, 1)
	newest := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, skipped := range []int{0, 15000} {
		key := &userstore.HistoryKey{WatchedAt: newest.Add(-time.Duration(skipped) * time.Minute).Format(time.RFC3339), ID: ""}
		page, err := store.ListHistoryPage(t.Context(), "heavy", key, limit)
		if err != nil || len(page) != limit || page[0].ID != fmt.Sprintf("heavy-%d", skipped+1) {
			t.Fatalf("page after %d plays = %d rows, err %v", skipped, len(page), err)
		}
	}
	if _, err := store.ListHistoryPage(t.Context(), "heavy", nil, limit); err != nil {
		t.Fatal(err)
	}
	if len(capture.statements) != 3 {
		t.Fatalf("captured %d pages, want 3", len(capture.statements))
	}
	for _, statement := range capture.statements {
		// Once to find where the page ends, and once to read it.
		if raw, plan := explainGenericRollup(t, pool, statement); plan.historyRowsScanned() > 3*limit {
			t.Errorf("generic plan read %.0f history rows for a page of %d\n%s", plan.historyRowsScanned(), limit, raw)
		}
	}
}

// historyRowsScanned counts the history rows a plan reads, those a filter then
// drops included: a page that skips its way through newer plays reads them all.
func (n rollupPlanNode) historyRowsScanned() float64 {
	var rows float64
	if n.Relation == "user_watch_history" {
		rows = (n.Rows + n.FilterRows) * n.Loops
	}
	for _, child := range n.Children {
		rows += child.historyRowsScanned()
	}
	return rows
}
