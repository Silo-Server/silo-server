package jellycompat

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"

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

// callCountingImageResolver counts resolver invocations, not paths: each call
// stands for one plugin round trip.
type callCountingImageResolver struct {
	calls int
}

func (r *callCountingImageResolver) ResolveImageURL(ctx context.Context, path, variant string) string {
	return r.ResolveImageURLWithExpiry(ctx, path, variant).URL
}

func (r *callCountingImageResolver) ResolveImageURLs(ctx context.Context, paths []string, variant string) map[string]string {
	out := make(map[string]string, len(paths))
	for path, value := range r.ResolveImageURLsWithExpiry(ctx, paths, variant) {
		out[path] = value.URL
	}
	return out
}

func (r *callCountingImageResolver) ResolveImageURLWithExpiry(_ context.Context, path, _ string) catalog.ResolvedImageURL {
	r.calls++
	return catalog.ResolvedImageURL{URL: "https://cdn.example.test/" + path}
}

func (r *callCountingImageResolver) ResolveImageURLsWithExpiry(_ context.Context, paths []string, _ string) map[string]catalog.ResolvedImageURL {
	r.calls++
	out := make(map[string]catalog.ResolvedImageURL, len(paths))
	for _, path := range paths {
		out[path] = catalog.ResolvedImageURL{URL: "https://cdn.example.test/" + path}
	}
	return out
}

// TestPresignCompatEpisodeTargetsBatchesPerImageType guards the episode-target
// loaders against a per-row presign: every image on a page, here each from a
// different series and season, resolves in one call per image type.
func TestPresignCompatEpisodeTargetsBatchesPerImageType(t *testing.T) {
	presign := func(n int) (int, map[string]compatEpisodeTarget) {
		scanned := make([]compatEpisodeTarget, 0, n)
		for i := range n {
			id := strconv.Itoa(i)
			scanned = append(scanned, compatEpisodeTarget{
				Item: upstreamListItem{
					ContentID:    "episode-" + id,
					PosterPath:   "tvdb://still-" + id,
					StillPath:    "tvdb://still-" + id,
					BackdropPath: "tmdb://backdrop-" + id,
					LogoPath:     "tmdb://logo-" + id,
				},
				SeriesImages: seriesImageSet{
					ContentID:    "series-" + id,
					PosterPath:   "tvdb://poster-" + id,
					BackdropPath: "tmdb://backdrop-" + id,
					LogoPath:     "tmdb://logo-" + id,
				},
				SeasonImages: seriesImageSet{ContentID: "season-" + id, PosterPath: "tvdb://season-" + id},
				SeasonID:     "season-" + id,
			})
		}
		resolver := &callCountingImageResolver{}
		detailSvc := &catalog.DetailService{}
		detailSvc.SetImageResolver(resolver)
		targets := presignCompatEpisodeTargets(context.Background(), detailSvc, scanned)
		return resolver.calls, targets
	}

	oneCalls, _ := presign(1)
	pageCalls, targets := presign(200)
	if oneCalls != 4 || pageCalls != oneCalls {
		t.Fatalf("resolver calls: 1 row = %d, 200 rows = %d; want 4 for both (still, backdrop, logo, poster)", oneCalls, pageCalls)
	}
	if len(targets) != 200 {
		t.Fatalf("targets = %d, want 200", len(targets))
	}

	got := targets["episode-7"]
	for field, pair := range map[string][2]string{
		"Item.PosterURL":           {got.Item.PosterURL, "tvdb://still-7"},
		"Item.StillURL":            {got.Item.StillURL, "tvdb://still-7"},
		"Item.BackdropURL":         {got.Item.BackdropURL, "tmdb://backdrop-7"},
		"Item.LogoURL":             {got.Item.LogoURL, "tmdb://logo-7"},
		"SeriesImages.PosterURL":   {got.SeriesImages.PosterURL, "tvdb://poster-7"},
		"SeriesImages.BackdropURL": {got.SeriesImages.BackdropURL, "tmdb://backdrop-7"},
		"SeriesImages.LogoURL":     {got.SeriesImages.LogoURL, "tmdb://logo-7"},
		"SeasonImages.PosterURL":   {got.SeasonImages.PosterURL, "tvdb://season-7"},
	} {
		if pair[0] != "https://cdn.example.test/"+pair[1] {
			t.Errorf("%s = %q, want the resolved URL of %s", field, pair[0], pair[1])
		}
	}
}
