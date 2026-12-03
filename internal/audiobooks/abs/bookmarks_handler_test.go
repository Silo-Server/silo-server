package abs

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ---------------------------------------------------------------------------
// In-memory fakes
// ---------------------------------------------------------------------------

// memBookmarkStore is an in-memory BookmarkStore for handler tests.
// Keyed on (userID, profileID, itemID, time) to mirror the SQL unique
// index. Thread-safe so parallel sub-tests can share an instance.
type memBookmarkStore struct {
	mu   sync.Mutex
	rows map[string]Bookmark // key = userID|profileID|itemID|time
	seq  int                 // monotonic counter for deterministic IDs in tests
}

func newMemBookmarkStore() *memBookmarkStore {
	return &memBookmarkStore{rows: map[string]Bookmark{}}
}

func bkKey(userID, profileID, itemID string, t float64) string {
	return userID + "|" + profileID + "|" + itemID + "|" + formatTime(t)
}

func formatTime(t float64) string {
	// Round-trip-safe encoding for map keys. Postgres compares float8
	// bit-for-bit too, so this matches production semantics.
	b, _ := json.Marshal(t)
	return string(b)
}

// ListForUser iterates the keyed map directly so a row only matches when
// both user and profile line up.
func (m *memBookmarkStore) ListForUser(_ context.Context, userID, profileID string) ([]Bookmark, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix := userID + "|" + profileID + "|"
	out := make([]Bookmark, 0)
	for k, b := range m.rows {
		if strings.HasPrefix(k, prefix) {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *memBookmarkStore) Upsert(_ context.Context, userID, profileID, itemID string, t float64, title string) (Bookmark, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := bkKey(userID, profileID, itemID, t)
	now := time.Now()
	if existing, ok := m.rows[key]; ok {
		existing.Title = title
		existing.UpdatedAt = now
		m.rows[key] = existing
		return existing, nil
	}
	m.seq++
	b := Bookmark{
		ID:            "01HTEST" + formatSeq(m.seq),
		LibraryItemID: itemID,
		Time:          t,
		Title:         title,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	m.rows[key] = b
	return b, nil
}

func (m *memBookmarkStore) Update(_ context.Context, userID, profileID, itemID string, t float64, title string) (Bookmark, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := bkKey(userID, profileID, itemID, t)
	b, ok := m.rows[key]
	if !ok {
		return Bookmark{}, ErrNotFound
	}
	b.Title = title
	b.UpdatedAt = time.Now()
	m.rows[key] = b
	return b, nil
}

func (m *memBookmarkStore) Delete(_ context.Context, userID, profileID, itemID string, t float64) (Bookmark, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := bkKey(userID, profileID, itemID, t)
	b, ok := m.rows[key]
	if !ok {
		return Bookmark{}, ErrNotFound
	}
	delete(m.rows, key)
	return b, nil
}

func (m *memBookmarkStore) CountByUser(_ context.Context, userID, profileID string) (map[string]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int{}
	prefix := userID + "|" + profileID + "|"
	for k := range m.rows {
		if strings.HasPrefix(k, prefix) {
			rest := k[len(prefix):]
			sep := -1
			for i, c := range rest {
				if c == '|' {
					sep = i
					break
				}
			}
			if sep < 0 {
				continue
			}
			itemID := rest[:sep]
			out[itemID]++
		}
	}
	return out, nil
}

func formatSeq(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// recordingPublisher captures the socket messages a handler publishes so
// tests can assert them.
type recordingPublisher struct {
	mu     sync.Mutex
	events []SocketMessage
	notify chan struct{}
}

func (p *recordingPublisher) PublishSocket(_ context.Context, m SocketMessage) {
	p.mu.Lock()
	p.events = append(p.events, m)
	ch := p.notify
	p.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// messages returns the messages published so far.
func (p *recordingPublisher) messages() []SocketMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.events)
}

func (p *recordingPublisher) waitForCount(t *testing.T, want int) []SocketMessage {
	t.Helper()
	p.mu.Lock()
	if p.notify == nil {
		p.notify = make(chan struct{}, 16)
	}
	ch := p.notify
	if len(p.events) >= want {
		out := slices.Clone(p.events)
		p.mu.Unlock()
		return out
	}
	p.mu.Unlock()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ch:
			if msgs := p.messages(); len(msgs) >= want {
				return msgs
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %d published socket events (got %d)", want, len(p.messages()))
		}
	}
}

// stubMediaStore satisfies MediaStore with a configurable item lookup so
// handler tests can drive both the 200 and 404 branches.
type stubMediaStore struct {
	noopMediaStore
	known     map[string]*models.MediaItem // itemID → row (nil means "exists but no row needed")
	lookupErr error
}

func (s *stubMediaStore) GetAudiobookByID(_ context.Context, id string, _ catalog.AccessFilter) (*models.MediaItem, error) {
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	if it, ok := s.known[id]; ok {
		if it == nil {
			return &models.MediaItem{ContentID: id}, nil
		}
		return it, nil
	}
	return nil, nil
}
func (s *stubMediaStore) GetAudiobooksByIDs(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	out := make(map[string]*models.MediaItem, len(ids))
	for _, id := range ids {
		if it, ok := s.known[id]; ok {
			if it == nil {
				out[id] = &models.MediaItem{ContentID: id}
			} else {
				out[id] = it
			}
		}
	}
	return out, nil
}
func (s *stubMediaStore) GetAuthorByID(_ context.Context, id string, _ catalog.AccessFilter) (Author, error) {
	return Author{}, ErrNotFound
}
func (s *stubMediaStore) GetSeriesByName(_ context.Context, name string, _ catalog.AccessFilter) (Series, error) {
	return Series{}, ErrNotFound
}

// ---------------------------------------------------------------------------
// Test harness
// ---------------------------------------------------------------------------

type bookmarksHarness struct {
	H    *Handler
	Pub  *recordingPublisher
	Book *memBookmarkStore
}

func newBookmarksHarness(t *testing.T, knownItems ...string) *bookmarksHarness {
	t.Helper()
	known := map[string]*models.MediaItem{}
	for _, id := range knownItems {
		known[id] = nil // exists, body content not used by handlers
	}
	pub := &recordingPublisher{}
	store := newMemBookmarkStore()
	h := New(Dependencies{
		MediaStore:    &stubMediaStore{known: known},
		BookmarkStore: store,
		Publisher:     pub,
	})
	return &bookmarksHarness{H: h, Pub: pub, Book: store}
}

// dispatchBookmark drives a bookmarks handler directly. Injects ctxAuth
// (the bearerAuth middleware's product) and chi route params so the
// handler can read both via absAuthFrom() and chi.URLParam() without
// running the full middleware chain.
func dispatchBookmark(h *Handler, method, path, itemID, timeParam string, body []byte, userID, profileID string, fn http.HandlerFunc) *httptest.ResponseRecorder {
	var rd *bytes.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	var req *http.Request
	if rd != nil {
		req = httptest.NewRequest(method, path, rd)
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	rctx := chi.NewRouteContext()
	if itemID != "" {
		rctx.URLParams.Add("itemId", itemID)
	}
	if timeParam != "" {
		rctx.URLParams.Add("time", timeParam)
	}
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
	ctx = context.WithValue(ctx, ctxKey{}, ctxAuth{UserID: userID, ProfileID: profileID})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	fn(rec, req)
	return rec
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// Each profile's user object carries its own bookmarks, in real ABS's
// bookmark shape. Catches user.bookmarks going back to an empty list, which
// leaves the ABS app and AudioBooth unable to restore bookmarks.
func TestUserObjectCarriesTheProfilesBookmarks(t *testing.T) {
	hb := newBookmarksHarness(t, "book-1")
	profiles := map[string]string{"00000000-0000-0000-0000-0000000000aa": "a", "00000000-0000-0000-0000-0000000000bb": "b"}
	for profile, title := range profiles {
		rec := dispatchBookmark(hb.H, http.MethodPost, "/api/me/item/book-1/bookmark", "book-1", "", []byte(`{"title":"`+title+`","time":1.5}`), "1", profile, hb.H.handleUpsertBookmark("bookmark_created"))
		if rec.Code != http.StatusOK {
			t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
		}
	}
	for profile, title := range profiles {
		rec := dispatchABSWithParams(http.MethodGet, "/api/me", nil, nil, "1", profile, hb.H.handleMe)
		var me struct {
			Bookmarks []map[string]any `json:"bookmarks"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
			t.Fatalf("decode /me: %v", err)
		}
		if len(me.Bookmarks) != 1 || me.Bookmarks[0]["title"] != title || me.Bookmarks[0]["libraryItemId"] != "book-1" || me.Bookmarks[0]["time"] != 1.5 {
			t.Fatalf("profile %s bookmarks = %v, want only its own", title, me.Bookmarks)
		}
	}
}

// The bookmark routes answer like real ABS MeController: POST and PATCH the
// one bookmark they wrote, PATCH and DELETE 404 for a time with no bookmark,
// DELETE 200 "OK". Times match exactly, fractions included.
func TestBookmarkRoutes_ABSResponses(t *testing.T) {
	hb := newBookmarksHarness(t, "book-1")
	create, update := hb.H.handleUpsertBookmark("bookmark_created"), hb.H.handleUpsertBookmark("bookmark_updated")
	write := func(fn http.HandlerFunc, item, body string) *httptest.ResponseRecorder {
		return dispatchBookmark(hb.H, http.MethodPost, "/api/me/item/"+item+"/bookmark", item, "", []byte(body), "1", "", fn)
	}
	remove := func(timeParam string) *httptest.ResponseRecorder {
		return dispatchBookmark(hb.H, http.MethodDelete, "/api/me/item/book-1/bookmark/"+timeParam, "book-1", timeParam, nil, "1", "", hb.H.handleDeleteBookmark)
	}
	bookmark := func(rec *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var b map[string]any
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &b) != nil {
			t.Fatalf("want one bookmark, got %d %s", rec.Code, rec.Body.String())
		}
		if len(b) != 4 || b["libraryItemId"] != "book-1" || b["time"] != 12.345 {
			t.Fatalf("bookmark = %v, want {libraryItemId, time, title, createdAt}", b)
		}
		return b
	}
	text := func(rec *httptest.ResponseRecorder, code int, body string) {
		t.Helper()
		if rec.Code != code || rec.Body.String() != body {
			t.Fatalf("got %d %q, want %d %q", rec.Code, rec.Body.String(), code, body)
		}
	}

	created := bookmark(write(create, "book-1", `{"title":"a","time":12.345}`))
	if again := bookmark(write(create, "book-1", `{"title":"b","time":12.345}`)); again["title"] != "b" || again["createdAt"] != created["createdAt"] {
		t.Fatalf("re-create at the same time = %v, want the bookmark retitled", again)
	}
	text(write(update, "book-1", `{"title":"c","time":99}`), http.StatusNotFound, "Not Found")
	if updated := bookmark(write(update, "book-1", `{"title":"c","time":12.345}`)); updated["title"] != "c" {
		t.Fatalf("update = %v, want title c", updated)
	}
	text(write(create, "book-1", `{"time":3}`), http.StatusBadRequest, "Invalid title")
	text(write(create, "book-1", `{"title":"x"}`), http.StatusBadRequest, "Invalid time")
	text(write(create, "missing", `{"title":"x","time":3}`), http.StatusNotFound, "Not Found")
	text(remove("12.345"), http.StatusOK, "OK")
	text(remove("12.345"), http.StatusNotFound, "Not Found")
}
