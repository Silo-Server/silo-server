package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

// genresContentService serves a catalog with one visible title for each genre
// and studio; its other methods come from countingContentService.
type genresContentService struct {
	countingContentService
	genres, studios []string
}

func (s *genresContentService) ListItemFilters(context.Context, *Session, url.Values) (*upstreamItemFiltersResponse, error) {
	return &upstreamItemFiltersResponse{Genres: s.genres, Studios: s.studios}, nil
}

func (s *genresContentService) BrowseItems(_ context.Context, _ *Session, params url.Values) (*upstreamBrowseResponse, error) {
	total := 0
	for _, name := range splitNonemptyGenres(params.Get("genres")) {
		if slices.Contains(s.genres, name) {
			total++
		}
	}
	for _, name := range splitNonemptyGenres(params.Get("studios")) {
		if slices.Contains(s.studios, name) {
			total++
		}
	}
	return &upstreamBrowseResponse{Total: total}, nil
}

// Jellyfin Web opens a genre or studio page by requesting that genre or studio
// as an item, reads its Type to choose GenreIds or StudioIds, and never leaves
// its loading spinner when the request fails. A name only other viewers can see
// must read as unknown.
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
	codec := NewResourceIDCodec()
	router := NewRouter(Dependencies{Config: cfg, SessionStore: sessions, IDCodec: codec, ContentService: &genresContentService{
		genres: []string{"Science Fiction"}, studios: []string{"Studio Ghibli", "007"},
	}})
	get := func(t *testing.T, path string, wantStatus int, into any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Emby-Token", token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("GET %s = %d, want %d; body=%s", path, rec.Code, wantStatus, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
	}
	itemPath := "/Users/" + userID.String() + "/Items/"
	for _, tc := range []struct {
		list, wantType string
		kind           EncodedIDType
		wantNames      []string
	}{
		{"/Genres", "Genre", EncodedIDGenre, []string{"Science Fiction"}},
		{"/Studios", "Studio", EncodedIDStudio, []string{"Studio Ghibli", "007"}},
	} {
		t.Run(tc.wantType, func(t *testing.T) {
			var list queryResultDTO
			get(t, tc.list, http.StatusOK, &list)
			if len(list.Items) != len(tc.wantNames) {
				t.Fatalf("GET %s returned %d items, want %d", tc.list, len(list.Items), len(tc.wantNames))
			}
			for i, listed := range list.Items {
				var item baseItemDTO
				get(t, itemPath+listed.ID, http.StatusOK, &item)
				if item.ID != listed.ID || item.Type != tc.wantType || item.Name != tc.wantNames[i] || item.ServerID != listed.ServerID {
					t.Errorf("item = %q %q %q on server %q, want %q %q %q on %q", item.ID, item.Type, item.Name, item.ServerID, listed.ID, tc.wantType, tc.wantNames[i], listed.ServerID)
				}
			}
			// Encoding registers the name, as another viewer's list would. The
			// browse splits names on "|", so the second one must not pass as
			// the visible name it contains.
			for _, name := range []string{"Hidden", "Hidden|" + tc.wantNames[0]} {
				var hidden map[string]any
				get(t, itemPath+codec.EncodeStringID(tc.kind, name), http.StatusNotFound, &hidden)
			}
		})
	}
}
