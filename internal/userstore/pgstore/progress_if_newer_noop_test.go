package pgstore

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A history import replays every record on each run, so most of its
// SetProgressIfNewer calls carry a play no newer than the stored one. Such a
// call must leave the row alone: no update, no row lock (which would show as a
// new xmax), and no synced_seq stamp from the trigger.
func TestSetProgressIfNewerLeavesTheRowAloneWhenNotNewerDB(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	userID := seedTestUser(t, pool, "progress-if-newer-noop")
	store := newStore(pool, userID)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}

	played := time.Date(2026, 3, 1, 20, 0, 0, 0, time.UTC)
	wrote, err := store.SetProgressIfNewer(ctx, "p1", "movie-1", 1200, 7200, false, played)
	if err != nil || !wrote {
		t.Fatalf("first write = %v, %v; want written", wrote, err)
	}

	type rowState struct {
		xmax     string
		seq      int64
		position float64
	}
	read := func() rowState {
		t.Helper()
		var st rowState
		if err := pool.QueryRow(ctx, `
			SELECT xmax::text, synced_seq, position_seconds FROM user_watch_progress
			WHERE user_id = $1 AND profile_id = 'p1' AND media_item_id = 'movie-1'`, userID,
		).Scan(&st.xmax, &st.seq, &st.position); err != nil {
			t.Fatalf("read progress row: %v", err)
		}
		return st
	}
	before := read()

	for _, at := range []time.Time{played, played.Add(-time.Hour)} {
		wrote, err := store.SetProgressIfNewer(ctx, "p1", "movie-1", 300, 7200, false, at)
		if err != nil || wrote {
			t.Fatalf("write at %v = %v, %v; want not written", at, wrote, err)
		}
		if after := read(); after != before {
			t.Fatalf("write at %v changed the row from %+v to %+v, want it untouched", at, before, after)
		}
	}

	wrote, err = store.SetProgressIfNewer(ctx, "p1", "movie-1", 3600, 7200, false, played.Add(time.Hour))
	if err != nil || !wrote {
		t.Fatalf("newer write = %v, %v; want written", wrote, err)
	}
	if after := read(); after.position != 3600 || after.seq <= before.seq {
		t.Fatalf("newer write left %+v, want position 3600 and a later synced_seq than %d", after, before.seq)
	}
}
