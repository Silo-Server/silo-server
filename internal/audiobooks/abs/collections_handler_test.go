package abs

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// memCollectionStore is an in-memory CollectionStore for handler tests.
type memCollectionStore struct {
	mu    sync.Mutex
	rows  map[string]Collection
	items map[string][]string // collection_id -> book IDs in order
}

func newMemCollectionStore() *memCollectionStore {
	return &memCollectionStore{rows: map[string]Collection{}, items: map[string][]string{}}
}

func (m *memCollectionStore) ListVisibleCollections(_ context.Context, userID, profileID string) ([]Collection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Collection, 0)
	for _, c := range m.rows {
		if c.IsPublic || (c.UserID == userID && c.ProfileID == profileID) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *memCollectionStore) GetCollection(_ context.Context, id string) (Collection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.rows[id]
	if !ok {
		return Collection{}, ErrNotFound
	}
	return c, nil
}

func (m *memCollectionStore) CreateCollection(_ context.Context, c Collection) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	c.CreatedAt, c.UpdatedAt = now, now
	m.rows[c.ID] = c
	m.items[c.ID] = slices.Clone(c.Books)
	return nil
}

func (m *memCollectionStore) UpdateCollection(_ context.Context, c Collection) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing := m.rows[c.ID]
	existing.Name, existing.Description, existing.UpdatedAt = c.Name, c.Description, time.Now()
	m.rows[c.ID] = existing
	return nil
}

func (m *memCollectionStore) DeleteCollection(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, id)
	delete(m.items, id)
	return nil
}

func (m *memCollectionStore) ListCollectionItems(_ context.Context, collectionID string) ([]CollectionItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CollectionItem, 0)
	for _, id := range m.items[collectionID] {
		out = append(out, CollectionItem{CollectionID: collectionID, LibraryItemID: id})
	}
	return out, nil
}

func (m *memCollectionStore) AddCollectionItems(_ context.Context, collectionID string, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		if !slices.Contains(m.items[collectionID], id) {
			m.items[collectionID] = append(m.items[collectionID], id)
		}
	}
	return nil
}

// AddCollectionItem seeds one book.
func (m *memCollectionStore) AddCollectionItem(ctx context.Context, collectionID, id string) error {
	return m.AddCollectionItems(ctx, collectionID, []string{id})
}

func (m *memCollectionStore) RemoveCollectionItems(_ context.Context, collectionID string, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[collectionID] = slices.DeleteFunc(m.items[collectionID], func(id string) bool { return slices.Contains(ids, id) })
	return nil
}

func (m *memCollectionStore) ReorderCollectionItems(_ context.Context, collectionID string, order []string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.items[collectionID]
	next := slices.Clone(cur)
	slices.SortStableFunc(next, func(a, b string) int { return slices.Index(order, a) - slices.Index(order, b) })
	m.items[collectionID] = next
	return !slices.Equal(cur, next), nil
}

// dispatchABSWithParams drives a handler directly with arbitrary URL
// params + injected ctxAuth, bypassing the bearerAuth middleware.
func dispatchABSWithParams(method, path string, params map[string]string, body []byte, userID, profileID string, fn http.HandlerFunc) *httptest.ResponseRecorder {
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	rctx := chi.NewRouteContext()
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
	ctx = context.WithValue(ctx, ctxKey{}, ctxAuth{UserID: userID, ProfileID: profileID})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	fn(rec, req)
	return rec
}

func collectionBooks(body map[string]any) []string { return ids(body["books"], "") }

// Collections follow Audiobookshelf: created with their books and library,
// readable by every reader of the library, and changed or deleted only with
// the update permission, a missing one answering 404 first.
func TestCollectionsFollowAudiobookshelfPermissions(t *testing.T) {
	hb := newLibraryContentHarness(t, newCatalogStub("One", "Two"))
	if code, _ := hb.do("2", http.MethodPost, "/api/collections", `{"name":"x","libraryId":"1","books":["b1"]}`); code != http.StatusForbidden {
		t.Fatalf("create without update permission = %d, want 403", code)
	}
	if code, body := hb.do("1", http.MethodPost, "/api/collections", `{"name":"x","libraryId":"1"}`); code != http.StatusBadRequest || body != "Invalid collection data. No books" {
		t.Fatalf("create without books = %d %q, want 400", code, body)
	}
	code, created := hb.doJSON("1", http.MethodPost, "/api/collections", `{"name":"<b>Saga</b>","libraryId":"1","books":["b1","b2"]}`)
	if code != http.StatusOK || created["name"] != "Saga" || created["libraryId"] != "1" || created["description"] != nil ||
		!slices.Equal(collectionBooks(created), []string{"b1", "b2"}) {
		t.Fatalf("create = %d %v, want Saga in library 1 with b1, b2", code, created)
	}
	if first, _ := created["books"].([]any)[0].(map[string]any); first["addedAt"] == nil || first["media"] == nil {
		t.Errorf("collection book = %v, want an expanded library item", first)
	}
	path := "/api/collections/" + created["id"].(string)

	if code, got := hb.doJSON("2", http.MethodGet, path, ""); code != http.StatusOK || !slices.Equal(collectionBooks(got), []string{"b1", "b2"}) {
		t.Errorf("read by another user = %d %v, want the library-wide collection", code, got)
	}
	code, page := hb.doJSON("2", http.MethodGet, "/api/libraries/1/collections?limit=5&page=0", "")
	if code != http.StatusOK || page["total"] != float64(1) || page["limit"] != float64(5) || page["page"] != float64(0) ||
		len(page["results"].([]any)) != 1 {
		t.Errorf("library collections = %d %v, want the one collection in a paged envelope", code, page)
	}
	for _, req := range []struct{ user, method, path, body string }{
		{"2", http.MethodPatch, path, `{"name":"Mine"}`},
		{"2", http.MethodPost, path + "/batch/add", `{"books":["b1"]}`},
		{"2", http.MethodDelete, path, ""},
	} {
		if code, _ := hb.do(req.user, req.method, req.path, req.body); code != http.StatusForbidden {
			t.Errorf("%s %s without permission = %d, want 403", req.method, req.path, code)
		}
	}
	if code, _ := hb.do("2", http.MethodPatch, "/api/collections/missing", `{"name":"Mine"}`); code != http.StatusNotFound {
		t.Errorf("update of a missing collection = %d, want 404 before the permission check", code)
	}
	if code, body := hb.do("1", http.MethodDelete, path, ""); code != http.StatusOK || body != "OK" {
		t.Errorf("delete = %d %q, want 200 OK", code, body)
	}
	if code, _ := hb.do("1", http.MethodGet, path, ""); code != http.StatusNotFound {
		t.Errorf("read after delete = %d, want 404", code)
	}
	var events []string
	for _, e := range hb.pub.events {
		events = append(events, e.Event)
	}
	if !slices.Equal(events, []string{"collection_added", "collection_removed"}) {
		t.Errorf("published %v, want collection_added then collection_removed", events)
	}
}

// The book routes Audiobookshelf clients send change a collection: the
// body-form add (and Silo's path alias), batch add and remove, reorder
// through PATCH books, and single removal.
func TestCollectionBookRoutes(t *testing.T) {
	hb := newLibraryContentHarness(t, newCatalogStub("One", "Two", "Three", "Four"))
	_, created := hb.doJSON("1", http.MethodPost, "/api/collections", `{"name":"Saga","libraryId":"1","books":["b1","b2"]}`)
	path := "/api/collections/" + created["id"].(string)
	for _, step := range []struct {
		name, method, suffix, body string
		wantCode                   int
		want                       []string
	}{
		{"add by body", http.MethodPost, "/book", `{"id":"b3"}`, http.StatusOK, []string{"b1", "b2", "b3"}},
		{"add twice", http.MethodPost, "/book", `{"id":"b3"}`, http.StatusBadRequest, nil},
		{"add unknown", http.MethodPost, "/book", `{"id":"nope"}`, http.StatusNotFound, nil},
		{"add by path alias", http.MethodPost, "/book/b4", ``, http.StatusOK, []string{"b1", "b2", "b3", "b4"}},
		{"batch remove", http.MethodPost, "/batch/remove", `{"books":["b2","nope"]}`, http.StatusOK, []string{"b1", "b3", "b4"}},
		{"batch add", http.MethodPost, "/batch/add", `{"books":["b2","nope"]}`, http.StatusOK, []string{"b1", "b3", "b4", "b2"}},
		{"batch add nothing valid", http.MethodPost, "/batch/add", `{"books":["nope"]}`, http.StatusBadRequest, nil},
		{"reorder", http.MethodPatch, "", `{"books":["b4","b3","b2","b1"],"description":"d"}`, http.StatusOK, []string{"b4", "b3", "b2", "b1"}},
		{"remove one", http.MethodDelete, "/book/b3", ``, http.StatusOK, []string{"b4", "b2", "b1"}},
	} {
		code, got := hb.doJSON("1", step.method, path+step.suffix, step.body)
		if code != step.wantCode || (step.want != nil && !slices.Equal(collectionBooks(got), step.want)) {
			t.Fatalf("%s = %d %v, want %d %v", step.name, code, collectionBooks(got), step.wantCode, step.want)
		}
	}
}

// A private collection from before collections were library-wide stays
// visible to its creator only.
func TestPrivateCollectionStaysWithItsCreator(t *testing.T) {
	hb := newLibraryContentHarness(t, newCatalogStub("One"))
	_ = hb.colls.CreateCollection(t.Context(), Collection{ID: "old", UserID: "2", Name: "Mine", Books: []string{"b1"}})

	if code, _ := hb.do("2", http.MethodGet, "/api/collections/old", ""); code != http.StatusOK {
		t.Errorf("creator read = %d, want 200", code)
	}
	if code, _ := hb.do("3", http.MethodGet, "/api/collections/old", ""); code != http.StatusNotFound {
		t.Errorf("other user read = %d, want 404", code)
	}
	_, list := hb.doJSON("3", http.MethodGet, "/api/collections", "")
	if got := ids(list["collections"], ""); len(got) != 0 {
		t.Errorf("other user's list = %v, want none", got)
	}
}
