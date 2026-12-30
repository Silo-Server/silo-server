package recommendations

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// newTestLibrary creates a movies library that the test removes afterwards.
func newTestLibrary(t *testing.T, pool *pgxpool.Pool, name string) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, name).Scan(&id); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, id) })
	return id
}

// seedTitle seeds a matched title in library (none when 0) and applies set,
// an UPDATE SET list over its media_items row. It returns the content ID.
func seedTitle(t *testing.T, pool *pgxpool.Pool, id, mediaType string, library int, set string) string {
	t.Helper()
	seedRecoMediaItem(t, pool, id, mediaType, "matched")
	if set != "" {
		if _, err := pool.Exec(t.Context(), `UPDATE media_items SET `+set+` WHERE content_id = $1`, id); err != nil {
			t.Fatalf("update %s: %v", id, err)
		}
	}
	if library != 0 {
		if _, err := pool.Exec(t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library); err != nil {
			t.Fatalf("library of %s: %v", id, err)
		}
	}
	return id
}

// watch records a completed watch of itemID by a profile, ago before now.
func watch(t *testing.T, pool *pgxpool.Pool, userID int, profileID, itemID string, ago time.Duration) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed, updated_at) VALUES ($1, $2, $3, true, NOW() - make_interval(secs => $4))`, userID, profileID, itemID, ago.Seconds()); err != nil {
		t.Fatalf("watch %s: %v", itemID, err)
	}
}

// addProfile adds a second profile to an account.
func addProfile(t *testing.T, pool *pgxpool.Pool, userID int, profileID string) string {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1)`, profileID, userID); err != nil {
		t.Fatalf("insert profile: %v", err)
	}
	return profileID
}

func itemIDs(items []ScoredItem) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.MediaItemID
	}
	return ids
}

// The default rows are queried for each viewer at read time: a restricted
// profile gets titles it can see, each profile loses only what it watched,
// and the rows show with recommendations disabled (no refresher) on a server
// that has cached nothing, without writing to the cache.
func TestDefaultRowsServeEachViewerLivePostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	const prefix = "tdefault-viewer-"
	cleanupRecoMediaItems(t, pool, prefix)
	open, adult := newTestLibrary(t, pool, prefix+"open"), newTestLibrary(t, pool, prefix+"adult")
	userID, grownUp := newTasteTestAccount(t, pool, prefix)
	kid := addProfile(t, pool, userID, "kid-"+grownUp)
	const kids = "content_rating = 'G', content_rating_age = 0, "

	adultTitle := seedTitle(t, pool, prefix+"adult", "movie", adult, "content_rating = 'R', content_rating_age = 17, rating_imdb = 9.0")
	watchedByGrownUp := seedTitle(t, pool, prefix+"family-88", "movie", open, kids+"rating_imdb = 8.8")
	family := seedTitle(t, pool, prefix+"family-85", "movie", open, kids+"rating_imdb = 8.5")
	// Unrated, so only Recently Added holds it.
	seedTitle(t, pool, prefix+"unrated", "movie", open, strings.TrimSuffix(kids, ", "))
	watch(t, pool, userID, grownUp, watchedByGrownUp, 0)

	grownUpFilter := catalog.AccessFilter{UserID: userID, ProfileID: grownUp, AllowedLibraryIDs: []int{open, adult}}
	kidFilter := catalog.AccessFilter{UserID: userID, ProfileID: kid, AllowedLibraryIDs: []int{open}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}
	cacheRows := func() int {
		return countRows(t, pool, `SELECT count(*) FROM recommendation_cache WHERE rec_type = $1 OR user_id = $2`, RecTypeTopRated, userID)
	}
	before := cacheRows()

	r := NewReader(NewRepo(pool), nil, nil, nil)
	section := func(profile string, filter catalog.AccessFilter) []string {
		t.Helper()
		row, err := r.GetSection(ctx, userID, profile, SectionKindTopRated, "", 60, filter)
		if err != nil {
			t.Fatal(err)
		}
		if row == nil || row.Type != RecTypeTopRated || row.Label != highlyRatedLabel {
			t.Fatalf("section = %+v", row)
		}
		return itemIDs(row.Items)
	}
	if got := section(grownUp, grownUpFilter); !slices.Equal(got, []string{adultTitle, family}) {
		t.Fatalf("grown-up highly rated = %v", got)
	}
	if got := section(kid, kidFilter); !slices.Equal(got, []string{watchedByGrownUp, family}) {
		t.Fatalf("kid highly rated = %v", got)
	}

	rows, err := r.GetDiscoverRows(ctx, userID, kid, 20, kidFilter)
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, row := range rows {
		labels = append(labels, row.Label)
		for _, item := range row.Items {
			if item.MediaItemID == adultTitle {
				t.Fatalf("kid's %q row shows the adult title", row.Label)
			}
		}
	}
	if !slices.Contains(labels, highlyRatedLabel) || !slices.Contains(labels, recentlyAddedLabel) {
		t.Fatalf("kid's discover rows = %v, want both default rows", labels)
	}
	if after := cacheRows(); after != before {
		t.Fatalf("reads wrote %d cache rows", after-before)
	}
}

// Each default row reads every media type from its own index, newest or best
// rated first, rather than scanning and sorting the catalog; a read then
// costs the same however many titles the server holds. Sequential scans and
// sorts are disabled only in this transaction because the test catalog is too
// small to favor an index naturally; only the type indexes supply the order
// without a sort.
func TestDefaultRowQueriesWalkTypeIndexesPostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, setting := range []string{"enable_seqscan", "enable_sort"} {
		if _, err := tx.Exec(ctx, "SET LOCAL "+setting+" = off"); err != nil {
			t.Fatal(err)
		}
	}
	filter := catalog.AccessFilter{AllowedLibraryIDs: []int{1, 2}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}
	exclude := []string{"watched-1", "watched-2"}
	for _, row := range []struct {
		kind, index string
		viewer      *rowViewer
	}{
		{RecTypeRecentlyAdded, "idx_media_items_type_added_at", nil},
		{RecTypeTopRated, "idx_media_items_type_catalog_rank", nil},
		{RecTypeRecentlyAdded, "idx_media_items_type_added_at", &rowViewer{1, "viewer"}},
		{RecTypeTopRated, "idx_media_items_type_catalog_rank", &rowViewer{1, "viewer"}},
	} {
		kind, index := row.kind, row.index
		query, args := defaultRowQuery(filter, kind, exclude, row.viewer, []int64{9, 3}, 60)
		var plan []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		var nodes []map[string]any
		if err := json.Unmarshal(plan, &nodes); err != nil {
			t.Fatalf("%s: plan: %v", kind, err)
		}
		reads := mediaItemsReads(nodes[0]["Plan"].(map[string]any))
		if len(reads) == 0 {
			t.Fatalf("%s reads no media_items: %s", kind, plan)
		}
		for _, read := range reads {
			if read != "Index Scan "+index {
				t.Fatalf("%s reads media_items by %q, want an index scan of %s: %s", kind, read, index, plan)
			}
		}
	}
}

// mediaItemsReads lists how a plan reads media_items: each scan's node type
// and index, prefixed "Sort > " when a sort sits between the scan and the
// limit above it, which means the index did not supply the order.
func mediaItemsReads(node map[string]any) []string {
	return mediaItemsReadsUnder(node, false)
}

func mediaItemsReadsUnder(node map[string]any, sorted bool) []string {
	switch node["Node Type"] {
	case "Limit":
		sorted = false
	case "Sort", "Incremental Sort":
		sorted = true
	}
	var reads []string
	if node["Relation Name"] == "media_items" {
		index, _ := node["Index Name"].(string)
		read := strings.TrimSpace(fmt.Sprintf("%v %s", node["Node Type"], index))
		if sorted {
			read = "Sort > " + read
		}
		reads = append(reads, read)
	}
	children, _ := node["Plans"].([]any)
	for _, child := range children {
		reads = append(reads, mediaItemsReadsUnder(child.(map[string]any), sorted)...)
	}
	return reads
}
