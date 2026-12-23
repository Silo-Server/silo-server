package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/database"
)

// TestViewerCollectionCountsStatementBudgetDB pins what counting server
// collections for a viewer costs: nothing for a viewer whose access narrows
// nothing, and otherwise one statement for every stored collection plus at
// most collectionCountConcurrency for the smart ones, and as many again to
// recount without the viewer's access the smart ones it can open nothing in,
// however many are listed.
func TestViewerCollectionCountsStatementBudgetDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	tracer := &statementCountTracer{}
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	prefix := fmt.Sprintf("viewer-count-budget-%d", time.Now().UnixNano())
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM library_collections WHERE slug LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id=$1`, library)
	})
	var members []string
	for i, age := range []int{7, 17} {
		id := fmt.Sprintf("%s-%d", prefix, i)
		members = append(members, id)
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,status,genres,content_rating,content_rating_age) VALUES($1,'movie',$1,'released','{}','x',$2)`, id, age); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, id, library); err != nil {
			t.Fatal(err)
		}
	}

	repo := NewLibraryCollectionRepository(pool)
	const storedCount, smartCount = 6, 9
	for i := range storedCount + smartCount {
		input := CreateLibraryCollectionInput{LibraryID: library, LibraryIDs: []int{library}, Slug: fmt.Sprintf("%s-%d", prefix, i), Title: prefix, CollectionType: "manual", Visibility: "visible"}
		if i >= storedCount {
			// Distinct definitions, so no two share a read.
			input.CollectionType = "smart"
			input.QueryDefinition = json.RawMessage(fmt.Sprintf(`{"media_scope":"movie","match":"all","groups":[],"limit":%d}`, 100+i))
		}
		c, err := repo.Create(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		if i < storedCount {
			for pos, id := range members {
				if err := repo.AddItem(ctx, c.ID, id, pos); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	// Read back as a listing reads them, with their stored counts.
	collections, err := repo.ListByLibrary(ctx, library, ListLibraryCollectionsOptions{})
	if err != nil || len(collections) != storedCount+smartCount {
		t.Fatalf("listed %d collections (%v), want %d", len(collections), err, storedCount+smartCount)
	}

	for _, tc := range []struct {
		name      string
		access    AccessFilter
		maxStmts  int64
		wantCount int
		wantHides bool
	}{
		{"unrestricted", AccessFilter{}, 0, -1, false},
		{"rating limited", AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}, 1 + collectionCountConcurrency, 1, false},
		{"every member hidden", AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "G"}}, 1 + 2*collectionCountConcurrency, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer.statements.Store(0)
			counts, err := repo.ViewerCollectionCounts(ctx, collections, tc.access)
			if err != nil {
				t.Fatal(err)
			}
			if got := tracer.statements.Load(); got > tc.maxStmts {
				t.Errorf("counting %d collections ran %d statements, want at most %d", len(collections), got, tc.maxStmts)
			}
			if tc.wantCount < 0 {
				if counts != nil {
					t.Errorf("counts = %v, want none", counts)
				}
				return
			}
			want := ViewerCollectionCount{Count: tc.wantCount, HidesMembers: tc.wantHides}
			for _, c := range collections {
				if got, ok := counts[c.ID]; !ok || got != want {
					t.Errorf("collection %s (%s) counts %+v, want %+v", c.ID, c.CollectionType, got, want)
				}
			}
		})
	}
}

// TestLibraryCollectionListCountsMembersOnceDB pins that a listing counts the
// members of every collection in one pass, and counts what a single
// collection's read does: members that are still in a library.
func TestLibraryCollectionListCountsMembersOnceDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("list-counts-%d", time.Now().UnixNano())
	var libraries [2]int
	for i := range libraries {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, fmt.Sprintf("%s-%d", prefix, i)).Scan(&libraries[i]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM library_collections WHERE slug LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = ANY($1)`, libraries[:])
	})
	repo := NewLibraryCollectionRepository(pool)
	// Two members are in a library, one of them in both, and one is in none.
	members := []string{prefix + "-both", prefix + "-one", prefix + "-none"}
	for i, id := range members {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', $1)`, id)
		for _, library := range libraries[:len(libraries)-i] {
			batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
		}
	}
	want := map[string]int{}
	for name, tc := range map[string]struct {
		libraries []int
		members   []string
		count     int
	}{
		"full":  {libraries[:], members, 2},
		"gone":  {libraries[:1], members[2:], 0},
		"empty": {libraries[:1], nil, 0},
	} {
		c, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: libraries[0], LibraryIDs: tc.libraries, Slug: prefix + "-" + name, Title: name, CollectionType: "manual", Visibility: "visible"})
		if err != nil {
			t.Fatal(err)
		}
		for pos, id := range tc.members {
			if err := repo.AddItem(ctx, c.ID, id, pos); err != nil {
				t.Fatal(err)
			}
		}
		want[c.ID] = tc.count
	}

	for name, library := range map[string]*int{"library": &libraries[0], "every library": nil} {
		listed, err := repo.ListAll(ctx, library, ListLibraryCollectionsOptions{})
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, c := range listed {
			count, ok := want[c.ID]
			if !ok {
				continue
			}
			found++
			single, err := repo.GetByID(ctx, c.ID)
			if err != nil || c.ItemCount != count || single.ItemCount != count {
				t.Errorf("%s: %s counts %d listed and %d read alone (%v), want %d", name, c.Title, c.ItemCount, single.ItemCount, err, count)
			}
		}
		if found != len(want) {
			t.Errorf("%s: listed %d of the %d collections", name, found, len(want))
		}

		query, args := listLibraryCollectionsSQL(library, ListLibraryCollectionsOptions{})
		var raw []byte
		if err := pool.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plan []struct{ Plan explainNode }
		if err := json.Unmarshal(raw, &plan); err != nil {
			t.Fatal(err)
		}
		if countsMembersPerRow(plan[0].Plan, false) {
			t.Errorf("%s: the listing counts members once per collection:\n%s", name, raw)
		}
	}
}

// countsMembersPerRow reports whether a correlated subplan of node reads the
// members.
func countsMembersPerRow(node explainNode, inSubPlan bool) bool {
	inSubPlan = inSubPlan || node.Parent == "SubPlan"
	if inSubPlan && node.Relation == "library_collection_items" {
		return true
	}
	return slices.ContainsFunc(node.Plans, func(child explainNode) bool { return countsMembersPerRow(child, inSubPlan) })
}

// TestLibraryCollectionListReadsOnlyShownMembersDB pins that a library with
// few collection members reads about that many, whatever other libraries and
// its own hidden and smart collections hold, and that no request leaves a
// named statement: its generic plan would read every library's members.
func TestLibraryCollectionListReadsOnlyShownMembersDB(t *testing.T) {
	ctx := t.Context()
	config := newBatchEquivTestPool(t).Config()
	config.MaxConns = 1 // the statement check below sees the listing's connection
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	prefix := fmt.Sprintf("shown-members-%d", time.Now().UnixNano())
	var library, other int
	for i, id := range []*int{&library, &other} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, fmt.Sprintf("%s-%d", prefix, i)).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM library_collections WHERE slug LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{library, other})
	})
	const titles = 5000
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title) SELECT $1 || n, 'movie', $1 FROM generate_series(1, $2::int) n`, prefix, titles)
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT content_id, $2 FROM media_items WHERE content_id LIKE $1`, prefix+"%", library)
	repo := NewLibraryCollectionRepository(pool)
	create := func(name, kind, visibility string, library, members int) {
		t.Helper()
		created, err := repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: library, LibraryIDs: []int{library}, Slug: prefix + "-" + name, Title: name, CollectionType: kind, Visibility: visibility})
		if err != nil {
			t.Fatal(err)
		}
		batchEquivExec(t, pool, `INSERT INTO library_collection_items (collection_id, media_item_id, position) SELECT $1, $2 || n, n FROM generate_series(1, $3::int) n`, created.ID, prefix, members)
	}
	create("shown", "manual", "visible", library, 5)
	create("hidden", "manual", "hidden", library, titles)
	create("smart", "smart", "visible", library, titles)
	for i := range 200 {
		create(fmt.Sprintf("elsewhere-%d", i), "manual", "visible", other, 20)
	}
	batchEquivExec(t, pool, `VACUUM (ANALYZE) library_collections, library_collection_libraries, library_collection_items, media_item_libraries`)

	listed, err := repo.ListAll(ctx, &library, ListLibraryCollectionsOptions{})
	if err != nil || len(listed) != 2 {
		t.Fatalf("listed %d collections, %v; want the shown and the smart one", len(listed), err)
	}
	var named int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_prepared_statements
		WHERE statement LIKE '%WITH members AS MATERIALIZED%' AND statement NOT LIKE '%pg_prepared_statements%'`).Scan(&named); err != nil {
		t.Fatal(err)
	}
	if named != 0 {
		t.Errorf("the listing left %d named statements, which switch to a generic plan", named)
	}

	query, args := listLibraryCollectionsSQL(&library, ListLibraryCollectionsOptions{})
	var raw []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, database.PlanPerRunArgs(pool, args)...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plan []struct {
		Plan struct {
			Hit  int `json:"Shared Hit Blocks"`
			Read int `json:"Shared Read Blocks"`
		}
	}
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	if blocks := plan[0].Plan.Hit + plan[0].Plan.Read; blocks > 100 {
		t.Errorf("listing 5 members read %d blocks, want at most 100:\n%s", blocks, raw)
	}
}
