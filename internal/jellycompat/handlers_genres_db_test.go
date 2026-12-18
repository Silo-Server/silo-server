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

// TestHandleGenreByNamePastListCapDB: /Genres/{name} finds a genre that sorts
// after the first 1,000 values of the genre filter list, with its stored
// spelling, and still answers 404 for a genre no title has.
func TestHandleGenreByNamePastListCapDB(t *testing.T) {
	pool, suffix := jellyfin12CompatPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("genrecap-%d", suffix)
	var libraryID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`, prefix).Scan(&libraryID); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, libraryID)
	})
	genres := make([]string, 0, 1001)
	for i := range 1000 {
		genres = append(genres, fmt.Sprintf("A Genre %04d", i))
	}
	genres = append(genres, " Zulu ")
	jellyfin12Exec(t, pool, `INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'movie', 'Capped', $2)`, prefix+"-m1", genres)
	jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, prefix+"-m1", libraryID)

	codec := NewResourceIDCodec()
	h := &ItemsHandler{
		content: &directContentService{browseRepo: catalog.NewBrowseRepository(pool)},
		codec:   codec, mapper: newMapper(codec, nil),
	}
	mux := chi.NewRouter()
	mux.Get("/Genres/{name}", h.HandleGenreByName)
	for name, want := range map[string]int{"zulu": http.StatusOK, "Missing Genre": http.StatusNotFound, "Bad\x00Name": http.StatusNotFound} {
		req := httptest.NewRequest(http.MethodGet, "/Genres/"+url.PathEscape(name), nil)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, collectionsTestSession()))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("GET /Genres/%s got %d, want %d: %s", name, rec.Code, want, rec.Body.String())
		}
		if want == http.StatusOK {
			var dto baseItemDTO
			if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil || dto.Name != "Zulu" {
				t.Fatalf("GET /Genres/%s returned %q (err %v), want Zulu", name, dto.Name, err)
			}
		}
	}
}
