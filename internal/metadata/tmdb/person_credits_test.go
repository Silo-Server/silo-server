package tmdb

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The credits a person page lists come from TMDB's combined credits: one
// card per title, with every role the person had on it. They
// follow the credits the library keeps for a title (the TMDB plugin's top 20
// billed cast, directing, writing and production crew, and series creators),
// so a requested title shows up under In library once it arrives. An
// appearance as themselves (talk shows, award shows, "Self" cameos) is not a
// part in the title, so it is left out, as is archive footage (a title with
// another role stays, under that role alone), and so is a series credit for
// one or two episodes: the library keeps only a series' regular cast and crew.
func TestPersonCreditsListsTheTitlesThePersonWorkedOn(t *testing.T) {
	var gotPath string
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{
		  "cast": [
		    {"id": 1399, "media_type": "tv", "name": "Game of Thrones", "first_air_date": "2011-04-17", "poster_path": "/got.jpg", "character": "Daenerys Targaryen", "genre_ids": [18], "episode_count": 62},
		    {"id": 615, "media_type": "tv", "name": "Guest Spot Show", "first_air_date": "1999-03-28", "character": "Marianne (voice)", "episode_count": 1},
		    {"id": 59941, "media_type": "tv", "name": "The Tonight Show", "first_air_date": "2014-02-17", "character": "Self - Guest", "genre_ids": [10767]},
		    {"id": 2000, "media_type": "movie", "title": "Awards Night", "release_date": "2019-02-24", "character": "Herself"},
		    {"id": 2001, "media_type": "movie", "title": "Silent Clowns", "release_date": "2023-02-24", "character": "Various Roles (Archive Footage)"},
		    {"id": 9999, "media_type": "movie", "title": "Directed Film", "release_date": "2022-05-01", "character": "(archive footage)"},
		    {"id": 2003, "media_type": "movie", "title": "Silent Clowns II", "release_date": "2024-02-24", "character": "Various Roles (archive footage) (uncredited)"},
		    {"id": 2004, "media_type": "movie", "title": "Silent Smiles", "release_date": "2024-03-01", "character": "Archive footage"},
		    {"id": 1234, "media_type": "movie", "title": "Terminator Genisys", "release_date": "2015-06-23", "character": "Sarah Connor", "popularity": 12.5, "vote_average": 5.9},
		    {"id": 777, "media_type": "tv", "name": "Talk Hour", "first_air_date": "2020-01-01", "character": "Guest", "genre_ids": [10767]},
		    {"id": 5555, "media_type": "movie", "title": "Untitled Project", "release_date": "", "character": "Lead"},
		    {"id": 4444, "media_type": "movie", "title": "Bit Part", "release_date": "2018-01-01", "character": "Waitress", "order": 31}
		  ],
		  "crew": [
		    {"id": 1234, "media_type": "movie", "title": "Terminator Genisys", "release_date": "2015-06-23", "job": "Producer", "department": "Production"},
		    {"id": 8888, "media_type": "movie", "title": "Thanked Film", "release_date": "2021-01-01", "job": "Thanks", "department": "Crew"},
		    {"id": 9999, "media_type": "movie", "title": "Directed Film", "release_date": "2022-05-01", "job": "Director", "department": "Directing"},
		    {"id": 3333, "media_type": "movie", "title": "Song Used", "release_date": "2020-01-01", "job": "Songs", "department": "Sound"},
		    {"id": 6666, "media_type": "tv", "name": "One Episode Directed", "first_air_date": "2021-01-01", "job": "Director", "department": "Directing", "episode_count": 1},
		    {"id": 2222, "media_type": "tv", "name": "Created Show", "first_air_date": "2019-01-01", "job": "Creator", "department": "Creator"}
		  ]
		}`))
	})

	credits, err := client.PersonCredits(t.Context(), 1223786)
	if err != nil {
		t.Fatalf("PersonCredits: %v", err)
	}
	if gotPath != "/person/1223786/combined_credits" {
		t.Fatalf("requested %q", gotPath)
	}
	type row struct {
		ID        int
		MediaType string
		Title     string
		Year      int
		Roles     []string
	}
	got := make([]row, 0, len(credits))
	for _, c := range credits {
		got = append(got, row{c.ID, c.MediaType, c.Title, c.Year, c.Roles})
	}
	slices.SortFunc(got, func(a, b row) int { return a.ID - b.ID })
	want := []row{
		{1234, "movie", "Terminator Genisys", 2015, []string{"Sarah Connor", "Producer"}},
		{1399, "series", "Game of Thrones", 2011, []string{"Daenerys Targaryen"}},
		{2222, "series", "Created Show", 2019, []string{"Creator"}},
		{5555, "movie", "Untitled Project", 0, []string{"Lead"}},
		{9999, "movie", "Directed Film", 2022, []string{"Director"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("credits =\n%+v\nwant\n%+v", got, want)
	}
	if got := credits[slices.IndexFunc(credits, func(c PersonCredit) bool { return c.ID == 1399 })].PosterPath; got != "/got.jpg" {
		t.Fatalf("poster paths not carried: %+v", credits)
	}
}

// A prolific voice actor's combined credits, overviews included, run past the
// 1 MB every other TMDB answer fits in; the person page still lists them.
func TestPersonCreditsReadsALargeFilmography(t *testing.T) {
	overview := strings.Repeat("x", 900)
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		var b strings.Builder
		b.WriteString(`{"cast":[`)
		for i := range 2000 {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"id":%d,"media_type":"movie","title":"Film %d","release_date":"2000-01-01","character":"Voice","overview":%q}`, i+1, i, overview)
		}
		b.WriteString(`],"crew":[]}`)
		_, _ = w.Write([]byte(b.String()))
	})

	credits, err := client.PersonCredits(t.Context(), 15831)
	if err != nil {
		t.Fatalf("PersonCredits: %v", err)
	}
	if len(credits) != 2000 {
		t.Fatalf("credits = %d, want 2000", len(credits))
	}
}
