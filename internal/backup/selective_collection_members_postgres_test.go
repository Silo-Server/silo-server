package backup

import (
	"context"
	"testing"
)

// A collection's episode and season members are as restorable as its
// titles: the plan finds them on this server, so a restore adds them rather
// than counting them unknown.
func TestCollectionPlanFindsEpisodeAndSeasonMembersDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	prefix := "bk-members-" + randomHex(t, 4)
	series, season, episode := prefix+"-series", prefix+"-s1", prefix+"-s1e1"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Show')`, []any{series}},
		{`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 1)`, []any{season, series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 1, 'One')`, []any{episode, series, season}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	known, err := existingCollectionMembers(ctx, pool, []string{series, season, episode, prefix + "-gone"})
	if err != nil {
		t.Fatal(err)
	}
	if len(known) != 3 || !known[series] || !known[season] || !known[episode] {
		t.Fatalf("known members = %v, want the series, season and episode", known)
	}
}
