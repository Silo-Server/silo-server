package jellycompat

import (
	"context"
	"fmt"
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
		return (params.Get("is_favorite") == "true" && item.ContentID != "movie-1") || (ids != "" && !slices.Contains(strings.Split(ids, ","), item.ContentID)) ||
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
		return (f.IsFavorite && ep.ContentID != "ep-1") || (f.ContentIDs != nil && !slices.Contains(f.ContentIDs, ep.ContentID)) ||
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

// ceilingSmartMembers is a smart collection limited to one title: its newest,
// "movie-4k", has only a 2160p file, so under a 1080p ceiling the limit picks
// "movie-hd" instead. It records the access each query ran with.
type ceilingSmartMembers struct{ accesses []catalog.AccessFilter }

func (s *ceilingSmartMembers) Preview(_ context.Context, _ catalog.QueryDefinition, access catalog.AccessFilter, _ int) ([]*models.MediaItem, int, error) {
	s.accesses = append(s.accesses, access)
	id := "movie-4k"
	if access.MaxPlaybackQuality != "" {
		id = "movie-hd"
	}
	return []*models.MediaItem{{ContentID: id}}, 1, nil
}

func (s *ceilingSmartMembers) PreviewPage(ctx context.Context, def catalog.QueryDefinition, access catalog.AccessFilter, limit, offset int, _ bool) ([]*models.MediaItem, int, bool, error) {
	items, total, err := s.Preview(ctx, def, access, limit)
	return items, total, false, err
}

func newCeilingSmartCollectionHandler() (*ItemsHandler, *ceilingSmartMembers, *models.LibraryCollection) {
	movies := &mixedBrowseMovies{}
	h, _ := newMixedBrowseHandler(movies)
	h.content = &mixedBrowseMoviesWithLibraries{mixedBrowseMovies: movies}
	h.accessFilter = func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{MaxPlaybackQuality: "1080p"}
	}
	collection := &models.LibraryCollection{ID: "collection-smart", LibraryID: 1, Title: "Newest", Visibility: "visible", CollectionType: "smart", QueryDefinition: []byte(`{"media_scope":"movie","limit":1,"match":"all","groups":[{"match":"all","rules":[{"field":"title","op":"is","value":"Movie 1"}]}]}`)}
	h.collections = &fakeCollectionSource{collections: []*models.LibraryCollection{collection}}
	smart := &ceilingSmartMembers{}
	h.queryExecutor = smart
	return h, smart, collection
}

// A record read of a smart collection (played, favorites, named items) keeps
// the members the viewer's own listing shows and adds those the quality
// ceiling rules out, even when the collection's item limit picks different
// titles with and without the ceiling.
func TestSmartCollectionRecordMembersKeepListedAndRuledOutMovies(t *testing.T) {
	h, smart, collection := newCeilingSmartCollectionHandler()
	listed, err := h.collectionMemberIDs(t.Context(), collectionsTestSession(), collection, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(listed, []string{"movie-hd"}) {
		t.Fatalf("listing members = %v, want [movie-hd]", listed)
	}
	records, err := h.collectionMemberIDs(t.Context(), collectionsTestSession(), collection, true)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Sort(records); !slices.Equal(records, []string{"movie-4k", "movie-hd"}) {
		t.Fatalf("record members = %v, want movie-4k and movie-hd", records)
	}

	// Without a ceiling the two sets are identical. Resolving the entire
	// collection a second time would double the work even for a single ID.
	h.accessFilter = nil
	smart.accesses = nil
	records, err = h.collectionMemberIDs(t.Context(), collectionsTestSession(), collection, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(records, []string{"movie-4k"}) || len(smart.accesses) != 1 {
		t.Errorf("uncapped records = %v in %d reads, want movie-4k in one read", records, len(smart.accesses))
	}

	// If the collection has room for every match, the record read already
	// includes every listed movie, even for a viewer with a ceiling.
	h, smart, collection = newCeilingSmartCollectionHandler()
	collection.QueryDefinition = []byte(`{"media_scope":"movie"}`)
	records, err = h.collectionMemberIDs(t.Context(), collectionsTestSession(), collection, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(records, []string{"movie-4k"}) || len(smart.accesses) != 1 {
		t.Errorf("records without an item limit = %v in %d reads, want movie-4k in one read", records, len(smart.accesses))
	}
}

// Played, favorites and named-item requests under a smart collection read
// records; a plain browse of it does not.
func TestSmartCollectionRecordBrowseKeepsRuledOutMovies(t *testing.T) {
	for _, tc := range []struct {
		params  string
		records bool
	}{
		{"IncludeItemTypes=Movie&SortBy=SortName", false},
		{"IncludeItemTypes=Movie&IsPlayed=true", true},
		{"IncludeItemTypes=Movie&Filters=IsFavorite", true},
		{"IncludeItemTypes=Movie&Ids=movie-hd", true},
	} {
		h, smart, _ := newCeilingSmartCollectionHandler()
		params := strings.Replace(tc.params, "Ids=movie-hd", "Ids="+h.codec.EncodeStringID(EncodedIDItem, "movie-hd"), 1)
		performItemsRequest(t, h, "/Items?"+params+"&ParentId="+h.codec.EncodeStringID(EncodedIDCollection, "collection-smart"))

		uncapped := slices.ContainsFunc(smart.accesses, func(a catalog.AccessFilter) bool { return a.MaxPlaybackQuality == "" })
		if len(smart.accesses) == 0 || uncapped != tc.records {
			t.Errorf("%s: smart queries %+v, want a query without the ceiling %v", tc.params, smart.accesses, tc.records)
		}
	}
}
