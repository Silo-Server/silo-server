package tmdb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestClient returns a client with the test key whose requests go to a
// test server running handler.
func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := NewClient("test-key", 1000)
	t.Cleanup(client.Close)
	client.SetBaseURL(server.URL)
	return client
}

func TestRequestErrorsLeaveOutTheAPIKey(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	baseURL := server.URL
	// Nothing listens once the server is closed, so the request fails in
	// transport and the error names the URL it requested.
	server.Close()

	client := NewClient("secret-test-key", 1000)
	client.SetBaseURL(baseURL)

	_, err := client.GetCollectionPreset(context.Background(), "trending", "all", "week", 10)
	if err == nil {
		t.Fatal("GetCollectionPreset returned no error for an unreachable server")
	}
	if strings.Contains(err.Error(), "secret-test-key") {
		t.Fatalf("error carries the API key: %v", err)
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("error %v does not wrap a *url.Error", err)
	}
	if want := baseURL + "/trending/all/week"; urlErr.URL != want {
		t.Fatalf("error URL = %q, want %q", urlErr.URL, want)
	}
}

// A shared lookup outlives the caller that started it while another caller
// still waits, so a closed page does not fail a collection sync that joined
// it; once every caller has given up, the fetch stops too, so it does not
// keep waiting for the request budget.
func TestSharedFetchEndsWithItsLastCaller(t *testing.T) {
	client := NewClient("test-key", 1000)
	t.Cleanup(client.Close)

	t.Run("a caller giving up leaves the others their result", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		fetch := func(ctx context.Context) (any, error) {
			close(started)
			select {
			case <-release:
				return "ids", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		first, cancelFirst := context.WithCancel(t.Context())
		firstDone := make(chan error, 1)
		go func() {
			_, err := client.sharedFetch(first, "k1", fetch)
			firstDone <- err
		}()
		<-started
		secondDone := make(chan any, 1)
		go func() {
			v, err := client.sharedFetch(t.Context(), "k1", func(context.Context) (any, error) {
				t.Error("second caller started its own fetch instead of joining")
				return nil, nil
			})
			if err != nil {
				t.Errorf("second caller: %v", err)
			}
			secondDone <- v
		}()
		waitUntilWaiters(t, client, "k1", 2)
		cancelFirst()
		if err := <-firstDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("first caller returned %v, want context.Canceled", err)
		}
		close(release)
		if got := <-secondDone; got != "ids" {
			t.Fatalf("second caller got %v, want the shared result", got)
		}
	})

	t.Run("the fetch stops once every caller has given up", func(t *testing.T) {
		fetchEnded := make(chan error, 1)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = client.sharedFetch(ctx, "k2", func(fetchCtx context.Context) (any, error) {
				<-fetchCtx.Done()
				fetchEnded <- fetchCtx.Err()
				return nil, fetchCtx.Err()
			})
		}()
		waitUntilWaiters(t, client, "k2", 1)
		cancel()
		<-done
		select {
		case err := <-fetchEnded:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("fetch ended with %v, want it canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("fetch kept running after its last caller gave up")
		}
	})
}

// waitUntilWaiters waits until n callers are waiting on key's shared fetch.
func waitUntilWaiters(t *testing.T, c *Client, key string, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		c.flightsMu.Lock()
		f := c.flights[key]
		got := 0
		if f != nil {
			got = f.waiters
		}
		c.flightsMu.Unlock()
		if got == n {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("%d callers waiting on %s, want %d", got, key, n)
		case <-time.After(time.Millisecond):
		}
	}
}

// A series' whole-run cast comes from its aggregate credits: the people in
// the most episodes first, each with the character they played longest.
func TestGetSeriesCast(t *testing.T) {
	// A long run's credits are far larger than the cap on other responses.
	var longRun strings.Builder
	longRun.WriteString(`{"cast": [`)
	for i := range 6000 {
		fmt.Fprintf(&longRun, `{"id": %d, "name": "Extra %d", "order": %d, "total_episode_count": 1, "roles": [{"character": "Passer-by with a long credit %d", "episode_count": 1}], "profile_path": "/extra-%d.jpg", "known_for_department": "Acting", "original_name": "Extra %d"},`, 100+i, i, 100+i, i, i, i)
	}
	longRun.WriteString(castAggregateEntries + `]}`)
	if longRun.Len() <= maxResponseBody {
		t.Fatalf("long-run fixture is %d bytes, want more than %d", longRun.Len(), maxResponseBody)
	}
	want := []MediaCastMember{
		{Name: "Long Runner", Character: "Sam", ProfilePath: "/long.jpg", Order: 0},
		{Name: "Uncredited Role", Order: 1},
		{Name: "Tie Billed First", Character: "Lee", Order: 2},
		{Name: "Tie Billed Later", Character: "Pat", Order: 3},
		{Name: "Guest Star", Character: "Visitor", ProfilePath: "/guest.jpg", Order: 4},
	}

	for _, tt := range []struct{ name, body string }{
		{"ordered by episode count", `{"cast": [` + castAggregateEntries + `]}`},
		{"larger than the usual response cap", longRun.String()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/tv/1/aggregate_credits" {
					t.Errorf("unexpected request for %s", r.URL.Path)
				}
				_, _ = w.Write([]byte(tt.body))
			})
			cast, err := client.GetSeriesCast(context.Background(), 1)
			if err != nil {
				t.Fatalf("GetSeriesCast: %v", err)
			}
			// The long run adds only one-episode extras after these.
			if got := cast[:min(len(cast), len(want))]; !slices.Equal(got, want) {
				t.Errorf("cast = %+v, want %+v", got, want)
			}
			if len(cast) > maxCast {
				t.Errorf("cast holds %d people, want at most %d", len(cast), maxCast)
			}
		})
	}
}

// Hand-written from TMDB's documented aggregate credits shape.
const castAggregateEntries = `
	{"id": 1, "name": "Guest Star", "profile_path": "/guest.jpg", "order": 0, "total_episode_count": 3,
		"roles": [{"character": "Visitor", "episode_count": 3}]},
	{"id": 2, "name": "Long Runner", "profile_path": "/long.jpg", "order": 40, "total_episode_count": 5000,
		"roles": [{"character": "Young Sam", "episode_count": 20}, {"character": "Sam", "episode_count": 4980}]},
	{"id": 3, "name": "Uncredited Role", "order": 7, "total_episode_count": 900,
		"roles": [{"character": "", "episode_count": 900}]},
	{"id": 4, "name": "Tie Billed Later", "order": 9, "total_episode_count": 100,
		"roles": [{"character": "Pat", "episode_count": 100}]},
	{"id": 5, "name": "Tie Billed First", "order": 2, "total_episode_count": 100,
		"roles": [{"character": "Lee", "episode_count": 100}]}`

// A worker disabling Discover must also stop a detail fetch already waiting
// on TMDB when no other caller needs it.
func TestMediaDetailCancelsAbandonedRequest(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	client := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-release:
		}
	})
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	caller, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { _, err := client.GetMediaDetailInLanguage(caller, "movie", 1, "en"); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("abandoned detail request still running")
	}
}

// The detail carries the fields outside-title embedding text is built from,
// for both of TMDB's keyword shapes.
func TestGetMediaDetailDecodesListsKeywordsAndCrew(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("append_to_response"); !strings.Contains(got, "similar") {
			t.Errorf("%s append_to_response = %q, want similar", r.URL.Path, got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/movie/603":
			_, _ = w.Write([]byte(`{"id": 603, "title": "The Matrix", "original_language": "en", "vote_count": 27000, "popularity": 81.5,
				"keywords": {"keywords": [{"id": 1, "name": "hacker"}, {"id": 2, "name": "simulated reality"}]},
				"credits": {"crew": [
					{"name": "Lana Wachowski", "job": "Director", "department": "Directing"},
					{"name": "Lilly Wachowski", "job": "Director", "department": "Directing"},
					{"name": "Lana Wachowski", "job": "Writer", "department": "Writing"},
					{"name": "Lilly Wachowski", "job": "Writer", "department": "Writing"},
					{"name": "Lana Wachowski", "job": "Screenplay", "department": "Writing"},
					{"name": "Joel Silver", "job": "Producer", "department": "Production"},
					{"name": "Bill Pope", "job": "Director of Photography", "department": "Camera"}
				]},
				"recommendations": {"results": [{"id": 604, "title": "The Matrix Reloaded"}]},
				"similar": {"results": [{"id": 1858, "title": "Transformers"}, {"id": 680, "title": "Pulp Fiction"}]},
				"release_dates": {"results": [{"iso_3166_1": "US", "release_dates": [
					{"certification": "NR", "type": 1}, {"certification": "R", "type": 3}, {"certification": "NC-17", "type": 4}
				]}]}}`))
		case "/tv/1396":
			_, _ = w.Write([]byte(`{"id": 1396, "name": "Breaking Bad", "original_language": "en", "vote_count": 15000, "popularity": 412.25,
				"production_companies": [{"id": 11073, "name": "Sony Pictures Television Studios"}, {"id": 33742, "name": " High Bridge Productions "}],
				"keywords": {"results": [{"id": 3, "name": "drug dealer"}]},
				"credits": {"crew": [
					{"name": "Vince Gilligan", "job": "Writer", "department": "Writing"},
					{"name": "Michelle MacLaren", "job": "Director", "department": "Directing"}
				]},
				"similar": {"results": [{"id": 60059, "name": "Better Call Saul"}]}}`))
		default:
			http.NotFound(w, r)
		}
	})

	movie, err := client.GetMediaDetail(context.Background(), "movie", 603)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(movie.Keywords, []string{"hacker", "simulated reality"}) {
		t.Errorf("movie keywords = %v", movie.Keywords)
	}
	if !slices.Equal(movie.Directors, []string{"Lana Wachowski", "Lilly Wachowski"}) || movie.Director != "Lana Wachowski" {
		t.Errorf("movie directors = %v, director = %q", movie.Directors, movie.Director)
	}
	if !slices.Equal(movie.Writers, []string{"Lana Wachowski", "Lilly Wachowski"}) {
		t.Errorf("movie writers = %v", movie.Writers)
	}
	if len(movie.Recommendations) != 1 || len(movie.Similar) != 2 || movie.Similar[0].ID != 1858 || movie.Similar[0].MediaType != "movie" {
		t.Errorf("movie recommendations = %+v, similar = %+v", movie.Recommendations, movie.Similar)
	}
	// Two or more US certifications: the plugin's rating is the theatrical
	// one; the enforcement rating stays the strictest.
	if movie.USContentRating != "R" || movie.USCertification != "NC-17" {
		t.Errorf("movie US content rating = %q, US certification = %q; want R and NC-17", movie.USContentRating, movie.USCertification)
	}
	if movie.VoteCount != 27000 || movie.OriginalLanguage != "en" || movie.Popularity != 81.5 {
		t.Errorf("movie vote count = %d, original language = %q, popularity = %v", movie.VoteCount, movie.OriginalLanguage, movie.Popularity)
	}

	series, err := client.GetMediaDetail(context.Background(), "series", 1396)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(series.Keywords, []string{"drug dealer"}) {
		t.Errorf("series keywords = %v", series.Keywords)
	}
	// Series studios are the production companies, as the metadata plugin
	// stores them; company IDs stay movie-only, the ones request routing reads.
	if !slices.Equal(series.ProductionCompanies, []string{"Sony Pictures Television Studios", "High Bridge Productions"}) || len(series.CompanyIDs) != 0 {
		t.Errorf("series production companies = %v, company IDs = %v", series.ProductionCompanies, series.CompanyIDs)
	}
	if series.Popularity != 412.25 {
		t.Errorf("series popularity = %v", series.Popularity)
	}
	if !slices.Equal(series.Writers, []string{"Vince Gilligan"}) || !slices.Equal(series.Directors, []string{"Michelle MacLaren"}) {
		t.Errorf("series writers = %v, directors = %v", series.Writers, series.Directors)
	}
	if len(series.Similar) != 1 || series.Similar[0].MediaType != "series" || series.Similar[0].Title != "Better Call Saul" {
		t.Errorf("series similar = %+v", series.Similar)
	}
	if series.VoteCount != 15000 || series.OriginalLanguage != "en" {
		t.Errorf("series vote count = %d, original language = %q", series.VoteCount, series.OriginalLanguage)
	}
}

// A detail is fetched and cached per language, and the callers that want
// TMDB's default language share the request GetMediaDetail always made.
func TestGetMediaDetailInLanguageKeysTheCacheByLanguage(t *testing.T) {
	var mu sync.Mutex
	var languages []string
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		language, sent := r.URL.Query()["language"]
		mu.Lock()
		languages = append(languages, strings.Join(language, ","))
		mu.Unlock()
		title := "The Matrix"
		if sent {
			title = "Matrix (" + language[0] + ")"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id": 603, "title": "` + title + `"}`))
	})
	ctx := context.Background()

	for _, tc := range []struct{ language, title string }{
		{"", "The Matrix"},
		{"fr", "Matrix (fr)"},
		{"pt-BR", "Matrix (pt-BR)"},
		{"FR", "Matrix (fr)"},             // same entry as "fr"
		{"en", "The Matrix"},              // English is TMDB's default
		{"x-silo-original", "The Matrix"}, // no single language to ask for
	} {
		detail, err := client.GetMediaDetailInLanguage(ctx, "movie", 603, tc.language)
		if err != nil {
			t.Fatal(err)
		}
		if detail.Title != tc.title {
			t.Errorf("language %q title = %q, want %q", tc.language, detail.Title, tc.title)
		}
	}
	if detail, err := client.GetMediaDetail(ctx, "movie", 603); err != nil || detail.Title != "The Matrix" {
		t.Fatalf("GetMediaDetail = %+v, %v; want the default-language detail", detail, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(languages, []string{"", "fr", "pt-BR"}) {
		t.Fatalf("language parameters sent = %q, want one request each for default, fr and pt-BR", languages)
	}
}
