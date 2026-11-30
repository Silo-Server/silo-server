package metadata

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// A rebind that keeps its matched source series releases the source's
// episode TMDB, TVDB and IMDb IDs, so the target's episode can store them
// (part of #4613). The IDs are unique across episodes.
func TestRebindKeptSourceReleasesEpisodeIDsPostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	suffix := uuid.NewString()
	source, target := "rebind-kept-source-"+suffix, "rebind-kept-target-"+suffix
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, target})
	})
	ids := []string{"tmdb-" + suffix, "tvdb-" + suffix, "tt" + suffix}
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, genres, status)
			VALUES ($1, 'series', 'Show', '{}'::text[], 'matched'), ($2, 'series', 'Show', '{}'::text[], 'matched')`, []any{source, target}},
		{`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 1), ($3, $4, 1)`,
			[]any{source + "-s1", source, target + "-s1", target}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, tmdb_id, tvdb_id, imdb_id)
			VALUES ($1, $2, $3, 1, 1, 'Pilot', $4, $5, $6)`, []any{source + "-e1", source, source + "-s1", ids[0], ids[1], ids[2]}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	// Process passes allowMatchedSource=false for a source it read as
	// provisional; one whose status turned matched since is kept.
	if err := identifyMoveService(pool).rebindItemOnto(ctx, source, target, false, false); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	var kept int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_items WHERE content_id = $1`, source).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if kept != 1 {
		t.Fatalf("source items left = %d, want the matched source kept", kept)
	}
	var tmdb, tvdb, imdb string
	if err := pool.QueryRow(ctx, `SELECT tmdb_id, tvdb_id, imdb_id FROM episodes WHERE content_id = $1`, source+"-e1").Scan(&tmdb, &tvdb, &imdb); err != nil {
		t.Fatal(err)
	}
	if tmdb != "" || tvdb != "" || imdb != "" {
		t.Fatalf("kept source episode IDs = %q %q %q, want them released", tmdb, tvdb, imdb)
	}
	// The episode upsert of the target, as a refresh writes it, can take them.
	if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, tmdb_id, tvdb_id, imdb_id)
		VALUES ($1, $2, $3, 1, 1, 'Pilot', $4, $5, $6)`, target+"-e1", target, target+"-s1", ids[0], ids[1], ids[2]); err != nil {
		t.Fatalf("target episode with the IDs: %v", err)
	}
}
