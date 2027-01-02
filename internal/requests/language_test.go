package requests

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

func TestRequestViewerLanguage(t *testing.T) {
	var cardReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		title := "River"
		if r.URL.Query().Get("language") == "fr" {
			title = "Riviere"
		}
		card := fmt.Sprintf(`{"id":42,"media_type":"movie","title":%q,"overview":%q,"poster_path":"/%s.jpg","tagline":%q,"genres":[{"id":18,"name":%q}]}`, title, title, title, title, title)
		switch r.URL.Path {
		case "/movie/42":
			if r.URL.Query().Get("append_to_response") == "" {
				cardReads.Add(1)
			}
			_, _ = fmt.Fprint(w, card)
		case "/movie/42/external_ids":
			_, _ = fmt.Fprint(w, "{}")
		case "/search/multi", "/movie/popular", "/discover/movie":
			_, _ = fmt.Fprintf(w, `{"page":1,"total_pages":1,"total_results":1,"results":[%s]}`, card)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := tmdb.NewClient("", 100)
	defer client.Close()
	client.SetBaseURL(server.URL)
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	saved := &Request{ID: "saved", MediaType: MediaTypeMovie, TMDBID: 42, Title: "River", PosterPath: "/River.jpg", RequestedByUserID: 1}
	store.mine = []*Request{saved}
	svc := NewService(store, client, &fakePresence{})
	svc.SetUserRepository(requestUserRepo{})

	for _, tc := range []struct{ language, title string }{{"fr", "Riviere"}, {"en", "River"}, {"fr", "Riviere"}} {
		viewer := Viewer{UserID: 1, ProfileID: "viewer-" + tc.language}
		ctx := access.SetScope(t.Context(), access.Scope{UserID: 1, ProfileID: viewer.ProfileID, PreferredMetadataLanguage: tc.language})
		rows, err := svc.ListMine(ctx, viewer, ListFilter{})
		if err != nil || len(rows) != 1 {
			t.Fatalf("ListMine: %v, %v", rows, err)
		}
		if row := rows[0]; row.Title != tc.title || row.PosterPath != "/"+tc.title+".jpg" || row.ID != saved.ID || row.TMDBID != 42 {
			t.Errorf("%s saved: %q %q", tc.language, row.Title, row.PosterPath)
		}
		check := func(surface string, results []MediaResult) {
			t.Helper()
			if len(results) != 1 || results[0].Title != tc.title || results[0].Overview != tc.title {
				t.Errorf("%s %s: %+v", tc.language, surface, results)
			}
		}
		search, err := svc.Search(ctx, viewer, "river", MediaTypeAll, 1)
		if err != nil {
			t.Fatal(err)
		}
		check("search", search.Results)
		chart, err := svc.DiscoverRow(ctx, viewer, "popular_movies", 1)
		if err != nil {
			t.Fatal(err)
		}
		check("chart", chart.Results)
		browse, err := svc.BrowseGenre(ctx, viewer, "drama", MediaTypeMovie, "", 1)
		if err != nil {
			t.Fatal(err)
		}
		check("browse", browse.Results)
		detail, err := svc.GetDetail(ctx, viewer, MediaTypeMovie, 42)
		if err != nil {
			t.Fatal(err)
		}
		if detail.Title != tc.title || detail.Tagline != tc.title || detail.Overview != tc.title || len(detail.Genres) != 1 || detail.Genres[0] != tc.title {
			t.Errorf("%s detail: %q %q %q %v", tc.language, detail.Title, detail.Tagline, detail.Overview, detail.Genres)
		}
		if saved.Title != "River" || saved.PosterPath != "/River.jpg" || svc.requestDetail(ctx, MediaTypeMovie, 42).Title != "River" {
			t.Fatal("viewer metadata changed the stored request or routing detail")
		}
	}
	if n := cardReads.Load(); n > 2 {
		t.Errorf("repeated list reads fetched %d cards", n)
	}
	viewer := testViewer(1)
	ctx := access.SetScope(t.Context(), access.Scope{UserID: 1, ProfileID: viewer.ProfileID, PreferredMetadataLanguage: "fr"})
	created, err := svc.CreateRequest(ctx, viewer, CreateRequestInput{
		MediaType: MediaTypeMovie, TMDBID: 42, Title: "Riviere", Overview: "Riviere", PosterPath: "/Riviere.jpg",
	})
	if err != nil {
		t.Fatal(err)
	}
	if input := store.created[0].Input; created.Title != "Riviere" || input.Title != "River" || input.Overview != "River" || input.PosterPath != "/River.jpg" {
		t.Errorf("localized create response %q, stored %q %q %q", created.Title, input.Title, input.Overview, input.PosterPath)
	}
}

func TestSavedRequestTranslationBudget(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		var id int
		if _, err := fmt.Sscanf(r.URL.Path, "/movie/%d", &id); err != nil {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = fmt.Fprintf(w, `{"id":%d,"title":"Le pont"}`, id)
	}))
	defer server.Close()
	client := tmdb.NewClient("", 100)
	defer client.Close()
	client.SetBaseURL(server.URL)
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	for i := range 50 {
		store.mine = append(store.mine, &Request{ID: fmt.Sprint(i), MediaType: MediaTypeMovie, TMDBID: i + 1, Title: "The bridge", Overview: "Stored"})
	}
	svc := NewService(store, client, nil)
	viewer := testViewer(1)
	ctx := access.SetScope(t.Context(), access.Scope{UserID: 1, ProfileID: viewer.ProfileID, PreferredMetadataLanguage: "fr"})
	rows, err := svc.ListMine(ctx, viewer, ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 50 || rows[0].Title != "Le pont" || rows[0].Overview != "Stored" || rows[49].Title == "" || reads.Load() > 4 {
		t.Fatalf("saved requests lost fallback fields or exceeded the page budget (%d reads)", reads.Load())
	}
}

func TestRequestTranslationFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tv/42":
			if r.URL.Query().Get("language") == "fr-CA" {
				_, _ = fmt.Fprint(w, `{"id":42,"name":"Le pont","overview":" ","seasons":[{"season_number":1,"name":"Été"}],
					"genres":[{"id":35,"name":" "},{"id":18,"name":"Drame"}],
					"recommendations":{"results":[{"id":8,"overview":"Chez nous"},{"id":7,"name":"Le lac"}]}}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"id":42,"name":"The bridge","overview":"Across the river","poster_path":"/bridge.jpg","seasons":[{"season_number":1,"name":"Summer","episode_count":3}],
				"genres":[{"id":18,"name":"Drama"},{"id":35,"name":"Comedy"}],
				"recommendations":{"results":[{"id":7,"name":"The lake","overview":"By the lake"},{"id":8,"name":"Home","overview":"Our house"}]}}`)
		case "/search/tv":
			if r.URL.Query().Get("language") == "fr-CA" {
				_, _ = fmt.Fprint(w, `{"results":[{"id":42,"name":"Le pont"}]}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"results":[{"id":77,"overview":"Unrelated"},{"id":42,"name":"The bridge","overview":"Across the river"}]}`)
		default:
			_, _ = fmt.Fprint(w, "{}")
		}
	}))
	defer server.Close()
	client := tmdb.NewClient("", 100)
	defer client.Close()
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	client.SetBaseURL(server.URL)
	svc := NewService(store, client, &fakePresence{})
	svc.SetUserRepository(requestUserRepo{})
	viewer := testViewer(1)
	ctx := access.SetScope(t.Context(), access.Scope{UserID: 1, ProfileID: viewer.ProfileID, PreferredMetadataLanguage: "fr-CA"})
	detail, err := svc.GetDetail(ctx, viewer, MediaTypeSeries, 42)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Title != "Le pont" || detail.Overview != "Across the river" || detail.PosterPath != "/bridge.jpg" {
		t.Errorf("partial translation: %q %q %q", detail.Title, detail.Overview, detail.PosterPath)
	}
	if len(detail.Seasons) != 1 || detail.Seasons[0].Name != "Été" || detail.Seasons[0].EpisodeCount != 3 {
		t.Errorf("translated season changed availability data: %+v", detail.Seasons)
	}
	if g := detail.Genres; len(g) != 2 || g[0] != "Drame" || g[1] != "Comedy" {
		t.Errorf("genre fallback by ID: %v", g)
	}
	if rec := detail.Recommendations; len(rec) != 2 || rec[0].Title != "Le lac" || rec[0].Overview != "By the lake" ||
		rec[1].Title != "Home" || rec[1].Overview != "Chez nous" {
		t.Errorf("recommendation fallback by ID: %+v", rec)
	}
	page, err := svc.Search(ctx, viewer, "pont", MediaTypeSeries, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Results) != 1 || page.Results[0].Title != "Le pont" || page.Results[0].Overview != "Across the river" {
		t.Errorf("search fallback must match the series by ID: %+v", page.Results)
	}
}
