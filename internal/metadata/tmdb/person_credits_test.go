package tmdb

import (
	"net/http"
	"reflect"
	"testing"
)

// One entry per title, with every role on it. Left out are the credits the
// library would not store for the title, appearances as themselves, and adult
// titles.
func TestPersonCredits(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{
		  "cast": [
		    {"id": 1, "media_type": "movie", "title": "Lead", "release_date": "2015-06-23", "character": "Ada", "order": 0},
		    {"id": 1, "media_type": "tv", "name": "Same ID", "first_air_date": "2011-04-17", "character": "Selfridge", "episode_count": 62},
		    {"id": 2, "media_type": "movie", "title": "Bit part", "character": "Waiter", "order": 20},
		    {"id": 3, "media_type": "tv", "name": "Guest", "character": "Marianne", "episode_count": 2},
		    {"id": 4, "media_type": "movie", "title": "Awards", "character": "Himself (uncredited)"},
		    {"id": 5, "media_type": "tv", "name": "Talk", "character": "Guest", "genre_ids": [10767], "episode_count": 9},
		    {"id": 6, "media_type": "movie", "title": "Clips", "character": "Various Roles (Archive Footage)"},
		    {"id": 10, "media_type": "movie", "title": "Adult", "character": "Ada", "adult": true}
		  ],
		  "crew": [
		    {"id": 1, "media_type": "movie", "title": "Lead", "release_date": "2015-06-23", "job": "Producer", "department": "Production"},
		    {"id": 6, "media_type": "movie", "title": "Clips", "job": "Director", "department": "Directing"},
		    {"id": 7, "media_type": "movie", "title": "Song", "job": "Songs", "department": "Sound"},
		    {"id": 8, "media_type": "tv", "name": "One episode", "job": "Director", "department": "Directing", "episode_count": 1},
		    {"id": 9, "media_type": "tv", "name": "Created", "job": "Creator", "department": "Creator", "episode_count": 1}
		  ]
		}`))
	})
	credits, err := client.PersonCredits(t.Context(), 5)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		id        int
		mediaType string
		roles     []string
	}
	var got []row
	for _, c := range credits {
		got = append(got, row{c.ID, c.MediaType, c.Roles})
	}
	want := []row{
		{1, "movie", []string{"Ada", "Producer"}},
		{1, "series", []string{"Selfridge"}},
		{6, "movie", []string{"Director"}},
		{9, "series", []string{"Creator"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("credits = %+v\nwant %+v", got, want)
	}
}
