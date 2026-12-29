package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// TestViewerCollectionCountsStatementBudgetDB pins what counting server
// collections for a viewer costs: nothing for a viewer whose access narrows
// nothing, and otherwise one statement for every stored collection plus at
// most collectionCountConcurrency for the smart ones, and as many again to
// recount without the viewer's access the smart ones it can open nothing in,
// however many are listed. A viewer whose only limit is a playback-quality
// ceiling costs nothing either, but for a smart collection without a kept count.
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
		_, _ = pool.Exec(cleanup, `DELETE FROM media_files WHERE media_folder_id=$1`, library)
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
		if _, err := pool.Exec(ctx, `INSERT INTO media_files(content_id,media_folder_id,file_path,resolution) VALUES($1,$2,$1,CASE WHEN $3 = 7 THEN '2160p' ELSE '4320p' END)`, id, library, age); err != nil {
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
			input.QueryDefinition = json.RawMessage(fmt.Sprintf(`{"library_ids":[%d],"media_scope":"movie","match":"all","groups":[],"limit":%d}`, library, 100+i))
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
	refresher := &SmartCountRefresher{Pool: pool, Executor: &QueryExecutor{Pool: pool}}
	// A recount runs for every active ceiling. It needs only the total,
	// even when several titles match and a preview would fetch a page first.
	def := []byte(fmt.Sprintf(`{"library_ids":[%d],"media_scope":"movie","match":"all","groups":[]}`, library))
	tracer.statements.Store(0)
	if total, err := refresher.countMatches(ctx, def, AccessFilter{}); err != nil || total != len(members) || tracer.statements.Load() != 1 {
		t.Fatalf("counted %d members in %d statements (%v), want %d in one", total, tracer.statements.Load(), err, len(members))
	}
	refresher.RefreshLibraries(ctx, []int{library})
	// The refresher keeps counts for the limits in use. A file added to any
	// library can change them, so a scan of another one recounts these too.
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE username LIKE $1`, prefix+"%") })
	if _, err := pool.Exec(ctx, `INSERT INTO users(username,role,max_playback_quality) VALUES($1,'user','2160p'),($1||'b','user','1080p')`, prefix); err != nil {
		t.Fatal(err)
	}
	refresher.RefreshLibraries(ctx, []int{library + 1})
	// A count from before another server's recount is not read.
	tag, err := pool.Exec(ctx, `UPDATE library_collection_quality_counts SET playable = 99, total = total + 1 WHERE quality = '2160p' AND collection_id = (SELECT id FROM library_collections WHERE slug = $1)`, fmt.Sprintf("%s-%d", prefix, storedCount))
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("aging a kept count changed %d rows (%v)", tag.RowsAffected(), err)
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
		{"quality limited", AccessFilter{MaxPlaybackQuality: access.PlaybackQuality4K}, 1, 1, false},
		{"every member above the quality limit", AccessFilter{MaxPlaybackQuality: access.PlaybackQualityStandard}, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Read as a listing for this viewer reads them.
			collections, err := repo.ListByLibrary(ctx, library, ListLibraryCollectionsOptions{Viewer: tc.access})
			if err != nil || len(collections) != storedCount+smartCount {
				t.Fatalf("listed %d collections (%v), want %d", len(collections), err, storedCount+smartCount)
			}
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

	// An old count with the same total must stop hiding the collection as
	// soon as a rule edit changes which movies it matches.
	slug := fmt.Sprintf("%s-%d", prefix, storedCount+1)
	var changed string
	if err := pool.QueryRow(ctx, `UPDATE library_collections SET smart_rule_generation = smart_rule_generation + 1 WHERE slug = $1 RETURNING id`, slug).Scan(&changed); err != nil {
		t.Fatal(err)
	}
	collections, err := repo.ListVisibleByIDs(ctx, []string{changed}, AccessFilter{MaxPlaybackQuality: "2160p"})
	if err != nil || len(collections) != 1 || collections[0].PlayableItemCount != nil {
		t.Fatalf("a rule edit left the previous rule's quality count in use: %v", err)
	}

	// A scan elsewhere can update the quality counts before a full
	// recount of the edited rule. An empty collection stays visible.
	empty := json.RawMessage(fmt.Sprintf(`{"library_ids":[%d],"media_scope":"movie","match":"all","groups":[{"match":"all","rules":[{"field":"content_rating","op":"is","value":"G"}]}]}`, library))
	if err := repo.Update(ctx, UpdateLibraryCollectionInput{ID: changed, QueryDefinition: empty}); err != nil {
		t.Fatal(err)
	}
	refresher.RefreshLibraries(ctx, []int{library + 1})
	viewer := AccessFilter{MaxPlaybackQuality: "2160p"}
	collections, err = repo.ListVisibleByIDs(ctx, []string{changed}, viewer)
	if err != nil || len(collections) != 1 {
		t.Fatalf("reading the edited collection: %v", err)
	}
	counts, err := repo.ViewerCollectionCounts(ctx, collections, viewer)
	if err != nil || counts[changed].HidesMembers || counts[changed].Count != 0 {
		t.Fatalf("an unrelated scan hid a globally empty collection: %v (%v)", counts, err)
	}

	// Counts of a limit nobody has any more go, or they would be out of date
	// once somebody has it again.
	if _, err := pool.Exec(ctx, `DELETE FROM users WHERE username LIKE $1`, prefix+"%"); err != nil {
		t.Fatal(err)
	}
	var smart string
	if err := pool.QueryRow(ctx, `SELECT id FROM library_collections WHERE slug = $1`, fmt.Sprintf("%s-%d", prefix, storedCount)).Scan(&smart); err != nil {
		t.Fatal(err)
	}
	if err := refresher.RefreshCountOnly(ctx, smart); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM library_collection_quality_counts qc JOIN library_collections lc ON lc.id = qc.collection_id WHERE lc.slug LIKE $1`, prefix+"%").Scan(&kept); err != nil || kept != 0 {
		t.Errorf("%d counts are left of limits nobody has (%v)", kept, err)
	}
}

// beforeQueryTracer calls before ahead of the statement sql.
type beforeQueryTracer struct {
	sql    string
	before func()
}

func (t *beforeQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if data.SQL == t.sql {
		t.before()
	}
	return ctx
}

func (*beforeQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestListedCollectionDeletedBeforeCountStaysHiddenDB deletes a collection
// after a listing has read it and before its members are counted. A viewer who
// may open none of its members must still not be shown it.
func TestListedCollectionDeletedBeforeCountStaysHiddenDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("list-delete-race-%d", time.Now().UnixNano())
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM library_collections WHERE slug = $1`, prefix)
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, prefix)
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	batchEquivExec(t, pool, `INSERT INTO media_items(content_id,type,title,content_rating,content_rating_age) VALUES($1,'movie',$1,'x',17)`, prefix)
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, prefix, library)
	created, err := NewLibraryCollectionRepository(pool).Create(ctx, CreateLibraryCollectionInput{LibraryID: library, LibraryIDs: []int{library}, Slug: prefix, Title: prefix, CollectionType: "manual", Visibility: "visible"})
	if err != nil {
		t.Fatal(err)
	}
	if err := NewLibraryCollectionRepository(pool).AddItem(ctx, created.ID, prefix, 0); err != nil {
		t.Fatal(err)
	}

	deleted := false
	config := pool.Config()
	config.ConnConfig.Tracer = &beforeQueryTracer{sql: fmt.Sprintf(listedMemberCountsSQL, "NULL::bigint"), before: func() {
		deleted = true
		batchEquivExec(t, pool, `DELETE FROM library_collections WHERE id = $1`, created.ID)
	}}
	racing, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(racing.Close)
	repo := NewLibraryCollectionRepository(racing)
	listed, err := repo.ListByLibrary(ctx, library, ListLibraryCollectionsOptions{})
	if err != nil || len(listed) != 1 || !deleted {
		t.Fatalf("listed %d collections (deleted %v, %v), want the one deleted meanwhile", len(listed), deleted, err)
	}
	counts, err := repo.ViewerCollectionCounts(ctx, listed, AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}})
	if err != nil {
		t.Fatal(err)
	}
	if shown := CollectionsShownToViewer(listed, counts); len(shown) != 0 {
		t.Errorf("a viewer who may open none of its members is shown %q", shown[0].Title)
	}
}
