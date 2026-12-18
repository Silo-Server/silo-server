package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// genresContentService serves fixed genre filters; other methods panic.
type genresContentService struct {
	countingContentService
	genres []string
}

func (s *genresContentService) ListItemFilters(context.Context, *Session, url.Values) (*upstreamItemFiltersResponse, error) {
	return &upstreamItemFiltersResponse{Genres: s.genres}, nil
}

// Jellyfin returns every genre when Limit is absent and none for Limit=0; the
// default page size of 24 is for item browsing.
func TestHandleGenresListsAllWithoutLimit(t *testing.T) {
	genres := make([]string, 30)
	for i := range genres {
		genres[i] = fmt.Sprintf("Genre %02d", i)
	}
	h := &ItemsHandler{content: &genresContentService{genres: genres}, codec: NewResourceIDCodec(), mapper: &mapper{serverID: "genre-server"}}
	for _, tc := range []struct {
		query     string
		wantItems int
		wantTotal int
		wantFirst string
	}{
		{"", 30, 30, "Genre 00"},
		{"?searchTerm=genre+1", 10, 10, "Genre 10"},
		{"?StartIndex=2&Limit=5", 5, 30, "Genre 02"},
		{"?Limit=0", 0, 30, ""},
	} {
		req := httptest.NewRequest("GET", "/Genres"+tc.query, nil)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{StreamAppUserID: 1, ProfileID: "p1"}))
		rec := httptest.NewRecorder()
		h.HandleGenres(rec, req)
		var result queryResultDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatalf("%q: %v: %s", tc.query, err, rec.Body.String())
		}
		first := ""
		if len(result.Items) > 0 {
			first = result.Items[0].Name
		}
		if len(result.Items) != tc.wantItems || result.TotalRecordCount != tc.wantTotal || first != tc.wantFirst {
			t.Errorf("%q: items=%d total=%d first=%q, want %d, %d and %q", tc.query, len(result.Items), result.TotalRecordCount, first, tc.wantItems, tc.wantTotal, tc.wantFirst)
		}
		for _, item := range result.Items {
			if item.ServerID != h.mapper.serverID {
				t.Fatalf("%q: %s ServerId = %q, want %q", tc.query, item.Name, item.ServerID, h.mapper.serverID)
			}
		}
	}
}

// The list can lag an edit. The resource named by an item must resolve
// immediately, and the removed genre must stop resolving.
type editedGenreSource struct{ stubBrowseSource }

func (*editedGenreSource) ListGenres(context.Context, catalog.BrowseFilters) ([]string, error) {
	return []string{"Old"}, nil
}

func (*editedGenreSource) FindGenres(_ context.Context, _ catalog.BrowseFilters, name string) ([]string, error) {
	if strings.EqualFold(name, "New") {
		return []string{"New"}, nil
	}
	return []string{}, nil
}

func TestHandleGenreByNameAfterEdit(t *testing.T) {
	codec := NewResourceIDCodec()
	h := &ItemsHandler{
		content: &directContentService{browseRepo: &editedGenreSource{}},
		codec:   codec, mapper: newMapper(codec, nil),
	}
	mux := chi.NewRouter()
	mux.Get("/Genres/{name}", h.HandleGenreByName)
	for name, want := range map[string]int{"new": http.StatusOK, "Old": http.StatusNotFound} {
		req := httptest.NewRequest(http.MethodGet, "/Genres/"+name, nil)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, collectionsTestSession()))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("GET /Genres/%s got %d, want %d", name, rec.Code, want)
		}
	}
}
