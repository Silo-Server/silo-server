package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// ruledOutGenreSource offers a genre only to a read that keeps movies the
// playback-quality ceiling rules out, as for a genre only such movies carry.
type ruledOutGenreSource struct{ stubBrowseSource }

func (s *ruledOutGenreSource) ListGenres(_ context.Context, filters catalog.BrowseFilters) ([]string, error) {
	if filters.KeepRuledOutMovies {
		return []string{"Noir"}, nil
	}
	return nil, nil
}

// A genre lookup by name answers for a genre whose only titles are movies the
// viewer's quality ceiling hides from discovery: the viewer still opens those
// movies by ID and sees the genre on them.
func TestHandleGenreByNameKeepsGenresOfRuledOutMovies(t *testing.T) {
	svc := &directContentService{browseRepo: &ruledOutGenreSource{}, storeProvider: compatTestUserStoreProvider{store: newJellycompatUserStore(t)}}
	h := &ItemsHandler{content: svc, codec: NewResourceIDCodec(), mapper: &mapper{serverID: "genre-server"}}
	req := httptest.NewRequest("GET", "/Genres/noir", nil)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("name", "noir")
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx)
	req = req.WithContext(context.WithValue(ctx, compatSessionKey, &Session{StreamAppUserID: 1, ProfileID: "p1"}))
	rec := httptest.NewRecorder()
	h.HandleGenreByName(rec, req)
	var genre baseItemDTO
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &genre) != nil || genre.Name != "Noir" {
		t.Fatalf("GET /Genres/noir = %d %s, want the Noir genre", rec.Code, rec.Body.String())
	}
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
