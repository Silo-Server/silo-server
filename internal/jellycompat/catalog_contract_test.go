package jellycompat

import (
	"context"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestItemsQueryCombinedCatalogFilters(t *testing.T) {
	q := parseItemsQuery(httptest.NewRequest("GET", "/Items?Genres=Drama%7CComedy&Years=2020,2024&SearchTerm=Film&Filters=IsFavorite,IsPlayed&StartIndex=2&Limit=1", nil), NewResourceIDCodec())
	params := buildBrowseParams(q)
	for key, want := range map[string]string{"genres": "Drama|Comedy", "years": "2020,2024", "search_term": "Film", "is_favorite": "true", "is_played": "true", "offset": "2", "limit": "1"} {
		if params.Get(key) != want {
			t.Errorf("%s = %q, want %q", key, params.Get(key), want)
		}
	}
	if !q.hasIntersectingFilters() {
		t.Fatal("combined request must use shared catalog predicates")
	}
}

// The Jellyfin SDKs send a list by repeating the parameter once per entry;
// other clients join it into one value. Both forms must ask for the same
// items: Jellyfin Web's library view repeats its filters.
func TestItemsQueryRepeatedListsMatchJoined(t *testing.T) {
	codec := NewResourceIDCodec()
	drama, comedy := codec.EncodeStringID(EncodedIDGenre, "Drama"), codec.EncodeStringID(EncodedIDGenre, "Comedy")
	person := codec.EncodeIntID(EncodedIDPerson, 7)
	parse := func(params string) itemsQuery {
		return parseItemsQuery(httptest.NewRequest("GET", "/Items?"+params, nil), codec)
	}
	for _, tc := range []struct{ name, repeated, joined, browseParam, want string }{
		{"genre names with a comma", "Genres=Action%2C+Adventure&Genres=Drama%7CHorror", "Genres=Action%2C+Adventure%7CDrama%7CHorror", "genres", "Action, Adventure|Drama|Horror"},
		{"years", "Years=2020&Years=2021,2022", "Years=2020,2021,2022", "years", "2020,2021,2022"},
		{"genre ids", "GenreIds=" + drama + "&GenreIds=" + comedy, "GenreIds=" + drama + "," + comedy, "genres", "Drama|Comedy"},
		{"person ids", "PersonIds=unknown&PersonIds=" + person, "PersonIds=unknown," + person, "person_id", "7"},
		{"filters", "Filters=Likes&Filters=IsPlayed&Filters=IsFavorite&Filters=IsNotFolder&Filters=IsResumable", "Filters=Likes,IsPlayed,IsFavorite,IsNotFolder,IsResumable", "is_favorite", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, joined := parse(tc.repeated), parse(tc.joined)
			if !reflect.DeepEqual(got, joined) {
				t.Errorf("%s parsed as\n%+v\nwant the same as %s\n%+v", tc.repeated, got, tc.joined, joined)
			}
			if value := buildBrowseParams(got).Get(tc.browseParam); value != tc.want || got.matchesNothing() {
				t.Errorf("%s browses %s=%q (matches nothing: %v), want %q", tc.repeated, tc.browseParam, value, got.matchesNothing(), tc.want)
			}
		})
	}
}

// A folder filter must not remove episodes a request lists without Recursive: a
// library's resume and played lists, and a series without its seasons. A plain
// browse of either lists none.
func TestFolderFilterKeepsListedEpisodes(t *testing.T) {
	codec := NewResourceIDCodec()
	library, series := "ParentId="+codec.EncodeIntID(EncodedIDLibrary, 1), "ParentId="+codec.EncodeStringID(EncodedIDItem, "series")
	for params, want := range map[string][]string{
		library + "&Filters=IsNotFolder&Filters=IsResumable": {compatMovieType, compatEpisodeType},
		library + "&Filters=IsNotFolder&Filters=IsPlayed":    {compatMovieType, compatEpisodeType},
		library + "&Filters=IsNotFolder&Filters=IsUnplayed":  {compatMovieType},
		library + "&Filters=IsNotFolder,IsPlayed,IsFavorite": {compatMovieType},
		series + "&IsFolder=false&ExcludeItemTypes=Season":   {compatMovieType, compatEpisodeType},
		series + "&IsFolder=false":                           nil,
	} {
		query := parseItemsQuery(httptest.NewRequest("GET", "/Items?"+params, nil), codec)
		query.excludeFolders()
		if !reflect.DeepEqual(query.itemTypes, want) {
			t.Errorf("%s lists %v, want %v", params, query.itemTypes, want)
		}
	}
}

type boundedEpisodeContractRepo struct {
	fakeSeasonEpisodeRepo
	filters            catalog.BrowseFilters
	access             catalog.AccessFilter
	seriesID, seasonID string
	seasonNumber       *int
	includeTotal       bool
}

func (r *boundedEpisodeContractRepo) BrowseEpisodes(_ context.Context, seriesID, seasonID string, seasonNumber *int, _ string, filters catalog.BrowseFilters, access catalog.AccessFilter, includeTotal bool) ([]*models.Episode, int, error) {
	r.filters = filters
	r.access = access
	r.seriesID = seriesID
	r.seasonID = seasonID
	r.seasonNumber = seasonNumber
	r.includeTotal = includeTotal
	total := 0
	if includeTotal {
		total = 6
	}
	return []*models.Episode{{ContentID: "selected", SeriesID: seriesID, SeasonNumber: 2, EpisodeNumber: 4}}, total, nil
}
func TestParentEpisodesComposeFiltersBeforePage(t *testing.T) {
	for _, tc := range []struct {
		name, totalParam string
		includeTotal     bool
	}{
		{name: "default", includeTotal: true},
		{name: "disabled", totalParam: "&EnableTotalRecordCount=false"},
	} {
		for _, route := range []string{"items", "shows"} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				codec := NewResourceIDCodec()
				repo := &boundedEpisodeContractRepo{}
				svc := &countingContentService{seasons: []upstreamSeason{{ContentID: "season2", SeasonNumber: 2, EpisodeCount: 20}}}
				h := &ItemsHandler{catalogUserState: true, content: svc, episodeRepo: repo, codec: codec, mapper: newMapper(codec, &config.Config{}), userData: &mockUserDataService{}, accessFilter: func(context.Context, int, string) catalog.AccessFilter {
					return catalog.AccessFilter{AllowedLibraryIDs: []int{3}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}
				}}
				seriesID := codec.EncodeStringID(EncodedIDItem, "series")
				params := "IncludeItemTypes=Episode&Genres=Drama&Years=2024&IsFavorite=true&IsPlayed=false&StartIndex=3&Limit=1&Season=2" + tc.totalParam
				var result queryResultDTO
				if route == "shows" {
					result = performEpisodesRequest(t, h, "/Shows/"+seriesID+"/Episodes?"+params, seriesID)
				} else {
					result = performItemsRequest(t, h, "/Items?ParentId="+seriesID+"&"+params)
				}
				if repo.seriesID != "series" || repo.seasonNumber == nil || *repo.seasonNumber != 2 || repo.filters.IsPlayed == nil || *repo.filters.IsPlayed || !repo.filters.IsFavorite || repo.filters.ProfileID == "" || repo.filters.Offset != 3 || repo.filters.Limit != 1 || len(repo.filters.Genres) != 1 || len(repo.filters.Years) != 1 || repo.access.MaxContentRating != "PG" || repo.includeTotal != tc.includeTotal {
					t.Fatalf("lost parent predicate or count option: %+v", repo)
				}
				wantTotal := 0
				if tc.includeTotal {
					wantTotal = 6
				}
				if len(result.Items) != 1 || result.TotalRecordCount != wantTotal || result.StartIndex != 3 {
					t.Fatalf("incorrect bounded page: %+v", result)
				}
			})
		}
	}
}

// An episode's Jellyfin SortName is built from its season and episode
// numbers, so a SortName sort of a series' episodes keeps season and episode
// order, while Name sorts by episode title. Jellyfin Android TV's "Play all"
// asks /Shows/{id}/Episodes for sortBy=SortName (#5193).
func TestParentEpisodesSortNameKeepsEpisodeOrder(t *testing.T) {
	for _, tc := range []struct {
		name, params, wantSort, wantOrder string
	}{
		{name: "sort name", params: "&SortBy=SortName", wantSort: "", wantOrder: "asc"},
		{name: "sort name descending", params: "&SortBy=SortName&SortOrder=Descending", wantSort: "", wantOrder: catalog.BrowseOrderDescending},
		{name: "name", params: "&SortBy=Name", wantSort: catalog.BrowseSortTitle, wantOrder: "asc"},
	} {
		for _, route := range []string{"items", "shows"} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				codec := NewResourceIDCodec()
				repo := &boundedEpisodeContractRepo{}
				svc := &countingContentService{seasons: []upstreamSeason{{ContentID: "season2", SeasonNumber: 2, EpisodeCount: 20}}}
				h := &ItemsHandler{catalogUserState: true, content: svc, episodeRepo: repo, codec: codec, mapper: newMapper(codec, &config.Config{}), userData: &mockUserDataService{}}
				seriesID := codec.EncodeStringID(EncodedIDItem, "series")
				if route == "shows" {
					performEpisodesRequest(t, h, "/Shows/"+seriesID+"/Episodes?isMissing=false"+tc.params, seriesID)
				} else {
					performItemsRequest(t, h, "/Items?ParentId="+seriesID+"&IncludeItemTypes=Episode&Recursive=true"+tc.params)
				}
				if repo.filters.Sort != tc.wantSort || repo.filters.Order != tc.wantOrder {
					t.Fatalf("episode browse sort = %q %q, want %q %q", repo.filters.Sort, repo.filters.Order, tc.wantSort, tc.wantOrder)
				}
			})
		}
	}
}

// Jellyfin returns a whole series when Limit is absent. Infuse lists every
// episode of a show in one such request and builds its seasons from the
// result, so the 24-item browse default hid later seasons (#1628).
func TestParentEpisodesWithoutLimitReturnWholeSeries(t *testing.T) {
	for _, tc := range []struct {
		name, params string
		wantLimit    int
	}{
		{name: "absent", params: "", wantLimit: catalog.MaxEpisodePageSize},
		{name: "explicit", params: "&Limit=24", wantLimit: 24},
	} {
		for _, route := range []string{"items", "shows"} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				codec := NewResourceIDCodec()
				repo := &boundedEpisodeContractRepo{}
				svc := &countingContentService{seasons: []upstreamSeason{{ContentID: "season2", SeasonNumber: 2, EpisodeCount: 20}}}
				h := &ItemsHandler{catalogUserState: true, content: svc, episodeRepo: repo, codec: codec, mapper: newMapper(codec, &config.Config{}), userData: &mockUserDataService{}}
				seriesID := codec.EncodeStringID(EncodedIDItem, "series")
				if route == "shows" {
					performEpisodesRequest(t, h, "/Shows/"+seriesID+"/Episodes?excludeLocationTypes=Virtual"+tc.params, seriesID)
				} else {
					performItemsRequest(t, h, "/Items?ParentId="+seriesID+"&IncludeItemTypes=Episode"+tc.params)
				}
				if repo.filters.Limit != tc.wantLimit {
					t.Fatalf("episode page limit = %d, want %d", repo.filters.Limit, tc.wantLimit)
				}
			})
		}
	}
}
