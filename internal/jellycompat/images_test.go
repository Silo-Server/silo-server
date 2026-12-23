package jellycompat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestRedirectImageURLRejectsNonHTTPURL(t *testing.T) {
	h := &ImagesHandler{}
	req := httptest.NewRequest(http.MethodGet, "/Items/1/Images/Primary", nil)
	rec := httptest.NewRecorder()

	h.redirectImageURL(rec, req, "catalog/poster.jpg")

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %s; want 502", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "" {
		t.Fatalf("Location = %q, want empty", got)
	}
}

type fakeImagePersonRepo struct {
	person *models.Person
}

func (r fakeImagePersonRepo) Get(_ context.Context, id int64) (*models.Person, error) {
	if r.person != nil && r.person.ID == id {
		return r.person, nil
	}
	return nil, errors.New("person not found")
}

type fakeImageItemRepo struct {
	item *models.MediaItem
}

func (r fakeImageItemRepo) GetArtworkByID(_ context.Context, contentID string) (*models.MediaItem, error) {
	if r.item != nil && r.item.ContentID == contentID {
		return r.item, nil
	}
	return nil, catalog.ErrItemNotFound
}

func (r fakeImageItemRepo) EnsureAccessible(context.Context, string, catalog.AccessFilter) error {
	return nil
}

type fakeImageFolderRepo struct {
	folder *models.MediaFolder
}

func (r fakeImageFolderRepo) GetPosterPath(_ context.Context, id int) (string, error) {
	if r.folder != nil && r.folder.ID == id {
		return r.folder.PosterPath, nil
	}
	return "", catalog.ErrFolderNotFound
}

// fakeLibraryArtwork resolves every key to one URL, as the artwork resolver
// does for a stored key.
type fakeLibraryArtwork struct {
	url string
}

func (p fakeLibraryArtwork) ResolveLibraryArtwork(_ context.Context, key string) catalog.ResolvedImageURL {
	return catalog.ResolvedImageURL{URL: p.url, Key: key, Exact: true}
}

func withImageRouteParams(r *http.Request, routeID, imageType string) *http.Request {
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", routeID)
	routeCtx.URLParams.Add("imageType", imageType)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, routeCtx))
}

func (r fakeImagePersonRepo) EnsureAccessible(_ context.Context, id int64, filter catalog.AccessFilter) error {
	if r.person == nil || r.person.ID != id || (filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0) {
		return pgx.ErrNoRows
	}
	return nil
}

type countingImageResolver struct {
	paths []string
}

func (r *countingImageResolver) ResolveImageURL(_ context.Context, path string, _ string) string {
	r.paths = append(r.paths, path)
	return "https://cdn.example.test/" + path
}

func (r *countingImageResolver) ResolveImageURLs(ctx context.Context, paths []string, variant string) map[string]string {
	out := make(map[string]string, len(paths))
	for _, path := range paths {
		out[path] = r.ResolveImageURL(ctx, path, variant)
	}
	return out
}
