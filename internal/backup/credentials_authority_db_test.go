package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type serverCollectionAuthFixture struct {
	prefix                     string
	libA, libB, userID         int
	syncedID, smartID, movedID string
	hiddenID, maskedMovie      string
}

func setupServerCollectionAuthFixture(t *testing.T, ctx context.Context, tx pgx.Tx) serverCollectionAuthFixture {
	t.Helper()
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %s: %v", sql, err)
		}
	}
	f := serverCollectionAuthFixture{prefix: fmt.Sprintf("auth-sc-%d", time.Now().UnixNano())}
	for i, target := range []*int{&f.libA, &f.libB} {
		if err := tx.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, fmt.Sprintf("%s-%d", f.prefix, i)).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, `INSERT INTO users(username,password_hash,role,library_ids) VALUES($1,'hash','user',$2) RETURNING id`, f.prefix, []int{f.libA}).Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	mustExec(`INSERT INTO user_profiles(user_id,id,name,is_primary,max_content_rating) VALUES($1,'parent','Parent',true,''),($1,'kid','Kid',false,'PG')`, f.userID)

	create := func(in catalog.CreateLibraryCollectionInput) string {
		t.Helper()
		id, err := catalog.CreateLibraryCollectionInTx(ctx, tx, in)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	f.syncedID = create(catalog.CreateLibraryCollectionInput{
		LibraryID: f.libA, LibraryIDs: []int{f.libA}, Slug: f.prefix + "-synced", Title: "Synced",
		CollectionType: "mdblist", Visibility: "visible", SourceURL: "https://mdblist.com/lists/narrow",
	})
	smartQuery := json.RawMessage(fmt.Sprintf(`{"library_ids":[%d],"media_scope":"movie","match":"all","groups":[{"match":"all","rules":[{"field":"content_rating","op":"is","value":"R"}]}]}`, f.libA))
	f.smartID = create(catalog.CreateLibraryCollectionInput{
		LibraryID: f.libA, LibraryIDs: []int{f.libA}, Slug: f.prefix + "-smart", Title: "Smart",
		CollectionType: "smart", Visibility: "visible", QueryDefinition: smartQuery,
	})
	f.movedID = create(catalog.CreateLibraryCollectionInput{
		LibraryID: f.libB, LibraryIDs: []int{f.libB}, Slug: f.prefix + "-moved", Title: "Moved",
		CollectionType: "manual", Visibility: "visible",
	})
	f.hiddenID = create(catalog.CreateLibraryCollectionInput{
		LibraryID: f.libA, LibraryIDs: []int{f.libA}, Slug: f.prefix + "-hidden", Title: "Hidden",
		CollectionType: "manual", Visibility: "hidden",
	})
	f.maskedMovie = f.prefix + "-masked-r"
	mustExec(`INSERT INTO media_items(content_id,type,title,status,genres,content_rating,content_rating_age) VALUES($1,'movie',$1,'released','{}','R',18)`, f.maskedMovie)
	mustExec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, f.maskedMovie, f.libB)
	mustExec(`INSERT INTO library_collection_items(collection_id,media_item_id,position) VALUES($1,$2,0)`, f.hiddenID, f.maskedMovie)
	for _, id := range []string{f.syncedID, f.smartID, f.movedID, f.hiddenID} {
		mustExec(`INSERT INTO profile_server_collection_allowances(user_id,profile_id,collection_id) VALUES($1,'kid',$2)`, f.userID, id)
	}
	return f
}

// TestServerCollectionAuthorityDB verifies that readAuthority + widerThan catch
// every server-collection widening on a full restore: a changed external sync
// source or type, a stale library_collection_smart_members cache whose query
// matches an R-rated title in the restored catalog, a dormant hidden collection
// holding the same title, and a collection moved out of the account's libraries
// on live that was still reachable in the backup.
func TestServerCollectionAuthorityDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %s: %v", sql, err)
		}
	}
	f := setupServerCollectionAuthFixture(t, ctx, tx)
	readOne := func(label string) accountAuthority {
		t.Helper()
		m, err := readAuthority(ctx, tx, []int{f.userID})
		if err != nil {
			t.Fatalf("readAuthority(%s): %v", label, err)
		}
		return m[f.userID]
	}

	live := readOne("live")
	if same := readOne("same"); same.widerThan(live) {
		t.Fatal("identical authority reported widerThan=true")
	}

	// 1. Synced source URL changed in restored backup (same empty item list).
	mustExec(`UPDATE library_collections SET source_url = 'https://mdblist.com/lists/wider' WHERE id = $1`, f.syncedID)
	if restored := readOne("synced-source"); !restored.widerThan(live) {
		t.Fatal("restored synced collection with different source_url was not flagged widerThan live")
	}
	mustExec(`UPDATE library_collections SET source_url = 'https://mdblist.com/lists/narrow' WHERE id = $1`, f.syncedID)

	// 2. Backup captured a new R movie matching the unchanged smart rule before
	// library_collection_smart_members refreshed.
	staleMovie := f.prefix + "-r-movie"
	mustExec(`INSERT INTO media_items(content_id,type,title,status,genres,content_rating,content_rating_age) VALUES($1,'movie',$1,'released','{}','R',18)`, staleMovie)
	mustExec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, staleMovie, f.libA)
	if restored := readOne("stale-smart-cache"); !restored.widerThan(live) {
		t.Fatal("restored catalog with unmaterialized smart-collection match was not flagged widerThan live")
	}
	mustExec(`DELETE FROM media_items WHERE content_id = $1`, staleMovie)

	// 3. A dormant hidden collection already holding maskedMovie must NOT mask
	// maskedMovie newly matching the visible smart collection in the backup.
	mustExec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, f.maskedMovie, f.libA)
	if restored := readOne("dormant-masked-smart"); !restored.widerThan(live) {
		t.Fatal("hidden allowed collection masked a new visible smart-collection match in backup")
	}
	mustExec(`DELETE FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`, f.maskedMovie, f.libA)

	// 4. A dormant hidden collection already holding maskedMovie must NOT mask
	// maskedMovie being added to another allowed manual server collection
	// (movedID is outside account's libA so resolved allowedTitles stays equal).
	mustExec(`INSERT INTO library_collection_items(collection_id,media_item_id,position) VALUES($1,$2,0)`, f.movedID, f.maskedMovie)
	if restored := readOne("dormant-masked-manual"); !restored.widerThan(live) {
		t.Fatal("hidden allowed collection masked a new manual server collection member in backup")
	}
	mustExec(`DELETE FROM library_collection_items WHERE collection_id = $1 AND media_item_id = $2`, f.movedID, f.maskedMovie)

	// 5. Collection moved out of account's libraries on live (libB) was still
	// reachable in the backup (libA).
	mustExec(`DELETE FROM library_collection_libraries WHERE collection_id = $1`, f.movedID)
	mustExec(`INSERT INTO library_collection_libraries(collection_id,library_id) VALUES($1,$2)`, f.movedID, f.libA)
	mustExec(`UPDATE library_collections SET library_id = $2 WHERE id = $1`, f.movedID, f.libA)
	if restored := readOne("reachable-in-backup"); !restored.widerThan(live) {
		t.Fatal("restored collection reachable by account (moved away on live) was not flagged widerThan live")
	}

	// 6. An unevaluable smart rule fails closed even when identical on both sides.
	mustExec(`UPDATE library_collections SET query_definition = '{"match":"invalid_op","groups":[]}'::jsonb WHERE id = $1`, f.smartID)
	brokenLive := readOne("broken-smart-live")
	if brokenRestored := readOne("broken-smart-restored"); !brokenRestored.widerThan(brokenLive) {
		t.Fatal("identical unevaluable smart collection on both sides was not flagged widerThan")
	}
}

// An allowed server collection can hold episode and season members, whose
// media_item_id is NULL. readAuthority reads them by their member ID, so a
// backup that adds one to an allowed collection counts as wider.
func TestServerCollectionAuthorityReadsEpisodeMembersDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	f := setupServerCollectionAuthFixture(t, ctx, tx)
	series, season, episode := f.prefix+"-series", f.prefix+"-s1", f.prefix+"-s1e1"
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Show')`, []any{series}},
		{`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 1)`, []any{season, series}},
		{`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 1, 'One')`, []any{episode, series, season}},
	} {
		if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	live, err := readAuthority(ctx, tx, []int{f.userID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO library_collection_items (collection_id, episode_id, position) VALUES ($1, $2, 0)`, f.syncedID, episode); err != nil {
		t.Fatal(err)
	}
	restored, err := readAuthority(ctx, tx, []int{f.userID})
	if err != nil {
		t.Fatalf("readAuthority with an episode member: %v", err)
	}
	if !restored[f.userID].widerThan(live[f.userID]) {
		t.Fatal("an episode added to an allowed server collection was not flagged widerThan live")
	}

	// A backup from before collections held episodes has no member_id.
	if err := catalog.AllowCollectionMemberDeletes(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM library_collection_items WHERE episode_id = $1`, episode); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE library_collection_items DROP COLUMN member_id CASCADE`); err != nil {
		t.Fatal(err)
	}
	if _, err := readAuthority(ctx, tx, []int{f.userID}); err != nil {
		t.Fatalf("readAuthority on a backup without member_id: %v", err)
	}
}
