package reattribute

import (
	"context"
	"fmt"
	"testing"
)

// TestMovePairsCollectionEpisodeMembersDB checks a series merge's episode
// pairs against an MDBList collection's episode members. A pair onto an
// existing target episode moves the member. A pair onto an ID the target
// series composes for an episode it has not scanned yet leaves the member on
// its source episode instead of failing the whole move: collection members
// reference real episodes, and the next sync picks the episode up again.
func TestMovePairsCollectionEpisodeMembersDB(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	from := fmt.Sprintf("reattr-coll-from-%d", env.suffix)
	to := fmt.Sprintf("reattr-coll-to-%d", env.suffix)
	paired, kept, future := from+"-s1e1", to+"-s1e1", to+"-s1e2"
	unpaired := from + "-s1e2"

	var folder int
	if err := env.pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("reattr-coll-%d", env.suffix)).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	collectionID := fmt.Sprintf("reattr-coll-%d", env.suffix)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = env.pool.Exec(bg, `DELETE FROM library_collections WHERE id = $1`, collectionID)
		_, _ = env.pool.Exec(bg, `DELETE FROM episodes WHERE series_id = ANY($1)`, []string{from, to})
		_, _ = env.pool.Exec(bg, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{from, to})
		_, _ = env.pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	if _, err := env.pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'From'), ($2, 'series', 'To')`,
		from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1, $3, 1, 1, 'A'), ($2, $3, 1, 2, 'B'), ($4, $5, 1, 1, 'A')`,
		paired, unpaired, from, kept, to); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO library_collections (id, library_id, slug, title, collection_type)
		VALUES ($1, $2, $1, 'Episodes', 'mdblist')`, collectionID, folder); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO library_collection_items (collection_id, episode_id, position, source_rank)
		VALUES ($1, $2, 0, 10), ($1, $3, 1, 20)`, collectionID, paired, unpaired); err != nil {
		t.Fatal(err)
	}

	tx, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := MovePairs(ctx, tx, []IDPair{{From: paired, To: kept}, {From: unpaired, To: future}}); err != nil {
		t.Fatalf("MovePairs = %v", err)
	}
	rows, err := tx.Query(ctx, `SELECT episode_id FROM library_collection_items WHERE collection_id = $1 ORDER BY position`, collectionID)
	if err != nil {
		t.Fatal(err)
	}
	var members []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		members = append(members, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(members) != 2 || members[0] != kept || members[1] != unpaired {
		t.Fatalf("collection members = %v, want [%s %s]", members, kept, unpaired)
	}
}
