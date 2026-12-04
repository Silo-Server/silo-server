package themesongs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A subtree theme pass runs after every autoscan. It must observe the subtree
// and the directories above it up to the series root without reading the rest
// of the library, which a large library turns into seconds per scan.
func TestDirectoriesReadsOnlyTheScannedSubtreeDB(t *testing.T) {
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
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('tvshows','theme directories',true) RETURNING id`).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id=$1`, folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folderID)
	}()
	lib := fmt.Sprintf("/theme-directories-%d", time.Now().UnixNano())
	show, gone := lib+"/Show", lib+"/Gone"
	for _, f := range []struct {
		path, root string
		missing    bool
	}{
		{show + "/Season 1/e1.mkv", show, false},
		{show + "/Season 2/e2.mkv", show, false},
		{show + "/Season 3/Disc 1/e3.mkv", show, false},
		{lib + "/flat.mkv", lib + "/flat.mkv", false},
		{gone + "/Season 1/e1.mkv", gone, true},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_files(media_folder_id,file_path,file_size,canonical_root_path,missing_since)
			VALUES($1,$2,1024,$3,CASE WHEN $4 THEN now() END)`, folderID, f.path, f.root, f.missing); err != nil {
			t.Fatal(err)
		}
	}
	// Enough unrelated series that a full read of the folder is the expensive plan.
	if _, err := pool.Exec(ctx, `INSERT INTO media_files(media_folder_id,file_path,file_size,canonical_root_path)
		SELECT $1, $2||'/Other '||(g/50)||'/Season 1/e'||g||'.mkv', 1024, $2||'/Other '||(g/50)
		FROM generate_series(1, 10000) g`, folderID, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE media_files`); err != nil {
		t.Fatal(err)
	}

	repo := NewRepository(pool)
	for _, tc := range []struct {
		name, scope string
		want        []string
	}{
		{"season", show + "/Season 1", []string{show, show + "/Season 1"}},
		{"nested disc", show + "/Season 3/Disc 1", []string{show, show + "/Season 3", show + "/Season 3/Disc 1"}},
		{"season without videos", show + "/Season 4", []string{show}},
		{"series", show, []string{show, show + "/Season 1", show + "/Season 2", show + "/Season 3", show + "/Season 3/Disc 1"}},
		{"missing videos only", gone + "/Season 1", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := repo.Directories(ctx, folderID, tc.scope)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("Directories(%q) = %q, want %q", tc.scope, got, tc.want)
			}
		})
	}

	t.Run("generic plans stay on their indexes", func(t *testing.T) {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		subtree, _ := directoriesQuery(folderID, show+"/Season 1")
		for _, tc := range []struct{ query, index, cond string }{
			{subtree, "idx_media_files_folder_file_path_pattern", "file_path ~>=~"},
			{scopeRootsQuery, "idx_media_files_folder_root", "canonical_root_path"},
		} {
			assertIndexedGenericPlan(t, conn.Conn().PgConn(), tc.query, tc.index, tc.cond)
		}
	})
}

// The theme lookup reads only an item's files in folders that hold themes.
// An item whose versions span folders must still find the themes of the one
// folder that has them, by ID and from an item detail already resolved.
func TestResolveFindsThemesInOneOfAnItemsFoldersDB(t *testing.T) {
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
	suffix := time.Now().UnixNano()
	movie := fmt.Sprintf("movie-theme-folders-%d", suffix)
	var plain, themed int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies','theme folders plain',true) RETURNING id`).Scan(&plain); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies','theme folders themed',true) RETURNING id`).Scan(&themed); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id IN ($1,$2)`, plain, themed)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, movie)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id IN ($1,$2)`, plain, themed)
	}()
	if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title) VALUES($1,'movie','Theme Folders')`, movie); err != nil {
		t.Fatal(err)
	}
	dir := func(folder int) string { return fmt.Sprintf("/theme-folders-%d/%d/Movie", suffix, folder) }
	for _, folder := range []int{plain, themed} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_files(media_folder_id,file_path,file_size,canonical_root_path,content_id)
			VALUES($1,$2,1024,$3,$4)`, folder, dir(folder)+"/movie.mkv", dir(folder), movie); err != nil {
			t.Fatal(err)
		}
	}
	repo := NewRepository(pool)
	item := Item{ID: movie, Type: "movie", SeriesID: movie}
	_, files, err := repo.ResolveItem(ctx, item, true, catalog.AccessFilter{})
	if err != nil || len(files) != 0 {
		t.Fatalf("ResolveItem without themes = %+v, %v", files, err)
	}
	if err := repo.Replace(ctx, themed, dir(themed), []File{{Song: Song{Title: "Theme", DurationSeconds: 30, Container: "mp3"}, AudioCodec: "mp3", AudioChannels: 2, BitrateKbps: 192, SampleRate: 44100,
		Path: dir(themed) + "/theme.mp3", Size: 1000, Modified: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}); err != nil {
		t.Fatal(err)
	}
	for name, resolve := range map[string]func() (string, []File, error){
		"by id":       func() (string, []File, error) { return repo.Resolve(ctx, movie, true, catalog.AccessFilter{}) },
		"from detail": func() (string, []File, error) { return repo.ResolveItem(ctx, item, true, catalog.AccessFilter{}) },
	} {
		owner, files, err := resolve()
		if err != nil || owner != movie || len(files) != 1 || files[0].FolderID != themed || files[0].Path != dir(themed)+"/theme.mp3" {
			t.Fatalf("%s: owner=%q files=%+v err=%v", name, owner, files, err)
		}
	}
}

// The orphan prune deletes a theme only when no video file of the folder lies
// under its owner, and a missing video still owns its themes until the scanner
// removes the row. It must also keep the orphan check out of an anti join,
// which a generic plan can run by reading every video of the folder; a large
// library turns that into seconds per scan.
func TestPruneOrphansKeepsOwnedThemesDB(t *testing.T) {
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
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('tvshows','theme prune',true) RETURNING id`).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM item_theme_songs WHERE media_folder_id=$1`, folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id=$1`, folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folderID)
	}()
	lib := fmt.Sprintf("/theme-prune-%d", time.Now().UnixNano())
	show := lib + "/Show"
	// The only video under Show is missing: it still covers the themes above it.
	if _, err := pool.Exec(ctx, `INSERT INTO media_files(media_folder_id,file_path,file_size,canonical_root_path,missing_since)
		VALUES($1,$2,1024,$3,now())`, folderID, show+"/Season 2/e2.mkv", show); err != nil {
		t.Fatal(err)
	}
	// Enough unrelated files that reading every video of the folder is the expensive plan.
	if _, err := pool.Exec(ctx, `INSERT INTO media_files(media_folder_id,file_path,file_size,canonical_root_path)
		SELECT $1, $2||'/Bulk '||(g/50)||'/Season 1/e'||g||'.mkv', 1024, $2||'/Bulk '||(g/50)
		FROM generate_series(1, 10000) g`, folderID, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE media_files`); err != nil {
		t.Fatal(err)
	}

	repo := NewRepository(pool)
	owners := []string{show, show + "/Season 1", show + "/Season 1/Disc 1", lib + "/Other"}
	for _, owner := range owners {
		file := File{
			Song:       Song{Title: "Theme", DurationSeconds: 30, Container: "mp3"},
			AudioCodec: "mp3", AudioChannels: 2, BitrateKbps: 192, SampleRate: 44100,
			Path: owner + "/theme.mp3", Size: 1000, Modified: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		}
		if err := repo.Replace(ctx, folderID, owner, []File{file}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("exact then subtree scan", func(t *testing.T) {
		// An exact scan reaches only the named owner; its descendant keeps its theme.
		if err := repo.PruneOrphans(ctx, folderID, show+"/Season 1", true); err != nil {
			t.Fatal(err)
		}
		want := []string{lib + "/Other", show, show + "/Season 1/Disc 1"}
		if got := themeOwners(t, pool, folderID); !slices.Equal(got, want) {
			t.Fatalf("owners after exact prune = %q, want %q", got, want)
		}
		// A subtree scan also reaches the descendant. The owners above the scope
		// and outside it stay: Show has a (missing) video and Other is out of scope.
		if err := repo.PruneOrphans(ctx, folderID, show+"/Season 1", false); err != nil {
			t.Fatal(err)
		}
		want = []string{lib + "/Other", show}
		if got := themeOwners(t, pool, folderID); !slices.Equal(got, want) {
			t.Fatalf("owners after subtree prune = %q, want %q", got, want)
		}
	})

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, tc := range []struct {
		name  string
		exact bool
	}{{"generic plan exact", true}, {"generic plan subtree", false}} {
		t.Run(tc.name, func(t *testing.T) {
			assertPruneGenericPlan(t, conn.Conn().PgConn(), pruneOrphansQuery(tc.exact))
		})
	}
}

// assertPruneGenericPlan fails unless the generic plan of the prune statement
// probes the folder path index once with both bounds of the owner's path range
// and never joins the orphan check as an anti join.
func assertPruneGenericPlan(t *testing.T, conn *pgconn.PgConn, query string) {
	t.Helper()
	plan, raw := explainGenericPlan(t, conn, query)
	const index = "idx_media_files_folder_file_path_pattern"
	assertIndexedPlan(t, plan, raw, index, "file_path ~>=~")
	var onIndex []planNode
	plan.walk(func(node planNode) {
		if strings.Contains(node.JoinType, "Anti") {
			t.Errorf("generic plan joins the orphan check as an anti join: %s", raw)
		}
		if node.IndexName == index {
			onIndex = append(onIndex, node)
		}
	})
	if len(onIndex) != 1 {
		t.Fatalf("generic plan has %d nodes on %s, want 1: %s", len(onIndex), index, raw)
	}
	for _, bound := range []string{"file_path ~>=~", "file_path ~<~"} {
		if !strings.Contains(onIndex[0].IndexCond, bound) {
			t.Errorf("index condition %q lacks %s: %s", onIndex[0].IndexCond, bound, raw)
		}
	}
}

// themeOwners returns the sorted owner paths of the folder's theme rows.
func themeOwners(t *testing.T, pool *pgxpool.Pool, folderID int) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT owner_path FROM item_theme_songs WHERE media_folder_id=$1 ORDER BY owner_path`, folderID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := []string{}
	for rows.Next() {
		var owner string
		if err := rows.Scan(&owner); err != nil {
			t.Fatal(err)
		}
		got = append(got, owner)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// explainGenericPlan returns the generic plan of query and its raw JSON for
// failure messages.
func explainGenericPlan(t *testing.T, conn *pgconn.PgConn, query string) (planNode, []byte) {
	t.Helper()
	// GENERIC_PLAN needs the simple query protocol to leave $n unbound.
	results, err := conn.Exec(t.Context(), `EXPLAIN (GENERIC_PLAN, FORMAT JSON) `+query).ReadAll()
	if err != nil || len(results) != 1 || len(results[0].Rows) != 1 {
		t.Fatalf("explain generic plan: %v", err)
	}
	raw := results[0].Rows[0][0]
	var explained []struct {
		Plan planNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &explained); err != nil || len(explained) != 1 {
		t.Fatalf("decode plan %s: %v", raw, err)
	}
	return explained[0].Plan, raw
}

// assertIndexedGenericPlan fails unless the generic plan of query bounds cond on
// index and never reads media_files sequentially. pgx prepares statements, and
// PostgreSQL may switch them to a generic plan after five executions.
func assertIndexedGenericPlan(t *testing.T, conn *pgconn.PgConn, query, index, cond string) {
	t.Helper()
	plan, raw := explainGenericPlan(t, conn, query)
	assertIndexedPlan(t, plan, raw, index, cond)
}

func assertIndexedPlan(t *testing.T, plan planNode, raw []byte, index, cond string) {
	t.Helper()
	var indexed bool
	plan.walk(func(node planNode) {
		if node.RelationName == "media_files" && node.NodeType == "Seq Scan" {
			t.Errorf("generic plan reads media_files sequentially: %s", raw)
		}
		if node.IndexName == index && strings.Contains(node.IndexCond, cond) {
			indexed = true
		}
	})
	if !indexed {
		t.Errorf("generic plan does not bound %s on %s: %s", cond, index, raw)
	}
}

type planNode struct {
	NodeType     string     `json:"Node Type"`
	JoinType     string     `json:"Join Type"`
	RelationName string     `json:"Relation Name"`
	IndexName    string     `json:"Index Name"`
	IndexCond    string     `json:"Index Cond"`
	Plans        []planNode `json:"Plans"`
}

func (n planNode) walk(visit func(planNode)) {
	visit(n)
	for _, child := range n.Plans {
		child.walk(visit)
	}
}
