package historyimport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func playedAt(at time.Time) jellyfinUserData {
	return jellyfinUserData{Played: true, PlayCount: 1, LastPlayedDate: &at}
}

func writeJellyfinItems(t *testing.T, w http.ResponseWriter, total int, items []jellyfinItem) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(jellyfinItemsResponse{Items: items, TotalRecordCount: total}); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}

// When the server ignores the sort, the lookback run reads the full played
// history and says so in a run warning, so nothing recent is silently missed.
// Here the first page holds only older plays, out of order, which would
// otherwise end the read at once with nothing imported.
func TestJellyfinProviderFetch_UnsortedLookbackFallsBackToFullRead(t *testing.T) {
	t.Parallel()

	since := time.Date(2026, 10, 14, 4, 0, 0, 0, time.UTC)
	full := []jellyfinItem{
		{ID: "old", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "1"}, UserData: playedAt(since.Add(-48 * time.Hour))},
		{ID: "recent", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "4"}, UserData: playedAt(since.Add(time.Hour))},
	}
	fullReads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/UserItems/Resume", r.URL.Path == "/Items" && (q.Get("Filters") == "IsFavorite" || q.Get("Filters") == "Likes"):
			writeJellyfinItems(t, w, 0, nil)
		case r.URL.Path == "/Items" && q.Get("Filters") == "IsPlayed" && q.Get("SortBy") == "DatePlayed":
			writeJellyfinItems(t, w, 3, []jellyfinItem{
				{ID: "old", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "1"}, UserData: playedAt(since.Add(-48 * time.Hour))},
				{ID: "older-but-newer", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "2"}, UserData: playedAt(since.Add(-time.Hour))},
				{ID: "undated", Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "3"}, UserData: jellyfinUserData{Played: true}},
			})
		case r.URL.Path == "/Items" && q.Get("Filters") == "IsPlayed":
			fullReads++
			writeJellyfinItems(t, w, 2, full)
		default:
			t.Errorf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	auth := jellyfinLocalAuth{BaseURL: server.URL, UserID: "user-1", AccessToken: "token-1"}
	ctx := withRunBudget(trustLoopback(context.Background()))
	records, warnings, err := NewJellyfinProvider(newUnthrottledJellyfinClient(), auth).WithPlayedSince(&since).Fetch(ctx)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if fullReads != 1 || len(records) != 2 {
		t.Fatalf("full reads = %d, records = %d, want the full played history once", fullReads, len(records))
	}
	if len(warnings) != 1 || PublicWarning(warnings[0]) != jellyfinLookbackUnsortedSummary {
		t.Fatalf("warnings = %v, want the unsorted-lookback warning", warnings)
	}
}
