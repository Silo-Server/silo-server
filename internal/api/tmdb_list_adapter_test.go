package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// tmdbListTestServer serves list 310 with entries alternating movie/tv and
// answers /{movie,tv}/{id}/external_ids. onLookup, when set, runs before each
// external-ID response.
func tmdbListTestServer(entries int, onLookup func()) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case r.URL.Path == "/list/310":
			items := make([]string, 0, entries)
			for i := 1; i <= entries; i++ {
				kind := "movie"
				if i%2 == 0 {
					kind = "tv"
				}
				items = append(items, fmt.Sprintf(`{"id":%d,"media_type":%q,"title":"Entry %d"}`, i, kind, i))
			}
			_, _ = fmt.Fprintf(w, `{"page":1,"total_pages":1,"items":[%s]}`, strings.Join(items, ","))
		case len(parts) == 3 && parts[2] == "external_ids":
			if onLookup != nil {
				onLookup()
			}
			id, _ := strconv.Atoi(parts[1])
			_, _ = fmt.Fprintf(w, `{"imdb_id":"tt%07d","tvdb_id":%d}`, id, id*10)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestTMDBEnrichExternalIDsFillsEntriesInPlace(t *testing.T) {
	server := tmdbListTestServer(20, nil)
	defer server.Close()
	client := tmdb.NewClient("test-key", 1000)
	client.SetBaseURL(server.URL)
	adapter := &tmdbListAdapter{client: client}

	entries, err := adapter.GetList(t.Context(), 310, 0)
	if err != nil {
		t.Fatalf("GetList: %v", err)
	}
	if err := adapter.EnrichExternalIDs(t.Context(), entries); err != nil {
		t.Fatalf("EnrichExternalIDs: %v", err)
	}
	for i, entry := range entries {
		id := i + 1
		if entry.ID != id || entry.IMDbID != fmt.Sprintf("tt%07d", id) || entry.TVDBID != id*10 {
			t.Fatalf("entries[%d] = %+v, want list position %d with its external IDs", i, entry, id)
		}
	}
}

func TestTMDBEnrichExternalIDsStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var once sync.Once
	server := tmdbListTestServer(20, func() { once.Do(cancel) })
	defer server.Close()
	client := tmdb.NewClient("test-key", 1000)
	client.SetBaseURL(server.URL)
	adapter := &tmdbListAdapter{client: client}

	entries, err := adapter.GetList(t.Context(), 310, 0)
	if err != nil {
		t.Fatalf("GetList: %v", err)
	}
	if err := adapter.EnrichExternalIDs(ctx, entries); !errors.Is(err, context.Canceled) {
		t.Fatalf("EnrichExternalIDs error = %v, want context.Canceled", err)
	}
}

// A collection sync goes on when TMDB fails to answer for one catalog title:
// that title stays unmatched and the others still get their TMDB IDs. The
// person page's list reads the same lookup as an outage.
func TestTMDBFindTMDBIDsSkipsATitleWhoseLookupFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/find/555":
			_, _ = w.Write([]byte(`{"tv_results":[{"id":20,"name":"Held"}]}`))
		case "/find/404":
			http.NotFound(w, r)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	client := tmdb.NewClient("test-key", 1000)
	client.SetBaseURL(server.URL)

	ids, err := (&tmdbListAdapter{client: client}).FindTMDBIDs(t.Context(), "series",
		[]catalog.TitleWithoutTMDBID{{TVDBID: "403"}, {TVDBID: "555"}})
	if err != nil || !slices.Equal(ids, []int{0, 20}) {
		t.Fatalf("FindTMDBIDs = %v, %v; want [0 20]", ids, err)
	}
	for tvdbID, wantErr := range map[string]bool{"403": true, "404": false} {
		if id, err := client.FindTMDBID(t.Context(), "series", "", tvdbID); id != 0 || (err != nil) != wantErr {
			t.Fatalf("FindTMDBID(%s) = %d, %v; want an error: %v", tvdbID, id, err, wantErr)
		}
	}
}
