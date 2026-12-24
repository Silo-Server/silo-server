package reattribute

import (
	"fmt"
	"testing"
	"time"
)

// seriesChoices are the tables with what a profile last chose for a series, and
// a column of each to tell two choices apart.
var seriesChoices = map[string]string{
	"user_audio_preferences":           "audio_language",
	"user_subtitle_preferences":        "subtitle_language",
	"user_series_playback_preferences": "resolution",
}

// A profile rated and dismissed both titles of a merge. What it did last is
// what it meant, whichever title it did it to.
func TestMergeKeepsNewestChoicesDB(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	older := time.Now().Add(-time.Hour)
	for name, newestOnSource := range map[string]bool{"source": true, "target": false} {
		from, to := fmt.Sprintf("newest-from-%s-%d", name, env.suffix), fmt.Sprintf("newest-to-%s-%d", name, env.suffix)
		sourceAt, targetAt := older, older.Add(-time.Hour)
		want := 9
		if !newestOnSource {
			sourceAt, targetAt, want = targetAt, sourceAt, 3
		}
		for _, row := range []struct {
			id     string
			rating int
			at     time.Time
		}{{from, 9, sourceAt}, {to, 3, targetAt}} {
			if _, err := env.pool.Exec(ctx, `INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating, rated_at) VALUES ($1, $2, $3, $4, $5)`,
				env.userID, env.profileID, row.id, row.rating, row.at); err != nil {
				t.Fatal(err)
			}
			if _, err := env.pool.Exec(ctx, `INSERT INTO user_home_item_dismissals (user_id, profile_id, surface, media_item_id, dismissed_at) VALUES ($1, $2, 'continue_watching', $3, $4)`,
				env.userID, env.profileID, row.id, row.at); err != nil {
				t.Fatal(err)
			}
			for table, choice := range seriesChoices {
				if _, err := env.pool.Exec(ctx, `INSERT INTO `+table+` (user_id, profile_id, series_id, `+choice+`, updated_at) VALUES ($1, $2, $3, $4, $5)`,
					env.userID, env.profileID, row.id, fmt.Sprint(row.rating), row.at); err != nil {
					t.Fatal(err)
				}
			}
		}
		tx, err := env.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Run(ctx, tx, Options{FromContentID: from, ToContentID: to, WholeItem: true}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var rating int
		var dismissedAt time.Time
		if err := env.pool.QueryRow(ctx, `SELECT r.rating, d.dismissed_at FROM user_ratings r JOIN user_home_item_dismissals d USING (user_id, profile_id, media_item_id)
			WHERE r.user_id = $1 AND r.media_item_id = $2`, env.userID, to).Scan(&rating, &dismissedAt); err != nil {
			t.Fatal(err)
		}
		if rating != want || !dismissedAt.Equal(older.Truncate(time.Microsecond)) {
			t.Errorf("newest on the %s: rating %d dismissed at %v, want %d at %v", name, rating, dismissedAt, want, older)
		}
		for table, choice := range seriesChoices {
			var got string
			if err := env.pool.QueryRow(ctx, `SELECT `+choice+` FROM `+table+` WHERE user_id = $1 AND series_id = $2`, env.userID, to).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != fmt.Sprint(want) {
				t.Errorf("newest on the %s: %s = %s, want %d", name, table, got, want)
			}
		}
	}
}
