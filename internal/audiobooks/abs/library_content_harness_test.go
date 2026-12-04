package abs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// catalogStub is an audiobook catalog of one library ("1") whose books every
// caller may see, for the collection, playlist, author and search routes.
type catalogStub struct {
	noopMediaStore
	mu          sync.Mutex
	books       map[string]*models.MediaItem
	searchLimit int
	series      []SeriesSummary
	author      Author
}

func newCatalogStub(titles ...string) *catalogStub {
	s := &catalogStub{books: map[string]*models.MediaItem{}}
	added := time.UnixMilli(1_700_000_000_000)
	for i, title := range titles {
		at := added.Add(time.Duration(i) * time.Hour)
		id := "b" + string(rune('1'+i))
		s.books[id] = &models.MediaItem{ContentID: id, Type: "audiobook", Title: title, AddedAt: &at, UpdatedAt: at}
	}
	return s
}

func (s *catalogStub) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return []AudiobookLibrary{{ID: 1, Name: "Audiobooks", Type: "audiobooks"}}, nil
}

func (s *catalogStub) GetAudiobookByID(_ context.Context, id string, _ catalog.AccessFilter) (*models.MediaItem, error) {
	return s.books[id], nil
}

func (s *catalogStub) GetAudiobooksByIDs(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	out := map[string]*models.MediaItem{}
	for _, id := range ids {
		if b := s.books[id]; b != nil {
			out[id] = b
		}
	}
	return out, nil
}

func (s *catalogStub) AudiobooksInLibrary(_ context.Context, libraryID int64, ids []string, _ catalog.AccessFilter) (map[string]bool, error) {
	out := map[string]bool{}
	for _, id := range ids {
		if s.books[id] != nil && libraryID == 1 {
			out[id] = true
		}
	}
	return out, nil
}

func (s *catalogStub) SearchAudiobooks(_ context.Context, _ int64, q string, limit int, _ catalog.AccessFilter) ([]*models.MediaItem, error) {
	s.mu.Lock()
	s.searchLimit = limit
	s.mu.Unlock()
	var out []*models.MediaItem
	for _, id := range []string{"b1", "b2", "b3", "b4"} {
		if b := s.books[id]; b != nil && strings.Contains(strings.ToLower(b.Title), strings.ToLower(q)) {
			out = append(out, b)
		}
	}
	return out, nil
}

func (s *catalogStub) SearchLibrarySeries(context.Context, int64, string, int, catalog.AccessFilter) ([]SeriesSummary, error) {
	return s.series, nil
}

func (s *catalogStub) GetAuthorByID(_ context.Context, id string, _ catalog.AccessFilter) (Author, error) {
	if id != s.author.ID {
		return Author{}, ErrNotFound
	}
	return s.author, nil
}

// libraryContentHarness serves the ABS router with in-memory stores. User "1"
// is the acting administrator; any other user is an ordinary account
// without Audiobookshelf's update permission.
type libraryContentHarness struct {
	t      *testing.T
	router http.Handler
	cfg    *staticConfig
	tokens *memTokenStore
	minted map[string]string
	media  *catalogStub
	colls  *memCollectionStore
	plays  *memPlaylistStore
	pub    *recordingPublisher
	owners *fakeOwnerResolver
}

func newLibraryContentHarness(t *testing.T, media *catalogStub) *libraryContentHarness {
	t.Helper()
	hb := &libraryContentHarness{
		t:      t,
		cfg:    &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")},
		tokens: newMemTokenStore(),
		minted: map[string]string{},
		media:  media,
		colls:  newMemCollectionStore(),
		plays:  newMemPlaylistStore(),
		pub:    &recordingPublisher{},
		owners: newFakeOwnerResolver(),
	}
	for _, uid := range []string{"1", "2", "3"} {
		hb.owners.set(uid, "", catalog.AccessFilter{})
		if uid != "1" {
			hb.owners.demote(uid)
		}
	}
	h := New(Dependencies{
		Config:          hb.cfg,
		TokenStore:      hb.tokens,
		MediaStore:      media,
		CollectionStore: hb.colls,
		PlaylistStore:   hb.plays,
		Publisher:       hb.pub,
		AccessResolver:  hb.owners,
	})
	r := chi.NewRouter()
	h.Mount(r)
	hb.router = r
	return hb
}

// do sends one request as userID and returns the status and body.
func (hb *libraryContentHarness) do(userID, method, path, body string) (int, string) {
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

// doJSON is do that also decodes a JSON object body.
func (hb *libraryContentHarness) doJSON(userID, method, path, body string) (int, map[string]any) {
	hb.t.Helper()
	code, raw := hb.do(userID, method, path, body)
	var out map[string]any
	_ = json.Unmarshal([]byte(raw), &out)
	return code, out
}

// ids returns the "id" of each object in list, or of its key sub-object
// when key is set.
func ids(list any, key string) []string {
	var out []string
	items, _ := list.([]any)
	for _, it := range items {
		m, _ := it.(map[string]any)
		if key != "" {
			m, _ = m[key].(map[string]any)
		}
		id, _ := m["id"].(string)
		out = append(out, id)
	}
	return out
}
