package abs

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"
)

// memPlaylistStore is an in-memory PlaylistStore for handler tests.
type memPlaylistStore struct {
	mu    sync.Mutex
	rows  map[string]Playlist
	items map[string][]PlaylistEntry // playlist_id -> entries in order
}

func newMemPlaylistStore() *memPlaylistStore {
	return &memPlaylistStore{rows: map[string]Playlist{}, items: map[string][]PlaylistEntry{}}
}

func (m *memPlaylistStore) ListUserPlaylists(_ context.Context, userID, profileID string) ([]Playlist, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Playlist, 0)
	for _, p := range m.rows {
		if p.UserID == userID && p.ProfileID == profileID {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *memPlaylistStore) GetPlaylist(_ context.Context, id string) (Playlist, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.rows[id]
	if !ok {
		return Playlist{}, ErrNotFound
	}
	return p, nil
}

func (m *memPlaylistStore) CreatePlaylist(_ context.Context, p Playlist) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	p.CreatedAt, p.UpdatedAt = now, now
	m.rows[p.ID] = p
	m.items[p.ID] = slices.Clone(p.Items)
	return nil
}

func (m *memPlaylistStore) UpdatePlaylist(_ context.Context, p Playlist) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing := m.rows[p.ID]
	existing.Name, existing.Description, existing.UpdatedAt = p.Name, p.Description, time.Now()
	m.rows[p.ID] = existing
	return nil
}

func (m *memPlaylistStore) DeletePlaylist(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, id)
	delete(m.items, id)
	return nil
}

func (m *memPlaylistStore) ListPlaylistItems(_ context.Context, playlistID string) ([]PlaylistItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PlaylistItem, 0)
	for i, e := range m.items[playlistID] {
		out = append(out, PlaylistItem{PlaylistID: playlistID, LibraryItemID: e.LibraryItemID, EpisodeID: e.EpisodeID, Position: i})
	}
	return out, nil
}

func (m *memPlaylistStore) AddPlaylistItems(_ context.Context, playlistID string, entries []PlaylistEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range entries {
		if !slices.Contains(m.items[playlistID], e) {
			m.items[playlistID] = append(m.items[playlistID], e)
		}
	}
	return nil
}

// AddPlaylistItem seeds one entry.
func (m *memPlaylistStore) AddPlaylistItem(ctx context.Context, playlistID, libraryItemID, episodeID string) error {
	return m.AddPlaylistItems(ctx, playlistID, []PlaylistEntry{{LibraryItemID: libraryItemID, EpisodeID: episodeID}})
}

func (m *memPlaylistStore) RemovePlaylistItem(_ context.Context, playlistID, libraryItemID, episodeID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[playlistID] = slices.DeleteFunc(m.items[playlistID], func(e PlaylistEntry) bool {
		return e == PlaylistEntry{LibraryItemID: libraryItemID, EpisodeID: episodeID}
	})
	return nil
}

func (m *memPlaylistStore) ReorderPlaylistItems(_ context.Context, playlistID string, order []PlaylistEntry) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.items[playlistID]
	next := slices.Clone(cur)
	slices.SortStableFunc(next, func(a, b PlaylistEntry) int { return slices.Index(order, a) - slices.Index(order, b) })
	m.items[playlistID] = next
	return !slices.Equal(cur, next), nil
}

// Playlists follow Audiobookshelf: one owner, the paged library list
// AudioBooth decodes, reordering through PATCH items, a playlist made from a
// collection, and removal of a playlist with its last entry.
func TestPlaylistsFollowAudiobookshelf(t *testing.T) {
	hb := newLibraryContentHarness(t, newCatalogStub("One", "Two", "Three"))
	items := func(body map[string]any) []string {
		var out []string
		list, _ := body["items"].([]any)
		for _, it := range list {
			m, _ := it.(map[string]any)
			lib, _ := m["libraryItem"].(map[string]any)
			if lib["id"] != m["libraryItemId"] {
				t.Errorf("entry %v lacks its library item", m)
			}
			id, _ := m["libraryItemId"].(string)
			out = append(out, id)
		}
		return out
	}

	code, created := hb.doJSON("2", http.MethodPost, "/api/playlists", `{"name":"Road","libraryId":"1","items":[{"libraryItemId":"b1"},{"libraryItemId":"b2"}]}`)
	if code != http.StatusOK || created["libraryId"] != "1" || created["userId"] != "2" || !slices.Equal(items(created), []string{"b1", "b2"}) {
		t.Fatalf("create = %d %v, want b1, b2 in library 1", code, created)
	}
	if code, _ := hb.do("2", http.MethodPost, "/api/playlists", `{"name":"Bad","libraryId":"1","items":[{"libraryItemId":"nope"}]}`); code != http.StatusBadRequest {
		t.Errorf("create with an unknown item = %d, want 400", code)
	}
	path := "/api/playlists/" + created["id"].(string)

	code, page := hb.doJSON("2", http.MethodGet, "/api/libraries/1/playlists", "")
	if code != http.StatusOK || page["total"] != float64(1) || page["limit"] != float64(0) || page["page"] != float64(0) ||
		len(page["results"].([]any)) != 1 {
		t.Errorf("library playlists = %d %v, want results, total, limit and page", code, page)
	}
	if _, page := hb.doJSON("2", http.MethodGet, "/api/libraries/1/playlists?limit=1&page=1", ""); page["total"] != float64(1) || len(page["results"].([]any)) != 0 {
		t.Errorf("second page = %v, want no results of one", page)
	}
	if code, _ := hb.do("3", http.MethodGet, path, ""); code != http.StatusForbidden {
		t.Errorf("read by another user = %d, want 403", code)
	}
	if code, got := hb.doJSON("2", http.MethodPatch, path, `{"items":[{"libraryItemId":"b2"},{"libraryItemId":"b1"}]}`); code != http.StatusOK || !slices.Equal(items(got), []string{"b2", "b1"}) {
		t.Errorf("reorder = %d %v, want b2, b1", code, items(got))
	}
	if code, _ := hb.do("2", http.MethodPatch, path, `{"items":[{"libraryItemId":"b2"}]}`); code != http.StatusBadRequest {
		t.Errorf("reorder naming one of two entries = %d, want 400", code)
	}

	// A collection becomes a playlist in its order.
	_, coll := hb.doJSON("1", http.MethodPost, "/api/collections", `{"name":"Saga","libraryId":"1","books":["b3","b1"]}`)
	code, fromColl := hb.doJSON("2", http.MethodPost, "/api/playlists/collection/"+coll["id"].(string), "")
	if code != http.StatusOK || fromColl["name"] != "Saga" || !slices.Equal(items(fromColl), []string{"b3", "b1"}) {
		t.Errorf("playlist from collection = %d %v, want Saga with b3, b1", code, fromColl)
	}

	if code, got := hb.doJSON("2", http.MethodDelete, path+"/item/b2", ""); code != http.StatusOK || !slices.Equal(items(got), []string{"b1"}) {
		t.Errorf("remove b2 = %d %v, want b1 left", code, items(got))
	}
	if code, _ := hb.do("2", http.MethodDelete, path+"/item/b2", ""); code != http.StatusNotFound {
		t.Errorf("remove an entry not in the playlist = %d, want 404", code)
	}
	if code, _ := hb.do("2", http.MethodDelete, path+"/item/b1", ""); code != http.StatusOK {
		t.Errorf("remove the last entry = %d, want 200", code)
	}
	if code, _ := hb.do("2", http.MethodGet, path, ""); code != http.StatusNotFound {
		t.Errorf("read after the last entry went = %d, want 404 (playlist deleted)", code)
	}
	if code, body := hb.do("2", http.MethodDelete, "/api/playlists/"+fromColl["id"].(string), ""); code != http.StatusOK || body != "OK" {
		t.Errorf("delete = %d %q, want 200 OK", code, body)
	}
}
