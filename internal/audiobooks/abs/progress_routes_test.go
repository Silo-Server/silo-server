package abs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// memProgressStore is an in-memory ProgressStore applying the same
// Audiobookshelf rules as the Postgres store.
type memProgressStore struct {
	ProgressStore

	rows   map[string]ProgressRow // by content id; one profile
	series map[string]bool
}

func (s *memProgressStore) GetProgress(_ context.Context, _, _, contentID string) (*ProgressRow, error) {
	if row, ok := s.rows[contentID]; ok {
		return &row, nil
	}
	return nil, nil
}

func (s *memProgressStore) ListProgressForAudiobooks(context.Context, string, string, int) ([]ProgressRow, error) {
	out := make([]ProgressRow, 0, len(s.rows))
	for _, row := range s.rows {
		out = append(out, row)
	}
	return out, nil
}

func (s *memProgressStore) ApplyProgress(_ context.Context, p ProgressPatch) (*ProgressRow, error) {
	cur, err := s.GetProgress(context.Background(), p.UserID, p.ProfileID, p.ContentID)
	if err != nil {
		return nil, err
	}
	next := ApplyProgressPatch(cur, p)
	if next.IsFinished {
		next.CurrentSeconds = 0
	}
	next.UpdatedAt = time.Now()
	s.rows[p.ContentID] = next
	return &next, nil
}

func (s *memProgressStore) ResolveProgressID(_ context.Context, userID, profileID, id string) (string, error) {
	for contentID := range s.rows {
		if ProgressID(userID, profileID, contentID) == id {
			return contentID, nil
		}
	}
	return "", nil
}

func (s *memProgressStore) SetHideFromContinue(_ context.Context, _, _, contentID string, hide bool) error {
	if row, ok := s.rows[contentID]; ok {
		row.HideFromContinue = hide
		s.rows[contentID] = row
	}
	return nil
}

func (s *memProgressStore) DeleteProgress(_ context.Context, _, _, contentID string) error {
	delete(s.rows, contentID)
	return nil
}

func (s *memProgressStore) ListSeriesHiddenFromContinue(context.Context, string, string) ([]string, error) {
	var ids []string
	for id, hidden := range s.series {
		if hidden {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// bookMediaStore holds one 300-second book in library 7.
type bookMediaStore struct {
	noopMediaStore
	item  *models.MediaItem
	files []*models.MediaFile
}

func (s *bookMediaStore) GetAudiobookByID(_ context.Context, id string, _ catalog.AccessFilter) (*models.MediaItem, error) {
	if id != s.item.ContentID {
		return nil, nil
	}
	return s.item, nil
}

func (s *bookMediaStore) GetAudiobooksByIDs(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	out := map[string]*models.MediaItem{}
	for _, id := range ids {
		if id == s.item.ContentID {
			out[id] = s.item
		}
	}
	return out, nil
}

func (s *bookMediaStore) GetMediaFiles(_ context.Context, id string, _ catalog.AccessFilter) ([]*models.MediaFile, error) {
	if id != s.item.ContentID {
		return nil, nil
	}
	return s.files, nil
}

func (s *bookMediaStore) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return []AudiobookLibrary{{ID: 7, Name: "Audiobooks", Type: "audiobooks"}}, nil
}

// absRouterClient drives the mounted ABS router as a signed-in client.
type absRouterClient struct {
	t        *testing.T
	h        *Handler
	router   http.Handler
	token    string
	progress *memProgressStore
	sessions *fakePlaybackSessionStore
	tokens   *memTokenStore
	pub      *recordingPublisher
}

func newABSRouterClient(t *testing.T) *absRouterClient {
	t.Helper()
	c := &absRouterClient{
		t:        t,
		progress: &memProgressStore{rows: map[string]ProgressRow{}, series: map[string]bool{}},
		sessions: &fakePlaybackSessionStore{},
		tokens:   newMemTokenStore(),
		pub:      &recordingPublisher{},
	}
	h := New(Dependencies{
		Config:        &staticConfig{secret: []byte("test-secret-32-bytes-aaaaaaaaaaaaa")},
		TokenStore:    c.tokens,
		CredValidator: principalValidator{Principal{UserID: "1", ProfileID: "p1", DisplayName: "Reader", LoginSessionID: "login-1"}},
		MediaStore: &bookMediaStore{
			item:  &models.MediaItem{ContentID: "book", Type: "audiobook", Title: "The Book", AudiobookDurationSeconds: 300},
			files: []*models.MediaFile{{ID: 11, FilePath: "/books/The Book.m4b", Duration: 300}},
		},
		ProgressStore:        c.progress,
		PlaybackSessionStore: c.sessions,
		Publisher:            c.pub,
	})
	c.h = h
	r := chi.NewRouter()
	h.Mount(r)
	c.router = r
	code, body := c.do(http.MethodPost, "/login", `{"username":"reader","password":"pw"}`)
	if code != http.StatusOK {
		t.Fatalf("login status = %d; body=%s", code, body)
	}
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

func (c *absRouterClient) do(method, path, body string) (int, string) {
	c.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	rec := httptest.NewRecorder()
	c.router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// expect sends a request and checks its status, and its body when want is
// not empty.
func (c *absRouterClient) expect(method, path, body string, status int, want string) string {
	c.t.Helper()
	code, got := c.do(method, path, body)
	if code != status || (want != "" && got != want) {
		c.t.Fatalf("%s %s = %d %q; want %d %q", method, path, code, got, status, want)
	}
	return got
}

func (c *absRouterClient) progressOf(path string) map[string]any {
	c.t.Helper()
	var p map[string]any
	if err := json.Unmarshal([]byte(c.expect(http.MethodGet, path, "", http.StatusOK, "")), &p); err != nil {
		c.t.Fatal(err)
	}
	return p
}

// The progress routes behave as Audiobookshelf's MeController: PATCH answers
// "OK" and keeps a rewind, un-finishing resets the position, the routes that
// take a progress id accept the id the server emits, batch/update reaches its
// own handler, and DELETE clears the progress.
func TestProgressRoutesFollowABS(t *testing.T) {
	c := newABSRouterClient(t)
	c.expect(http.MethodPatch, "/api/me/progress/book", `{"currentTime":100,"duration":300}`, http.StatusOK, "OK")
	c.expect(http.MethodPatch, "/api/me/progress/book", `{"currentTime":40}`, http.StatusOK, "OK")
	p := c.progressOf("/api/me/progress/book")
	id, _ := p["id"].(string)
	if id != ProgressID("1", "p1", "book") || p["currentTime"] != 40.0 || p["duration"] != 300.0 {
		t.Fatalf("progress = %v; want the emitted id at the rewound position", p)
	}
	if again := c.progressOf("/api/me/progress/" + id); again["libraryItemId"] != "book" {
		t.Fatalf("progress by its id = %v", again)
	}

	c.expect(http.MethodPatch, "/api/me/progress/book", `{"isFinished":true}`, http.StatusOK, "OK")
	c.expect(http.MethodPatch, "/api/me/progress/book", `{"isFinished":false}`, http.StatusOK, "OK")
	if p := c.progressOf("/api/me/progress/book"); p["isFinished"] != false || p["currentTime"] != 0.0 {
		t.Fatalf("after finish and un-finish = %v; want unfinished at 0", p)
	}

	c.expect(http.MethodPatch, "/api/me/progress/batch/update", `[{"libraryItemId":"book","currentTime":120}]`, http.StatusOK, "OK")
	if p := c.progressOf("/api/me/progress/book"); p["currentTime"] != 120.0 {
		t.Fatalf("after batch update = %v; want position 120", p)
	}
	c.expect(http.MethodPatch, "/api/me/progress/batch/update", `[]`, http.StatusBadRequest, "Missing request payload")

	var user struct {
		MediaProgress []map[string]any `json:"mediaProgress"`
	}
	body := c.expect(http.MethodGet, "/api/me/progress/"+id+"/remove-from-continue-listening", "", http.StatusOK, "")
	if err := json.Unmarshal([]byte(body), &user); err != nil || len(user.MediaProgress) != 1 || user.MediaProgress[0]["hideFromContinueListening"] != true {
		t.Fatalf("remove from continue listening answered %s (%v); want the user with the row hidden", body, err)
	}

	c.expect(http.MethodDelete, "/api/me/progress/"+id, "", http.StatusOK, "OK")
	c.expect(http.MethodDelete, "/api/me/progress/"+id, "", http.StatusNotFound, "Not Found")
	c.expect(http.MethodGet, "/api/me/progress/book", "", http.StatusNotFound, "Not Found")
	c.expect(http.MethodPatch, "/api/me/progress/missing", `{"currentTime":1}`, http.StatusNotFound, "Library item not found")
}

// A play session follows SessionController: it starts with the request's
// device and player in the library, syncs save the position, a close answers
// "OK", and once closed the session is gone for sync, close and GET.
func TestPlaySessionLifecycleFollowsABS(t *testing.T) {
	c := newABSRouterClient(t)
	c.progress.rows["book"] = ProgressRow{UserID: "1", ProfileID: "p1", ContentID: "book", CurrentSeconds: 30, DurationSeconds: 300}
	body := c.expect(http.MethodPost, "/api/items/book/play",
		`{"mediaPlayer":"exo-player","deviceInfo":{"deviceId":"phone-1","manufacturer":"Acme","model":"P9","sdkVersion":34,"clientVersion":"0.14.2"}}`,
		http.StatusOK, "")
	var play struct {
		ID          string         `json:"id"`
		LibraryID   string         `json:"libraryId"`
		MediaPlayer string         `json:"mediaPlayer"`
		StartTime   float64        `json:"startTime"`
		DeviceInfo  map[string]any `json:"deviceInfo"`
		AudioTracks []struct {
			ContentURL string `json:"contentUrl"`
			Ino        string `json:"ino"`
		} `json:"audioTracks"`
		LibraryItem map[string]any `json:"libraryItem"`
	}
	if err := json.Unmarshal([]byte(body), &play); err != nil {
		t.Fatal(err)
	}
	if play.LibraryID != "7" || play.MediaPlayer != "exo-player" || play.StartTime != 30 ||
		play.DeviceInfo["deviceId"] != "phone-1" || play.DeviceInfo["sdkVersion"] != "34" ||
		play.DeviceInfo["clientName"] != "Abs Android" || play.DeviceInfo["deviceName"] != "Acme P9" {
		t.Fatalf("play session = %s", body)
	}
	if len(play.AudioTracks) != 1 || play.AudioTracks[0].ContentURL != "/api/items/book/file/"+play.AudioTracks[0].Ino {
		t.Fatalf("audio tracks = %+v; want the relative item file route", play.AudioTracks)
	}
	if _, isNumber := play.LibraryItem["size"].(float64); !isNumber {
		t.Fatalf("libraryItem.size = %#v; want a number", play.LibraryItem["size"])
	}

	session := "/api/session/" + play.ID
	c.expect(http.MethodGet, session, "", http.StatusOK, "")
	c.expect(http.MethodPost, session+"/sync", `{"currentTime":12,"timeListened":5}`, http.StatusOK, "OK")
	if p := c.progressOf("/api/me/progress/book"); p["currentTime"] != 12.0 || p["duration"] != 300.0 {
		t.Fatalf("progress after a backward sync = %v; want 12 of 300", p)
	}
	c.expect(http.MethodPost, session+"/close", `{"currentTime":296,"timeListened":3}`, http.StatusOK, "OK")
	if p := c.progressOf("/api/me/progress/book"); p["isFinished"] != true {
		t.Fatalf("progress after closing 4 s from the end = %v; want finished", p)
	}
	c.expect(http.MethodPost, session+"/close", "", http.StatusNotFound, "Not Found")
	c.expect(http.MethodPost, session+"/sync", `{"currentTime":10}`, http.StatusNotFound, "Not Found")
	c.expect(http.MethodGet, session, "", http.StatusNotFound, "Not Found")
}
