package requests

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// A request plugin is told the title in the server's own words, so a client
// names it by its TMDB ID alone.
func TestCheckTitleRequestNamesTheTitle(t *testing.T) {
	poster := "/abcdefghijk.jpg"
	for _, tc := range []struct {
		media MediaType
		ids   tmdb.ExternalIDs
		want  map[string]string
	}{
		{MediaTypeMovie, tmdb.ExternalIDs{IMDbID: "tt0137523"}, map[string]string{"tmdb": "550", "imdb": "tt0137523"}},
		{MediaTypeSeries, tmdb.ExternalIDs{IMDbID: "tt0137523", TVDBID: 81189}, map[string]string{"tmdb": "550", "imdb": "tt0137523", "tvdb": "81189"}},
	} {
		service := newTestServiceWithTMDB(newFakeStore(), &fakeTMDBClient{
			externalIDs: &tc.ids,
			detail:      &tmdb.MediaDetail{Title: " A Title ", Year: 1999, PosterPath: poster, Seasons: []tmdb.SeasonSummary{{Number: 1, EpisodeCount: 7}}},
		})
		title, err := service.CheckTitleRequest(context.Background(), Viewer{UserID: 7, ProfileID: "main"}, tc.media, 550)
		if err != nil {
			t.Fatalf("%s: %v", tc.media, err)
		}
		if title.MediaType != tc.media || title.Name != "A Title" || title.Year != 1999 || title.PosterPath != poster || len(title.Seasons) != 1 {
			t.Errorf("%s: %+v", tc.media, title)
		}
		if !maps.Equal(title.ExternalIDs, tc.want) {
			t.Errorf("%s: IDs %v, want %v", tc.media, title.ExternalIDs, tc.want)
		}
	}
}

func TestWithinRatingLimits(t *testing.T) {
	titles := []WatchlistKey{{MediaTypeMovie, 1}, {MediaTypeMovie, 2}, {MediaTypeMovie, 3}}
	for name, tc := range map[string]struct {
		limit string
		fails error
		want  int
	}{
		"no limit":            {fails: errors.New("not to be asked"), want: 3},
		"PG":                  {limit: "PG", want: 1}, // R and no rating are not within it
		"TMDB does not reply": {limit: "PG", fails: errors.New("down")},
	} {
		service := NewService(newFakeStore(), &certTMDBClient{certs: map[int]string{1: "G", 2: "R"}, certErr: tc.fails}, &fakePresence{})
		service.SetEntitlementResolver(ratedCeiling{rating: tc.limit})
		got, err := service.WithinRatingLimits(context.Background(), Viewer{UserID: 7, ProfileID: "kid"}, titles)
		if err != nil || len(got) != tc.want || tc.want > 0 && !got[titles[0]] {
			t.Errorf("%s: %v, %v; want %d", name, got, err, tc.want)
		}
	}
}

func (f *fakeStore) ListRequestedTMDB(_ context.Context, viewer Viewer, mediaType MediaType, ids []int) (map[int]bool, error) {
	out := map[int]bool{}
	for _, req := range f.requests {
		if req.MediaType == mediaType && slices.Contains(ids, req.TMDBID) && req.RequestedByUserID == viewer.UserID && req.RequestedByProfileID == viewer.ProfileID {
			out[req.TMDBID] = true
		}
	}
	return out, nil
}

// A title counts as requested under an ID TMDB has replaced since, and
// whatever became of the request.
func TestRequestedBefore(t *testing.T) {
	store := newFakeStore()
	viewer := Viewer{UserID: 7, ProfileID: "main"}
	store.requests["1"] = &Request{ID: "1", MediaType: MediaTypeMovie, TMDBID: 80, RequestedByUserID: 7, RequestedByProfileID: "main", Outcome: OutcomeDeclined}
	service := NewService(store, &certTMDBClient{}, &fakePresence{})
	titles := []WatchlistTitle{{MediaType: MediaTypeMovie, TMDBID: 8, FormerTMDBIDs: []int{80}}, {MediaType: MediaTypeMovie, TMDBID: 9}, {MediaType: MediaTypeSeries, TMDBID: 80}}
	got, err := service.RequestedBefore(context.Background(), viewer, titles)
	if want := map[WatchlistKey]bool{{MediaTypeMovie, 8}: true}; err != nil || !maps.Equal(got, want) {
		t.Fatalf("requested before: %v, %v; want %v", got, err, want)
	}
}

func TestCheckTitleRequestRefuses(t *testing.T) {
	viewer := Viewer{UserID: 7, ProfileID: "main"}
	for name, tc := range map[string]struct {
		viewer  Viewer
		media   MediaType
		id      int
		change  func(*fakeStore, *Service)
		unnamed bool
		want    error
	}{
		"requests are off":           {viewer: viewer, media: MediaTypeMovie, id: 550, change: func(s *fakeStore, _ *Service) { s.settings.RequestsEnabled = false }, want: ErrRequestsDisabled},
		"a rating above the limit":   {viewer: viewer, media: MediaTypeMovie, id: 550, change: func(_ *fakeStore, s *Service) { s.SetEntitlementResolver(ratedCeiling{rating: "PG"}) }, want: ErrForbidden},
		"no such kind of title":      {viewer: viewer, media: "song", id: 550, want: ErrInvalidMediaType},
		"no title":                   {viewer: viewer, media: MediaTypeMovie, want: ErrForbidden},
		"no profile":                 {viewer: Viewer{UserID: 7}, media: MediaTypeMovie, id: 550, want: ErrInvalidInput},
		"TMDB does not know a title": {viewer: viewer, media: MediaTypeMovie, id: 550, unnamed: true, want: ErrTitleUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore()
			client := &certTMDBClient{certs: map[int]string{550: "R"}}
			if !tc.unnamed {
				client.detail = &tmdb.MediaDetail{Title: "A Title"}
			}
			service := NewService(store, client, &fakePresence{})
			service.SetUserRepository(requestUserRepo{})
			if tc.change != nil {
				tc.change(store, service)
			}
			if _, err := service.CheckTitleRequest(context.Background(), tc.viewer, tc.media, tc.id); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// Rules must not take a title nobody could look up for one they do not match.
func TestTitleFacts(t *testing.T) {
	client := &fakeTMDBClient{detail: &tmdb.MediaDetail{MediaType: "series", Year: 1999, OriginalLanguage: "ja", Status: "Ended"}}
	service := newTestServiceWithTMDB(newFakeStore(), client)
	facts, err := service.TitleFacts(t.Context(), MediaTypeSeries, 550)
	if err != nil || facts.Year != 1999 || facts.OriginalLanguage != "ja" || facts.SeriesStatus == nil || *facts.SeriesStatus != "ended" {
		t.Errorf("facts = %+v, %v", facts, err)
	}
	client.detail = nil
	if _, err := service.TitleFacts(t.Context(), MediaTypeSeries, 550); !errors.Is(err, ErrTitleUnavailable) {
		t.Errorf("of a title TMDB does not answer for: %v", err)
	}
}
