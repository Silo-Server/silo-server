package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

// genresContentService serves fixed genre and studio filters; other methods
// panic.
type genresContentService struct {
	countingContentService
	genres, studios []string
}

func (s *genresContentService) ListItemFilters(context.Context, *Session, url.Values) (*upstreamItemFiltersResponse, error) {
	return &upstreamItemFiltersResponse{Genres: s.genres, Studios: s.studios}, nil
}

// Jellyfin Web opens a genre or studio page by requesting that genre or studio
// as an item, reads its Type to choose GenreIds or StudioIds, and never leaves
// its loading spinner when the request fails.
func TestGenreAndStudioIDsOpenAsItems(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	const token = "genre-test-token"
	userID := PseudoUserID(1, "p1")
	sessions := NewSessionStore(time.Hour, time.Now)
	if err := sessions.Put(Session{Token: token, StreamAppUserID: 1, ProfileID: "p1", PseudoUserID: userID}); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	router := NewRouter(Dependencies{Config: cfg, SessionStore: sessions, ContentService: &genresContentService{
		genres: []string{"Science Fiction"}, studios: []string{"Studio Ghibli"},
	}})
	get := func(path string, into any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Emby-Token", token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200; body=%s", path, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
	}
	for _, tc := range []struct{ list, wantType, wantName string }{
		{"/Genres", "Genre", "Science Fiction"},
		{"/Studios", "Studio", "Studio Ghibli"},
	} {
		t.Run(tc.wantType, func(t *testing.T) {
			var list queryResultDTO
			get(tc.list, &list)
			if len(list.Items) != 1 {
				t.Fatalf("GET %s returned %d items, want 1", tc.list, len(list.Items))
			}
			id := list.Items[0].ID
			var item baseItemDTO
			get("/Users/"+userID.String()+"/Items/"+id, &item)
			if item.ID != id || item.Type != tc.wantType || item.Name != tc.wantName || item.ServerID != list.Items[0].ServerID {
				t.Fatalf("item = %q %q %q on server %q, want %q %q %q on %q", item.ID, item.Type, item.Name, item.ServerID, id, tc.wantType, tc.wantName, list.Items[0].ServerID)
			}
		})
	}
}
