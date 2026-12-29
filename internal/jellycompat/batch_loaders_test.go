package jellycompat

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestApplyCompatLibraryAccessUsesItemLevelDisabledExclusion(t *testing.T) {
	access := catalog.AccessFilter{DisabledLibraryIDs: []int{9}}
	var conditions []string
	var args []any
	argIdx := 2
	if !applyCompatLibraryAccess(&access, nil, "mi.content_id", &conditions, &args, &argIdx) {
		t.Fatal("disabled-only scope must remain queryable")
	}

	sql := strings.Join(conditions, " AND ")
	if !strings.Contains(sql, "EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mi.content_id)") {
		t.Fatalf("disabled-only scope must require positive membership, got %s", sql)
	}
	if !strings.Contains(sql, "NOT EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mi.content_id AND mil.media_folder_id = ANY($2))") {
		t.Fatalf("dual-membership items must be rejected with NOT EXISTS, got %s", sql)
	}
	if len(args) != 1 || argIdx != 3 {
		t.Fatalf("args = %v, argIdx = %d; want one disabled-list arg and 3", args, argIdx)
	}
}

func TestApplyCompatLibraryAccessNarrowsRequestedLibraryBeforeDeny(t *testing.T) {
	libraryID := 7
	access := catalog.AccessFilter{
		AllowedLibraryIDs:  []int{7, 8},
		DisabledLibraryIDs: []int{9},
	}
	var conditions []string
	var args []any
	argIdx := 1
	if !applyCompatLibraryAccess(&access, &libraryID, "si.content_id", &conditions, &args, &argIdx) {
		t.Fatal("requested allowed library must remain queryable")
	}

	if !reflect.DeepEqual(access.AllowedLibraryIDs, []int{7}) {
		t.Fatalf("allowed libraries = %v, want requested library only", access.AllowedLibraryIDs)
	}
	sql := strings.Join(conditions, " AND ")
	if !strings.Contains(sql, "mil.media_folder_id = ANY($1)") ||
		!strings.Contains(sql, "NOT EXISTS") ||
		!strings.Contains(sql, "mil.media_folder_id = ANY($2)") {
		t.Fatalf("requested library and global deny must be independent predicates, got %s", sql)
	}
}

// countingItemRepo is an in-memory itemRepoForBatchLoader fake. It records
// invocation counts so tests can assert that the compatPool() == nil fallback
// uses the batched GetListedByIDsWithAccess instead of a per-item EnsureAccessible
// loop (audit 2026-05-01 §3.3).
type countingItemRepo struct {
	itemsByID              map[string]*models.MediaItem
	getByIDsCalls          int
	listedCalls            int
	getItemsInLibraryCalls int
	libraryMembership      map[int]map[string]bool
	listedAccess           catalog.AccessFilter
	listedIDs              []string
}

func (r *countingItemRepo) GetByIDs(_ context.Context, contentIDs []string) ([]*models.MediaItem, error) {
	r.getByIDsCalls++
	out := make([]*models.MediaItem, 0, len(contentIDs))
	for _, id := range contentIDs {
		if it, ok := r.itemsByID[id]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}

func (r *countingItemRepo) GetListedByIDsWithAccess(_ context.Context, contentIDs []string, access catalog.AccessFilter) ([]*models.MediaItem, error) {
	r.listedCalls++
	r.listedAccess = access
	r.listedIDs = append([]string(nil), contentIDs...)
	out := make([]*models.MediaItem, 0, len(contentIDs))
	for _, id := range contentIDs {
		if it, ok := r.itemsByID[id]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}

func (r *countingItemRepo) GetItemsInLibrary(_ context.Context, contentIDs []string, libraryID int) (map[string]bool, error) {
	r.getItemsInLibraryCalls++
	result := make(map[string]bool, len(contentIDs))
	allowed, ok := r.libraryMembership[libraryID]
	if !ok {
		return result, nil
	}
	for _, id := range contentIDs {
		if allowed[id] {
			result[id] = true
		}
	}
	return result, nil
}

// TestFetchCompatItemsByContentIDsFallback_LibraryOutsideAllowlistShortCircuits
// confirms that when the caller-supplied libraryID is not in the access
// allowlist, the fallback returns an empty result without hitting the
// repository.
func TestFetchCompatItemsByContentIDsFallback_LibraryOutsideAllowlistShortCircuits(t *testing.T) {
	repo := &countingItemRepo{itemsByID: map[string]*models.MediaItem{}}
	h := &ItemsHandler{
		itemRepo: repo,
		accessFilter: func(context.Context, int, string) catalog.AccessFilter {
			return catalog.AccessFilter{AllowedLibraryIDs: []int{1, 2}}
		},
	}
	disallowed := 99

	got, err := h.fetchCompatItemsByContentIDs(
		context.Background(),
		&Session{},
		[]string{"a"},
		&disallowed,
	)
	if err != nil {
		t.Fatalf("fetchCompatItemsByContentIDs returned error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("expected empty result when libraryID is outside the access allowlist; got %v", got)
	}
	if repo.listedCalls != 0 {
		t.Errorf("expected zero GetListedByIDsWithAccess calls; got %d", repo.listedCalls)
	}
}

// A stored collection's member list, which Play all, Shuffle and Ids reads draw
// from, leaves out a movie with no version within the viewer's quality ceiling
// (#6241). Reading that movie, or a genre only it has, by ID still answers:
// Jellyfin Web's genre page never stops loading on a 404.
func TestStoredCollectionMembersFollowTheQualityCeilingDB(t *testing.T) {
	pool := newCompatTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("compat-ceiling-%d", time.Now().UnixNano())
	hd, uhd := prefix+"-hd", prefix+"-uhd"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM library_collections WHERE id = $1`, prefix)
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE content_id = ANY($1)`, []string{hd, uhd})
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{hd, uhd})
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	exec(`INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, prefix, library)
	for id, resolution := range map[string]string{hd: "1080p", uhd: "2160p"} {
		exec(`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'movie', $1, 'matched', ARRAY[$1])`, id)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
		exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, resolution) VALUES ($1, $2, $1, $3)`, id, library, resolution)
		exec(`INSERT INTO library_collection_items (collection_id, media_item_id) VALUES ($1, $2)`, prefix, id)
	}
	viewer := func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{MaxPlaybackQuality: "1080p"}
	}
	browse := catalog.NewBrowseRepository(pool)
	h := &ItemsHandler{
		content:      &directContentService{browseRepo: browse, accessFilter: viewer, folderRepo: catalog.NewFolderRepository(pool)},
		mapper:       newMapper(NewResourceIDCodec(), &config.Config{}),
		browseRepo:   browse,
		collections:  catalog.NewLibraryCollectionRepository(pool),
		accessFilter: viewer,
	}
	session := &Session{StreamAppUserID: 1, ProfileID: "p"}
	members, err := h.collectionMemberIDs(ctx, session, &models.LibraryCollection{ID: prefix, CollectionType: "manual"})
	if err != nil || len(members) != 1 || members[0] != hd {
		t.Errorf("members = %v (%v), want only %s", members, err, hd)
	}
	items, err := h.loadCompatItemsByContentIDs(ctx, session, []string{uhd}, nil)
	if err != nil || len(items) != 1 {
		t.Errorf("read by ID = %v (%v), want the movie", items, err)
	}
	// Mixed Ids requests select media and box sets separately. Naming a
	// box set must not add a movie its parent collection leaves out.
	h.codec = NewResourceIDCodec()
	parent := h.codec.EncodeStringID(EncodedIDCollection, prefix)
	path := "/Items?ParentId=" + parent + "&IncludeItemTypes=Movie&Ids=" + h.codec.EncodeStringID(EncodedIDItem, hd) + "," + h.codec.EncodeStringID(EncodedIDItem, uhd) + "," + parent
	query := h.parseItemsQuery(httptest.NewRequest(http.MethodGet, path, nil))
	ids, err := h.filteredSpecificMediaIDs(ctx, session, query)
	if err != nil || len(ids) != 1 || ids[0] != hd {
		t.Errorf("mixed Ids under a collection = %v (%v), want only %s", ids, err, hd)
	}

	genre := httptest.NewRecorder()
	h.handleNameItem(genre, httptest.NewRequest(http.MethodGet, "/", nil), session, baseItemDTO{Name: uhd}, "genres")
	if genre.Code != http.StatusOK {
		t.Errorf("genre by ID = %d, want 200", genre.Code)
	}
}
