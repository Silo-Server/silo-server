package abs

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// scopedLibraryStore lists only the audiobook libraries the access filter
// allows, as ABSMediaStore does.
type scopedLibraryStore struct {
	stubMediaStore
	libs []AudiobookLibrary
}

func (s *scopedLibraryStore) ListAudiobookLibraries(_ context.Context, access catalog.AccessFilter) ([]AudiobookLibrary, error) {
	if access.AllowedLibraryIDs == nil {
		return s.libs, nil
	}
	var out []AudiobookLibrary
	for _, lib := range s.libs {
		if slices.Contains(access.AllowedLibraryIDs, int(lib.ID)) {
			out = append(out, lib)
		}
	}
	return out, nil
}

func twoLibraryStore(known ...string) *scopedLibraryStore {
	items := map[string]*models.MediaItem{}
	for _, id := range known {
		items[id] = nil
	}
	return &scopedLibraryStore{
		stubMediaStore: stubMediaStore{known: items},
		libs: []AudiobookLibrary{
			{ID: 1, Name: "Adults", Type: "audiobooks"},
			{ID: 2, Name: "Kids", Type: "audiobooks"},
		},
	}
}

// A profile limited to the server's second audiobook library sees that
// library's ID on a collection from before collections recorded their
// library, not the server's first library.
func TestCollectionBooks_CarryTheProfileLibrary(t *testing.T) {
	ctx := context.Background()
	store := newMemCollectionStore()
	_ = store.CreateCollection(ctx, Collection{ID: "c1", UserID: "1", ProfileID: "kids", Name: "Bedtime"})
	_ = store.AddCollectionItem(ctx, "c1", "book-known")
	_ = store.AddCollectionItem(ctx, "c1", "book-missing")
	h := New(Dependencies{
		MediaStore:      twoLibraryStore("book-known"),
		CollectionStore: store,
		AccessResolver:  newFakeOwnerResolver().set("1", "kids", catalog.AccessFilter{AllowedLibraryIDs: []int{2}}),
	})

	rec := dispatchABSWithParams(http.MethodGet, "/api/collections/c1", map[string]string{"id": "c1"}, nil, "1", "kids", h.handleGetCollection)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Books []map[string]any `json:"books"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// The book the profile cannot see is left out, as Audiobookshelf leaves
	// out books a user may not access.
	if len(got.Books) != 1 {
		t.Fatalf("books = %d, want the 1 visible book; body=%s", len(got.Books), rec.Body.String())
	}
	for _, b := range got.Books {
		if b["libraryId"] != "2" {
			t.Errorf("book %v libraryId = %v, want the profile's library 2", b["id"], b["libraryId"])
		}
	}
}

// When the caller's scope can't be resolved, collection and playlist requests
// fail closed: the request is refused before it lists catalog data or writes.
func TestScopeResolutionFailure_FailsClosed(t *testing.T) {
	ctx := context.Background()
	newHandler := func() (*Handler, *memPlaylistStore) {
		colls := newMemCollectionStore()
		_ = colls.CreateCollection(ctx, Collection{ID: "c1", UserID: "1", ProfileID: "p1", Name: "Mine"})
		_ = colls.AddCollectionItem(ctx, "c1", "book-known")
		plays := newMemPlaylistStore()
		_ = plays.CreatePlaylist(ctx, Playlist{ID: "pl1", UserID: "1", ProfileID: "p1", Name: "Mine"})
		_ = plays.AddPlaylistItem(ctx, "pl1", "book-known", "")
		return New(Dependencies{
			MediaStore:      twoLibraryStore("book-known"),
			CollectionStore: colls,
			PlaylistStore:   plays,
			AccessResolver:  failingOwnerResolver{},
		}), plays
	}

	cases := []struct {
		name    string
		method  string
		path    string
		params  map[string]string
		body    string
		handler func(*Handler) http.HandlerFunc
	}{
		{name: "get collection", method: http.MethodGet, path: "/api/collections/c1",
			params: map[string]string{"id": "c1"}, handler: func(h *Handler) http.HandlerFunc { return h.handleGetCollection }},
		{name: "library collections", method: http.MethodGet, path: "/api/libraries/2/collections",
			params: map[string]string{"libraryId": "2"}, handler: func(h *Handler) http.HandlerFunc { return h.handleListLibraryCollections }},
		{name: "get playlist", method: http.MethodGet, path: "/api/playlists/pl1",
			params: map[string]string{"id": "pl1"}, handler: func(h *Handler) http.HandlerFunc { return h.handleGetPlaylist }},
		{name: "create playlist", method: http.MethodPost, path: "/api/playlists",
			body: `{"name":"New","items":[{"libraryItemId":"book-known"}]}`, handler: func(h *Handler) http.HandlerFunc { return h.handleCreatePlaylist }},
		{name: "reset progress", method: http.MethodDelete, path: "/api/me/progress/book-known",
			params: map[string]string{"libraryItemId": "book-known"}, handler: func(h *Handler) http.HandlerFunc { return h.handleDeleteItemProgress }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, plays := newHandler()
			var body []byte
			if tc.body != "" {
				body = []byte(tc.body)
			}
			rec := dispatchABSWithParams(tc.method, tc.path, tc.params, body, "1", "p1", tc.handler(h))
			if rec.Code != http.StatusForbidden {
				t.Errorf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "book-known") {
				t.Errorf("response lists a book despite the failed scope: %s", rec.Body.String())
			}
			if tc.method == http.MethodPost {
				if n := len(plays.rows); n != 1 {
					t.Errorf("playlists = %d after the refused create, want only the 1 seeded", n)
				}
			}
		})
	}
}

type resetProgressStore struct {
	fakeProgressStore
	deletes int
}

func (s *resetProgressStore) GetProgress(_ context.Context, userID, profileID, contentID string) (*ProgressRow, error) {
	if contentID != "book" || s.deletes > 0 {
		return nil, nil
	}
	return &ProgressRow{UserID: userID, ProfileID: profileID, ContentID: contentID, CurrentSeconds: 30}, nil
}

func (s *resetProgressStore) DeleteProgress(context.Context, string, string, string) error {
	s.deletes++
	return nil
}

func TestResetProgressRequiresAccessibleAudiobook(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
		libs []int
		want int
	}{
		{"accessible book", "book", []int{1}, http.StatusOK},
		{"unknown identifier", "unknown", []int{1}, http.StatusNotFound},
		{"denied book", "book", []int{2}, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			progress := &resetProgressStore{}
			h := New(Dependencies{
				MediaStore: &accessMediaStore{
					item:  &models.MediaItem{ContentID: "book", Type: "audiobook"},
					files: []*models.MediaFile{{MediaFolderID: 1}},
				},
				ProgressStore:  progress,
				AccessResolver: newFakeOwnerResolver().set("1", "p1", catalog.AccessFilter{AllowedLibraryIDs: tc.libs}),
			})
			// As in ABS, a second reset finds no progress.
			for i, want := range []int{tc.want, http.StatusNotFound} {
				rec := dispatchABSWithParams(http.MethodDelete, "/api/me/progress/"+tc.id,
					map[string]string{"libraryItemId": tc.id}, nil, "1", "p1", h.handleDeleteItemProgress)
				if rec.Code != want {
					t.Fatalf("reset %d status = %d, want %d; body=%s", i+1, rec.Code, want, rec.Body.String())
				}
			}
			if tc.want == http.StatusNotFound && progress.deletes != 0 {
				t.Fatalf("refused reset reached persistence %d times", progress.deletes)
			}
		})
	}
}
