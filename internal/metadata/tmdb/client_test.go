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

// A regional tag reaches TMDB with its casing intact, and English in any
// casing becomes en-US.
func TestGetCollectionLanguage(t *testing.T) {
	for _, tt := range []struct{ language, want string }{
		{"pt-BR", "pt-BR"},
		{" pt-PT ", "pt-PT"},
		{"pt", "pt"},
		{" EN ", "en-US"},
		{"", ""},
	} {
		t.Run(tt.language, func(t *testing.T) {
			var got url.Values
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.Query()
				_, _ = fmt.Fprint(w, `{"id": 1}`)
			})
			if _, err := client.GetCollection(t.Context(), 1, tt.language); err != nil {
				t.Fatal(err)
			}
			if got.Get("language") != tt.want || got.Has("language") != (tt.want != "") {
				t.Fatalf("language sent = %q, want %q", got["language"], tt.want)
			}
		})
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
