package mdblist

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/collectionutil"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := NewClient("secret-key", srv.Client())
	c.baseURL = srv.URL
	return c
}

// An episode list's /items page carries its episodes and seasons in arrays
// of their own, each named by its own TMDB ID (id), its show's TMDB ID and
// its numbers (the episode shape seen on the live API). A list with nothing in it is just
// empty: there is no other endpoint to try.
func TestListItemsReadsAnEpisodeList(t *testing.T) {
	t.Parallel()

	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lists/alice/holiday-episodes":
			_, _ = w.Write([]byte(`[{"id":21,"mediatype":null,"movies":0,"shows":0,"episodes":2}]`))
		case "/lists/21/items":
			_, _ = w.Write([]byte(`{"movies":[],"shows":[],"seasons":[
				{"id":7001,"show_id":1399,"mediatype":"season","title":"Season 3","rank":3,"season_number":3}
			],"episodes":[
				{"id":9001,"show_id":"1400","mediatype":"episode","imdb_id":null,"tvdb_id":null,"title":"Winter Special","rank":2,"season_number":0,"episode_number":3},
				{"id":9002,"show_id":1668,"mediatype":"episode","imdb_id":null,"tvdb_id":null,"title":"The Holiday One","rank":1,"season_number":5,"episode_number":10}
			],"pagination":{"has_more":false}}`))
		case "/lists/22/items":
			_, _ = w.Write([]byte(`{"movies":[],"shows":[],"seasons":[],"episodes":[],"pagination":{"has_more":false}}`))
		default:
			t.Errorf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	entries, err := c.ListItems(context.Background(), collectionutil.MDBListRef{User: "alice", Slug: "holiday-episodes"}, 0)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	wantEpisodes := []collectionutil.MDBListEpisode{{TMDBID: 9002, ShowTMDBID: 1668, Season: 5, Episode: 10}, {TMDBID: 9001, ShowTMDBID: 1400, Season: 0, Episode: 3}}
	wantSeason := collectionutil.MDBListSeason{TMDBID: 7001, ShowTMDBID: 1399, Season: 3}
	if len(entries) != 3 {
		t.Fatalf("entries = %+v, want two episodes and a season", entries)
	}
	for i, want := range wantEpisodes {
		if e := entries[i]; e.ItemType() != "episode" || e.Episode == nil || *e.Episode != want {
			t.Errorf("entry %d = %+v (episode %+v), want episode %+v", i, e, e.Episode, want)
		}
	}
	if e := entries[2]; e.ItemType() != "season" || e.Season == nil || *e.Season != wantSeason {
		t.Errorf("entry 2 = %+v (season %+v), want season %+v", e, e.Season, wantSeason)
	}

	if entries, err := c.ListItems(context.Background(), collectionutil.MDBListRef{ID: 22}, 0); err != nil || len(entries) != 0 {
		t.Fatalf("empty list = %+v, %v; want no entries and no error", entries, err)
	}
}

// Offset paging counts the items MDBList sent, including ones it skips, so a
// page of unusable episodes doesn't make it ask for the same page again.
func TestListItemsPagesPastSkippedItems(t *testing.T) {
	t.Parallel()

	var offsets []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		offsets = append(offsets, r.URL.Query().Get("offset"))
		if len(offsets) > 2 {
			t.Errorf("request %d: paging should have ended", len(offsets))
			_, _ = w.Write([]byte(`{"pagination":{"has_more":false}}`))
			return
		}
		if r.URL.Query().Get("offset") == "" {
			_, _ = w.Write([]byte(`{"episodes":[
				{"id":1,"show_id":0,"rank":1,"season_number":1,"episode_number":1},
				{"id":2,"show_id":0,"rank":2,"season_number":1,"episode_number":2}
			],"pagination":{"has_more":true}}`))
			return
		}
		_, _ = w.Write([]byte(`{"episodes":[
			{"id":3,"show_id":1668,"rank":3,"season_number":5,"episode_number":10}
		],"pagination":{"has_more":false}}`))
	})

	entries, err := c.ListItems(context.Background(), collectionutil.MDBListRef{ID: 21}, 0)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if !slices.Equal(offsets, []string{"", "2"}) || len(entries) != 1 {
		t.Fatalf("offsets = %q, entries = %+v; want offsets [\"\" \"2\"] and one entry", offsets, entries)
	}
}
