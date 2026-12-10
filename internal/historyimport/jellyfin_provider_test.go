package historyimport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Without a LastPlayedDate the record must not claim to be newer than local
// activity: a zero UpdatedAt sorts before any Silo progress on re-import.
func TestNormalizeJellyfinItem_MissingLastPlayedDateLeavesUpdatedAtZero(t *testing.T) {
	record := normalizeJellyfinItem(jellyfinItem{ID: "m1", Type: "Movie", UserData: jellyfinUserData{Played: true}}, jellyfinItem{})
	if !record.UpdatedAt.IsZero() || record.LastPlayedAt != nil {
		t.Fatalf("UpdatedAt = %v, LastPlayedAt = %v; want zero and nil", record.UpdatedAt, record.LastPlayedAt)
	}
}

func TestJellyfinProviderFetch_MergesDuplicates(t *testing.T) {
	first := Record{ExternalID: "1", Kind: KindMovie, Title: "Movie", Played: false, PlayCount: 1, PositionSeconds: 10, DurationSeconds: 100, UpdatedAt: time.Unix(1, 0).UTC()}
	second := Record{ExternalID: "1", Kind: KindMovie, Title: "Movie", Played: true, PlayCount: 2, PositionSeconds: 20, DurationSeconds: 120, UpdatedAt: time.Unix(2, 0).UTC()}
	merged := mergeRecords(first, second)
	if !merged.Played || merged.PlayCount != 2 || merged.PositionSeconds != 20 || merged.DurationSeconds != 120 || !merged.UpdatedAt.Equal(time.Unix(2, 0).UTC()) {
		t.Fatalf("unexpected merged record: %+v", merged)
	}
}

// Treating a resume failure as a warning must not hide a cancellation.
func TestJellyfinProviderFetch_ResumeCancellationStopsTheRun(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(trustLoopback(context.Background()))
	defer cancel()
	fetch := newJellyfinFetchHandler(t, map[string][]jellyfinItem{
		"IsPlayed":   {{ID: "matrix", Type: "Movie", Name: "The Matrix", UserData: jellyfinUserData{Played: true}}},
		"IsFavorite": {},
	}, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/UserItems/Resume" {
			cancel()
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		fetch.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	records, _, err := NewJellyfinProvider(newUnthrottledJellyfinClient(), jellyfinLocalAuth{BaseURL: server.URL, UserID: "user-1", AccessToken: "token-1"}).Fetch(ctx)
	if err == nil {
		t.Fatalf("Fetch returned %d records and no error, want the run to stop on cancellation", len(records))
	}
}

// newJellyfinFetchServer serves newJellyfinFetchHandler.
func newJellyfinFetchServer(t *testing.T, byFilter map[string][]jellyfinItem, byID map[string]jellyfinItem) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(newJellyfinFetchHandler(t, byFilter, byID))
	t.Cleanup(server.Close)
	return server
}

// newJellyfinFetchHandler serves /Items by filter, keeping the requested
// IncludeItemTypes (a filter absent from byFilter answers 500; "" is the
// unfiltered listing), an empty /UserItems/Resume, and /Items?Ids= lookups
// from byID (a nil byID answers 500).
func newJellyfinFetchHandler(t *testing.T, byFilter map[string][]jellyfinItem, byID map[string]jellyfinItem) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertJellyfinAuthorization(t, r, "token-1")
		query := r.URL.Query()
		var items []jellyfinItem
		switch {
		case r.URL.Path == "/UserItems/Resume":
		case r.URL.Path == "/Items" && query.Get("Ids") != "":
			if byID == nil {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			for id := range strings.SplitSeq(query.Get("Ids"), ",") {
				if item, ok := byID[id]; ok {
					items = append(items, item)
				}
			}
		case r.URL.Path == "/Items":
			if query.Get("UserId") != "user-1" {
				t.Errorf("UserId = %q, want user-1", query.Get("UserId"))
			}
			found, ok := byFilter[query.Get("Filters")]
			if !ok {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			if query.Get("Filters") == "IsFavorite" && query.Get("IncludeItemTypes") != "Movie,Series,Episode" {
				t.Errorf("favorite IncludeItemTypes = %q", query.Get("IncludeItemTypes"))
			}
			types := strings.Split(query.Get("IncludeItemTypes"), ",")
			for _, item := range found {
				if slices.Contains(types, item.Type) {
					items = append(items, item)
				}
			}
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jellyfinItemsResponse{Items: items, TotalRecordCount: len(items)})
	})
}

// A Jellyfin error body can echo the request's credentials in forms the text
// redactor misses, so warning logs keep only the HTTP status.
func TestJellyfinWarningLogErrorDropsResponseBody(t *testing.T) {
	t.Parallel()

	body := `{"Authorization":"MediaBrowser Client=\"watch-importer\", Token=\"secret-token-1\""}`
	err := fmt.Errorf("fetching Jellyfin resumable items: %w", &jellyfinHTTPError{StatusCode: http.StatusBadGateway, Body: body})
	if got := jellyfinWarningLogError(err); got != "jellyfin http 502" {
		t.Fatalf("jellyfinWarningLogError = %q, want only the status", got)
	}
	err = fmt.Errorf("fetching Emby Items/Resume: %w", &embyHTTPError{StatusCode: http.StatusInternalServerError, Body: body})
	if got := warningLogError("emby", err); got != "emby http 500" {
		t.Fatalf("warningLogError(emby) = %q, want only the status", got)
	}
}

// Jellyfin reports a multi-episode file (S01E04-E05) as one item with
// IndexNumberEnd. A played one imports a play for every episode it covers,
// splitting its runtime, as the Emby import does; a favorite of the same file
// keeps the first episode's share, as does the file's resumable copy; only
// the first episode carries the file's favorite (#5358).
func TestJellyfinProviderExpandsPlayedEpisodeRange(t *testing.T) {
	t.Parallel()

	played := time.Date(2026, 11, 1, 20, 0, 0, 0, time.UTC)
	file := jellyfinItem{
		ID: "ep-4", Type: "Episode", Name: "Part One", SeriesID: "series-1", SeriesName: "The Show",
		ParentIndexNumber: 1, IndexNumber: 4, IndexNumberEnd: 5, RunTimeTicks: 36_000_000_000,
		ProviderIDs: map[string]string{"Tvdb": "1004"},
		UserData:    jellyfinUserData{Played: true, PlayCount: 1, LastPlayedDate: &played, IsFavorite: true},
	}
	// The same file is also resumable: its progress copy is not expanded and
	// carries the whole file's runtime.
	resumable := file
	resumable.UserData.PlaybackPositionTicks = 6_000_000_000
	resumable.UserData.Played = false
	series := jellyfinItem{ID: "series-1", Type: "Series", Name: "The Show", ProviderIDs: map[string]string{"Tvdb": "100"}}
	fetch := newJellyfinFetchHandler(t, map[string][]jellyfinItem{
		"IsPlayed":   {file},
		"IsFavorite": {file},
	}, map[string]jellyfinItem{"series-1": series})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/UserItems/Resume" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(jellyfinItemsResponse{Items: []jellyfinItem{resumable}, TotalRecordCount: 1})
			return
		}
		fetch.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	records, _, err := NewJellyfinProvider(newUnthrottledJellyfinClient(), jellyfinLocalAuth{BaseURL: server.URL, UserID: "user-1", AccessToken: "token-1"}).Fetch(trustLoopback(context.Background()))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	byID := map[string]Record{}
	for _, record := range records {
		byID[record.ExternalID] = record
	}
	first, second := byID["ep-4"], byID["ep-4#E5"]
	if !first.Played || first.EpisodeNumber != 4 || first.DurationSeconds != 1800 || first.TVDBID != "1004" {
		t.Fatalf("range first episode = %+v, want E04 played with half the runtime and its own TVDB ID", first)
	}
	if !first.Favorite {
		t.Fatalf("range first episode = %+v, want the file's favorite on it", first)
	}
	if !second.Played || second.SeasonNumber != 1 || second.EpisodeNumber != 5 || second.DurationSeconds != 1800 || second.TVDBID != "" {
		t.Fatalf("range second episode = %+v, want E05 played with half the runtime and no episode IDs", second)
	}
	if second.Favorite {
		t.Fatalf("range second episode = %+v, want the file's favorite on E04 only", second)
	}
}

// ratedJellyfin gives data a Jellyfin rating and the like Jellyfin derives
// from it.
func ratedJellyfin(rating float64, data jellyfinUserData) jellyfinUserData {
	likes := rating >= 6.5
	data.Rating, data.Likes = &rating, &likes
	return data
}

// countedRating is how the run should count one item: once, with this rating,
// and with or without watch state.
type countedRating struct {
	rating       int
	noWatchState bool
}

// streamCountedRatings streams provider from the start and checks that the
// run counts exactly the items in want, each once as described, and warns
// exactly wantWarnings. It returns the IDs of the records that repeat a watch
// record.
func streamCountedRatings(t *testing.T, provider *JellyfinProvider, want map[string]countedRating, wantWarnings ...string) []string {
	t.Helper()
	counted := map[string][]Record{}
	var repeats, warnings []string
	err := provider.Stream(trustLoopback(t.Context()), nil, func(batch RecordBatch) error {
		warnings = append(warnings, batch.Warnings...)
		for _, record := range batch.Records {
			if record.RepeatOfWatch {
				repeats = append(repeats, record.ExternalID)
			} else {
				counted[record.ExternalID] = append(counted[record.ExternalID], record)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if !slices.Equal(warnings, wantWarnings) {
		t.Errorf("warnings = %v, want %v", warnings, wantWarnings)
	}
	if len(counted) != len(want) {
		t.Errorf("counted items = %v, want %d items", counted, len(want))
	}
	for id, w := range want {
		if got := counted[id]; len(got) != 1 || got[0].Rating != w.rating || got[0].NoWatchState != w.noWatchState {
			t.Errorf("%s counted as %+v, want once as %+v", id, got, w)
		}
	}
	slices.Sort(repeats)
	return repeats
}

// Every record carries its item's own rating, and an item counts once however
// many listings return it: a rated item already delivered as a watch record
// repeats it, and a rated favorite keeps its rating on its favorite record.
// Ratings below a like come from the read of every movie and show.
func TestJellyfinProviderImportsRatingsOncePerItem(t *testing.T) {
	t.Parallel()

	played := time.Date(2026, 11, 1, 20, 0, 0, 0, time.UTC)
	watched := jellyfinItem{ID: "watched", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "1"}, UserData: ratedJellyfin(8, playedAt(played))}
	watchedEpisode := jellyfinItem{ID: "watched-ep", Type: "Episode", SeriesID: "show", ParentIndexNumber: 1, IndexNumber: 1, UserData: ratedJellyfin(1, playedAt(played))}
	favoriteShow := jellyfinItem{ID: "favorite-show", Type: "Series", ProviderIDs: map[string]string{"Tvdb": "2"}, UserData: ratedJellyfin(10, jellyfinUserData{IsFavorite: true})}
	likedShow := jellyfinItem{ID: "liked-show", Type: "Series", ProviderIDs: map[string]string{"Tvdb": "3"}, UserData: ratedJellyfin(6.6, jellyfinUserData{})}
	likedEpisode := jellyfinItem{ID: "liked-ep", Type: "Episode", SeriesID: "show", ParentIndexNumber: 1, IndexNumber: 2, UserData: ratedJellyfin(10, jellyfinUserData{})}
	disliked := jellyfinItem{ID: "disliked", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "4"}, UserData: ratedJellyfin(1, jellyfinUserData{})}
	dislikedShow := jellyfinItem{ID: "disliked-show", Type: "Series", ProviderIDs: map[string]string{"Tvdb": "5"}, UserData: ratedJellyfin(3, jellyfinUserData{})}
	unrated := jellyfinItem{ID: "unrated", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "6"}}
	server := newJellyfinFetchServer(t, map[string][]jellyfinItem{
		"IsPlayed":   {watched, watchedEpisode},
		"IsFavorite": {favoriteShow},
		"Likes":      {watched, favoriteShow, likedShow, likedEpisode},
		// The read of every movie and show, unfiltered.
		"": {watched, favoriteShow, likedShow, disliked, dislikedShow, unrated},
	}, map[string]jellyfinItem{"show": {ID: "show", Type: "Series", ProviderIDs: map[string]string{"Tvdb": "7"}}})

	provider := NewJellyfinProvider(newUnthrottledJellyfinClient(), jellyfinLocalAuth{BaseURL: server.URL, UserID: "user-1", AccessToken: "token-1"})
	repeats := streamCountedRatings(t, provider, map[string]countedRating{
		"watched": {8, false}, "watched-ep": {1, false},
		"favorite-show": {10, true}, "liked-show": {7, true}, "liked-ep": {10, true},
		"disliked": {1, true}, "disliked-show": {3, true},
	})
	if !slices.Equal(repeats, []string{"watched"}) {
		t.Errorf("repeats = %v, want the watched movie's rating repeating its watch record", repeats)
	}
}

// A lookback reads liked items in full but skips the read of every movie and
// show. A rated item still counts once: its rating repeats the watch record
// the lookback delivered, in progress or played inside the window, and counts
// on its own when the window left its play out.
func TestJellyfinProviderLookbackCountsRatedItemsOnce(t *testing.T) {
	t.Parallel()

	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	recent := jellyfinItem{ID: "recent", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "1"}, UserData: ratedJellyfin(10, playedAt(since.Add(time.Hour)))}
	older := jellyfinItem{ID: "older", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "2"}, UserData: ratedJellyfin(9, playedAt(since.Add(-time.Hour)))}
	resuming := jellyfinItem{ID: "resuming", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "3"}, UserData: ratedJellyfin(7, jellyfinUserData{PlaybackPositionTicks: 600_000_000})}
	// No unfiltered listing: requesting one answers 500, and its warning fails
	// the test.
	fetch := newJellyfinFetchHandler(t, map[string][]jellyfinItem{
		"IsPlayed":   {recent, older},
		"IsFavorite": nil,
		"Likes":      {recent, older, resuming},
	}, map[string]jellyfinItem{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/UserItems/Resume" {
			writeJellyfinItems(t, w, 1, []jellyfinItem{resuming})
			return
		}
		fetch.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	provider := NewJellyfinProvider(newUnthrottledJellyfinClient(), jellyfinLocalAuth{BaseURL: server.URL, UserID: "user-1", AccessToken: "token-1"}).WithPlayedSince(&since)
	repeats := streamCountedRatings(t, provider, map[string]countedRating{
		"recent": {10, false}, "resuming": {7, false}, "older": {9, true},
	})
	if !slices.Equal(repeats, []string{"recent", "resuming"}) {
		t.Errorf("repeats = %v, want the ratings of the items the lookback delivered", repeats)
	}
}

// When the resume or favorites listing fails, every rated item still counts
// once: an unplayed item in progress came as no watch record, so its rating
// record counts on its own, and a rated favorite arrives with its rating from
// the rating listings.
func TestJellyfinProviderRatingsSurviveFailedResumeAndFavorites(t *testing.T) {
	t.Parallel()

	inProgress := jellyfinItem{ID: "in-progress", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "1"}, UserData: ratedJellyfin(8, jellyfinUserData{PlaybackPositionTicks: 600_000_000})}
	favorite := jellyfinItem{ID: "favorite", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "2"}, UserData: ratedJellyfin(10, jellyfinUserData{IsFavorite: true})}
	// No IsFavorite listing: requesting one answers 500.
	fetch := newJellyfinFetchHandler(t, map[string][]jellyfinItem{
		"IsPlayed": nil,
		"Likes":    {inProgress, favorite},
		"":         {inProgress, favorite},
	}, map[string]jellyfinItem{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/UserItems/Resume" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		fetch.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	provider := NewJellyfinProvider(newUnthrottledJellyfinClient(), jellyfinLocalAuth{BaseURL: server.URL, UserID: "user-1", AccessToken: "token-1"})
	repeats := streamCountedRatings(t, provider, map[string]countedRating{
		"in-progress": {8, true}, "favorite": {10, true},
	}, warnJellyfinResumeUnavailable, warnJellyfinFavoritesUnavailable)
	if len(repeats) != 0 {
		t.Errorf("repeats = %v, want none: no watch record was delivered", repeats)
	}
}

// A run resumed past the favorites listing cannot tell whether it failed
// before the restart, so a rated favorite still arrives with its rating and
// favorite from the rating listings.
func TestJellyfinProviderResumePastFavoritesKeepsRatedFavorites(t *testing.T) {
	t.Parallel()

	favorite := jellyfinItem{ID: "favorite", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "1"}, UserData: ratedJellyfin(10, jellyfinUserData{IsFavorite: true})}
	server := newJellyfinFetchServer(t, map[string][]jellyfinItem{
		"Likes": {favorite},
		"":      {favorite},
	}, map[string]jellyfinItem{})

	provider := NewJellyfinProvider(newUnthrottledJellyfinClient(), jellyfinLocalAuth{BaseURL: server.URL, UserID: "user-1", AccessToken: "token-1"})
	var got []Record
	err := provider.Stream(trustLoopback(t.Context()), &StreamPosition{Stage: jellyfinStageLiked}, func(batch RecordBatch) error {
		got = append(got, batch.Records...)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if len(got) != 1 || got[0].ExternalID != "favorite" || got[0].Rating != 10 || !got[0].Favorite {
		t.Errorf("records = %+v, want the favorite once, rated 10 and still a favorite", got)
	}
}

// Rating stages follow the older ones, so a checkpoint saved before they
// existed reads on through them, and a resume inside one reads on from its
// offset without reading the listings before it again.
func TestJellyfinProviderResumesThroughRatingStages(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		from StreamPosition
		want []string
	}{
		{from: StreamPosition{Stage: jellyfinStageFavorites}, want: []string{"IsFavorite@0", "Likes@0", "@0"}},
		{from: StreamPosition{Stage: jellyfinStageDisliked, Offset: 400}, want: []string{"@400"}},
	} {
		var mu sync.Mutex
		var listings []string
		fetch := newJellyfinFetchHandler(t, map[string][]jellyfinItem{"IsFavorite": nil, "Likes": nil, "": nil}, map[string]jellyfinItem{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/Items" {
				mu.Lock()
				listings = append(listings, r.URL.Query().Get("Filters")+"@"+r.URL.Query().Get("StartIndex"))
				mu.Unlock()
			}
			fetch.ServeHTTP(w, r)
		}))
		provider := NewJellyfinProvider(newUnthrottledJellyfinClient(), jellyfinLocalAuth{BaseURL: server.URL, UserID: "user-1", AccessToken: "token-1"})
		err := provider.Stream(trustLoopback(t.Context()), &tc.from, func(RecordBatch) error { return nil })
		server.Close()
		mu.Lock()
		got := slices.Clone(listings)
		mu.Unlock()
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("resume from %+v: listings = %v, err = %v; want %v", tc.from, got, err, tc.want)
		}
	}
}
