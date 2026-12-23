package abs

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// editStore serves one book, its author and its series.
type editStore struct {
	noopMediaStore
	mu     sync.Mutex
	item   *models.MediaItem
	files  []*models.MediaFile
	author Author
}

func (s *editStore) GetAudiobookByID(_ context.Context, id string, _ catalog.AccessFilter) (*models.MediaItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id != s.item.ContentID {
		return nil, nil
	}
	cp := *s.item
	return &cp, nil
}

func (s *editStore) GetMediaFiles(_ context.Context, id string, _ catalog.AccessFilter) ([]*models.MediaFile, error) {
	if id != s.item.ContentID {
		return nil, nil
	}
	return s.files, nil
}

func (s *editStore) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return []AudiobookLibrary{{ID: 7, Name: "Audiobooks", Type: "audiobooks"}}, nil
}

func (s *editStore) GetAuthorByID(_ context.Context, id string, _ catalog.AccessFilter) (Author, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id != s.author.ID {
		return Author{}, ErrNotFound
	}
	return s.author, nil
}

func (s *editStore) GetSeriesByName(_ context.Context, id string, _ catalog.AccessFilter) (Series, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.item.AudiobookSeries {
		if SeriesID(m.Name) == strings.ToLower(id) {
			return Series{ID: SeriesID(m.Name), Name: m.Name, Books: []*models.MediaItem{s.item}}, nil
		}
	}
	return Series{}, ErrNotFound
}

// recordingEditor applies each edit to the store's book, as the catalog
// would show it, and records the calls.
type recordingEditor struct {
	CatalogEditor

	store *editStore
	calls []string
	cover string
}

func (e *recordingEditor) SetCover(_ context.Context, _ string, _ []byte, source string) error {
	e.calls = append(e.calls, "SetCover")
	e.cover = source
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	e.store.item.PosterPath, e.store.item.PosterSourcePath = "local/audiobooks/book/poster", source
	return nil
}

func (e *recordingEditor) FetchImage(context.Context, string) ([]byte, error) {
	e.calls = append(e.calls, "FetchImage")
	return nil, fetchFailedError{}
}

type fetchFailedError struct{}

func (fetchFailedError) Error() string { return "Request failed with status code 404" }

// editClient drives the mounted router as a signed-in admin of one book in
// a real folder: an audio part and a cover image.
type editClient struct {
	*absRouterClient
	owner  *fakeOwnerResolver
	editor *recordingEditor
	store  *editStore
	folder string
}

func newEditClient(t *testing.T) *editClient {
	t.Helper()
	folder := t.TempDir()
	part := filepath.Join(folder, "01.mp3")
	if err := os.WriteFile(part, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	var cover bytes.Buffer
	if err := png.Encode(&cover, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "back.png"), cover.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	added := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	store := &editStore{
		item: &models.MediaItem{
			ContentID: "book", Type: "audiobook", Title: "Old Title", AddedAt: &added, UpdatedAt: added,
			People:          []models.ItemPerson{{Person: models.Person{ID: 1, Name: "Ann Author"}, Kind: models.PersonKindAuthor}},
			AudiobookSeries: []models.AudiobookSeriesMembership{{Name: "Old Saga"}},
		},
		files: []*models.MediaFile{{
			ID: 11, ContentID: "book", MediaFolderID: 7, ObservedRootPath: folder, FilePath: part,
			Duration: 300, PreciseDuration: 300, CodecAudio: "mp3",
		}},
		author: Author{ID: "1", Name: "Ann Author"},
	}
	editor := &recordingEditor{store: store}
	owner := newFakeOwnerResolver().set("1", "p1", catalog.AccessFilter{})
	c := &editClient{absRouterClient: &absRouterClient{t: t}, owner: owner, editor: editor, store: store, folder: folder}
	h := New(Dependencies{
		Config:         &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")},
		TokenStore:     newMemTokenStore(),
		CredValidator:  principalValidator{Principal{UserID: "1", ProfileID: "p1", DisplayName: "Admin", LoginSessionID: "login-1"}},
		MediaStore:     store,
		AccessResolver: owner,
		CatalogEditor:  editor,
	})
	r := chi.NewRouter()
	h.Mount(r)
	c.router = r
	body := c.expect(http.MethodPost, "/login", `{"username":"admin","password":"pw"}`, http.StatusOK, "")
	var login struct {
		User struct {
			AccessToken string `json:"accessToken"`
		} `json:"user"`
	}
	if err := json.Unmarshal([]byte(body), &login); err != nil || login.User.AccessToken == "" {
		t.Fatalf("login body %s: %v", body, err)
	}
	c.token = login.User.AccessToken
	return c
}

// item reads GET /api/items/book?expanded=1 as a generic map.
func (c *editClient) item() map[string]any {
	c.t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(c.expect(http.MethodGet, "/api/items/book?expanded=1", "", http.StatusOK, "")), &out); err != nil {
		c.t.Fatal(err)
	}
	return out
}

// Every catalog-editing route checks Audiobookshelf's permissions before it
// edits anything: update and upload are the acting admin's, and delete,
// which a delete or media upload needs, is no one's.
func TestABSCatalogEditGating(t *testing.T) {
	c := newEditClient(t)
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodDelete, "/api/items/book", "", http.StatusForbidden},
		{http.MethodDelete, "/api/items/book?hard=1", "", http.StatusForbidden},
		{http.MethodDelete, "/api/items/book/cover", "", http.StatusForbidden},
		{http.MethodDelete, "/api/items/nope", "", http.StatusNotFound},
		{http.MethodPost, "/api/items/batch/delete", `{"libraryItemIds":["book"]}`, http.StatusForbidden},
		{http.MethodPost, "/api/upload", "", http.StatusForbidden},
		{http.MethodDelete, "/api/authors/1", "", http.StatusForbidden},
		{http.MethodDelete, "/api/authors/1/image", "", http.StatusForbidden},
		{http.MethodPatch, "/api/items/nope/media", `{}`, http.StatusNotFound},
		{http.MethodPatch, "/api/items/book/tracks", `{"orderedFileData":[{"ino":"x"}]}`, http.StatusBadRequest},
	} {
		c.expect(tc.method, tc.path, tc.body, tc.status, http.StatusText(tc.status))
	}
	// A household member, not the acting admin, may edit nothing.
	c.owner.notPrimary("1", "p1")
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPatch, "/api/items/book/media", `{"metadata":{"title":"X"}}`},
		{http.MethodPost, "/api/items/book/chapters", `{"chapters":[]}`},
		{http.MethodPost, "/api/items/book/cover", `{"url":"https://example.com/c.jpg"}`},
		{http.MethodPost, "/api/items/book/match", `{}`},
		{http.MethodPost, "/api/items/book/scan", `{}`},
		{http.MethodGet, "/api/items/book/metadata-object", ""},
		{http.MethodPost, "/api/items/batch/update", `[{"id":"book","mediaPayload":{}}]`},
		{http.MethodPost, "/api/items/batch/quickmatch", `{"libraryItemIds":["book"]}`},
		{http.MethodPatch, "/api/authors/1", `{"name":"X"}`},
		{http.MethodPost, "/api/authors/1/image", `{"url":"https://example.com/a.jpg"}`},
		{http.MethodPatch, "/api/series/old%20saga", `{"name":"X"}`},
	} {
		c.expect(tc.method, tc.path, tc.body, http.StatusForbidden, "Forbidden")
	}
	if len(c.editor.calls) != 0 {
		t.Errorf("editor calls = %v, want none", c.editor.calls)
	}
}

// A cover picked from the book's folder is read from there and stored as
// artwork; a path outside the folder is refused with Audiobookshelf's text.
func TestABSLocalCoverEdit(t *testing.T) {
	c := newEditClient(t)
	c.expect(http.MethodPatch, "/api/items/book/cover", `{}`, http.StatusBadRequest, "Invalid request no cover path")
	c.expect(http.MethodPatch, "/api/items/book/cover", `{"cover":"/etc/hostname"}`, http.StatusInternalServerError, "Invalid cover path")
	path := filepath.ToSlash(filepath.Join(c.folder, "back.png"))
	c.expect(http.MethodPatch, "/api/items/book/cover", `{"cover":"`+path+`"}`, http.StatusOK, `{"success":true,"cover":"`+path+`"}`+"\n")
	if c.editor.cover != "file://"+path {
		t.Errorf("cover source = %q, want the picked file", c.editor.cover)
	}
	if got := c.item()["media"].(map[string]any)["coverPath"]; got != path {
		t.Errorf("GET coverPath = %v, want %s", got, path)
	}
	c.expect(http.MethodPost, "/api/items/book/cover", `{}`, http.StatusBadRequest, "Invalid request no file or url")
	c.expect(http.MethodPost, "/api/items/book/cover", `{"url":"https://example.com/c.jpg"}`, http.StatusBadRequest, "Failed to download image from url")
}
