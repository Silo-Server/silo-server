package jellycompat

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// pagedLibraryContent is a media_items browse over n movies. It caps a page at
// compatBrowseMaxLimit, as the catalog does, and records each call's limit,
// offset and whether it asked for the total.
type pagedLibraryContent struct {
	countingContentService
	n     int
	calls []pagedLibraryCall
}

type pagedLibraryCall struct {
	limit, offset int
	total         bool
	sort          string
}

func (s *pagedLibraryContent) BrowseItems(_ context.Context, _ *Session, params url.Values) (*upstreamBrowseResponse, error) {
	limit, _ := strconv.Atoi(params.Get("limit"))
	offset, _ := strconv.Atoi(params.Get("offset"))
	wantTotal := params.Get("include_total") != "false"
	s.calls = append(s.calls, pagedLibraryCall{limit, offset, wantTotal, params.Get("sort")})
	limit = min(limit, compatBrowseMaxLimit)
	end := min(offset+limit, s.n)
	items := []upstreamListItem{}
	for i := offset; i < end; i++ {
		items = append(items, upstreamListItem{ContentID: fmt.Sprintf("movie-%d", i), Type: "movie", Title: fmt.Sprintf("Movie %d", i)})
	}
	total := 0
	if wantTotal {
		total = s.n
	}
	return &upstreamBrowseResponse{Items: items, Total: total, HasMore: end < s.n}, nil
}

// Jellyfin returns every matching item when Limit is absent, and Seerr's
// library sync reads a library in one such request (#5312). An explicit Limit
// keeps paging, and Limit=0 still only counts.
func TestBrowseItemsWithoutLimitReturnsEveryItem(t *testing.T) {
	for _, tc := range []struct {
		params    string
		wantCount int
		wantFirst string
		wantCalls []pagedLibraryCall
	}{
		{"", 2037, "movie-0", []pagedLibraryCall{{1000, 0, true, "sort_title"}, {1000, 1000, false, "sort_title"}, {1000, 2000, false, "sort_title"}}},
		{"&StartIndex=1000", 1037, "movie-1000", []pagedLibraryCall{{1000, 1000, true, "sort_title"}, {1000, 2000, false, "sort_title"}}},
		{"&Limit=24", 24, "movie-0", []pagedLibraryCall{{24, 0, true, "sort_title"}}},
		{"&Limit=0", 0, "", []pagedLibraryCall{{1, 0, true, "sort_title"}}},
	} {
		t.Run(tc.params, func(t *testing.T) {
			content := &pagedLibraryContent{n: 2037}
			codec := NewResourceIDCodec()
			h := &ItemsHandler{
				catalogUserState: true,
				content:          content,
				codec:            codec,
				mapper:           newMapper(codec, &config.Config{}),
				userData:         &mockUserDataService{},
			}

			result := performItemsRequest(t, h, "/Items?IncludeItemTypes=Movie,Series&Recursive=true&SortBy=SortName"+tc.params)

			ids := decodedItemIDs(t, codec, result)
			if len(ids) != tc.wantCount || result.TotalRecordCount != 2037 {
				t.Fatalf("items = %d total = %d, want %d total 2037", len(ids), result.TotalRecordCount, tc.wantCount)
			}
			if tc.wantFirst != "" && ids[0] != tc.wantFirst {
				t.Fatalf("first item = %q, want %q", ids[0], tc.wantFirst)
			}
			if fmt.Sprint(content.calls) != fmt.Sprint(tc.wantCalls) {
				t.Fatalf("browse calls = %v, want %v", content.calls, tc.wantCalls)
			}
		})
	}
}

// countingUserData records the IDs each favorites and progress lookup names.
// Every 500th movie is a favorite with progress, so each lookup returns some.
type countingUserData struct {
	mockUserDataService
	favoriteLookups, progressLookups []int
}

// markedMovie reports whether countingUserData gives the movie state.
func markedMovie(id string) bool {
	var n int
	_, err := fmt.Sscanf(id, "movie-%d", &n)
	return err == nil && n%500 == 0
}

func (u *countingUserData) ListFavoritesByMediaItems(_ context.Context, _ *Session, ids []string) (map[string]bool, error) {
	u.favoriteLookups = append(u.favoriteLookups, len(ids))
	favorites := map[string]bool{}
	for _, id := range ids {
		if markedMovie(id) {
			favorites[id] = true
		}
	}
	return favorites, nil
}

func (u *countingUserData) ListProgressByMediaItems(_ context.Context, _ *Session, ids []string) (map[string]*upstreamProgress, error) {
	u.progressLookups = append(u.progressLookups, len(ids))
	progress := map[string]*upstreamProgress{}
	for _, id := range ids {
		if markedMovie(id) {
			progress[id] = &upstreamProgress{MediaItemID: id, PositionSeconds: 60, DurationSeconds: 600}
		}
	}
	return progress, nil
}

// A browse without Limit can list a whole library. Its user state is read in
// lookups of at most 1,000 IDs, as the SQLite user store binds one parameter
// per ID; a random order is read in a stable order and shuffled once, so no
// item is skipped between pages.
func TestBrowseItemsWithoutLimitBoundsLookupsAndShufflesOnce(t *testing.T) {
	content := &pagedLibraryContent{n: 2037}
	userData := &countingUserData{}
	codec := NewResourceIDCodec()
	h := &ItemsHandler{
		catalogUserState: true,
		content:          content,
		codec:            codec,
		mapper:           newMapper(codec, &config.Config{}),
		userData:         userData,
	}

	result := performItemsRequest(t, h, "/Items?IncludeItemTypes=Movie&Recursive=true&SortBy=Random")

	ids := decodedItemIDs(t, codec, result)
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	if len(slices.Compact(sorted)) != 2037 {
		t.Fatalf("items = %d distinct of %d, want all 2037 once", len(slices.Compact(sorted)), len(ids))
	}
	for _, call := range content.calls {
		if call.sort != "sort_title" {
			t.Fatalf("browse call sort = %q, want the stable title order", call.sort)
		}
	}
	if want := []int{1000, 1000, 37}; !slices.Equal(userData.favoriteLookups, want) || !slices.Equal(userData.progressLookups, want) {
		t.Fatalf("favorite lookups = %v progress lookups = %v, want %v", userData.favoriteLookups, userData.progressLookups, want)
	}
	// The marked movies fall in all three lookups, and each keeps its state.
	var marked []string
	for i, item := range result.Items {
		state := item.UserData != nil && item.UserData.IsFavorite && item.UserData.PlaybackPositionTicks == 60*10_000_000
		if state != markedMovie(ids[i]) {
			t.Fatalf("%s user data = %+v, want favorite and 60 s in only for every 500th movie", ids[i], item.UserData)
		}
		if state {
			marked = append(marked, ids[i])
		}
	}
	slices.Sort(marked)
	if want := []string{"movie-0", "movie-1000", "movie-1500", "movie-2000", "movie-500"}; !slices.Equal(marked, want) {
		t.Fatalf("movies with user state = %v, want %v", marked, want)
	}
}

// A random browse with StartIndex shuffles every match and then skips
// StartIndex of them, so the items it returns can be any of the library's,
// not only those after StartIndex in title order.
func TestBrowseItemsWithoutLimitShufflesBeforeStartIndex(t *testing.T) {
	content := &pagedLibraryContent{n: 2037}
	codec := NewResourceIDCodec()
	h := &ItemsHandler{
		catalogUserState: true,
		content:          content,
		codec:            codec,
		mapper:           newMapper(codec, &config.Config{}),
		userData:         &mockUserDataService{},
	}

	result := performItemsRequest(t, h, "/Items?IncludeItemTypes=Movie&Recursive=true&SortBy=Random&StartIndex=1000")

	ids := decodedItemIDs(t, codec, result)
	if len(ids) != 1037 || result.TotalRecordCount != 2037 {
		t.Fatalf("items = %d total = %d, want 1037 total 2037", len(ids), result.TotalRecordCount)
	}
	if content.calls[0].offset != 0 {
		t.Fatalf("first browse offset = %d, want 0: every match is read before the shuffle", content.calls[0].offset)
	}
	early := 0
	for _, id := range ids {
		var n int
		if _, err := fmt.Sscanf(id, "movie-%d", &n); err == nil && n < 1000 {
			early++
		}
	}
	// About half of a uniform shuffle's last 1,037 come from the first 1,000
	// in title order; none did when StartIndex was skipped first.
	if early == 0 {
		t.Fatal("no item from before StartIndex in title order came back")
	}
}

// detailBatchContent records the IDs each detail batch names.
type detailBatchContent struct {
	pagedLibraryContent
	batches []int
}

func (s *detailBatchContent) GetItemDetailsByIDs(_ context.Context, _ *Session, ids []string, _ *int, _ detailBatchOptions) (map[string]*upstreamItemDetail, error) {
	s.batches = append(s.batches, len(ids))
	return map[string]*upstreamItemDetail{}, nil
}

// A browse without Limit that asks for detail fields reads details a catalog
// page at a time, so no batch names the whole library.
func TestBrowseItemsWithoutLimitBoundsDetailBatches(t *testing.T) {
	content := &detailBatchContent{pagedLibraryContent: pagedLibraryContent{n: 2037}}
	codec := NewResourceIDCodec()
	h := &ItemsHandler{
		catalogUserState: true,
		content:          content,
		codec:            codec,
		mapper:           newMapper(codec, &config.Config{}),
		userData:         &mockUserDataService{},
	}

	result := performItemsRequest(t, h, "/Items?IncludeItemTypes=Movie&Recursive=true&Fields=MediaSources")

	if len(result.Items) != 2037 {
		t.Fatalf("items = %d, want 2037", len(result.Items))
	}
	if want := []int{1000, 1000, 37}; !slices.Equal(content.batches, want) {
		t.Fatalf("detail batches = %v, want %v", content.batches, want)
	}
}

// With a user store outside PostgreSQL, Silo filters the catalog itself. A
// browse without Limit scans the catalog once, not once per 1,000 matches.
func TestBrowseItemsWithoutLimitScansConfiguredStoreOnce(t *testing.T) {
	source := &stubBrowseSource{}
	for i := range 2037 {
		source.items = append(source.items, &models.MediaItem{ContentID: fmt.Sprintf("movie-%d", i), Type: "movie"})
	}
	h := &ItemsHandler{content: &directContentService{browseRepo: source, storeProvider: &rollupPageStore{}}}

	result, err := h.browseAllItems(t.Context(), &Session{StreamAppUserID: 1, ProfileID: "profile-1"},
		itemsQuery{isFavorite: true, enableTotalRecordCount: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 2037 || result.Total != 2037 {
		t.Fatalf("items = %d total = %d, want 2037", len(result.Items), result.Total)
	}
	for i := 1; i < len(source.calls); i++ {
		if source.calls[i].filters.Offset <= source.calls[i-1].filters.Offset {
			t.Fatalf("catalog read %d restarts at offset %d, after %d", i, source.calls[i].filters.Offset, source.calls[i-1].filters.Offset)
		}
	}
}
