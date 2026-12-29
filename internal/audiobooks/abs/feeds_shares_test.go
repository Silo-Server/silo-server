package abs

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// h2Media is a library of three books with audio files: b1 (two files) and
// b2 (one file) form the series "dune"; b3 has no files.
type h2Media struct {
	*catalogStub
	files map[string][]*models.MediaFile
}

func (m *h2Media) GetMediaFiles(_ context.Context, id string, _ catalog.AccessFilter) ([]*models.MediaFile, error) {
	return m.files[id], nil
}

func (m *h2Media) GetMediaFilesForAudiobooks(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string][]*models.MediaFile, error) {
	out := map[string][]*models.MediaFile{}
	for _, id := range ids {
		out[id] = m.files[id]
	}
	return out, nil
}

// GetAudiobooksByIDs honors AllowedContentIDs, standing in for a profile
// that may read only some of the books.
func (m *h2Media) GetAudiobooksByIDs(ctx context.Context, ids []string, access catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	out, err := m.catalogStub.GetAudiobooksByIDs(ctx, ids, access)
	if len(access.AllowedContentIDs) > 0 {
		for id := range out {
			if !slices.Contains(access.AllowedContentIDs, id) {
				delete(out, id)
			}
		}
	}
	return out, err
}

func (m *h2Media) GetSeriesByName(_ context.Context, id string, _ catalog.AccessFilter) (Series, error) {
	if id != "dune" {
		return Series{}, ErrNotFound
	}
	return Series{ID: "dune", Name: "Dune", Books: []*models.MediaItem{m.books["b1"], m.books["b2"], m.books["b3"]}}, nil
}

// memShareStore is an in-memory ShareStore.
type memShareStore struct {
	ShareStore

	mu       sync.Mutex
	shares   map[string]MediaItemShare
	sessions map[string]ShareSession
}

func (m *memShareStore) live(s MediaItemShare) bool {
	return s.ExpiresAt == nil || s.ExpiresAt.After(time.Now())
}

func (m *memShareStore) CreateShare(_ context.Context, s MediaItemShare) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.shares {
		if e.MediaItemID == s.MediaItemID {
			return ErrItemAlreadyShared
		}
		if e.Slug == s.Slug {
			return ErrSlugInUse
		}
	}
	m.shares[s.ID] = s
	return nil
}

func (m *memShareStore) find(match func(MediaItemShare) bool) (MediaItemShare, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.shares {
		if m.live(s) && match(s) {
			return s, nil
		}
	}
	return MediaItemShare{}, ErrNotFound
}

func (m *memShareStore) GetShare(_ context.Context, id string) (MediaItemShare, error) {
	return m.find(func(s MediaItemShare) bool { return s.ID == id })
}

func (m *memShareStore) GetShareBySlug(_ context.Context, slug string) (MediaItemShare, error) {
	return m.find(func(s MediaItemShare) bool { return s.Slug == slug })
}

func (m *memShareStore) SharesForItems(_ context.Context, ids []string) (map[string]MediaItemShare, error) {
	out := map[string]MediaItemShare{}
	for _, id := range ids {
		if s, err := m.find(func(s MediaItemShare) bool { return s.MediaItemID == id }); err == nil {
			out[id] = s
		}
	}
	return out, nil
}

func (m *memShareStore) PutShareSession(_ context.Context, s ShareSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[s.ID] = s
	return nil
}

func (m *memShareStore) GetShareSession(_ context.Context, id string) (ShareSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return ShareSession{}, ErrNotFound
	}
	return s, nil
}

func (m *memShareStore) UpdateShareSessionTime(_ context.Context, id string, t float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	s.CurrentTime = t
	m.sessions[id] = s
	return nil
}

// h2Harness serves the ABS router over h2Media. User "1" is the acting
// administrator; user "2" an ordinary account.
type h2Harness struct {
	t        *testing.T
	router   http.Handler
	cfg      *staticConfig
	tokens   *memTokenStore
	minted   map[string]string
	media    *h2Media
	feeds    *memRSSFeedStore
	shares   *memShareStore
	owners   *fakeOwnerResolver
	accounts *downloadAccounts
	audio    map[int][]byte
	h        *Handler
	pub      *recordingPublisher
}

func newH2Harness(t *testing.T) *h2Harness {
	t.Helper()
	dir := t.TempDir()
	stub := newCatalogStub("Dune", "Dune Messiah", "Children of Dune")
	for _, b := range stub.books {
		b.PosterPath = "local/covers/" + b.ContentID + ".jpg"
	}
	media := &h2Media{catalogStub: stub, files: map[string][]*models.MediaFile{}}
	audio := map[int][]byte{}
	for i, f := range []struct {
		book, name string
		id         int
	}{{"b1", "01.mp3", 11}, {"b1", "02.mp3", 12}, {"b2", "dm.mp3", 21}} {
		body := []byte("audio-" + f.name)
		p := filepath.Join(dir, f.book, f.name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
		audio[f.id] = body
		media.files[f.book] = append(media.files[f.book], &models.MediaFile{ID: f.id, ContentID: f.book, MediaFolderID: 1,
			FilePath: p, FileSize: int64(len(body)), Duration: 10 * (i + 1)})
	}
	hb := &h2Harness{
		t:        t,
		cfg:      &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")},
		tokens:   newMemTokenStore(),
		minted:   map[string]string{},
		media:    media,
		feeds:    newMemRSSFeedStore(),
		shares:   &memShareStore{shares: map[string]MediaItemShare{}, sessions: map[string]ShareSession{}},
		owners:   newFakeOwnerResolver(),
		accounts: &downloadAccounts{denied: map[int]bool{}},
		audio:    audio,
		pub:      &recordingPublisher{},
	}
	hb.owners.set("1", "", catalog.AccessFilter{})
	hb.owners.set("2", "", catalog.AccessFilter{})
	hb.owners.demote("2")
	h := New(Dependencies{
		Config:          hb.cfg,
		TokenStore:      hb.tokens,
		MediaStore:      media,
		CollectionStore: newMemCollectionStore(),
		RSSFeedStore:    hb.feeds,
		ShareStore:      hb.shares,
		AccessResolver:  hb.owners,
		Publisher:       hb.pub,
		CoverResolver: func(_ context.Context, path, _ string) string {
			return "https://cdn.test/" + path
		},
	})
	var all []*models.MediaFile
	for _, files := range media.files {
		all = append(all, files...)
	}
	h.SetDownloads(newDownloadService(true, hb.accounts, all...))
	hb.h = h
	r := chi.NewRouter()
	h.Mount(r)
	hb.router = r
	return hb
}

// do sends one request, as userID when it is set, with the share session
// cookie when it is set.
func (hb *h2Harness) do(userID, method, path, body, cookie string) *httptest.ResponseRecorder {
	hb.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if userID != "" {
		tok, ok := hb.minted[userID]
		if !ok {
			tok = mintAndPersistAccess(hb.t, hb.tokens, hb.cfg, userID, "jti-"+userID)
			hb.minted[userID] = tok
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: shareSessionCookie, Value: cookie})
	}
	rec := httptest.NewRecorder()
	hb.router.ServeHTTP(rec, req)
	return rec
}

func jsonObject(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

// expect fails unless rec has status code and, when body is set, that body.
func expect(t *testing.T, what string, rec *httptest.ResponseRecorder, code int, body string) {
	t.Helper()
	if rec.Code != code || (body != "" && strings.TrimSpace(rec.Body.String()) != body) {
		t.Errorf("%s = %d %q, want %d %q", what, rec.Code, rec.Body.String(), code, body)
	}
}

// Every /api/feeds route is an administrator's, as in Audiobookshelf; the
// feed list used to answer 200 to anyone.
func TestRSSFeedRoutesNeedAnAdministrator(t *testing.T) {
	hb := newH2Harness(t)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/feeds"},
		{http.MethodPost, "/api/feeds/item/b1/open"},
		{http.MethodPost, "/api/feeds/series/dune/open"},
		{http.MethodPost, "/api/feeds/collection/c1/open"},
		{http.MethodPost, "/api/feeds/f1/close"},
	} {
		expect(t, "user "+c.method+" "+c.path, hb.do("2", c.method, c.path, `{}`, ""), http.StatusForbidden, "Forbidden")
	}
	expect(t, "admin feed list", hb.do("1", http.MethodGet, "/api/feeds", "", ""), http.StatusOK, `{"feeds":[],"minified":[]}`)
}

// A series feed's URLs need no sign-in and serve every book its owner may
// read, so a profile that may not read all of them sees neither the feed nor
// its socket events.
func TestSeriesFeedHiddenFromANarrowerProfile(t *testing.T) {
	hb := newH2Harness(t)
	if rec := hb.do("1", http.MethodPost, "/api/feeds/series/dune/open", `{"serverAddress":"http://abs.test","slug":"dune-feed"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("open = %d %s", rec.Code, rec.Body)
	}
	feedURL := func() any {
		rf, _ := jsonObject(t, hb.do("2", http.MethodGet, "/api/series/dune?include=rssfeed", "", ""))["rssFeed"].(map[string]any)
		return rf["feedUrl"]
	}
	// The feed serves b1 and b2 (b3 has no audio).
	hb.owners.set("2", "", catalog.AccessFilter{AllowedContentIDs: []string{"b1", "b2"}})
	if got := feedURL(); got != "/feed/dune-feed" {
		t.Errorf("feed for a profile that reads every book it serves = %v; want it", got)
	}
	narrow := catalog.AccessFilter{AllowedContentIDs: []string{"b1"}}
	hb.owners.set("2", "", narrow)
	if got := feedURL(); got != nil {
		t.Errorf("feed for a profile that may not read b2 = %v; want none", got)
	}

	var opened *SocketMessage
	for _, m := range hb.pub.messages() {
		if m.Event == socketRSSFeedOpen {
			opened = &m
		}
	}
	if opened == nil || !slices.Equal(opened.ContentIDs, []string{"b1", "b2"}) {
		t.Fatalf("rss_feed_open = %+v; want one naming the books the feed serves", opened)
	}
	ctx := t.Context()
	if _, ok := hb.h.SocketPayload(ctx, SocketPrincipal{UserID: "2", access: narrow}, *opened); ok {
		t.Error("rss_feed_open reached a profile that may not read b2")
	}
	if payload, ok := hb.h.SocketPayload(ctx, SocketPrincipal{UserID: "3"}, *opened); !ok || !bytes.Equal(payload.(json.RawMessage), opened.Data) {
		t.Errorf("rss_feed_open for a profile that reads every book = %v, %v; want the feed", payload, ok)
	}
}

// A share plays to anyone with its link through the session its page
// opens; every other request needs that session's cookie.
func TestMediaItemShareLifecycle(t *testing.T) {
	hb := newH2Harness(t)
	expect(t, "user create", hb.do("2", http.MethodPost, "/api/share/mediaitem", `{}`, ""), http.StatusForbidden, "Forbidden")
	for _, c := range []struct{ body, want string }{
		{`{}`, "Missing or invalid required fields"},
		{`{"slug":"s1","mediaItemType":"book","mediaItemId":"b1"}`, "Invalid expiration date"},
		{`{"slug":"s1","mediaItemType":"film","mediaItemId":"b1","expiresAt":0}`, "Invalid media item type"},
	} {
		expect(t, "create "+c.body, hb.do("1", http.MethodPost, "/api/share/mediaitem", c.body, ""), http.StatusBadRequest, c.want)
	}
	expect(t, "unknown book", hb.do("1", http.MethodPost, "/api/share/mediaitem", `{"slug":"s1","mediaItemType":"book","mediaItemId":"zz","expiresAt":0}`, ""), http.StatusNotFound, "Media item not found")
	rec := hb.do("1", http.MethodPost, "/api/share/mediaitem", `{"slug":"s1","mediaItemType":"book","mediaItemId":"b1","expiresAt":0}`, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	share := jsonObject(t, rec)
	if share["slug"] != "s1" || share["mediaItemId"] != "b1" || share["expiresAt"] != nil || share["isDownloadable"] != false {
		t.Errorf("share = %v", share)
	}
	expect(t, "share the book again", hb.do("1", http.MethodPost, "/api/share/mediaitem", `{"slug":"s2","mediaItemType":"book","mediaItemId":"b1","expiresAt":0}`, ""), http.StatusConflict, "Item is already shared")
	expect(t, "reuse the slug", hb.do("1", http.MethodPost, "/api/share/mediaitem", `{"slug":"s1","mediaItemType":"book","mediaItemId":"b2","expiresAt":0}`, ""), http.StatusConflict, "Slug is already in use")

	page := hb.do("", http.MethodGet, "/public/share/s1", "", "")
	if page.Code != http.StatusOK {
		t.Fatalf("share page = %d %s", page.Code, page.Body)
	}
	var cookie string
	for _, c := range page.Result().Cookies() {
		if c.Name == shareSessionCookie && c.HttpOnly {
			cookie = c.Value
		}
	}
	if cookie == "" {
		t.Fatal("share page set no share_session_id cookie")
	}
	session := jsonObject(t, page)["playbackSession"].(map[string]any)
	tracks := session["audioTracks"].([]any)
	if session["userId"] != nil || session["mediaPlayer"] != "web-share" || len(tracks) != 2 ||
		tracks[1].(map[string]any)["contentUrl"] != "/public/share/s1/track/2" {
		t.Errorf("share playback session = %v", session)
	}

	expect(t, "track without a session", hb.do("", http.MethodGet, "/public/share/s1/track/1", "", ""), http.StatusNotFound, "Share session not set")
	expect(t, "track with another session", hb.do("", http.MethodGet, "/public/share/s1/track/1", "", "00000000-0000-4000-8000-000000000000"), http.StatusNotFound, "Share session not found")
	if tr := hb.do("", http.MethodGet, "/public/share/s1/track/2", "", cookie); tr.Code != http.StatusOK || tr.Body.String() != string(hb.audio[12]) {
		t.Errorf("track = %d %q", tr.Code, tr.Body)
	}
	expect(t, "track out of range", hb.do("", http.MethodGet, "/public/share/s1/track/3", "", cookie), http.StatusNotFound, "Track not found")
	expect(t, "download a share that does not allow it", hb.do("", http.MethodGet, "/public/share/s1/download", "", cookie), http.StatusForbidden, "Download is not allowed for this item")

	expect(t, "progress", hb.do("", http.MethodPatch, "/public/share/s1/progress", `{"currentTime":5}`, cookie), http.StatusNoContent, "")
	again := jsonObject(t, hb.do("", http.MethodGet, "/public/share/s1", "", cookie))["playbackSession"].(map[string]any)
	if again["currentTime"] != float64(5) || again["id"] != session["id"] {
		t.Errorf("resumed session = %v, want session %v at 5", again, session["id"])
	}
	expect(t, "unknown slug", hb.do("", http.MethodGet, "/public/share/nope", "", ""), http.StatusNotFound, "Not Found")

	// The share serves only while its owner is an administrator.
	hb.owners.demote("1")
	expect(t, "owner demoted", hb.do("", http.MethodGet, "/public/share/s1/track/1", "", cookie), http.StatusNotFound, "Not Found")
}

// A downloadable share downloads only while its owner may download.
func TestShareDownloadFollowsDownloadRules(t *testing.T) {
	hb := newH2Harness(t)
	if rec := hb.do("1", http.MethodPost, "/api/share/mediaitem", `{"slug":"dl","mediaItemType":"book","mediaItemId":"b2","expiresAt":0,"isDownloadable":true}`, ""); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	page := hb.do("", http.MethodGet, "/public/share/dl", "", "")
	cookie := page.Result().Cookies()[0].Value
	if rec := hb.do("", http.MethodGet, "/public/share/dl/download", "", cookie); rec.Code != http.StatusOK || rec.Body.String() != string(hb.audio[21]) {
		t.Errorf("download = %d %q", rec.Code, rec.Body)
	}
	hb.accounts.denied[1] = true
	expect(t, "download after the owner lost the permission", hb.do("", http.MethodGet, "/public/share/dl/download", "", cookie), http.StatusForbidden, "Download is not allowed for this item")
}

// Guessing slugs from one address is cut off, while a listener with a
// session keeps streaming.
func TestShareSlugGuessesAreLimited(t *testing.T) {
	hb := newH2Harness(t)
	if rec := hb.do("1", http.MethodPost, "/api/share/mediaitem", `{"slug":"s1","mediaItemType":"book","mediaItemId":"b1","expiresAt":0}`, ""); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d", rec.Code)
	}
	cookie := hb.do("", http.MethodGet, "/public/share/s1", "", "").Result().Cookies()[0].Value
	limited := false
	for i := 0; i < shareAttemptPolicy.MaxAttempts+1 && !limited; i++ {
		limited = hb.do("", http.MethodGet, "/public/share/guess", "", "").Code == http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("slug guesses were never limited")
	}
	if rec := hb.do("", http.MethodGet, "/public/share/s1/track/1", "", cookie); rec.Code != http.StatusOK {
		t.Errorf("listener track after the lockout = %d", rec.Code)
	}
}
