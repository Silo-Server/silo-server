package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A scan that adds or removes a library's titles refreshes the stored count of
// each smart collection drawing from that library, including one drawing from
// every library, and leaves the others alone (#3697).
func TestSmartCountRefreshFollowsScannedLibraryDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	prefix := fmt.Sprintf("smart-count-scan-%d", time.Now().UnixNano())
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}

	var scanned, other int
	for i, target := range []*int{&scanned, &other} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, fmt.Sprintf("%s-%d", prefix, i)).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,password_hash,role) VALUES($1,'hash','user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO user_profiles(user_id,id,name,is_primary) VALUES($1,'parent','Parent',true),($1,'kid','Kid',false)`, userID)
	repo := NewLibraryCollectionRepository(pool)
	ids := map[string]string{}
	defer func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id=$1`, userID)
		for _, id := range ids {
			_ = repo.Delete(cleanup, id)
			_, _ = pool.Exec(cleanup, `DELETE FROM library_collection_revisions WHERE collection_id=$1`, id)
		}
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id=ANY($1)`, []int{scanned, other})
	}()
	for name, query := range map[string]string{
		"scanned": fmt.Sprintf(`{"library_ids":[%d],"media_scope":"movie","match":"all","groups":[]}`, scanned),
		"other":   fmt.Sprintf(`{"library_ids":[%d],"media_scope":"movie","match":"all","groups":[]}`, other),
		"every":   `{"media_scope":"movie","match":"all","groups":[]}`,
	} {
		c, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: scanned, Slug: prefix + "-" + name, Title: name, CollectionType: "smart", Visibility: "visible", QueryDefinition: json.RawMessage(query)})
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = c.ID
	}
	// Allow only "scanned" for a profile so refresh materializes its members and
	// leaves unallowed smart collections out of library_collection_smart_members.
	exec(`INSERT INTO profile_server_collection_allowances(user_id,profile_id,collection_id) VALUES($1,'kid',$2)`, userID, ids["scanned"])
	// -1 marks a count the refresh has not written.
	for _, id := range ids {
		exec(`UPDATE library_collections SET item_count_cached=-1 WHERE id=$1`, id)
	}
	counts := func() map[string]int {
		t.Helper()
		got := map[string]int{}
		for name, id := range ids {
			var n int
			if err := pool.QueryRow(ctx, `SELECT item_count_cached FROM library_collections WHERE id=$1`, id).Scan(&n); err != nil {
				t.Fatal(err)
			}
			got[name] = n
		}
		return got
	}

	// The refresh also recounts other tests' smart collections that draw from
	// every library, and one of them may hold a rule that cannot be counted, so
	// the error total is not this test's to check: the counts below are.
	refresher := &SmartCountRefresher{Pool: pool, Executor: &QueryExecutor{Pool: pool}}
	added := prefix + "-added"
	exec(`INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'movie',$1,'released','{}')`, added)
	exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, added, scanned)
	smartMemberCount := func(collectionID string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM library_collection_smart_members sm
			JOIN library_collections lc ON lc.id = sm.collection_id
			WHERE sm.collection_id = $1 AND sm.rule_generation = lc.smart_rule_generation`, collectionID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// While counting rests, a scan still updates what restricted profiles may see.
	refresher.RefreshLibraries(ctx, []int{scanned}, false)
	if n, got := smartMemberCount(ids["scanned"]), counts(); n != 1 || got["scanned"] != -1 {
		t.Fatalf("refresh without counts: %d members and a count of %d, want 1 member and no count (-1)", n, got["scanned"])
	}
	refresher.RefreshLibraries(ctx, []int{scanned}, true)
	if got := counts(); got["scanned"] != 1 || got["every"] < 1 || got["other"] != -1 {
		t.Fatalf("after adding a title, counts are %v; want scanned 1, every at least 1, other untouched (-1)", got)
	}
	if smartMemberCount(ids["scanned"]) != 1 || smartMemberCount(ids["every"]) != 0 || smartMemberCount(ids["other"]) != 0 {
		t.Fatalf("smart member counts = scanned:%d every:%d other:%d, want 1/0/0",
			smartMemberCount(ids["scanned"]), smartMemberCount(ids["every"]), smartMemberCount(ids["other"]))
	}

	// A guarded SERIALIZABLE rule edit advances smart_rule_generation so older
	// materialized rows (even rows from generation 0) immediately stop matching
	// reads, and RefreshSmartMembers populates only the new generation.
	var curRev int64
	if err := pool.QueryRow(ctx, `SELECT revision FROM library_collection_revisions WHERE collection_id=$1`, ids["scanned"]).Scan(&curRev); err != nil {
		t.Fatal(err)
	}
	oldDef := json.RawMessage(fmt.Sprintf(`{"library_ids":[%d],"media_scope":"movie","match":"all","groups":[]}`, scanned))
	narrowDef := json.RawMessage(fmt.Sprintf(`{"library_ids":[%d],"media_scope":"movie","match":"all","groups":[{"match":"all","rules":[{"field":"content_rating","op":"is","value":"G"}]}]}`, scanned))
	if err := repo.Update(ctx, UpdateLibraryCollectionInput{ID: ids["scanned"], ExpectedRevision: &curRev, QueryDefinition: narrowDef}); err != nil {
		t.Fatalf("guarded update of smart rule: %v", err)
	}
	if n := smartMemberCount(ids["scanned"]); n != 0 {
		t.Fatalf("effective smart member count immediately after guarded rule edit = %d, want 0 (fail closed)", n)
	}
	// Even if a stale row tagged with generation 0 existed (committed after a
	// SERIALIZABLE snapshot began), readers matching lc.smart_rule_generation
	// ignore it, and RefreshSmartMembers cleans it up.
	exec(`INSERT INTO library_collection_smart_members(collection_id,media_item_id,rule_generation) VALUES($1,$2,0) ON CONFLICT (collection_id,media_item_id) DO UPDATE SET rule_generation=0`, ids["scanned"], added)
	if n := smartMemberCount(ids["scanned"]); n != 0 {
		t.Fatalf("stale generation-0 row matched after guarded rule edit: got %d, want 0", n)
	}
	if err := refresher.RefreshSmartMembers(ctx, ids["scanned"]); err != nil {
		t.Fatalf("RefreshSmartMembers on narrowed rule: %v", err)
	}
	var rawRows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM library_collection_smart_members WHERE collection_id=$1`, ids["scanned"]).Scan(&rawRows); err != nil || rawRows != 0 {
		t.Fatalf("raw smart member rows after RefreshSmartMembers on narrowed rule = %d (%v), want 0", rawRows, err)
	}
	// Restore the original rule and refresh so the removal check below runs.
	if err := repo.Update(ctx, UpdateLibraryCollectionInput{ID: ids["scanned"], QueryDefinition: oldDef}); err != nil {
		t.Fatalf("restoring smart rule: %v", err)
	}
	if err := refresher.RefreshSmartMembers(ctx, ids["scanned"]); err != nil {
		t.Fatalf("RefreshSmartMembers: %v", err)
	}
	if n := smartMemberCount(ids["scanned"]); n != 1 {
		t.Fatalf("smart member count after RefreshSmartMembers = %d, want 1", n)
	}

	exec(`DELETE FROM media_item_libraries WHERE content_id=$1`, added)
	refresher.RefreshLibraries(ctx, []int{scanned}, false)
	if n, got := smartMemberCount(ids["scanned"]), counts(); n != 0 || got["scanned"] != 1 {
		t.Fatalf("refresh without counts after a removal: %d members and a count of %d, want no member and the old count of 1", n, got["scanned"])
	}
	refresher.RefreshLibraries(ctx, []int{scanned}, true)
	if got := counts(); got["scanned"] != 0 || got["other"] != -1 {
		t.Fatalf("after removing the title, counts are %v; want scanned 0, other untouched (-1)", got)
	}
	if smartMemberCount(ids["scanned"]) != 0 {
		t.Fatalf("smart member count after removal = %d, want 0", smartMemberCount(ids["scanned"]))
	}

	// A recount that finds the same number leaves the revision, and so open
	// cursors and editor saves, alone.
	revision := func() int64 {
		t.Helper()
		var v int64
		if err := pool.QueryRow(ctx, `SELECT revision FROM library_collection_revisions WHERE collection_id=$1`, ids["scanned"]).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := revision()
	refresher.RefreshLibraries(ctx, []int{scanned}, true)
	if after := revision(); after != before {
		t.Fatalf("a recount with no change moved the collection revision from %d to %d", before, after)
	}
}
