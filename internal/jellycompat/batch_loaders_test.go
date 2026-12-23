package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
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
// uses the batched GetByIDsWithAccess instead of a per-item EnsureAccessible
// loop (audit 2026-05-01 §3.3).
type countingItemRepo struct {
	itemsByID                map[string]*models.MediaItem
	getByIDsCalls            int
	getByIDsWithAccessCalls  int
	getItemsInLibraryCalls   int
	libraryMembership        map[int]map[string]bool
	getByIDsWithAccessAccess catalog.AccessFilter
	getByIDsWithAccessIDs    []string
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

func (r *countingItemRepo) GetByIDsWithAccess(_ context.Context, contentIDs []string, access catalog.AccessFilter) ([]*models.MediaItem, error) {
	r.getByIDsWithAccessCalls++
	r.getByIDsWithAccessAccess = access
	r.getByIDsWithAccessIDs = append([]string(nil), contentIDs...)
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
	if repo.getByIDsWithAccessCalls != 0 {
		t.Errorf("expected zero GetByIDsWithAccess calls; got %d", repo.getByIDsWithAccessCalls)
	}
}

// TestCompatItemsByIDKeepMoviesAboveQualityCeilingDB keeps reads by ID, such
// as played history and Included In, answering for a movie whose only version
// is above the viewer's playback-quality ceiling: the ceiling hides movies
// from discovery only.
func TestCompatItemsByIDKeepMoviesAboveQualityCeilingDB(t *testing.T) {
	pool := newCompatTestPool(t)
	ctx := t.Context()
	movie := fmt.Sprintf("compat-ceiling-%d", time.Now().UnixNano())
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, movie).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE content_id = $1`, movie)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, movie)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'movie', $1, 'released', '{}')`, movie); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution) VALUES ($1, $2, $3, '2160p')`, movie, library, "/"+movie+".mkv"); err != nil {
		t.Fatal(err)
	}
	h := &ItemsHandler{
		browseRepo: catalog.NewBrowseRepository(pool),
		accessFilter: func(context.Context, int, string) catalog.AccessFilter {
			return catalog.AccessFilter{MaxPlaybackQuality: "1080p"}
		},
	}
	items, err := h.loadCompatItemsByContentIDs(ctx, &Session{StreamAppUserID: 1, ProfileID: "p"}, []string{movie}, nil)
	if err != nil {
		t.Fatalf("load by ID: %v", err)
	}
	if len(items) != 1 || items[0].ContentID != movie {
		t.Fatalf("items = %v, want %s", items, movie)
	}
}

// directContentWithLibrary is the catalog content service for a viewer who
// sees one library.
type directContentWithLibrary struct {
	*directContentService
	library int
}

func (s directContentWithLibrary) ListUserLibraries(context.Context, *Session) ([]upstreamUserLibrary, error) {
	return []upstreamUserLibrary{{ID: s.library, Name: "Movies", Type: "movies"}}, nil
}

// TestStoredCollectionReadsKeepToListedMembersDB covers a stored collection
// that holds a movie whose only version is above the viewer's quality ceiling.
// Play all and Shuffle must not queue it (#6241), and favorites and named-item
// reads filter the members the collection lists, so neither brings it back.
func TestStoredCollectionReadsKeepToListedMembersDB(t *testing.T) {
	pool := newCompatTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("compat-stored-ceiling-%d", time.Now().UnixNano())
	hd, uhd, profile := prefix+"-hd", prefix+"-uhd", prefix+"-profile"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM library_collections WHERE id = $1`, prefix)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE content_id = ANY($1)`, []string{hd, uhd})
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{hd, uhd})
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, profile, userID)
	exec(`INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, prefix, library)
	for id, resolution := range map[string]string{hd: "1080p", uhd: "2160p"} {
		exec(`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'movie', $1, 'released', '{}')`, id)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
		exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, resolution) VALUES ($1, $2, $3, $4)`, id, library, "/"+id+".mkv", resolution)
		exec(`INSERT INTO library_collection_items (collection_id, media_item_id) VALUES ($1, $2)`, prefix, id)
		exec(`INSERT INTO user_favorites (user_id, profile_id, media_item_id, added_at) VALUES ($1, $2, $3, NOW())`, userID, profile, id)
	}

	h, _ := newMixedBrowseHandler(&mixedBrowseMovies{})
	h.browseRepo = catalog.NewBrowseRepository(pool)
	h.accessFilter = func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{MaxPlaybackQuality: "1080p"}
	}
	h.content = directContentWithLibrary{&directContentService{
		catalogUserState: true, browseRepo: h.browseRepo, accessFilter: h.accessFilter,
	}, library}
	h.collections = &fakeCollectionSource{
		collections: []*models.LibraryCollection{{ID: prefix, LibraryID: library, Title: prefix, Visibility: "visible", CollectionType: "manual"}},
		items:       map[string][]*models.LibraryCollectionItem{prefix: {{MediaItemID: hd}, {MediaItemID: uhd}}},
	}

	ids := h.codec.EncodeStringID(EncodedIDItem, hd) + "," + h.codec.EncodeStringID(EncodedIDItem, uhd)
	for _, params := range []string{
		"Recursive=true&Filters=IsNotFolder",
		"Recursive=true&Filters=IsNotFolder&SortBy=Random",
		"IncludeItemTypes=Movie&Filters=IsFavorite",
		"IncludeItemTypes=Movie&SortBy=SortName&Ids=" + ids,
	} {
		req := httptest.NewRequest(http.MethodGet, "/Items?"+params+"&ParentId="+h.codec.EncodeStringID(EncodedIDCollection, prefix), nil)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{StreamAppUserID: userID, ProfileID: profile}))
		rec := httptest.NewRecorder()
		h.HandleItems(rec, req)
		var result queryResultDTO
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("%s = %d %s", params, rec.Code, rec.Body.String())
		}
		if got := decodedItemIDs(t, h.codec, result); !slices.Equal(got, []string{hd}) || result.TotalRecordCount != 1 {
			t.Errorf("%s = %v (total %d), want only the listed member %s", params, got, result.TotalRecordCount, hd)
		}
	}
}

// Count calls to the resolver. The number of plugin requests also depends
// on the cache and which plugins own the paths.
type episodeArtworkResolver struct {
	latestTestImageResolver
	calls     int
	onResolve func()
}

func (r *episodeArtworkResolver) ResolveImageURL(ctx context.Context, path, variant string) string {
	r.calls++
	r.onResolve()
	return r.latestTestImageResolver.ResolveImageURL(ctx, path, variant)
}

func (r *episodeArtworkResolver) ResolveImageURLs(ctx context.Context, paths []string, variant string) map[string]string {
	r.calls++
	r.onResolve()
	return r.latestTestImageResolver.ResolveImageURLs(ctx, paths, variant)
}

func TestCompatEpisodeArtworkBatchesDB(t *testing.T) {
	f := newLatestParityFixture(t, 0, 2, 2)
	f.exec(t, `UPDATE media_items SET poster_path = 'tvdb://poster/' || content_id,
		backdrop_path = 'tmdb://backdrop/' || content_id, logo_path = 'tmdb://logo/' || content_id
		WHERE content_id = ANY($1)`, f.series)
	f.exec(t, `INSERT INTO seasons (content_id, series_id, season_number, title, poster_path)
		SELECT content_id || '-s', content_id, 1, 'Season 1', 'tvdb://season/' || content_id
		FROM media_items WHERE content_id = ANY($1)`, f.series)
	f.exec(t, `UPDATE episodes SET still_path = 'tvdb://still/' || content_id, season_id = series_id || '-s'
		WHERE series_id = ANY($1)`, f.series)
	ids := []string{f.series[0] + "-e1", f.series[0] + "-e2", f.series[1] + "-e1"}
	for _, name := range []string{"pool", "fallback"} {
		t.Run(name, func(t *testing.T) {
			resolver := &episodeArtworkResolver{onResolve: func() {
				if f.pool.Stat().AcquiredConns() != 0 {
					t.Error("loader still holds a connection while resolving artwork")
				}
			}}
			f.handler.detailSvc.SetImageResolver(resolver)
			load := f.handler.fetchCompatEpisodeTargetsByContentIDs
			if name == "fallback" {
				load = f.handler.fetchCompatEpisodeTargetsByContentIDsFallback
			}
			targets, err := load(t.Context(), f.session, ids, nil)
			if err != nil {
				t.Fatal(err)
			}
			if resolver.calls != 4 {
				t.Errorf("got %d resolver calls, want one per image type", resolver.calls)
			}
			want := func(path string) string { return "https://images.test/" + path + "?v=card" }
			for _, id := range ids {
				got := targets[id]
				series := got.Item.SeriesID
				if got.Item.StillURL != want("tvdb://still/"+id) || got.Item.PosterURL != got.Item.StillURL ||
					got.Item.BackdropURL != want("tmdb://backdrop/"+series) || got.SeriesImages.BackdropURL != got.Item.BackdropURL ||
					got.Item.LogoURL != want("tmdb://logo/"+series) || got.SeriesImages.LogoURL != got.Item.LogoURL ||
					got.SeriesImages.PosterURL != want("tvdb://poster/"+series) {
					t.Errorf("wrong artwork for %s: %+v", id, got)
				}
				if name == "pool" && got.SeasonImages.PosterURL != want("tvdb://season/"+series) {
					t.Errorf("wrong season poster for %s: %q", id, got.SeasonImages.PosterURL)
				}
			}
		})
	}
}
