package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// mixedBrowseMovies is the media_items browse: it pages two movies, at most
// pageCap per call when set, as a played filter's scan budget can end a page
// short. It records the types and whether each call asked for a count.
type mixedBrowseMovies struct {
	countingContentService
	pageCap int
	types   []string
	counted []bool
	// extra lists more items after the two movies, such as a series.
	extra []upstreamListItem
}

func (s *mixedBrowseMovies) BrowseItems(_ context.Context, _ *Session, params url.Values) (*upstreamBrowseResponse, error) {
	s.types = append(s.types, params.Get("type"))
	s.counted = append(s.counted, params.Get("include_total") == "true")
	all := []upstreamListItem{{ContentID: "movie-1", Type: "movie", Title: "Movie 1"}, {ContentID: "movie-2", Type: "movie", Title: "Movie 2"}}
	all = append(all, s.extra...)
	// movie-1 is the favorite; content_ids is an Ids allowlist.
	all = slices.DeleteFunc(all, func(item upstreamListItem) bool {
		ids, types := params.Get("content_ids"), params.Get("type")
		return (params.Get("is_favorite") != "" && params.Get("is_favorite") != strconv.FormatBool(item.ContentID == "movie-1")) || (ids != "" && !slices.Contains(strings.Split(ids, ","), item.ContentID)) ||
			(types != "" && !slices.Contains(strings.Split(types, ","), item.Type))
	})
	offset, _ := strconv.Atoi(params.Get("offset"))
	limit, _ := strconv.Atoi(params.Get("limit"))
	if s.pageCap > 0 {
		limit = min(limit, s.pageCap)
	}
	page := slicePage(all, offset, limit)
	total := 0
	if params.Get("include_total") == "true" {
		total = len(all)
	}
	// Limit=0 counts without rows, as the catalog's BrowseCount does.
	if params.Get("count_only") == "true" {
		return &upstreamBrowseResponse{Items: []upstreamListItem{}, Total: len(all)}, nil
	}
	return &upstreamBrowseResponse{Items: page, Total: total, HasMore: offset+len(page) < len(all)}, nil
}

// mixedBrowseEpisodes is the episode browse over three episodes of one series.
type mixedBrowseEpisodes struct {
	fakeSeasonEpisodeRepo
	all   []*models.Episode
	pages []catalog.BrowseFilters
	// noFiles names episodes without a live file, which the viewer can't see.
	noFiles map[string]bool
}

// HasFilesByIDs reports every known episode outside noFiles as having a live
// file.
func (r *mixedBrowseEpisodes) HasFilesByIDs(_ context.Context, ids []string) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	for _, episode := range r.all {
		if slices.Contains(ids, episode.ContentID) && !r.noFiles[episode.ContentID] {
			out[episode.ContentID] = true
		}
	}
	return out, nil
}

func (r *mixedBrowseEpisodes) BrowseEpisodes(_ context.Context, seriesID, seasonID string, _ *int, _ string, f catalog.BrowseFilters, _ catalog.AccessFilter, includeTotal bool) ([]*models.Episode, int, error) {
	r.pages = append(r.pages, f)
	// ep-1 is the favorite; ContentIDs is an Ids allowlist.
	all := slices.DeleteFunc(slices.Clone(r.all), func(ep *models.Episode) bool {
		return (f.IsFavorite != nil && *f.IsFavorite != (ep.ContentID == "ep-1")) || (f.ContentIDs != nil && !slices.Contains(f.ContentIDs, ep.ContentID)) ||
			(seriesID != "" && ep.SeriesID != seriesID) || (seasonID != "" && ep.SeasonID != seasonID)
	})
	total := 0
	if includeTotal {
		total = len(all)
	}
	if f.Limit <= 0 {
		return []*models.Episode{}, total, nil
	}
	return slicePage(all, f.Offset, f.Limit), total, nil
}

func (r *mixedBrowseEpisodes) GetByIDs(_ context.Context, ids []string) ([]*models.Episode, error) {
	var out []*models.Episode
	for _, ep := range r.all {
		if slices.Contains(ids, ep.ContentID) {
			out = append(out, ep)
		}
	}
	return out, nil
}

// IncludeItemTypes=Episode,Movie is a union. The media_items browse holds no
// episodes, so the episodes are paged after the other types and counted in
// TotalRecordCount (#4257). The other types are counted only when the total or
// the episodes' offset needs it, and episodes join a page only once the other
// types have run out.
func TestBrowseItemsWithEpisodeAndOtherTypesIncludesEpisodes(t *testing.T) {
	type episodePage struct{ offset, limit int }
	for _, tc := range []struct {
		params       string
		pageCap      int
		wantIDs      []string
		wantTotal    int
		wantCounted  []bool
		wantEpisodes []episodePage
	}{
		{"", 0, []string{"movie-1", "movie-2", "ep-1", "ep-2", "ep-3"}, 5, []bool{true}, []episodePage{{0, 22}}},
		{"&StartIndex=1&Limit=2", 0, []string{"movie-2", "ep-1"}, 5, []bool{true}, []episodePage{{0, 1}}},
		{"&StartIndex=3&Limit=10", 0, []string{"ep-2", "ep-3"}, 5, []bool{true}, []episodePage{{1, 10}}},
		{"&Limit=2", 0, []string{"movie-1", "movie-2"}, 5, []bool{true}, []episodePage{{0, 0}}},
		{"&Limit=0", 0, nil, 5, []bool{true}, []episodePage{{0, 0}}},
		{"&Limit=2&EnableTotalRecordCount=false", 0, []string{"movie-1", "movie-2"}, 0, []bool{false}, nil},
		{"&Limit=10&EnableTotalRecordCount=false", 0, []string{"movie-1", "movie-2", "ep-1", "ep-2", "ep-3"}, 0, []bool{false}, []episodePage{{0, 8}}},
		{"&StartIndex=3&Limit=1&EnableTotalRecordCount=false", 0, []string{"ep-2"}, 0, []bool{false, true}, []episodePage{{1, 1}}},
		{"&Limit=10", 1, []string{"movie-1"}, 5, []bool{true}, []episodePage{{0, 0}}},
		{"&StartIndex=1&Limit=10", 1, []string{"movie-2", "ep-1", "ep-2", "ep-3"}, 5, []bool{true}, []episodePage{{0, 9}}},
		{"&Limit=2000", 0, []string{"movie-1", "movie-2", "ep-1", "ep-2", "ep-3"}, 5, []bool{true}, []episodePage{{0, 998}}},
	} {
		t.Run(fmt.Sprintf("%s/cap=%d", tc.params, tc.pageCap), func(t *testing.T) {
			movies := &mixedBrowseMovies{pageCap: tc.pageCap}
			h, episodes := newMixedBrowseHandler(movies)

			result := performItemsRequest(t, h, "/Items?IncludeItemTypes=Episode,Movie&Recursive=true"+tc.params)

			gotIDs := decodedItemIDs(t, h.codec, result)
			if !slices.Equal(gotIDs, tc.wantIDs) || result.TotalRecordCount != tc.wantTotal {
				t.Fatalf("items = %v total = %d, want %v total %d", gotIDs, result.TotalRecordCount, tc.wantIDs, tc.wantTotal)
			}
			if slices.ContainsFunc(movies.types, func(types string) bool { return types != "movie" }) {
				t.Fatalf("media_items browse types = %v, want only movie", movies.types)
			}
			if !slices.Equal(movies.counted, tc.wantCounted) {
				t.Fatalf("media_items calls counted = %v, want %v", movies.counted, tc.wantCounted)
			}
			var gotEpisodes []episodePage
			for _, page := range episodes.pages {
				gotEpisodes = append(gotEpisodes, episodePage{page.Offset, page.Limit})
			}
			if !slices.Equal(gotEpisodes, tc.wantEpisodes) {
				t.Fatalf("episode pages = %v, want %v", gotEpisodes, tc.wantEpisodes)
			}
		})
	}
}

// Without Recursive, Jellyfin lists a library ParentId's direct children,
// which are never episodes, when Episode comes only from an ExcludeItemTypes
// filter (here the movie, series and episode default). An IncludeItemTypes
// that names Episode there, and any type filter at the user root, searches
// recursively and pages the episodes too.
func TestNonRecursiveMixedBrowseFollowsJellyfinScope(t *testing.T) {
	for _, tc := range []struct {
		name         string
		params       string
		library      bool
		wantIDs      []string
		wantEpisodes bool
	}{
		{"library exclude only", "ExcludeItemTypes=Season", true, []string{"movie-1", "movie-2"}, false},
		{"library include", "IncludeItemTypes=Movie,Episode", true, []string{"movie-1", "movie-2", "ep-1", "ep-2", "ep-3"}, true},
		{"user root exclude only", "ExcludeItemTypes=Season", false, []string{"movie-1", "movie-2", "ep-1", "ep-2", "ep-3"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			movies := &mixedBrowseMovies{}
			h, episodes := newMixedBrowseHandler(movies)
			path := "/Items?" + tc.params
			if tc.library {
				path += "&ParentId=" + h.codec.EncodeIntID(EncodedIDLibrary, 1)
			}

			result := performItemsRequest(t, h, path)

			if gotIDs := decodedItemIDs(t, h.codec, result); !slices.Equal(gotIDs, tc.wantIDs) || result.TotalRecordCount != len(tc.wantIDs) {
				t.Fatalf("items = %v total = %d, want %v total %d", gotIDs, result.TotalRecordCount, tc.wantIDs, len(tc.wantIDs))
			}
			if got := len(episodes.pages) > 0; got != tc.wantEpisodes {
				t.Fatalf("episode pages = %v, want episodes browsed %v", episodes.pages, tc.wantEpisodes)
			}
		})
	}
}

// favoriteMoviesUserData lists the favorites a media_items favorites browse
// finds: the favorite movie, never the favorite episode.
type favoriteMoviesUserData struct{ mockUserDataService }

func (*favoriteMoviesUserData) ListFavorites(context.Context, *Session, int, int) ([]upstreamListItem, error) {
	return []upstreamListItem{{ContentID: "movie-1", Type: "movie", Title: "Movie 1"}}, nil
}

// Favorites and Ids lookups are unions across a mixed IncludeItemTypes too, so
// the favorite or named episodes come back beside the movies (#4546).
func TestFavoritesAndIdsWithEpisodeAndOtherTypesIncludeEpisodes(t *testing.T) {
	for _, tc := range []struct {
		params  string
		ids     []string
		parent  string
		wantIDs []string
	}{
		{"IncludeItemTypes=Movie,Series,Episode&Filters=IsFavorite&Recursive=true", nil, "", []string{"movie-1", "ep-1"}},
		{"IncludeItemTypes=Movie,Series,Episode&Filters=IsFavorite&Recursive=true&SortBy=SortName", nil, "", []string{"movie-1", "ep-1"}},
		{"IncludeItemTypes=Movie,Episode", []string{"movie-2", "ep-2"}, "", []string{"movie-2", "ep-2"}},
		{"IncludeItemTypes=Episode", []string{"movie-2", "ep-2"}, "", []string{"ep-2"}},
		{"IncludeItemTypes=Movie,Episode&Filters=IsFavorite", []string{"movie-1", "movie-2", "ep-1", "ep-3"}, "", []string{"movie-1", "ep-1"}},
		// No IncludeItemTypes means every type, Episode included (#5331).
		{"Filters=IsFavorite&Recursive=true", nil, "", []string{"movie-1", "ep-1"}},
		{"Filters=IsFavorite&Recursive=true&SortBy=SortName", nil, "", []string{"movie-1", "ep-1"}},
		{"SortBy=SortName", []string{"movie-2", "ep-2"}, "", []string{"movie-2", "ep-2"}},
		{"Filters=IsFavorite", []string{"movie-1", "movie-2", "ep-1", "ep-3"}, "", []string{"movie-1", "ep-1"}},
		// IsFavorite=false keeps the rest, unless Filters asks for favorites.
		{"IncludeItemTypes=Movie,Episode&IsFavorite=false&Recursive=true", nil, "", []string{"movie-2", "ep-2", "ep-3"}},
		{"IsFavorite=false", []string{"movie-1", "movie-2", "ep-1", "ep-3"}, "", []string{"movie-2", "ep-3"}},
		{"IncludeItemTypes=Movie,Episode&IsFavorite=false&Filters=IsFavorite&Recursive=true", nil, "", []string{"movie-1", "ep-1"}},
		// A series or season ParentId keeps only its own episodes.
		{"IncludeItemTypes=Episode&Recursive=true", []string{"ep-1", "ep-2"}, "series", []string{"ep-1", "ep-2"}},
		{"IncludeItemTypes=Episode&Recursive=true", []string{"ep-1", "ep-2"}, "other-series", nil},
		{"IncludeItemTypes=Episode&Recursive=true", []string{"ep-1", "ep-3"}, "season-2", []string{"ep-3"}},
		{"IncludeItemTypes=Episode&Recursive=true", []string{"ep-1"}, "collection-1", nil},
		// Other types are no descendants of a series or season (#5332).
		{"IncludeItemTypes=Movie,Episode&Recursive=true", []string{"movie-1", "ep-1"}, "series", []string{"ep-1"}},
		{"IncludeItemTypes=Movie,Episode&Recursive=true", []string{"movie-1", "ep-1", "ep-3"}, "season-2", []string{"ep-3"}},
		{"IncludeItemTypes=Movie&Recursive=true", []string{"movie-1"}, "series", nil},
		{"SortBy=SortName", []string{"movie-1", "ep-2"}, "series", []string{"ep-2"}},
		// A collection ParentId keeps only its members, the episodes of an
		// episode-scoped smart collection included; one the viewer can't see
		// keeps none.
		{"IncludeItemTypes=Movie,Series&Recursive=true", []string{"movie-1", "movie-2"}, "collection-1", []string{"movie-1"}},
		{"IncludeItemTypes=Movie,Episode&Recursive=true", []string{"movie-1", "movie-2", "ep-1"}, "collection-1", []string{"movie-1"}},
		{"IncludeItemTypes=Movie,Episode&Recursive=true", []string{"movie-1", "ep-1", "ep-2"}, "collection-smart", []string{"ep-2"}},
		{"IncludeItemTypes=Episode&Recursive=true", []string{"ep-1", "ep-2"}, "collection-smart", []string{"ep-2"}},
		{"IncludeItemTypes=Movie&Recursive=true", []string{"movie-1"}, "collection-hidden", nil},
		// A recursive lookup under a collection that holds a series keeps the
		// series' episodes too, as the recursive Episode listing does (#5651).
		{"IncludeItemTypes=Episode&Recursive=true", []string{"ep-1", "ep-3"}, "collection-series", []string{"ep-1", "ep-3"}},
		{"IncludeItemTypes=Movie,Episode&Recursive=true", []string{"movie-2", "ep-1"}, "collection-series", []string{"ep-1"}},
		{"IncludeItemTypes=Episode&Recursive=true&IsFavorite=false", []string{"ep-1", "ep-3"}, "collection-series", []string{"ep-3"}},
		// ep-2 has no live file, so the listing leaves it out and so does Ids.
		{"IncludeItemTypes=Episode&Recursive=true", []string{"ep-1", "ep-2"}, "collection-series", []string{"ep-1"}},
		{"IncludeItemTypes=Episode", []string{"ep-1"}, "collection-series", nil},
		{"IncludeItemTypes=Series,Episode&Recursive=true", []string{"ep-1"}, "collection-series", nil},
		// A leaf lookup keeps no member series, as the leaf listing replaces
		// it with its episodes (#5670); other lookups keep it.
		{"Filters=IsNotFolder&Recursive=true&SortBy=SortName", []string{"series", "movie-1"}, "collection-mixed", []string{"movie-1"}},
		{"IsFolder=false&Recursive=true&SortBy=SortName", []string{"series"}, "collection-mixed", nil},
		{"IncludeItemTypes=Series,Episode&Filters=IsNotFolder&Recursive=true", []string{"series", "ep-1"}, "collection-mixed", []string{"ep-1"}},
		{"Recursive=true&SortBy=SortName", []string{"series", "movie-1"}, "collection-mixed", []string{"movie-1", "series"}},
	} {
		t.Run(fmt.Sprintf("%s/Ids=%v/ParentId=%s", tc.params, tc.ids, tc.parent), func(t *testing.T) {
			movies := &mixedBrowseMovies{extra: []upstreamListItem{{ContentID: "series", Type: "series", Title: "Series"}}}
			h, episodes := newMixedBrowseHandler(movies)
			episodes.noFiles = map[string]bool{"ep-2": true}
			h.userData = &favoriteMoviesUserData{}
			h.content = &mixedBrowseMoviesWithLibraries{mixedBrowseMovies: movies}
			h.collections = &fakeCollectionSource{
				collections: []*models.LibraryCollection{
					{ID: "collection-1", LibraryID: 1, Title: "Picks", Visibility: "visible"},
					{ID: "collection-smart", LibraryID: 1, Title: "Episodes", Visibility: "visible", CollectionType: "smart", QueryDefinition: []byte(`{"media_scope":"episode","match":"all","groups":[{"match":"all","rules":[{"field":"show_title","op":"is","value":"Series"}]}]}`)},
					{ID: "collection-hidden", LibraryID: 1, Title: "Hidden", Visibility: "hidden"},
					{ID: "collection-series", LibraryID: 1, Title: "Shows", Visibility: "visible"},
					{ID: "collection-mixed", LibraryID: 1, Title: "Mixed", Visibility: "visible"},
				},
				items: map[string][]*models.LibraryCollectionItem{
					"collection-1":      {{MediaItemID: "movie-1"}},
					"collection-hidden": {{MediaItemID: "movie-1"}},
					"collection-series": {{MediaItemID: "series"}},
					"collection-mixed":  {{MediaItemID: "movie-1"}, {MediaItemID: "series"}},
				},
			}
			h.queryExecutor = &fixedSmartMembers{ids: []string{"ep-2"}}
			path := "/Items?" + tc.params
			if len(tc.ids) > 0 {
				encoded := make([]string, len(tc.ids))
				for i, id := range tc.ids {
					encoded[i] = h.codec.EncodeStringID(EncodedIDItem, id)
				}
				path += "&Ids=" + strings.Join(encoded, ",")
			}
			if tc.parent != "" {
				kind := EncodedIDItem
				switch {
				case strings.HasPrefix(tc.parent, "season"):
					kind = EncodedIDSeason
				case strings.HasPrefix(tc.parent, "collection"):
					kind = EncodedIDCollection
				}
				path += "&ParentId=" + h.codec.EncodeStringID(kind, tc.parent)
			}

			result := performItemsRequest(t, h, path)

			if gotIDs := decodedItemIDs(t, h.codec, result); !slices.Equal(gotIDs, tc.wantIDs) || result.TotalRecordCount != len(tc.wantIDs) {
				t.Fatalf("items = %v total = %d, want %v total %d", gotIDs, result.TotalRecordCount, tc.wantIDs, len(tc.wantIDs))
			}
		})
	}
}

// favoriteLeavesUserData marks movie-1 and ep-1 as the profile's favorites.
type favoriteLeavesUserData struct{ mockUserDataService }

func (*favoriteLeavesUserData) ListFavoritesByMediaItems(context.Context, *Session, []string) (map[string]bool, error) {
	return map[string]bool{"movie-1": true, "ep-1": true}, nil
}

// IsFavorite=false takes favorites out of a list and nothing else, so lists
// that hold episodes without it keep the episodes that are not favorites.
func TestIsFavoriteFalseKeepsOtherEpisodes(t *testing.T) {
	for _, tc := range []struct {
		parent, params string
		wantIDs        []string
		wantTotal      int
	}{
		{"", "SearchTerm=two&Recursive=true", []string{"movie-2", "ep-2", "ep-3"}, 3},
		{"", "Filters=IsResumable&Recursive=true", []string{"movie-2", "ep-2", "ep-3"}, 3},
		{"", "Filters=IsPlayed&Recursive=true", []string{"movie-2", "ep-2", "ep-3"}, 3},
		{"", "Recursive=true", []string{"movie-2"}, 1},
		// These list no episodes without IsFavorite=false either.
		{"", "SearchTerm=two&IsPlayed=false&Recursive=true", []string{"movie-2"}, 1},
		{"", "SearchTerm=two&SortBy=SortName&Recursive=true", []string{"movie-2"}, 1},
		{"library", "SearchTerm=two", []string{"movie-2", "ep-2", "ep-3"}, 3},
		{"library", "", []string{"movie-2"}, 1},
		{"collection-smart", "", []string{"ep-2"}, 1},
		{"collection-smart", "IncludeItemTypes=Episode", []string{"ep-2"}, 1},
		{"collection-smart", "IncludeItemTypes=Episode&Limit=0", nil, 1},
		{"collection-smart", "IncludeItemTypes=Episode&Recursive=true", []string{"ep-2"}, 1},
		{"collection-mixed", "Filters=IsNotFolder&Recursive=true", []string{"ep-2", "ep-3"}, 2},
		{"collection-mixed", "IncludeItemTypes=Episode&Recursive=true&StartIndex=1&Limit=1", []string{"ep-3"}, 2},
	} {
		t.Run(tc.parent+"/"+tc.params, func(t *testing.T) {
			movies := &mixedBrowseMovies{}
			h, episodes := newMixedBrowseHandler(movies)
			episodes.bySeason = map[string][]*models.Episode{
				episodeBySeasonKey("series", 1): episodes.all[:2],
				episodeBySeasonKey("series", 2): episodes.all[2:],
			}
			h.userData = &favoriteLeavesUserData{}
			h.content = &mixedBrowseMoviesWithLibraries{mixedBrowseMovies: movies}
			h.collections = &fakeCollectionSource{
				collections: []*models.LibraryCollection{
					{ID: "collection-smart", LibraryID: 1, Title: "Episodes", Visibility: "visible", CollectionType: "smart", QueryDefinition: []byte(`{"media_scope":"episode","match":"all","groups":[{"match":"all","rules":[{"field":"show_title","op":"is","value":"Series"}]}]}`)},
					{ID: "collection-mixed", LibraryID: 1, Title: "Mixed", Visibility: "visible"},
				},
				items: map[string][]*models.LibraryCollectionItem{
					"collection-mixed": {{MediaItemID: "movie-1"}, {MediaItemID: "series"}},
				},
			}
			h.queryExecutor = &fixedSmartMembers{ids: []string{"ep-1", "ep-2"}}
			path := "/Items?IsFavorite=False&" + tc.params
			switch tc.parent {
			case "":
			case "library":
				path += "&ParentId=" + h.codec.EncodeIntID(EncodedIDLibrary, 1)
			default:
				path += "&ParentId=" + h.codec.EncodeStringID(EncodedIDCollection, tc.parent)
			}

			result := performItemsRequest(t, h, path)

			if gotIDs := decodedItemIDs(t, h.codec, result); !slices.Equal(gotIDs, tc.wantIDs) || result.TotalRecordCount != tc.wantTotal {
				t.Fatalf("items = %v total = %d, want %v total %d", gotIDs, result.TotalRecordCount, tc.wantIDs, tc.wantTotal)
			}
		})
	}
}

// The SQLite user store binds one variable per ID, so a collection with more
// members than SQLite allows in a statement is looked up in batches.
func TestDropFavoritesFromMoreMembersThanSQLiteBinds(t *testing.T) {
	store := newJellycompatUserStore(t)
	members := make([]string, 33_000)
	for i := range members {
		members[i] = fmt.Sprintf("ep-%05d", i)
	}
	for _, id := range []string{members[0], members[len(members)-1]} {
		if _, err := store.AddFavorite(t.Context(), "p1", id); err != nil {
			t.Fatal(err)
		}
	}
	h := &ItemsHandler{userData: &directUserDataService{storeProvider: compatTestUserStoreProvider{store: store}}}
	got, err := h.dropFavorites(t.Context(), &Session{StreamAppUserID: 1, ProfileID: "p1"}, itemsQuery{isFavorite: new(false)}, members)
	if err != nil || !slices.Equal(got, members[1:len(members)-1]) {
		t.Fatalf("kept %d members, err=%v, want all but the first and last", len(got), err)
	}
}

// Items/Counts reads isFavorite=false as the items that are not favorites, box
// sets included, and a value that is no boolean as no filter.
func TestItemCountsByFavorite(t *testing.T) {
	for query, want := range map[string]itemCountsDTO{
		"":                  {MovieCount: 2, EpisodeCount: 3, BoxSetCount: 1, ItemCount: 6},
		"?isFavorite=true":  {MovieCount: 1, EpisodeCount: 1, ItemCount: 2},
		"?isFavorite=false": {MovieCount: 1, EpisodeCount: 2, BoxSetCount: 1, ItemCount: 4},
		"?isFavorite=FaLsE": {MovieCount: 1, EpisodeCount: 2, BoxSetCount: 1, ItemCount: 4},
		"?isFavorite=maybe": {MovieCount: 2, EpisodeCount: 3, BoxSetCount: 1, ItemCount: 6},
	} {
		movies := &mixedBrowseMovies{}
		h, _ := newMixedBrowseHandler(movies)
		h.content = &mixedBrowseMoviesWithLibraries{mixedBrowseMovies: movies}
		h.collections = &fakeCollectionSource{collections: []*models.LibraryCollection{{ID: "collection-1", LibraryID: 1, Title: "Picks", Visibility: "visible"}}}
		req := httptest.NewRequest(http.MethodGet, "/Items/Counts"+query, nil)
		rec := httptest.NewRecorder()
		h.HandleItemCounts(rec, req.WithContext(context.WithValue(req.Context(), compatSessionKey, collectionsTestSession())))
		var got itemCountsDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got != want {
			t.Fatalf("Items/Counts%s = %+v err=%v, want %+v", query, got, err, want)
		}
	}
}

// Latest, seasons and episodes have no IsFavorite parameter in Jellyfin, so
// false there must not hide favorites; HandleItems and HandleItemCounts read it
// themselves.
func TestSharedItemsQueryIgnoresIsFavoriteFalse(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/Items/Latest?IsFavorite=false", nil)
	if got := buildBrowseParams(parseItemsQuery(req, NewResourceIDCodec())).Get("is_favorite"); got != "" {
		t.Fatalf("is_favorite = %q, want no filter", got)
	}
}

// An Ids list that names a collection beside episodes matches the named items
// against the filters before adding the collection, and the episodes, which
// the media_items browse holds none of, match through the episode browse
// (#5342). Paging and TotalRecordCount cover the whole list.
func TestIdsNamingCollectionAndEpisodesIncludeEpisodes(t *testing.T) {
	for _, tc := range []struct {
		params  string
		ids     []string
		wantIDs []string
	}{
		{"IncludeItemTypes=BoxSet,Episode", []string{"collection-1", "ep-1"}, []string{"ep-1", "collection-1"}},
		{"IncludeItemTypes=BoxSet,Episode,Movie", []string{"collection-1", "ep-2", "movie-1"}, []string{"ep-2", "movie-1", "collection-1"}},
		{"IncludeItemTypes=BoxSet,Movie", []string{"collection-1", "ep-1", "movie-1"}, []string{"movie-1", "collection-1"}},
		{"IncludeItemTypes=Episode", []string{"collection-1", "ep-1", "movie-1"}, []string{"ep-1"}},
		{"Filters=IsFavorite", []string{"collection-1", "ep-1", "ep-2", "movie-1", "movie-2"}, []string{"ep-1", "movie-1"}},
		{"IncludeItemTypes=BoxSet,Episode&StartIndex=1&Limit=1", []string{"ep-1", "collection-1", "ep-2"}, []string{"ep-2"}},
		// Limit=0 counts every named match, the movie included, and lists none.
		{"IncludeItemTypes=BoxSet,Episode,Movie&Limit=0", []string{"collection-1", "ep-1", "movie-1"}, nil},
	} {
		t.Run(tc.params+"/Ids="+strings.Join(tc.ids, ","), func(t *testing.T) {
			movies := &mixedBrowseMovies{}
			h, _ := newMixedBrowseHandler(movies)
			h.userData = &favoriteMoviesUserData{}
			h.content = &mixedBrowseMoviesWithLibraries{mixedBrowseMovies: movies}
			h.collections = &fakeCollectionSource{collections: []*models.LibraryCollection{
				{ID: "collection-1", LibraryID: 1, Title: "Collection", Visibility: "visible"},
			}}
			encoded := make([]string, len(tc.ids))
			for i, id := range tc.ids {
				kind := EncodedIDItem
				if strings.HasPrefix(id, "collection") {
					kind = EncodedIDCollection
				}
				encoded[i] = h.codec.EncodeStringID(kind, id)
			}

			result := performItemsRequest(t, h, "/Items?"+tc.params+"&Ids="+strings.Join(encoded, ","))

			var gotIDs []string
			for _, item := range result.Items {
				kind := EncodedIDItem
				if item.Type == itemTypeBoxSet {
					kind = EncodedIDCollection
				}
				id, err := h.codec.DecodeStringID(kind, item.ID)
				if err != nil {
					t.Fatalf("item id %q: %v", item.ID, err)
				}
				gotIDs = append(gotIDs, id)
			}
			wantTotal := len(tc.wantIDs)
			if strings.Contains(tc.params, "StartIndex=1") || strings.Contains(tc.params, "Limit=0") {
				wantTotal = 3
			}
			if !slices.Equal(gotIDs, tc.wantIDs) || result.TotalRecordCount != wantTotal {
				t.Fatalf("items = %v total = %d, want %v total %d", gotIDs, result.TotalRecordCount, tc.wantIDs, wantTotal)
			}
		})
	}
}

// fixedSmartMembers is a smart collection query that matches ids.
type fixedSmartMembers struct{ ids []string }

func (f *fixedSmartMembers) Preview(_ context.Context, _ catalog.QueryDefinition, _ catalog.AccessFilter, limit int) ([]*models.MediaItem, int, error) {
	items := make([]*models.MediaItem, 0, len(f.ids))
	for _, id := range f.ids[:min(limit, len(f.ids))] {
		items = append(items, &models.MediaItem{ContentID: id})
	}
	return items, len(f.ids), nil
}

func (f *fixedSmartMembers) PreviewPage(ctx context.Context, def catalog.QueryDefinition, access catalog.AccessFilter, limit, offset int, _ bool) ([]*models.MediaItem, int, bool, error) {
	items, total, err := f.Preview(ctx, def, access, offset+limit)
	return items[min(offset, len(items)):], total, offset+limit < total, err
}

// mixedBrowseMoviesWithLibraries also lists library 1, which holds the
// collection.
type mixedBrowseMoviesWithLibraries struct{ *mixedBrowseMovies }

func (*mixedBrowseMoviesWithLibraries) ListUserLibraries(context.Context, *Session) ([]upstreamUserLibrary, error) {
	return []upstreamUserLibrary{{ID: 1, Name: "Movies", Type: "movies"}}, nil
}

// Jellyfin's /Shows/{id}/Episodes has no Ids filter, so an Ids parameter
// there still lists the whole series.
func TestShowEpisodesIgnoresIds(t *testing.T) {
	h, _ := newMixedBrowseHandler(&mixedBrowseMovies{countingContentService: countingContentService{seasons: []upstreamSeason{
		{ContentID: "season-1", SeasonNumber: 1}, {ContentID: "season-2", SeasonNumber: 2},
	}}})
	seriesID := h.codec.EncodeStringID(EncodedIDItem, "series")

	result := performEpisodesRequest(t, h, "/Shows/"+seriesID+"/Episodes?Ids="+h.codec.EncodeStringID(EncodedIDItem, "ep-2"), seriesID)

	if gotIDs := decodedItemIDs(t, h.codec, result); !slices.Equal(gotIDs, []string{"ep-1", "ep-2", "ep-3"}) || result.TotalRecordCount != 3 {
		t.Fatalf("items = %v total = %d, want every episode of the series", gotIDs, result.TotalRecordCount)
	}
}

// newMixedBrowseHandler serves movies' media_items browse and three episodes
// of one series.
func newMixedBrowseHandler(movies *mixedBrowseMovies) (*ItemsHandler, *mixedBrowseEpisodes) {
	codec := NewResourceIDCodec()
	episodes := &mixedBrowseEpisodes{all: []*models.Episode{
		{ContentID: "ep-1", SeriesID: "series", SeasonNumber: 1, EpisodeNumber: 1, Title: "One"},
		{ContentID: "ep-2", SeriesID: "series", SeasonNumber: 1, EpisodeNumber: 2, Title: "Two"},
		{ContentID: "ep-3", SeriesID: "series", SeasonID: "season-2", SeasonNumber: 2, EpisodeNumber: 1, Title: "Three"},
	}}
	return &ItemsHandler{
		catalogUserState: true,
		content:          movies,
		episodeRepo:      episodes,
		itemRepo: &fakeBatchItemRepo{items: map[string]*models.MediaItem{
			"movie-1": {ContentID: "movie-1", Type: "movie", Title: "Movie 1"},
			"series":  {ContentID: "series", Type: "series", Title: "Series"},
		}},
		codec:    codec,
		mapper:   newMapper(codec, &config.Config{}),
		userData: &mockUserDataService{},
	}, episodes
}

func decodedItemIDs(t *testing.T, codec *ResourceIDCodec, result queryResultDTO) []string {
	t.Helper()
	var ids []string
	for _, item := range result.Items {
		id, err := codec.DecodeStringID(EncodedIDItem, item.ID)
		if err != nil {
			t.Fatalf("item id %q: %v", item.ID, err)
		}
		ids = append(ids, id)
	}
	return ids
}
