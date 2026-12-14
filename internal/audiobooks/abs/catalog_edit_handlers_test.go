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

func (s *editStore) GetAudiobooksByIDs(ctx context.Context, ids []string, access catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	out := map[string]*models.MediaItem{}
	for _, id := range ids {
		if it, _ := s.GetAudiobookByID(ctx, id, access); it != nil {
			out[id] = it
		}
	}
	return out, nil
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
	store *editStore
	calls []string
	edits []BookEdit
	cover string
}

func (e *recordingEditor) UpdateBook(_ context.Context, _ string, edit BookEdit) error {
	e.calls = append(e.calls, "UpdateBook")
	e.edits = append(e.edits, edit)
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	it := e.store.item
	if edit.Title != nil {
		it.Title = *edit.Title
	}
	if edit.Subtitle != nil {
		it.Tagline = *edit.Subtitle
	}
	if edit.Description != nil {
		it.Overview = *edit.Description
	}
	if edit.Genres != nil {
		it.Genres = *edit.Genres
	}
	if edit.PublishedYear != nil {
		it.Year = *edit.PublishedYear
	}
	credit := func(names *[]string, kind models.PersonKind) {
		if names == nil {
			return
		}
		people := []models.ItemPerson{}
		for _, p := range it.People {
			if p.Kind != kind {
				people = append(people, p)
			}
		}
		for i, n := range *names {
			people = append(people, models.ItemPerson{Person: models.Person{ID: int64(100*int(kind) + i), Name: n}, Kind: kind})
		}
		it.People = people
	}
	credit(edit.Authors, models.PersonKindAuthor)
	credit(edit.Narrators, models.PersonKindNarrator)
	if edit.Series != nil {
		it.AudiobookSeries = nil
		for _, s := range *edit.Series {
			it.AudiobookSeries = append(it.AudiobookSeries, models.AudiobookSeriesMembership{Name: s.Name, Index: s.Sequence})
		}
	}
	return nil
}

func (e *recordingEditor) SetChapters(_ context.Context, _ string, chapters []ChapterABS) error {
	e.calls = append(e.calls, "SetChapters")
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	e.store.item.AudiobookChapters = []models.MediaChapter{}
	for i, c := range chapters {
		e.store.item.AudiobookChapters = append(e.store.item.AudiobookChapters, models.MediaChapter{Index: i, Title: c.Title, StartSeconds: c.Start, EndSeconds: c.End})
	}
	return nil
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

func (e *recordingEditor) MatchBook(context.Context, string) error {
	e.calls = append(e.calls, "MatchBook")
	return ErrNoMatch
}

func (e *recordingEditor) ScanBook(context.Context, int, string) (ScanOutcome, error) {
	e.calls = append(e.calls, "ScanBook")
	return ScanUpToDate, nil
}

func (e *recordingEditor) ProbeFile(context.Context, string) ([]byte, error) {
	e.calls = append(e.calls, "ProbeFile")
	return []byte(`{"streams":[],"format":{}}`), nil
}

func (e *recordingEditor) RenameAuthor(_ context.Context, _ string, name string) (string, bool, error) {
	e.calls = append(e.calls, "RenameAuthor")
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	e.store.author.Name = name
	return e.store.author.ID, false, nil
}

func (e *recordingEditor) SetAuthorDescription(_ context.Context, _ string, d string) error {
	e.calls = append(e.calls, "SetAuthorDescription")
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	e.store.author.Description = d
	return nil
}

func (e *recordingEditor) SetAuthorImage(context.Context, string, []byte, string) error {
	e.calls = append(e.calls, "SetAuthorImage")
	return nil
}

func (e *recordingEditor) RenameSeries(_ context.Context, _ string, name string) error {
	e.calls = append(e.calls, "RenameSeries")
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	e.store.item.AudiobookSeries[0].Name = name
	return nil
}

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

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(b.String(), "\n")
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

// A media edit answers {updated, libraryItem} as Audiobookshelf does, saves
// the fields Silo stores, and shows on the next read; sending the book's own
// values back changes nothing.
func TestABSMediaEditShowsOnItem(t *testing.T) {
	c := newEditClient(t)
	edit := `{"metadata":{"title":"New Title","subtitle":"A Subtitle","authors":[{"name":"Ann Author"},{"name":"Bo Writer"}],
		"narrators":["Nia Reader"],"series":[{"name":"New Saga","sequence":"2"}],"genres":["Mystery"],"publishedYear":1999,
		"description":"<p>Plot</p><script>x()</script>","isbn":"9780000000000","explicit":true},"tags":["t"]}`
	var resp struct {
		Updated     any            `json:"updated"`
		LibraryItem map[string]any `json:"libraryItem"`
	}
	if err := json.Unmarshal([]byte(c.expect(http.MethodPatch, "/api/items/book/media", edit, http.StatusOK, "")), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Updated != true {
		t.Errorf("updated = %v, want true", resp.Updated)
	}
	media, _ := resp.LibraryItem["media"].(map[string]any)
	if _, expanded := media["tracks"]; expanded || resp.LibraryItem["numFiles"] != nil {
		t.Errorf("libraryItem is not LibraryItem.toOldJSON: %v", resp.LibraryItem)
	}
	got := c.editor.edits[0]
	if *got.Title != "New Title" || *got.Subtitle != "A Subtitle" || *got.PublishedYear != 1999 ||
		*got.Description != "<p>Plot</p>" || jsonOf(t, got.Authors) != `["Ann Author","Bo Writer"]` ||
		jsonOf(t, got.Narrators) != `["Nia Reader"]` || jsonOf(t, got.Genres) != `["Mystery"]` ||
		jsonOf(t, got.Series) != `[{"Name":"New Saga","Sequence":2}]` || got.Publisher != nil || got.Language != nil {
		t.Errorf("saved edit = %s", jsonOf(t, got))
	}
	meta := wireMetadata(c.item())
	for key, want := range map[string]string{
		"title": `"New Title"`, "subtitle": `"A Subtitle"`, "publishedYear": `"1999"`, "genres": `["Mystery"]`,
		"narrators": `["Nia Reader"]`, "authorName": `"Ann Author, Bo Writer"`, "seriesName": `"New Saga #2"`,
		"description": `"<p>Plot</p>"`, "isbn": "null", "explicit": "false",
	} {
		if g := jsonOf(t, meta[key]); g != want {
			t.Errorf("GET metadata.%s = %s, want %s", key, g, want)
		}
	}

	// The same values again: nothing to save, and no updated key.
	body := c.expect(http.MethodPatch, "/api/items/book/media", edit, http.StatusOK, "")
	if strings.Contains(body, `"updated"`) || len(c.editor.edits) != 1 {
		t.Errorf("repeated edit saved again (%d edits) or answered updated: %.120s", len(c.editor.edits), body)
	}
}

// Chapters are validated as Audiobookshelf validates them, saved, and shown
// as the book's chapters; the same list again changes nothing.
func TestABSChapterEdit(t *testing.T) {
	c := newEditClient(t)
	c.expect(http.MethodPost, "/api/items/book/chapters", `{"chapters":[{"title":"","start":0,"end":1}]}`, http.StatusBadRequest, "Bad Request")
	list := `{"chapters":[{"id":0,"title":"Opening","start":0,"end":120.5},{"id":1,"title":"End","start":120.5,"end":300}]}`
	c.expect(http.MethodPost, "/api/items/book/chapters", list, http.StatusOK, `{"success":true,"updated":true}`+"\n")
	item := c.item()
	media := item["media"].(map[string]any)
	if got := jsonOf(t, media["chapters"]); got != `[{"end":120.5,"id":0,"start":0,"title":"Opening"},{"end":300,"id":1,"start":120.5,"title":"End"}]` || media["numChapters"] != float64(2) {
		t.Errorf("GET chapters = %s (numChapters %v)", got, media["numChapters"])
	}
	c.expect(http.MethodPost, "/api/items/book/chapters", list, http.StatusOK, `{"success":true,"updated":false}`+"\n")
}

func TestABSChapterEditValidationAndSorting(t *testing.T) {
	c := newEditClient(t)
	c.expect(http.MethodPost, "/api/items/book/chapters", `{"chapters":[{"title":"Neg","start":-1,"end":10}]}`, http.StatusBadRequest, "Bad Request")
	c.expect(http.MethodPost, "/api/items/book/chapters", `{"chapters":[{"title":"Rev","start":50,"end":10}]}`, http.StatusBadRequest, "Bad Request")
	unsorted := `{"chapters":[{"id":0,"title":"End","start":120.5,"end":300},{"id":1,"title":"Opening","start":0,"end":120.5}]}`
	c.expect(http.MethodPost, "/api/items/book/chapters", unsorted, http.StatusOK, `{"success":true,"updated":true}`+"\n")
	item := c.item()
	media := item["media"].(map[string]any)
	if got := jsonOf(t, media["chapters"]); got != `[{"end":120.5,"id":0,"start":0,"title":"Opening"},{"end":300,"id":1,"start":120.5,"title":"End"}]` {
		t.Errorf("GET chapters = %s, want sorted by start", got)
	}
}

// The book's own track order is accepted; Silo cannot reorder or leave out
// a book's files, so any other order is refused.
func TestABSTrackEditRefusesReorder(t *testing.T) {
	c := newEditClient(t)
	ino := inoForPath(c.store.files[0].FilePath)
	c.expect(http.MethodPatch, "/api/items/book/tracks", `{"orderedFileData":[{"ino":"`+ino+`"}]}`, http.StatusOK, "")
	c.expect(http.MethodPatch, "/api/items/book/tracks", `{"orderedFileData":[{"ino":"`+ino+`","exclude":true}]}`, http.StatusForbidden, "Forbidden")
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

// Author and series edits answer Audiobookshelf's shapes and texts.
func TestABSAuthorSeriesEdit(t *testing.T) {
	c := newEditClient(t)
	c.expect(http.MethodPatch, "/api/authors/1", `{"imagePath":"/x"}`, http.StatusBadRequest, "Invalid request payload. No valid keys found")
	var resp struct {
		Author  map[string]any `json:"author"`
		Updated bool           `json:"updated"`
	}
	if err := json.Unmarshal([]byte(c.expect(http.MethodPatch, "/api/authors/1", `{"name":"Ann Writer","description":"Bio","asin":null}`, http.StatusOK, "")), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Updated || resp.Author["name"] != "Ann Writer" || resp.Author["description"] != "Bio" || resp.Author["asin"] != nil {
		t.Errorf("author update = %+v", resp)
	}
	c.expect(http.MethodPost, "/api/authors/1/match", `{"q":"Ann"}`, http.StatusNotFound, "Author not found")
	c.expect(http.MethodPost, "/api/authors/1/image", `{}`, http.StatusBadRequest, "Invalid request payload. 'url' not in request body")
	c.expect(http.MethodPost, "/api/authors/1/image", `{"url":"ftp://x"}`, http.StatusBadRequest, `Invalid request payload. Invalid url "ftp://x"`)

	c.expect(http.MethodPatch, "/api/series/old%20saga", `{"name":3}`, http.StatusBadRequest, "No valid fields to update")
	var series map[string]any
	if err := json.Unmarshal([]byte(c.expect(http.MethodPatch, "/api/series/old%20saga", `{"name":"Grand Saga","description":"d"}`, http.StatusOK, "")), &series); err != nil {
		t.Fatal(err)
	}
	if series["id"] != "grand saga" || series["name"] != "Grand Saga" || series["description"] != nil {
		t.Errorf("series update = %v", series)
	}
}

// The metadata object is what Audiobookshelf would embed in the files, in
// its key order and without empty tags.
func TestABSMetadataObject(t *testing.T) {
	c := newEditClient(t)
	c.store.item.Tagline = "Sub"
	c.expect(http.MethodGet, "/api/items/book/metadata-object", "", http.StatusOK,
		`{"title":"Old Title","artist":"Ann Author","album_artist":"Ann Author","album":"Old Title: Sub","TIT3":"Sub","TRACKTOTAL":"1","grouping":"Old Saga"}`+"\n")
}

// ffprobe answers for the book's audio files only.
func TestABSFFprobe(t *testing.T) {
	c := newEditClient(t)
	ino := inoForPath(c.store.files[0].FilePath)
	c.expect(http.MethodGet, "/api/items/book/ffprobe/"+ino, "", http.StatusOK, `{"streams":[],"format":{}}`)
	c.expect(http.MethodGet, "/api/items/book/ffprobe/123", "", http.StatusNotFound, "Not Found")
}
