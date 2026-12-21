package requests

import (
	"context"
	"errors"
	"maps"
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
