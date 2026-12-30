package tmdb

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestRejectedPageLanguage(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if r.URL.Query().Get("page") != "2" {
			t.Errorf("lost requested page: %s", r.URL)
		}
		switch r.URL.Query().Get("language") {
		case "fr":
			w.WriteHeader(http.StatusUnprocessableEntity)
		case "fr-CA":
			w.WriteHeader(http.StatusBadRequest)
		case "de":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			_, _ = fmt.Fprint(w, `{"results":[{"id":42,"title":"River","overview":"By the water"}]}`)
		}
	}))
	defer server.Close()
	client := NewClient("", 100)
	defer client.Close()
	client.SetBaseURL(server.URL)
	check := func(page *MediaPage, err error) {
		t.Helper()
		if n := reads.Swap(0); n != 2 || err != nil || len(page.Results) != 1 || page.Results[0].Title != "River" {
			t.Errorf("expected one default-page retry, got %d reads, %v, %v", n, page, err)
		}
	}
	check(client.SearchMedia(t.Context(), "movie", "river", 2, "fr"))
	check(client.ChartPage(t.Context(), ChartParams{MediaType: "movie", Preset: "popular", Language: "fr-CA"}, 2))
	check(client.DiscoverPage(t.Context(), "movie", DiscoverParams{SortBy: "popularity.desc", Language: "fr"}, 2))
	if _, err := client.SearchMedia(t.Context(), "movie", "river", 2, "de"); err == nil || reads.Load() != 1 {
		t.Error("unexpected retry for authentication failure")
	}
}
