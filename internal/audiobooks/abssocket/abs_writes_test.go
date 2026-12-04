package abssocket

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
)

// kidKey signs the API key sa_kid in as profile kid of account 7.
type kidKey struct{}

func (kidKey) AuthenticateAPIKey(_ context.Context, key string) (abs.Principal, error) {
	if key != "sa_kid" {
		return abs.Principal{}, abs.ErrAPIKeyRefused
	}
	return abs.Principal{UserID: "7", ProfileID: "kid"}, nil
}

// oneBook is a catalog of one book in library 3. Calls it does not expect
// panic on the nil embedded store.
type oneBook struct {
	abs.MediaStore
	item *models.MediaItem
}

func (s oneBook) GetAudiobookByID(_ context.Context, id string, _ catalog.AccessFilter) (*models.MediaItem, error) {
	if id != s.item.ContentID {
		return nil, nil
	}
	return s.item, nil
}

func (s oneBook) GetAudiobooksByIDs(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	out := map[string]*models.MediaItem{}
	for _, id := range ids {
		if id == s.item.ContentID {
			out[id] = s.item
		}
	}
	return out, nil
}

func (s oneBook) GetMediaFiles(_ context.Context, id string, _ catalog.AccessFilter) ([]*models.MediaFile, error) {
	if id != s.item.ContentID {
		return nil, nil
	}
	return []*models.MediaFile{{ID: 11, FilePath: "/books/Book.m4b", Duration: 300, MediaFolderID: 3}}, nil
}

func (oneBook) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]abs.AudiobookLibrary, error) {
	return []abs.AudiobookLibrary{{ID: 3, Name: "Audiobooks", Type: "audiobooks"}}, nil
}

// progressRows keeps one profile's progress with Audiobookshelf's rules.
type progressRows struct {
	abs.ProgressStore
	mu   sync.Mutex
	rows map[string]abs.ProgressRow
}

func (s *progressRows) ApplyProgress(_ context.Context, p abs.ProgressPatch) (*abs.ProgressRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cur *abs.ProgressRow
	if row, ok := s.rows[p.ContentID]; ok {
		cur = &row
	}
	next := abs.ApplyProgressPatch(cur, p)
	s.rows[p.ContentID] = next
	return &next, nil
}

func (s *progressRows) ListProgressForAudiobooks(context.Context, string, string, int) ([]abs.ProgressRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]abs.ProgressRow, 0, len(s.rows))
	for _, row := range s.rows {
		out = append(out, row)
	}
	return out, nil
}

func (*progressRows) ListSeriesHiddenFromContinue(context.Context, string, string) ([]string, error) {
	return nil, nil
}

// An ABS client's progress write reaches Silo's own clients as one
// user_state.changed for the writer's profile, marked as made through the
// ABS API, and the profile's ABS sockets get one user_updated: the handler
// sends it, and the socket server does not turn the native event into a
// second.
func TestABSProgressWriteNotifiesEachSurfaceOnce(t *testing.T) {
	hub := events.NewHub("node-a", nil)
	native, unsubscribe := hub.Subscribe()
	t.Cleanup(unsubscribe)

	h := abs.New(abs.Dependencies{
		MediaStore:      oneBook{item: &models.MediaItem{ContentID: "b1", Type: "audiobook", Title: "Book", AudiobookDurationSeconds: 300}},
		APIKeys:         kidKey{},
		ProgressStore:   &progressRows{rows: map[string]abs.ProgressRow{}},
		UserStateEvents: hub,
	})
	srv := New(h, Options{Hub: hub})
	h.SetSocketServer(srv)
	router := chi.NewRouter()
	h.Mount(router)
	ts := httptest.NewServer(router)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Close)

	sock := dial(t, ts.URL)
	sock.emit("auth", "sa_kid")
	sock.expect("init")

	req, err := http.NewRequest(http.MethodPatch, ts.URL+"/api/me/progress/b1", strings.NewReader(`{"currentTime":42,"duration":300}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sa_kid")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "OK" {
		t.Fatalf("PATCH progress = %d %q; want 200 OK", resp.StatusCode, body)
	}

	// The handler published before it answered, so the native events are
	// queued for this subscriber already.
	var changes []events.Envelope
	for len(native) > 0 {
		if env := <-native; env.Channel == events.ChannelUserState {
			changes = append(changes, env)
		}
	}
	if len(changes) != 1 {
		t.Fatalf("user_state events = %d; want 1", len(changes))
	}
	var payload map[string]any
	_ = json.Unmarshal(changes[0].Data, &payload)
	if env := changes[0]; env.Event != "user_state.changed" || env.UserID != 7 || env.ProfileID != "kid" || env.V2Only ||
		env.Origin != events.OriginAudiobookshelf || payload["profile_id"] != "kid" || payload["content_id"] != "b1" || payload["change"] != "progress" {
		t.Fatalf("user_state event = %+v %s; want kid's progress change of b1 from the ABS API", env, env.Data)
	}

	// A later item change queues behind any user_updated the native event
	// could have caused, so by its item_updated the socket has had them all.
	if err := hub.PublishJSON(t.Context(), events.ChannelCatalog, "catalog.item.changed",
		map[string]any{"library_id": "3", "content_id": "b1", "change": "metadata_updated"}, events.PublishOptions{}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for ev := sock.next(); ev.name != abs.SocketItemUpdated; ev = sock.next() {
		got = append(got, ev.name)
	}
	if len(got) != 1 || got[0] != "user_updated" {
		t.Fatalf("socket events before item_updated = %v; want one user_updated", got)
	}
}
