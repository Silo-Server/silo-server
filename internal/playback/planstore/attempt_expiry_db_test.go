package planstore

import (
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// TestAttemptByPlaybackAttemptIDExpiresByTheDatabaseClockDB pins what the
// Watch Companion's attempt binding relies on: a node never compares an
// attempt's expiry with its own clock, because the read itself finds only an
// attempt the database's clock still counts as live. The row's expiry is moved
// on the database's clock, so the node's clock cannot decide either way.
func TestAttemptByPlaybackAttemptIDExpiresByTheDatabaseClockDB(t *testing.T) {
	ctx, pool, store, session := newLifecycleAttemptDB(t)
	var attempt string
	if err := pool.QueryRow(ctx, `SELECT playback_attempt_id FROM playback_v3_attempts WHERE session_id = $1`, session).Scan(&attempt); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		expires string
		found   bool
	}{
		{"expired a second ago by the database", "NOW() - interval '1 second'", false},
		{"live for another hour by the database", "NOW() + interval '1 hour'", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET expires_at = `+tc.expires+` WHERE session_id = $1`, session); err != nil {
				t.Fatal(err)
			}
			rec, err := store.GetAttemptByPlaybackAttemptID(ctx, attempt)
			switch {
			case tc.found && (err != nil || rec == nil):
				t.Fatalf("a live attempt read = %v, %v; want the attempt", rec, err)
			case !tc.found && !errors.Is(err, playback.ErrSessionNotFound):
				t.Fatalf("an expired attempt read = %v, %v; want ErrSessionNotFound", rec, err)
			}
		})
	}
}
