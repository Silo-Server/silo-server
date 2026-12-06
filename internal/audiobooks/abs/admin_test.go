package abs

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// adminWorld is a Silo server behind the admin routes: its libraries (in
// Silo's library order, other types among them), the library editor's
// calls, and fakes of the other admin services.
type adminWorld struct {
	noopMediaStore
	mu        sync.Mutex
	slots     []LibrarySlot // every library, in sort order
	libs      map[int64]*AudiobookLibrary
	nextID    int64
	created   []LibraryCreate
	updated   []LibraryUpdate
	deleted   []int64
	scanned   []string
	refreshed []int64
	reordered []LibrarySlot
	runErr    error

	books    []BookFields
	genres   []BookFields
	setGenre map[string][]int // content ID → locks written
	setNarr  map[string][]string
	locksOf  map[string][]int
	written  []map[string]string
	stored   map[string]string
	scans    []ActiveScan
	issueLib []int64

	backups    BackupListing
	listCalls  int
	objects    map[string]string
	testedMail []string
}

func newAdminWorld() *adminWorld {
	w := &adminWorld{
		libs: map[int64]*AudiobookLibrary{}, nextID: 100,
		setGenre: map[string][]int{}, setNarr: map[string][]string{}, locksOf: map[string][]int{}, stored: map[string]string{},
	}
	// Silo's order: a movie library, audiobook library 1, a series
	// library, audiobook library 2.
	w.slots = []LibrarySlot{{ID: 10, SortOrder: 0}, {ID: 1, SortOrder: 1}, {ID: 11, SortOrder: 2}, {ID: 2, SortOrder: 3}}
	w.libs[1] = &AudiobookLibrary{ID: 1, Name: "Audiobooks", Type: "audiobooks", WatcherEnabled: true, Folders: []AudiobookLibraryFolder{{ID: 7, Path: "/media/audiobooks"}}}
	w.libs[2] = &AudiobookLibrary{ID: 2, Name: "Lectures", Type: "audiobooks", WatcherEnabled: true, Folders: []AudiobookLibraryFolder{{ID: 8, Path: "/media/lectures"}}}
	return w
}

// MediaStore: the audiobook libraries in Silo's order.

func (w *adminWorld) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	slots := slices.Clone(w.slots)
	slices.SortStableFunc(slots, func(a, b LibrarySlot) int { return a.SortOrder - b.SortOrder })
	var out []AudiobookLibrary
	for _, s := range slots {
		if lib, ok := w.libs[s.ID]; ok {
			l := *lib
			l.DisplayOrder = len(out) + 1
			out = append(out, l)
		}
	}
	return out, nil
}

func (w *adminWorld) GetAudiobookByID(_ context.Context, id string, _ catalog.AccessFilter) (*models.MediaItem, error) {
	if id == "b1" {
		return &models.MediaItem{ContentID: "b1", Type: "audiobook", Title: "One"}, nil
	}
	return nil, nil
}

// LibraryAdmin.

func (w *adminWorld) CreateLibrary(_ context.Context, in LibraryCreate) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.created = append(w.created, in)
	w.nextID++
	lib := &AudiobookLibrary{ID: w.nextID, Name: in.Name, Type: "audiobooks", WatcherEnabled: in.Watch}
	for i, p := range in.Paths {
		lib.Folders = append(lib.Folders, AudiobookLibraryFolder{ID: w.nextID*10 + int64(i), Path: p})
	}
	w.libs[lib.ID] = lib
	w.slots = append(w.slots, LibrarySlot{ID: lib.ID, SortOrder: len(w.slots)})
	return lib.ID, nil
}

func (w *adminWorld) UpdateLibrary(_ context.Context, id int64, _ int, in LibraryUpdate) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.updated = append(w.updated, in)
	lib := w.libs[id]
	if in.Name != nil {
		lib.Name = *in.Name
	}
	if in.Watch != nil {
		lib.WatcherEnabled = *in.Watch
	}
	if in.Paths != nil {
		lib.Folders = nil
		for i, p := range *in.Paths {
			lib.Folders = append(lib.Folders, AudiobookLibraryFolder{ID: id*10 + int64(i), Path: p})
		}
	}
	return nil
}

func (w *adminWorld) DeleteLibrary(_ context.Context, id int64, _ int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deleted = append(w.deleted, id)
	delete(w.libs, id)
	return nil
}

func (w *adminWorld) LibrarySlots(context.Context) ([]LibrarySlot, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.slots), nil
}

func (w *adminWorld) ReorderLibraries(_ context.Context, slots []LibrarySlot) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reordered = append(w.reordered, slots...)
	for _, s := range slots {
		for i := range w.slots {
			if w.slots[i].ID == s.ID {
				w.slots[i].SortOrder = s.SortOrder
			}
		}
	}
	return nil
}

func (w *adminWorld) ScanLibrary(_ context.Context, id int64, path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.scanned = append(w.scanned, fmt.Sprintf("%d:%s", id, path))
	return w.runErr
}

func (w *adminWorld) ScanVanishedPath(_ context.Context, id int64, path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.scanned = append(w.scanned, fmt.Sprintf("%d:%s", id, path))
	return w.runErr
}

func (w *adminWorld) RefreshLibrary(_ context.Context, id int64, _ int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.refreshed = append(w.refreshed, id)
	return w.runErr
}

// AdminCatalog.

func (w *adminWorld) ListBookGenres(context.Context) ([]string, error) {
	return []string{"Speech", "Science Fiction"}, nil
}

func (w *adminWorld) BooksWithGenres(_ context.Context, genres []string) ([]BookFields, error) {
	var out []BookFields
	for _, b := range w.genres {
		if slices.ContainsFunc(b.Genres, func(g string) bool { return slices.Contains(genres, g) }) {
			out = append(out, b)
		}
	}
	return out, nil
}

func (w *adminWorld) BooksWithNarrator(_ context.Context, _ int64, name string) ([]BookFields, error) {
	var out []BookFields
	for _, b := range w.books {
		if slices.Contains(b.Narrators, name) {
			out = append(out, b)
		}
	}
	return out, nil
}

func (w *adminWorld) RemoveIssueBooks(_ context.Context, libraryID int64) (int, error) {
	w.issueLib = append(w.issueLib, libraryID)
	return 1, nil
}

func (w *adminWorld) ListActiveScans(context.Context) ([]ActiveScan, error) { return w.scans, nil }

// MetadataEditor.

func (w *adminWorld) SetGenres(_ context.Context, id string, genres []string, locked []int) error {
	w.setGenre[id] = locked
	w.setNarr["genres:"+id] = genres
	return nil
}

func (w *adminWorld) SetNarrators(_ context.Context, id string, narrators []string, locked []int) error {
	w.setNarr[id] = narrators
	w.locksOf[id] = locked
	return nil
}

// SettingsAdmin.

func (w *adminWorld) ReadSettings(_ context.Context, keys ...string) (map[string]string, error) {
	out := map[string]string{}
	for _, k := range keys {
		out[k] = w.stored[k]
	}
	return out, nil
}

func (w *adminWorld) WriteSettings(_ context.Context, values map[string]string) error {
	w.written = append(w.written, values)
	for k, v := range values {
		w.stored[k] = v
	}
	return nil
}

// EmailSender.

func (w *adminWorld) SendTestEmail(_ context.Context, to string) error {
	w.testedMail = append(w.testedMail, to)
	return nil
}

// BackupAdmin: a backup started by StartBackup is running for one listing,
// then done.

func (w *adminWorld) ListBackups(context.Context) (BackupListing, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.listCalls++
	if w.backups.Active != "" && w.listCalls > 1 {
		w.backups.Backups = append(w.backups.Backups, BackupSummary{ID: w.backups.Active, Finished: true, CreatedAt: time.UnixMilli(1_700_000_000_000)})
		w.backups.LastRun = &BackupRun{ID: w.backups.Active, Succeeded: true}
		w.backups.Active = ""
	}
	return w.backups, nil
}

func (w *adminWorld) StartBackup(context.Context) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.listCalls = 0
	w.backups.Active = "20261202T100000.000Z-manual"
	return w.backups.Active, nil
}

func (w *adminWorld) DeleteBackup(_ context.Context, id string) error {
	w.backups.Backups = slices.DeleteFunc(w.backups.Backups, func(b BackupSummary) bool { return b.ID == id })
	return nil
}

func (w *adminWorld) BackupObjects(_ context.Context, id string) ([]string, error) {
	if !slices.ContainsFunc(w.backups.Backups, func(b BackupSummary) bool { return b.ID == id }) {
		return nil, ErrNotFound
	}
	names := []string{}
	for name := range w.objects {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

func (w *adminWorld) OpenBackupObject(_ context.Context, _, name string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(w.objects[name])), nil
}

// adminHarness serves the ABS router over an adminWorld. User "1" is the
// acting administrator; user "2" is an ordinary account.
type adminHarness struct {
	t      *testing.T
	world  *adminWorld
	router http.Handler
	cfg    *staticConfig
	tokens *memTokenStore
	minted map[string]string
	h      *Handler
}

func newAdminHarness(t *testing.T) *adminHarness {
	t.Helper()
	world := newAdminWorld()
	owners := newFakeOwnerResolver()
	owners.set("1", "", catalog.AccessFilter{})
	owners.set("2", "", catalog.AccessFilter{})
	owners.demote("2")
	hb := &adminHarness{
		t: t, world: world,
		cfg:    &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")},
		tokens: newMemTokenStore(), minted: map[string]string{},
	}
	h := New(Dependencies{
		Config: hb.cfg, TokenStore: hb.tokens, MediaStore: world, AccessResolver: owners,
		LibraryWatcher: func(context.Context) bool { return true },
	})
	h.SetAdmin(AdminServices{
		Catalog: world, Libraries: world, Settings: world, Metadata: world, Email: world, Backups: world,
	})
	hb.h = h
	r := chi.NewRouter()
	h.Mount(r)
	hb.router = r
	return hb
}

func (hb *adminHarness) do(userID, method, path, body string) (int, string) {
	hb.t.Helper()
	tok, ok := hb.minted[userID]
	if !ok {
		tok = mintAndPersistAccess(hb.t, hb.tokens, hb.cfg, userID, "jti-"+userID)
		hb.minted[userID] = tok
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	hb.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (hb *adminHarness) doJSON(userID, method, path, body string) (int, map[string]any) {
	hb.t.Helper()
	code, raw := hb.do(userID, method, path, body)
	var out map[string]any
	_ = json.Unmarshal([]byte(raw), &out)
	return code, out
}

// Audiobookshelf's admin routes answer only its admin and root users, Silo's
// acting administrator: anyone else gets ABS's refusal (404 on the email
// routes) and no Silo service is called.
func TestABSAdminRoutesRefuseOtherUsers(t *testing.T) {
	hb := newAdminHarness(t)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/libraries", `{"name":"x","folders":[{"fullPath":"/x"}]}`},
		{http.MethodPatch, "/api/libraries/1", `{"name":"x"}`},
		{http.MethodDelete, "/api/libraries/1", ""},
		{http.MethodPost, "/api/libraries/order", `[]`},
		{http.MethodPost, "/api/libraries/1/scan", ""},
		{http.MethodGet, "/api/libraries/1/matchall", ""},
		{http.MethodDelete, "/api/libraries/1/issues", ""},
		{http.MethodDelete, "/api/libraries/1/narrators/eA%3D%3D", ""},
		{http.MethodGet, "/api/libraries/1/podcast-titles", ""},
		{http.MethodPost, "/api/libraries/1/remove-metadata", ""},
		{http.MethodGet, "/api/genres", ""},
		{http.MethodPost, "/api/genres/rename", `{"genre":"a","newGenre":"b"}`},
		{http.MethodDelete, "/api/tags/eA%3D%3D", ""},
		{http.MethodPatch, "/api/settings", `{"scannerDisableWatcher":true}`},
		{http.MethodPatch, "/api/sorting-prefixes", `{"sortingPrefixes":["the"]}`},
		{http.MethodGet, "/api/filesystem", ""},
		{http.MethodGet, "/api/logger-data", ""},
		{http.MethodPost, "/api/cache/purge", ""},
		{http.MethodPost, "/api/watcher/update", `{"libraryId":"1","path":"/x","type":"add"}`},
		{http.MethodPost, "/api/tools/item/b1/encode-m4b", ""},
		{http.MethodGet, "/api/backups", ""},
		{http.MethodPost, "/api/backups", ""},
		{http.MethodGet, "/api/notifications", ""},
		{http.MethodPatch, "/api/notifications", `{}`},
	} {
		if code, body := hb.do("2", tc.method, tc.path, tc.body); code != http.StatusForbidden || body != "Forbidden" {
			t.Errorf("%s %s by a user = %d %q, want 403 Forbidden", tc.method, tc.path, code, body)
		}
	}
	for _, path := range []string{"/api/emails/settings", "/abs/api/emails/settings"} {
		if code, _ := hb.do("2", http.MethodGet, path, ""); code != http.StatusNotFound {
			t.Errorf("GET %s by a user = %d, want 404 as ABS hides the email routes", path, code)
		}
	}
	w := hb.world
	if len(w.created)+len(w.updated)+len(w.deleted)+len(w.scanned)+len(w.refreshed)+len(w.reordered)+len(w.written)+len(w.issueLib) != 0 || w.backups.Active != "" {
		t.Errorf("a refused request reached Silo: %+v", w)
	}
}

// Library create, update, reorder, scan and delete go to Silo's library
// editor. Only the watcher setting maps onto Silo; changing any other ABS
// setting is refused before anything is written.
func TestABSLibraryAdminUsesSiloLibraryEditor(t *testing.T) {
	hb := newAdminHarness(t)
	id := checkLibraryCreate(t, hb)
	checkLibraryUpdate(t, hb, id)
	checkLibraryReorder(t, hb, id)
	checkLibraryScans(t, hb)
	checkLibraryRemoval(t, hb, id)
}

func checkLibraryCreate(t *testing.T, hb *adminHarness) string {
	t.Helper()
	w := hb.world

	if code, body := hb.do("1", http.MethodPost, "/api/libraries", `{"name":"Books","folders":[{"fullPath":"/media/books"}],"settings":{"hideSingleBookSeries":true}}`); code != http.StatusBadRequest || !strings.Contains(body, "hideSingleBookSeries") {
		t.Errorf("create changing an unsupported setting = %d %q, want 400 naming it", code, body)
	}
	if code, body := hb.do("1", http.MethodPost, "/api/libraries", `{"name":"Books","folders":[{"path":"books"}]}`); code != http.StatusBadRequest || body != `Invalid request. Invalid folder directory "books"` {
		t.Errorf("create with a relative folder = %d %q, want ABS's invalid folder 400", code, body)
	}
	if code, body := hb.do("1", http.MethodPost, "/api/libraries", `{"folders":[]}`); code != http.StatusBadRequest || body != "Invalid request. Name must be a string" {
		t.Errorf("create without a name = %d %q", code, body)
	}
	if len(w.created) != 0 {
		t.Fatalf("refused creates reached Silo: %+v", w.created)
	}
	code, lib := hb.doJSON("1", http.MethodPost, "/api/libraries", `{"name":"Books","folders":[{"fullPath":"/media/books/"}],"mediaType":"book","settings":{"disableWatcher":true,"coverAspectRatio":1}}`)
	if code != http.StatusOK || lib["name"] != "Books" || lib["displayOrder"] != float64(3) || lib["lastScanVersion"] != nil {
		t.Fatalf("create = %d %v", code, lib)
	}
	if settings, _ := lib["settings"].(map[string]any); settings["disableWatcher"] != true {
		t.Errorf("created library settings = %v, want the watcher off", settings)
	}
	if !reflect.DeepEqual(w.created, []LibraryCreate{{Name: "Books", Paths: []string{"/media/books"}, Watch: false}}) {
		t.Errorf("Silo create = %+v", w.created)
	}
	id := lib["id"].(string)

	return id
}

func checkLibraryUpdate(t *testing.T, hb *adminHarness, id string) {
	t.Helper()
	w := hb.world
	_, lib := hb.doJSON("1", http.MethodGet, "/api/libraries/"+id, "")
	// The client echoes the settings it read, keeps the library's folder by
	// its ID and adds one.
	folders := lib["folders"].([]any)
	keep := folders[0].(map[string]any)["id"].(string)
	echo, _ := json.Marshal(lib["settings"])
	code, updated := hb.doJSON("1", http.MethodPatch, "/api/libraries/"+id,
		`{"name":"Novels","icon":"audiobookshelf","provider":"audible","settings":`+string(echo)+`,"folders":[{"id":"`+keep+`"},{"fullPath":"/media/more"}]}`)
	if code != http.StatusOK || updated["name"] != "Novels" || len(updated["folders"].([]any)) != 2 {
		t.Fatalf("update = %d %v", code, updated)
	}
	if got := w.updated[len(w.updated)-1]; got.Name == nil || *got.Name != "Novels" || got.Paths == nil ||
		!slices.Equal(*got.Paths, []string{"/media/books", "/media/more"}) || got.Watch != nil {
		t.Errorf("Silo update = %+v", got)
	}
	if code, body := hb.do("1", http.MethodPatch, "/api/libraries/"+id, `{"icon":"database"}`); code != http.StatusBadRequest || !strings.Contains(body, `"icon"`) {
		t.Errorf("update changing the icon = %d %q, want 400", code, body)
	}

}

func checkLibraryReorder(t *testing.T, hb *adminHarness, id string) {
	t.Helper()
	w := hb.world
	// Moving the new library first keeps the movie and series libraries in
	// their places.
	code, order := hb.doJSON("1", http.MethodPost, "/api/libraries/order", `[{"id":"`+id+`","newOrder":1},{"id":"1","newOrder":2}]`)
	var names []string
	for _, l := range order["libraries"].([]any) {
		names = append(names, l.(map[string]any)["name"].(string))
	}
	if code != http.StatusOK || !slices.Equal(names, []string{"Novels", "Audiobooks", "Lectures"}) {
		t.Errorf("reorder = %d %v", code, names)
	}
	for _, s := range w.reordered {
		if s.ID == 10 || s.ID == 11 {
			t.Errorf("reorder moved library %d of another type", s.ID)
		}
	}
	if code, body := hb.do("1", http.MethodPost, "/api/libraries/order", `[{"id":"99","newOrder":1}]`); code != http.StatusBadRequest || body != "Library not found with id 99" {
		t.Errorf("reorder of an unknown library = %d %q", code, body)
	}

}

func checkLibraryScans(t *testing.T, hb *adminHarness) {
	t.Helper()
	w := hb.world
	// Scans: a plain scan, a forced one (a full refresh), match all, and a
	// scan of a library already scanning, which ABS also answers 200.
	for _, req := range []struct{ method, path string }{
		{http.MethodPost, "/api/libraries/1/scan"}, {http.MethodPost, "/api/libraries/1/scan?force=1"}, {http.MethodGet, "/api/libraries/1/matchall"},
	} {
		if code, body := hb.do("1", req.method, req.path, ""); code != http.StatusOK || body != "OK" {
			t.Errorf("%s %s = %d %q", req.method, req.path, code, body)
		}
	}
	w.runErr = &AdminError{Status: http.StatusConflict, Message: "already running"}
	if code, _ := hb.do("1", http.MethodPost, "/api/libraries/1/scan", ""); code != http.StatusOK {
		t.Errorf("scan while scanning = %d, want 200", code)
	}
	w.runErr = nil
	if !slices.Equal(w.scanned, []string{"1:", "1:"}) || !slices.Equal(w.refreshed, []int64{1, 1}) {
		t.Errorf("scans %v refreshes %v", w.scanned, w.refreshed)
	}
	if code, _ := hb.do("1", http.MethodGet, "/api/libraries/1/scan", ""); code != http.StatusMethodNotAllowed && code != http.StatusNotFound {
		t.Errorf("GET scan = %d, want no route as in ABS", code)
	}

}

func checkLibraryRemoval(t *testing.T, hb *adminHarness, id string) {
	t.Helper()
	w := hb.world
	if code, _ := hb.do("1", http.MethodDelete, "/api/libraries/1/issues", ""); code != http.StatusOK || !slices.Equal(w.issueLib, []int64{1}) {
		t.Errorf("remove issues = %d, cleaned %v", code, w.issueLib)
	}
	code, gone := hb.doJSON("1", http.MethodDelete, "/api/libraries/"+id, "")
	if code != http.StatusOK || gone["name"] != "Novels" || len(w.deleted) != 1 {
		t.Errorf("delete = %d %v, deleted %v", code, gone, w.deleted)
	}
	if code, body := hb.do("1", http.MethodDelete, "/api/libraries/"+id, ""); code != http.StatusNotFound || body != "Library not found" {
		t.Errorf("delete again = %d %q", code, body)
	}
}

// Genre and narrator edits rewrite each book through Silo's metadata editor
// and add the admin lock that keeps a scan from undoing them.
func TestABSGenreAndNarratorEditsLockTheField(t *testing.T) {
	hb := newAdminHarness(t)
	w := hb.world
	w.genres = []BookFields{
		{ContentID: "b1", Genres: []string{"Scifi", "Space"}, Locked: []int{0}},
		{ContentID: "b2", Genres: []string{"Science Fiction"}},
	}
	code, got := hb.doJSON("1", http.MethodPost, "/api/genres/rename", `{"genre":"Scifi","newGenre":"Science Fiction"}`)
	if code != http.StatusOK || got["genreMerged"] != true || got["numItemsUpdated"] != float64(1) {
		t.Errorf("rename genre = %d %v", code, got)
	}
	if !slices.Equal(w.setNarr["genres:b1"], []string{"Space", "Science Fiction"}) || !slices.Equal(w.setGenre["b1"], []int{0, lockGenres}) {
		t.Errorf("b1 genres %v locks %v", w.setNarr["genres:b1"], w.setGenre["b1"])
	}
	if _, touched := w.setGenre["b2"]; touched {
		t.Error("rename rewrote a book without the old genre")
	}
	if code, got := hb.doJSON("1", http.MethodDelete, "/api/genres/U3BhY2U%3D", ""); code != http.StatusOK || got["numItemsUpdated"] != float64(1) {
		t.Errorf("delete genre Space = %d %v", code, got)
	}
	if code, body := hb.do("1", http.MethodPost, "/api/genres/rename", `{"genre":"Scifi"}`); code != http.StatusBadRequest || body != "Bad Request" {
		t.Errorf("rename without newGenre = %d %q", code, body)
	}
	if code, got := hb.doJSON("1", http.MethodGet, "/api/tags", ""); code != http.StatusOK || len(got["tags"].([]any)) != 0 {
		t.Errorf("tags = %d %v, want none: Silo books have no tags", code, got)
	}

	w.books = []BookFields{{ContentID: "b1", Narrators: []string{"Ann Reader", "Bo Voice"}}}
	if code, body := hb.do("1", http.MethodPatch, "/api/libraries/1/narrators/QW5uIFJlYWRlcg%3D%3D", `{}`); code != http.StatusBadRequest || body != "Invalid request payload. Name not specified." {
		t.Errorf("rename narrator without a name = %d %q", code, body)
	}
	if code, got := hb.doJSON("1", http.MethodPatch, "/api/libraries/1/narrators/QW5uIFJlYWRlcg%3D%3D", `{"name":"Ann Reed"}`); code != http.StatusOK || got["updated"] != float64(1) {
		t.Errorf("rename narrator = %d %v", code, got)
	}
	if !slices.Equal(w.setNarr["b1"], []string{"Bo Voice", "Ann Reed"}) || !slices.Equal(w.locksOf["b1"], []int{lockCredits}) {
		t.Errorf("b1 narrators %v locks %v", w.setNarr["b1"], w.locksOf["b1"])
	}
	if code, got := hb.doJSON("1", http.MethodDelete, "/api/libraries/1/narrators/Qm8gVm9pY2U%3D", ""); code != http.StatusOK || got["updated"] != float64(1) || !slices.Equal(w.setNarr["b1"], []string{"Ann Reader"}) {
		t.Errorf("remove narrator = %d %v, narrators %v", code, got, w.setNarr["b1"])
	}
}

// Server settings: the watcher switch writes Silo's real-time monitoring
// setting; other ABS settings may only be sent unchanged.
func TestABSServerSettingsWriteOnlyTheWatcher(t *testing.T) {
	hb := newAdminHarness(t)
	w := hb.world
	code, got := hb.doJSON("1", http.MethodPatch, "/api/settings", `{"scannerDisableWatcher":true,"language":"en-us","tokenSecret":"x"}`)
	if code != http.StatusOK || got["serverSettings"].(map[string]any)["scannerDisableWatcher"] != true {
		t.Errorf("settings = %d %v", code, got)
	}
	if len(w.written) != 1 || !reflect.DeepEqual(w.written[0], map[string]string{realtimeMonitoringKey: "false"}) {
		t.Errorf("written %v", w.written)
	}
	if code, body := hb.do("1", http.MethodPatch, "/api/settings", `{"language":"de"}`); code != http.StatusBadRequest || !strings.Contains(body, `"language"`) {
		t.Errorf("changing the language = %d %q, want 400", code, body)
	}
	if code, body := hb.do("1", http.MethodPatch, "/api/settings", `not json`); code != http.StatusBadRequest || body != "Bad Request" {
		t.Errorf("a body that is not JSON = %d %q", code, body)
	}
	if code, got := hb.doJSON("1", http.MethodPatch, "/api/sorting-prefixes", `{"sortingPrefixes":[" The ","a","the"]}`); code != http.StatusOK || got["rowsUpdated"] != float64(0) {
		t.Errorf("same sorting prefixes = %d %v", code, got)
	}
	if code, body := hb.do("1", http.MethodPatch, "/api/sorting-prefixes", `{"sortingPrefixes":["an"]}`); code != http.StatusBadRequest || !strings.Contains(body, "sorting prefixes") {
		t.Errorf("new sorting prefixes = %d %q", code, body)
	}
	if len(w.written) != 1 {
		t.Errorf("writes %v, want only the watcher's", w.written)
	}
}

// Tasks list the running scans of the libraries the caller may open.
func TestABSTasksListRunningScans(t *testing.T) {
	hb := newAdminHarness(t)
	hb.world.scans = []ActiveScan{{ID: "run-1", LibraryID: 1, StartedAt: time.UnixMilli(1_700_000_000_000)}, {ID: "run-9", LibraryID: 10}}
	code, got := hb.doJSON("2", http.MethodGet, "/api/tasks?include=queue", "")
	tasks, _ := got["tasks"].([]any)
	if code != http.StatusOK || len(tasks) != 1 || got["queuedTaskData"] == nil {
		t.Fatalf("tasks = %d %v", code, got)
	}
	task := tasks[0].(map[string]any)
	if task["id"] != "run-1" || task["action"] != "library-scan" || task["title"] != `Scanning "Audiobooks" library` ||
		task["startedAt"] != float64(1_700_000_000_000) || task["isFinished"] != false || task["data"].(map[string]any)["libraryId"] != "1" {
		t.Errorf("task = %v", task)
	}
}

// Backups: Silo's backups list as ABS Backup objects; creating one answers
// once it finished; download zips its files; restore is refused.
func TestABSBackupsUseSiloBackups(t *testing.T) {
	old := backupPollInterval
	backupPollInterval = time.Millisecond
	t.Cleanup(func() { backupPollInterval = old })
	hb := newAdminHarness(t)
	w := hb.world
	w.backups = BackupListing{Location: "/backups/silo", Backups: []BackupSummary{
		{ID: "20261201T040000.000Z-nightly", Finished: true, SizeBytes: 42, Location: "/backups/silo/20261201T040000.000Z-nightly", CreatedAt: time.UnixMilli(1_764_561_600_000)},
		{ID: "20261130T040000.000Z-nightly", Finished: true, Failed: true},
	}}
	w.objects = map[string]string{"db.dump": "dump", "manifest.json": "{}"}

	code, got := hb.doJSON("1", http.MethodGet, "/api/backups", "")
	list, _ := got["backups"].([]any)
	if code != http.StatusOK || len(list) != 1 || got["backupLocation"] != "/backups/silo" {
		t.Fatalf("backups = %d %v", code, got)
	}
	if b := list[0].(map[string]any); b["filename"] != "20261201T040000.000Z-nightly.zip" || b["fileSize"] != float64(42) ||
		b["backupDirPath"] != "/backups/silo" || b["key"] != nil || b["datePretty"] != "Mon, Dec 1 2025 04:00" {
		t.Errorf("backup = %v", b)
	}
	code, got = hb.doJSON("1", http.MethodPost, "/api/backups", "")
	if list, _ := got["backups"].([]any); code != http.StatusOK || len(list) != 2 {
		t.Errorf("create = %d %v, want the list with the finished backup", code, got)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/backups/20261201T040000.000Z-nightly/download", nil)
	req.Header.Set("Authorization", "Bearer "+hb.minted["1"])
	rec := httptest.NewRecorder()
	hb.router.ServeHTTP(rec, req)
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if rec.Code != http.StatusOK || err != nil || len(zr.File) != 2 || zr.File[0].Name != "db.dump" {
		t.Errorf("download = %d (zip err %v)", rec.Code, err)
	}
	if code, _ := hb.do("1", http.MethodGet, "/api/backups/nope/download", ""); code != http.StatusNotFound {
		t.Errorf("download of an unknown backup = %d, want 404", code)
	}
	if code, body := hb.do("1", http.MethodGet, "/api/backups/20261201T040000.000Z-nightly/apply", ""); code != http.StatusBadRequest || body != msgBackupRestore {
		t.Errorf("apply = %d %q", code, body)
	}
	if code, _ := hb.do("1", http.MethodGet, "/api/backups/nope/apply", ""); code != http.StatusNotFound {
		t.Errorf("apply of an unknown backup = %d, want 404", code)
	}
	if code, body := hb.do("1", http.MethodPatch, "/api/backups/path", `{"path":"/backups/silo"}`); code != http.StatusOK || body != "Backup path unchanged" {
		t.Errorf("same backup path = %d %q", code, body)
	}
	if code, _ := hb.do("1", http.MethodPatch, "/api/backups/path", `{"path":"/elsewhere"}`); code != http.StatusBadRequest {
		t.Errorf("new backup path = %d, want 400", code)
	}
}

// Email settings read and write Silo's SMTP settings; the stored password is
// never shown, and a null one leaves it as it is.
func TestABSEmailSettingsUseSiloSMTPSettings(t *testing.T) {
	hb := newAdminHarness(t)
	w := hb.world
	w.stored = map[string]string{emailSMTPHost: "smtp.example.test", emailSMTPPort: "587", emailSMTPSecurity: "starttls", emailFromAddress: "silo@example.test"}
	code, got := hb.doJSON("1", http.MethodGet, "/api/emails/settings", "")
	settings, _ := got["settings"].(map[string]any)
	if code != http.StatusOK || settings["host"] != "smtp.example.test" || settings["port"] != float64(587) || settings["secure"] != false ||
		settings["pass"] != nil || settings["user"] != nil || len(settings["ereaderDevices"].([]any)) != 0 {
		t.Fatalf("email settings = %d %v", code, got)
	}
	settings["port"], settings["secure"], settings["user"] = 465, true, "mailer"
	body, _ := json.Marshal(settings)
	if code, _ := hb.do("1", http.MethodPatch, "/api/emails/settings", string(body)); code != http.StatusOK {
		t.Fatalf("update = %d", code)
	}
	want := map[string]string{emailSMTPPort: "465", emailSMTPSecurity: "tls", emailSMTPUsername: "mailer"}
	if len(w.written) != 1 || !reflect.DeepEqual(w.written[0], want) {
		t.Errorf("written %v, want %v (no password)", w.written, want)
	}
	if code, body := hb.do("1", http.MethodPatch, "/api/emails/settings", `{"testAddress":"me@example.test"}`); code != http.StatusBadRequest || !strings.Contains(body, "test address") {
		t.Errorf("test address = %d %q", code, body)
	}
	if code, _ := hb.do("1", http.MethodPost, "/api/emails/test", ""); code != http.StatusOK || !slices.Equal(w.testedMail, []string{"silo@example.test"}) {
		t.Errorf("test email = %d to %v", code, w.testedMail)
	}
	if code, body := hb.do("1", http.MethodPost, "/api/emails/ereader-devices", `{"ereaderDevices":[{"name":"Kindle","email":"k@example.test"}]}`); code != http.StatusBadRequest || body != msgNoEreaderDevices {
		t.Errorf("add e-reader = %d %q", code, body)
	}
	if code, _ := hb.do("1", http.MethodPost, "/api/emails/ereader-devices", `{"ereaderDevices":[]}`); code != http.StatusOK {
		t.Errorf("no e-readers = %d", code)
	}
	if code, body := hb.do("2", http.MethodPost, "/api/emails/send-ebook-to-device", `{"libraryItemId":"b1","deviceName":"Kindle"}`); code != http.StatusNotFound || body != "Ereader device not found" {
		t.Errorf("send ebook = %d %q", code, body)
	}
}

// Notifications report no Apprise setup, which is true on Silo; a write that
// would set one up is refused rather than pretend to succeed.
func TestABSNotificationsReportNoApprise(t *testing.T) {
	hb := newAdminHarness(t)
	code, got := hb.doJSON("1", http.MethodGet, "/api/notifications", "")
	data, _ := got["data"].(map[string]any)
	settings, _ := got["settings"].(map[string]any)
	if code != http.StatusOK || len(data["events"].([]any)) != 6 || settings["appriseApiUrl"] != nil || len(settings["notifications"].([]any)) != 0 {
		t.Fatalf("notifications = %d %v", code, got)
	}
	for _, tc := range []struct {
		method, path, body string
		code               int
	}{
		{http.MethodPatch, "/api/notifications", `{"appriseApiUrl":null,"maxFailedAttempts":5}`, http.StatusOK},
		{http.MethodPatch, "/api/notifications", `{"appriseApiUrl":"http://apprise:8000"}`, http.StatusBadRequest},
		{http.MethodPost, "/api/notifications", `{"eventName":"onTest","urls":["mailto://x"]}`, http.StatusBadRequest},
		{http.MethodPost, "/api/notifications", `{"eventName":"onTest","urls":[]}`, http.StatusOK},
		{http.MethodGet, "/api/notifications/test", "", http.StatusOK},
		{http.MethodDelete, "/api/notifications/n1", "", http.StatusNotFound},
		{http.MethodGet, "/api/notifications/n1/test", "", http.StatusNotFound},
	} {
		if code, body := hb.do("1", tc.method, tc.path, tc.body); code != tc.code {
			t.Errorf("%s %s %s = %d %q, want %d", tc.method, tc.path, tc.body, code, body, tc.code)
		}
	}
}

// Routes that would change media files are refused with 403 once the
// caller and book check out, as ABS answers a disallowed action.
func TestABSMediaFileToolsAreRefused(t *testing.T) {
	hb := newAdminHarness(t)
	for _, tc := range []struct {
		method, path, body string
		code               int
		text               string
	}{
		{http.MethodPost, "/api/tools/item/b1/encode-m4b", "", http.StatusForbidden, msgMediaFilesReadOnly},
		{http.MethodPost, "/api/tools/item/b1/embed-metadata", "", http.StatusForbidden, msgMediaFilesReadOnly},
		{http.MethodPost, "/api/tools/item/missing/embed-metadata", "", http.StatusNotFound, "Not Found"},
		{http.MethodDelete, "/api/tools/item/b1/encode-m4b", "", http.StatusNotFound, "Not Found"},
		{http.MethodPost, "/api/tools/batch/embed-metadata", `{"libraryItemIds":["b1"]}`, http.StatusForbidden, msgMediaFilesReadOnly},
		{http.MethodPost, "/api/libraries/1/remove-metadata", "", http.StatusForbidden, msgMediaFilesReadOnly},
		{http.MethodPost, "/api/filesystem/pathexists", `{"directory":"x","folderPath":"/media/audiobooks"}`, http.StatusForbidden, "Forbidden"},
	} {
		if code, body := hb.do("1", tc.method, tc.path, tc.body); code != tc.code || body != tc.text {
			t.Errorf("%s %s = %d %q, want %d %q", tc.method, tc.path, code, body, tc.code, tc.text)
		}
	}
}

// The operator's acting-admin policy, which the native admin routes enforce,
// holds on the ABS admin routes too: it takes admin powers away, never adds
// them, and a decision that cannot be made fails closed.
func TestActingAdminPolicyLimitsAdminRoutes(t *testing.T) {
	hb := newAdminHarness(t)
	const path = "/api/backups"
	if code, body := hb.do("1", http.MethodGet, path, ""); code != http.StatusOK {
		t.Fatalf("admin without a policy = %d %s", code, body)
	}
	var asked []string
	hb.h.SetActingAdminPolicy(func(_ context.Context, userID, profileID string) (bool, error) {
		asked = append(asked, userID+"/"+profileID)
		return false, nil
	})
	if code, _ := hb.do("1", http.MethodGet, path, ""); code != http.StatusForbidden {
		t.Errorf("admin the policy refuses = %d, want 403", code)
	}
	hb.h.SetActingAdminPolicy(func(context.Context, string, string) (bool, error) { return true, nil })
	if code, _ := hb.do("2", http.MethodGet, path, ""); code != http.StatusForbidden {
		t.Errorf("non-admin the policy would allow = %d, want 403", code)
	}
	hb.h.SetActingAdminPolicy(func(context.Context, string, string) (bool, error) { return false, errors.New("policy down") })
	if code, _ := hb.do("1", http.MethodGet, path, ""); code != http.StatusInternalServerError {
		t.Errorf("admin while the policy cannot decide = %d, want 500", code)
	}
	if !slices.Equal(asked, []string{"1/"}) {
		t.Errorf("policy asked about %v; want account 1 once", asked)
	}
}

// validABSCron gives node-cron's verdict.
func TestValidABSCron(t *testing.T) {
	for expr, want := range map[string]bool{
		"0 * * * *":            true,
		"*/5 * * * * *":        true,
		"0 0 31 2 *":           true,
		"0 9 * jan,Mar mon":    true,
		"0 9 * * 1-5":          true,
		"0 9 * * 7":            true,
		"5abc * * * *":         true, // parseInt reads the leading digits
		"0   1 * *  *":         true,
		"bad":                  false,
		"60 * * * *":           false,
		"* 24 * * *":           false,
		"0 0 0 * *":            false,
		"0 0 * 13 *":           false,
		"* * * *":              false,
		"*/x * * * *":          false,
		"1-99999999 * * * *":   false,
		"0-9999/20000 * * * *": true, // a step can bring a wide range back in bounds
		// Ranges that each stay under the cap but together pass it.
		strings.Repeat("0-9000/9000,", 2) + "0 * * * *": false,
		strings.Repeat("0,", 600) + "0 * * * *":         false, // longer than maxCronExpressionLen
	} {
		if got := validABSCron(expr); got != want {
			t.Errorf("validABSCron(%q) = %v, want %v", expr, got, want)
		}
	}
	hb := newAdminHarness(t)
	for body, want := range map[string]int{`{"expression":"0 * * * *"}`: 200, `{"expression":"bad"}`: 400, `{}`: 400, `{"expression":5}`: 400} {
		if code, _ := hb.do("2", http.MethodPost, "/api/validate-cron", body); code != want {
			t.Errorf("validate-cron %s = %d, want %d", body, code, want)
		}
	}
}

// A watcher reports the "._" file macOS writes beside each copy like any
// other; scans skip hidden files, so it is acknowledged without a scan.
func TestWatcherUpdateSkipsHiddenFiles(t *testing.T) {
	hb := newAdminHarness(t)
	for _, body := range []string{
		`{"libraryId":"1","path":"/books/Author/Book/._Book.m4b","type":"add"}`,
		`{"libraryId":"1","path":"/books/Author/Book/._Book.m4b","type":"unlink"}`,
		`{"libraryId":"1","path":"/books/Author/Book/Book.m4b","type":"add"}`,
	} {
		if code, got := hb.do("1", http.MethodPost, "/api/watcher/update", body); code != http.StatusOK || got != "OK" {
			t.Fatalf("%s = %d %q, want 200 OK", body, code, got)
		}
	}
	// A directory is scanned whatever its name: a configured library root
	// may start with a dot.
	root := filepath.Join(t.TempDir(), ".audiobooks")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"libraryId":"1","path":` + strconv.Quote(root) + `,"type":"add"}`
	if code, got := hb.do("1", http.MethodPost, "/api/watcher/update", body); code != http.StatusOK || got != "OK" {
		t.Fatalf("%s = %d %q, want 200 OK", body, code, got)
	}
	if want := []string{"1:/books/Author/Book/Book.m4b", "1:" + root}; !slices.Equal(hb.world.scanned, want) {
		t.Fatalf("scans = %v, want %v", hb.world.scanned, want)
	}
}
