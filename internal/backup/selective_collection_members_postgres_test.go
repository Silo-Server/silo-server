package backup

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A section's own collection carries its episode and season members too:
// the preview counts the ones missing here, and the restore adds them back.
func TestManagedSectionRestoresEpisodeAndSeasonMembersDB(t *testing.T) {
	f := newSelectiveFixture(t)
	ctx, pool := t.Context(), f.pool
	wirePageTargets(f, new(bool), &[]string{})
	s := seedPages(t, f)
	series, season, episode := "bkpg-"+s.suffix+"-series", "bkpg-"+s.suffix+"-s1", "bkpg-"+s.suffix+"-s1e1"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
	})
	dbExec(t, pool, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Show')`, series)
	dbExec(t, pool, `INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 1)`, season, series)
	dbExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		VALUES ($1, $2, $3, 1, 1, 'One')`, episode, series, season)
	dbExec(t, pool, `INSERT INTO library_collection_items (collection_id, episode_id, position) VALUES ($1, $2, 10)`, s.managedCollection, episode)
	dbExec(t, pool, `INSERT INTO library_collection_items (collection_id, season_id, position) VALUES ($1, $2, 11)`, s.managedCollection, season)
	source, err := backupUnderLock(t, f.svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := catalog.AllowCollectionMemberDeletes(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM library_collection_items WHERE collection_id = $1 AND member_id = ANY($2)`,
		s.managedCollection, []string{episode, season}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	preview, err := f.svc.Preview(ctx, source.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	// Version 9 readers treat every member as a title and would silently
	// drop the episode and season instead of refusing the newer set.
	if preview.FormatVersion < 10 {
		t.Fatalf("restore set with episode and season members is readable by version 9: format %d", preview.FormatVersion)
	}
	id := homeSectionItemID(s.managed)
	got := previewItem(t, preview, SectionHomeSections, id)
	var wire struct {
		MissingCollectionItems int `json:"missing_collection_items"`
	}
	if raw, err := json.Marshal(got.HomeSection); err != nil || json.Unmarshal(raw, &wire) != nil || wire.MissingCollectionItems != 2 {
		t.Fatalf("section whose collection lost its episode and season = %+v %+v, want 2 missing", got, wire)
	}
	report := f.restoreRequest(t, RestoreRequest{BackupID: source.ID, Digest: preview.Digest, Selection: map[string][]string{SectionHomeSections: {id}}})
	if got := reportItem(t, report, SectionHomeSections, id); got.Outcome != OutcomeRestored {
		t.Fatalf("restoring it = %+v", got)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM library_collection_items WHERE collection_id = $1 AND member_id = ANY($2)`,
		s.managedCollection, []string{episode, season}); n != 2 {
		t.Fatalf("restored collection holds %d of the episode and season, want 2", n)
	}
}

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
