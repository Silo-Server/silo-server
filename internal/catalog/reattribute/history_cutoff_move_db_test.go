package reattribute

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// TestMovedHistoryKeepsItsCutoffsDB checks that history moving to another item
// takes the profile's history cutoffs with it. A mark unwatched keeps plays in
// history, so a play that moves without its cutoff would count as watched on
// the destination.
func TestMovedHistoryKeepsItsCutoffsDB(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	older := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	unmarked := older.Add(24 * time.Hour)
	tx, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// read answers an item's watched-state cutoff and its history-listing
	// cutoff, nil when nothing was removed from history.
	read := func(t *testing.T, item string) (hidden time.Time, removed *time.Time) {
		t.Helper()
		if err := tx.QueryRow(ctx, `
			SELECT hidden_before, NULLIF(COALESCE(removed_before, hidden_before), '-infinity')
			FROM user_history_hidden_items
			WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
			env.userID, env.profileID, item).Scan(&hidden, &removed); err != nil {
			t.Fatalf("cutoffs of %s: %v", item, err)
		}
		return hidden, removed
	}

	t.Run("merge", func(t *testing.T) {
		from := fmt.Sprintf("reattr-cutoff-from-%d", env.suffix)
		to := fmt.Sprintf("reattr-cutoff-to-%d", env.suffix)
		// The destination's own row predates removed_before (NULL); the
		// source was unmarked later.
		if _, err := tx.Exec(ctx, `
			INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, removed_before, updated_at)
			VALUES ($1, $2, $3, $5, NULL, $5), ($1, $2, $4, $6, '-infinity', $6)`,
			env.userID, env.profileID, to, from, older, unmarked); err != nil {
			t.Fatal(err)
		}
		var report Report
		if err := movePairs(ctx, tx, []IDPair{{From: from, To: to}}, &report); err != nil {
			t.Fatal(err)
		}
		// A raised cutoff changes what the profile has watched, so the
		// merge refreshes its recommendations.
		if !report.MovedUserState() {
			t.Fatal("a merge that raised the destination's cutoff reported no user-state change")
		}
		hidden, removed := read(t, to)
		if !hidden.Equal(unmarked) || removed == nil || !removed.Equal(older) {
			t.Fatalf("destination cutoffs = %s, %v; want the source's unmark %s and its own removal %s", hidden, removed, unmarked, older)
		}
	})

	t.Run("evidence split", func(t *testing.T) {
		from := fmt.Sprintf("reattr-cutoff-split-from-%d", env.suffix)
		to := fmt.Sprintf("reattr-cutoff-split-to-%d", env.suffix)
		const movedFile = 501
		if _, err := tx.Exec(ctx, `
			INSERT INTO admin_playback_history (session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at)
			VALUES ($1, $2, $3, $4, $5, 'direct_play', $6, $6)`,
			fmt.Sprintf("reattr-cutoff-session-%d", env.suffix), env.userID, env.profileID, from, movedFile, older); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed)
			VALUES (gen_random_uuid()::text, $1, $2, $3, $4, true)`,
			env.userID, env.profileID, from, older); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, removed_before, updated_at)
			VALUES ($1, $2, $3, $4, '-infinity', $4)`,
			env.userID, env.profileID, from, unmarked); err != nil {
			t.Fatal(err)
		}
		var report Report
		opts := Options{FromContentID: from, ToContentID: to, MovedFileIDs: []int{movedFile}, Mode: HistoryModeEvidence}
		if err := moveHistorySubset(ctx, tx, opts, &report); err != nil {
			t.Fatal(err)
		}
		if report.HistoryMoved != 1 || report.IntentMoved != 1 {
			t.Fatalf("history moved = %d, cutoffs carried = %d; want 1 and 1", report.HistoryMoved, report.IntentMoved)
		}
		if hidden, _ := read(t, to); !hidden.Equal(unmarked) {
			t.Fatalf("destination watched-state cutoff = %s, want %s", hidden, unmarked)
		}
		if hidden, _ := read(t, from); !hidden.Equal(unmarked) {
			t.Fatalf("source watched-state cutoff = %s, want it kept at %s", hidden, unmarked)
		}
	})
	t.Run("removed play stays private across a split and a merge", func(t *testing.T) {
		from := fmt.Sprintf("reattr-removed-%d", env.suffix)
		split, merged := from+"-split", from+"-merged"
		// The original play was removed. A later play was only unmarked.
		if _, err := tx.Exec(ctx, `
			INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, removed_before)
			VALUES ($1, $2, $3, $5, $4), ($1, $2, $6, $4, '-infinity')`,
			env.userID, env.profileID, from, older, unmarked, merged); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO admin_playback_history (session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at)
			VALUES ($3, $1, $2, $3, 1, 'direct_play', $5, $5),
			       ($3 || '-later', $1, $2, $3, 1, 'direct_play', $6, $6),
			       ($4, $1, $2, $4, 2, 'direct_play', $5, $5)`,
			env.userID, env.profileID, from, merged, older, unmarked); err != nil {
			t.Fatal(err)
		}
		if _, err := Run(ctx, tx, Options{FromContentID: from, ToContentID: split, MovedFileIDs: []int{1}}); err != nil {
			t.Fatal(err)
		}
		if _, err := Run(ctx, tx, Options{FromContentID: split, ToContentID: merged, WholeItem: true}); err != nil {
			t.Fatal(err)
		}
		var all, removed int
		var original bool
		if err := tx.QueryRow(ctx, `
			SELECT count(*), count(*) FILTER (WHERE history_removed), bool_or(history_removed AND session_id = $2)
			FROM admin_playback_history WHERE media_item_id = $1`, merged, from).Scan(&all, &removed, &original); err != nil {
			t.Fatal(err)
		}
		if all != 3 || removed != 1 || !original {
			t.Fatalf("got %d plays, %d removed, original removed %v; want all 3 plays and only the original removed", all, removed, original)
		}
	})
	episode := fmt.Sprintf("reattr-episode-%d", env.suffix)
	for _, move := range []struct {
		name string
		opts Options
	}{
		{"evidence", Options{Mode: HistoryModeEvidence, MovedFileIDs: []int{1}}},
		{"move all", Options{Mode: HistoryModeMoveAll, MovedFileIDs: []int{1}}},
		{"keep", Options{Mode: HistoryModeKeep, MovedFileIDs: []int{1}}},
		{"merge", Options{WholeItem: true}},
		{"series and episode", Options{WholeItem: true, EpisodePairs: []IDPair{{From: episode, To: episode + "-target"}}}},
	} {
		t.Run("overlap "+move.name, func(t *testing.T) {
			opts := move.opts
			opts.FromContentID = fmt.Sprintf("reattr-remove-%s-%d", move.name, env.suffix)
			opts.ToContentID = opts.FromContentID + "-target"
			testMoveDuringRemoval(t, env, opts)
			if opts.Mode != HistoryModeKeep {
				if hidden, removed := read(t, opts.ToContentID); hidden.IsZero() || removed != nil {
					t.Fatalf("destination cutoffs = %v, %v; want the watched-state cutoff and no listing cutoff", hidden, removed)
				}
			}
		})
	}
}

// A removal marks sessions in ID order before deleting personal history.
// Insert them in reverse order, then start the move after marking the first.
func testMoveDuringRemoval(t *testing.T, env *testEnv, opts Options) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	from, to := opts.FromContentID, opts.ToContentID
	first, target := from, to
	if len(opts.EpisodePairs) > 0 {
		first, target = opts.EpisodePairs[0].From, opts.EpisodePairs[0].To
	}
	if _, err := env.pool.Exec(ctx, `
		WITH play AS (
			INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed)
			VALUES ($3, $1, $2, $3, now(), true)
		)
		INSERT INTO admin_playback_history (session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at)
		VALUES ($3 || '-second', $1, $2, $3, 1, 'direct_play', now(), now()),
		       ($3, $1, $2, $5, 1, 'direct_play', now() - interval '1 hour', now() - interval '1 hour'),
		       ($4, $1, $2, $4, 2, 'direct_play', now(), now())`, env.userID, env.profileID, from, to, first); err != nil {
		t.Fatal(err)
	}
	remove, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remove.Rollback(context.Background()) }()
	if _, err := remove.Exec(ctx, `UPDATE admin_playback_history SET history_removed = true WHERE session_id = $1`, from); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- pgx.BeginFunc(ctx, env.pool, func(tx pgx.Tx) error {
			_, err := Run(ctx, tx, opts)
			return err
		})
	}()
	for waiting := false; !waiting; {
		if err := env.pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
				AND $1 = ANY(pg_blocking_pids(pid)))`, remove.Conn().PgConn().PID()).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("move finished before the removal committed: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := remove.Exec(ctx, `
		WITH marked AS (
			UPDATE admin_playback_history SET history_removed = true WHERE session_id = $3 || '-second'
		)
		INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, removed_before)
		VALUES ($1, $2, $3, now(), now())`, env.userID, env.profileID, from); err != nil {
		t.Fatal(err)
	}
	deleted, err := remove.Exec(ctx, `DELETE FROM user_watch_history
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`, env.userID, env.profileID, from)
	if err != nil || deleted.RowsAffected() != 1 {
		t.Fatalf("removed %d plays, %v; want 1", deleted.RowsAffected(), err)
	}
	if err := remove.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var correct bool
	if err := env.pool.QueryRow(ctx, `SELECT count(*) = 3 AND bool_and(history_removed = (session_id <> $1))
		FROM admin_playback_history WHERE media_item_id IN ($1, $2)`, to, target).Scan(&correct); err != nil || !correct {
		t.Fatalf("want only the two moved sessions removed at %s: %v", to, err)
	}
}
