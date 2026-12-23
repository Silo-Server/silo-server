package jellycompat

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
)

type fakeAutoscanFolders struct {
	folders []*models.MediaFolder
}

func (f *fakeAutoscanFolders) GetByID(_ context.Context, id int) (*models.MediaFolder, error) {
	for _, folder := range f.folders {
		if folder.ID == id {
			return folder, nil
		}
	}
	return nil, catalog.ErrFolderNotFound
}

func (f *fakeAutoscanFolders) List(context.Context) ([]*models.MediaFolder, error) {
	return f.folders, nil
}

type fakeAutoscanQueue struct {
	calls    []queuedScan
	batches  [][]scantrigger.Target
	batchErr error
}

type queuedScan struct {
	libraryID int
	mode      string
	path      string
	trigger   string
}

func (q *fakeAutoscanQueue) EnqueueScan(_ context.Context, folderID int, mode, path, trigger string) (bool, error) {
	q.calls = append(q.calls, queuedScan{libraryID: folderID, mode: mode, path: path, trigger: trigger})
	return true, nil
}

func (q *fakeAutoscanQueue) EnqueueScans(_ context.Context, targets []scantrigger.Target) error {
	copied := append([]scantrigger.Target(nil), targets...)
	q.batches = append(q.batches, copied)
	if q.batchErr != nil {
		return q.batchErr
	}
	for _, target := range targets {
		folderID := 0
		if target.Folder != nil {
			folderID = target.Folder.ID
		}
		q.calls = append(q.calls, queuedScan{
			libraryID: folderID,
			mode:      target.Mode,
			path:      target.Path,
			trigger:   target.Trigger,
		})
	}
	return nil
}

func TestAutoscanMediaUpdatedRejectsAmbiguousLibraryWithoutPartialEnqueue(t *testing.T) {
	root := t.TempDir()
	ambiguousRoot := t.TempDir()
	filePath := filepath.Join(root, "Movie.mkv")
	ambiguousPath := filepath.Join(ambiguousRoot, "Other.mkv")
	if err := os.WriteFile(filePath, []byte("test"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ambiguousPath, []byte("test"), 0o644); err != nil {
		t.Fatal(err)
	}
	queue := &fakeAutoscanQueue{}
	handler := NewAutoscanHandler(&fakeAutoscanFolders{folders: []*models.MediaFolder{
		{
			ID:      4,
			Name:    "Movies",
			Type:    "movie",
			Enabled: true,
			Paths:   []string{root},
		},
		{
			ID:      5,
			Name:    "Movies A",
			Type:    "movie",
			Enabled: true,
			Paths:   []string{ambiguousRoot},
		},
		{
			ID:      6,
			Name:    "Movies B",
			Type:    "movie",
			Enabled: true,
			Paths:   []string{ambiguousRoot},
		},
	}}, queue, NewResourceIDCodec(), nil)

	payload := map[string]any{"Updates": []map[string]string{
		{"path": filePath, "updateType": "Modified"},
		{"path": ambiguousPath, "updateType": "Modified"},
	}}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/Library/Media/Updated", bytes.NewReader(data))
	rec := httptest.NewRecorder()

	handler.HandleMediaUpdated(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(queue.calls) != 0 {
		t.Fatalf("expected no partial enqueue, got %#v", queue.calls)
	}
}

func TestAutoscanMediaUpdatedSkipsUnreadablePaths(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a folder without permissions, so no path is unreadable")
	}
	root := t.TempDir()
	movieDir := filepath.Join(root, "Movie (2024)")
	deniedDir := filepath.Join(root, "Denied (2024)")
	for _, dir := range []string{movieDir, deniedDir} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Movie.mkv"), []byte("test"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(deniedDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(deniedDir, 0o755) })
	denied := mediaUpdatedEntry{Path: filepath.Join(deniedDir, "Movie.mkv")}
	readable := mediaUpdatedEntry{Path: filepath.Join(movieDir, "Movie.mkv")}

	for _, tc := range []struct {
		name    string
		updates []mediaUpdatedEntry
		status  int
		scans   []queuedScan
	}{
		{"beside a readable path", []mediaUpdatedEntry{denied, readable}, http.StatusNoContent,
			[]queuedScan{{libraryID: 11, mode: "subtree", path: movieDir, trigger: "jellyfin_autoscan"}}},
		{"nothing readable", []mediaUpdatedEntry{denied}, http.StatusBadRequest, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queue := &fakeAutoscanQueue{}
			handler := NewAutoscanHandler(&fakeAutoscanFolders{folders: []*models.MediaFolder{
				{ID: 11, Type: "movie", Enabled: true, Paths: []string{root}},
			}}, queue, NewResourceIDCodec(), nil)
			data, err := json.Marshal(mediaUpdatedRequest{Updates: tc.updates})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			handler.HandleMediaUpdated(rec, httptest.NewRequest(http.MethodPost, "/Library/Media/Updated", bytes.NewReader(data)))
			if rec.Code != tc.status {
				t.Fatalf("got %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if !slices.Equal(queue.calls, tc.scans) {
				t.Fatalf("queued scans = %#v, want %#v", queue.calls, tc.scans)
			}
		})
	}
}
