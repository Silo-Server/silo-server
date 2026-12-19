package metadata

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

func wireFallbackSynthesisFakes(h *testHarness, file *models.MediaFile) (*fakeEpisodeLinkerFileRepo, *fakeEpisodeRepo) {
	fileRepo := newFakeEpisodeLinkerFileRepo()
	seasonRepo := newFakeSeasonRepo()
	episodeRepo := newFakeEpisodeRepo()
	fileRepo.files[file.ID] = file
	h.fileRepo = &fileRepo.fakeFileRepo
	h.service.fileRepo = fileRepo
	h.service.seasonRepo = seasonRepo
	h.service.episodeRepo = episodeRepo
	return fileRepo, episodeRepo
}

func assertFallbackEpisodeSynthesized(t *testing.T, fileRepo *fakeEpisodeLinkerFileRepo, episodeRepo *fakeEpisodeRepo, fileID int, seriesID string) {
	t.Helper()
	epID := fileRepo.episodeLinks[fileID]
	if epID == "" {
		t.Fatalf("expected file %d to be linked to a synthesized fallback episode for %s, got no link", fileID, seriesID)
	}
	found := false
	for _, ep := range episodeRepo.episodes {
		if ep.ContentID == epID && ep.SeriesID == seriesID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("synthesized episode %q not stored under moved series %s (stored: %d)", epID, seriesID, len(episodeRepo.episodes))
	}
}

func TestProcessFileMovedFailureUsesResultContentID(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  *ProcessResult
		err     error
		movedID string
	}{
		{
			name:    "process error",
			result:  &ProcessResult{ContentID: "series-tvdb-100"},
			err:     errors.New("write localization failed"),
			movedID: "series-tvdb-100",
		},
		{
			name:    "nil error not updated",
			result:  &ProcessResult{ContentID: "series-tvdb-101", Updated: false},
			err:     nil,
			movedID: "series-tvdb-101",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			h.service.folderRepo = &fakeWorkerFolderRepo{
				folders: map[int]*models.MediaFolder{
					1: {ID: 1, Enabled: true, Type: "series"},
				},
			}
			file := &models.MediaFile{
				ID:               10,
				MediaFolderID:    1,
				FilePath:         "/media/tv/Show/Season 01/Show - S01E01.mkv",
				ObservedRootPath: "/media/tv/Show",
				FileSize:         1024,
			}
			fileRepo, episodeRepo := wireFallbackSynthesisFakes(h, file)
			h.fileRepo.groupFiles["1:/media/tv/Show"] = []*models.MediaFile{file}

			var oldID string
			h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
				oldID = req.ContentID
				delete(h.itemRepo.items, oldID)
				h.itemRepo.items[tc.movedID] = &models.MediaItem{
					ContentID: tc.movedID,
					Type:      "series",
					Title:     "Show",
					Status:    "pending",
				}
				h.fileRepo.contentIDs[file.ID] = tc.movedID
				return tc.result, tc.err
			}

			worker := NewMatchWorker(h.service, fileRepo, 1, 10, 0)
			worker.ProcessFile(t.Context(), file)

			if oldID == "" {
				t.Fatal("expected Process to be called")
			}
			if got := h.itemRepo.items[tc.movedID].Status; got != "unmatched" {
				t.Errorf("moved item status = %q, want %q", got, "unmatched")
			}
			if _, ok := h.itemRepo.items[oldID]; ok {
				t.Errorf("old skeleton %s should not be recreated", oldID)
			}
			assertFallbackEpisodeSynthesized(t, fileRepo, episodeRepo, file.ID, tc.movedID)
		})
	}
}

func TestProcessFileMovedUpdatedPublishesCatalogNotification(t *testing.T) {
	const movedID = "series-tvdb-102"
	h := newTestHarness()
	h.service.folderRepo = &fakeWorkerFolderRepo{
		folders: map[int]*models.MediaFolder{
			1: {ID: 1, Enabled: true, Type: "series"},
		},
	}
	file := &models.MediaFile{
		ID:               11,
		MediaFolderID:    1,
		FilePath:         "/media/tv/Show/Season 01/Show - S01E01.mkv",
		ObservedRootPath: "/media/tv/Show",
		FileSize:         1024,
	}
	h.fileRepo.groupFiles["1:/media/tv/Show"] = []*models.MediaFile{file}
	h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
		delete(h.itemRepo.items, req.ContentID)
		h.itemRepo.items[movedID] = &models.MediaItem{
			ContentID: movedID,
			Type:      "series",
			Title:     "Show",
			Status:    "matched",
		}
		h.fileRepo.contentIDs[file.ID] = movedID
		return &ProcessResult{ContentID: movedID, Updated: true}, nil
	}

	hub := notifications.NewHub("test", nil)
	ch, unsub := hub.Subscribe()
	defer unsub()

	worker := NewMatchWorker(h.service, h.fileRepo, 1, 10, 0)
	worker.SetRealtimeHub(hub)
	worker.ProcessFile(t.Context(), file)

	select {
	case env := <-ch:
		if env.ContentID != movedID {
			t.Errorf("notification content_id = %q, want %q", env.ContentID, movedID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for catalog item changed notification")
	}
}

func TestMovieQueueMovedFailureUsesResultContentID(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  *ProcessResult
		err     error
		movedID string
	}{
		{
			name:    "process error",
			result:  &ProcessResult{ContentID: "movie-tmdb-200"},
			err:     errors.New("write aliases failed"),
			movedID: "movie-tmdb-200",
		},
		{
			name:    "nil error not updated",
			result:  &ProcessResult{ContentID: "movie-tmdb-201", Updated: false},
			err:     nil,
			movedID: "movie-tmdb-201",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			h.service.folderRepo = &fakeWorkerFolderRepo{
				folders: map[int]*models.MediaFolder{
					1: {ID: 1, Enabled: true, Type: "series"},
				},
			}
			file := &models.MediaFile{
				ID:            20,
				MediaFolderID: 1,
				FilePath:      "/media/movies/Film (2024)/Film (2024).mkv",
				FileSize:      2048,
			}
			queue := newFakeMovieQueueRepo(file)

			h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
				delete(h.itemRepo.items, req.ContentID)
				h.itemRepo.items[tc.movedID] = &models.MediaItem{
					ContentID: tc.movedID,
					Type:      "movie",
					Title:     "Film",
					Status:    "pending",
				}
				h.fileRepo.contentIDs[file.ID] = tc.movedID
				return tc.result, tc.err
			}

			worker := NewMatchWorker(h.service, h.fileRepo, 1, 10, 0)
			worker.SetMovieFileClaimer(queue)

			ok := worker.processQueuedMovieFile(t.Context(), models.MovieMatchJob{
				File:       file,
				LeaseToken: "lease-1",
			}, &sync.Map{})
			if ok {
				t.Fatal("processQueuedMovieFile = true, want false on unresolved Process result")
			}
			if got := h.itemRepo.items[tc.movedID].Status; got != "unmatched" {
				t.Errorf("moved movie status = %q, want %q", got, "unmatched")
			}
		})
	}
}

func TestSeriesRootQueueMovedFailureUsesResultContentID(t *testing.T) {
	branches := []struct {
		name         string
		prelinked    bool
		observedRoot string
		filePath     string
	}{
		{"already linked pending skeleton", true, "/media/tv/Prelinked", "/media/tv/Prelinked/Season 01/Prelinked - S01E01.mkv"},
		{"new unlinked skeleton", false, "/media/tv/Fresh", "/media/tv/Fresh/Season 01/Fresh - S01E01.mkv"},
	}
	outcomes := []struct {
		name       string
		movedID    string
		result     *ProcessResult
		err        error
		wantStatus string
	}{
		{"process error", "series-tvdb-301", &ProcessResult{ContentID: "series-tvdb-301"}, errors.New("write series failed"), "unmatched"},
		{"nil error not updated", "series-tvdb-302", &ProcessResult{ContentID: "series-tvdb-302", Updated: false}, nil, "unmatched"},
		{"pinned series", "series-tvdb-303", &ProcessResult{ContentID: "series-tvdb-303", Pinned: true}, nil, "pending"},
	}
	for _, branch := range branches {
		for _, outcome := range outcomes {
			t.Run(branch.name+"/"+outcome.name, func(t *testing.T) {
				runSeriesRootMovedCase(t, branch.prelinked, branch.observedRoot, branch.filePath, outcome.movedID, outcome.result, outcome.err, outcome.wantStatus)
			})
		}
	}
}

func runSeriesRootMovedCase(
	t *testing.T,
	prelinked bool,
	observedRoot, filePath, movedID string,
	result *ProcessResult,
	processErr error,
	wantStatus string,
) {
	t.Helper()
	h := newTestHarness()
	h.service.folderRepo = &fakeWorkerFolderRepo{
		folders: map[int]*models.MediaFolder{
			1: {ID: 1, Enabled: true},
		},
	}
	file := &models.MediaFile{
		ID:               30,
		MediaFolderID:    1,
		FilePath:         filePath,
		ObservedRootPath: observedRoot,
		FileSize:         1024,
	}
	fileRepo, episodeRepo := wireFallbackSynthesisFakes(h, file)
	if prelinked {
		const oldID = "local-prelinked-series"
		file.ContentID = oldID
		h.fileRepo.contentIDs[file.ID] = oldID
		h.itemRepo.items[oldID] = &models.MediaItem{
			ContentID: oldID,
			Type:      "series",
			Title:     "Prelinked",
			Status:    "pending",
		}
	}
	h.fileRepo.groupFiles["1:"+observedRoot] = []*models.MediaFile{file}
	job := models.SeriesRootMatchJob{
		MediaFolderID:    1,
		ObservedRootPath: observedRoot,
		LeaseToken:       "lease-series",
	}
	queue := newFakeSeriesQueueRepo(job)

	h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
		delete(h.itemRepo.items, req.ContentID)
		h.itemRepo.items[movedID] = &models.MediaItem{
			ContentID: movedID,
			Type:      "series",
			Title:     "Series",
			Status:    "pending",
		}
		h.fileRepo.contentIDs[file.ID] = movedID
		return result, processErr
	}

	worker := NewMatchWorker(h.service, fileRepo, 1, 10, 0)
	worker.SetSeriesRootClaimer(queue, true)

	if _, err := worker.processSeriesRoot(t.Context(), job, &sync.Map{}); err != nil {
		t.Fatalf("processSeriesRoot returned error: %v", err)
	}
	if got := h.itemRepo.items[movedID].Status; got != wantStatus {
		t.Errorf("moved series status = %q, want %q", got, wantStatus)
	}
	assertFallbackEpisodeSynthesized(t, fileRepo, episodeRepo, file.ID, movedID)
}

func TestScopedRetryMovedFailureCountsMovedItem(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result *ProcessResult
		err    error
	}{
		{
			name:   "ErrItemNotFound",
			result: &ProcessResult{ContentID: "movie-tmdb-400"},
			err:    catalog.ErrItemNotFound,
		},
		{
			name:   "nil error not updated",
			result: &ProcessResult{ContentID: "movie-tmdb-400", Updated: false},
			err:    nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const oldID, movedID = "local-retry-1", "movie-tmdb-400"
			h := newTestHarness()
			h.itemRepo.items[oldID] = &models.MediaItem{
				ContentID: oldID,
				Type:      "movie",
				Title:     "Film",
				Status:    "unmatched",
			}
			h.itemRepo.unmatchedIDs = []string{oldID}

			h.service.hooks.process = func(_ context.Context, _ ProcessRequest) (*ProcessResult, error) {
				delete(h.itemRepo.items, oldID)
				h.itemRepo.items[movedID] = &models.MediaItem{
					ContentID: movedID,
					Type:      "movie",
					Title:     "Film",
					Status:    "pending",
				}
				return tc.result, tc.err
			}

			worker := NewMatchWorker(h.service, h.fileRepo, 1, 10, 0)
			retried, stillUnmatched, err := worker.RetryUnmatchedItemsByFolderAndPathPrefix(t.Context(), 1, "/media/movies")
			if err != nil {
				t.Fatalf("RetryUnmatchedItemsByFolderAndPathPrefix: %v", err)
			}
			if retried != 1 || stillUnmatched != 1 {
				t.Errorf("retried/stillUnmatched = %d/%d, want 1/1", retried, stillUnmatched)
			}
		})
	}
}

func assertCatalogNotificationContentID(t *testing.T, ch <-chan notifications.Envelope, wantID string) {
	t.Helper()
	select {
	case env := <-ch:
		if env.ContentID != wantID {
			t.Errorf("notification content_id = %q, want %q", env.ContentID, wantID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for catalog item changed notification")
	}
}

func TestMovieQueueMovedUpdatedPublishesCatalogNotification(t *testing.T) {
	const movedID = "movie-tmdb-202"
	h := newTestHarness()
	h.service.folderRepo = &fakeWorkerFolderRepo{
		folders: map[int]*models.MediaFolder{
			1: {ID: 1, Enabled: true},
		},
	}
	file := &models.MediaFile{
		ID:            22,
		MediaFolderID: 1,
		FilePath:      "/media/movies/Film (2024)/Film (2024).mkv",
		FileSize:      2048,
	}
	queue := newFakeMovieQueueRepo(file)

	h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
		delete(h.itemRepo.items, req.ContentID)
		h.itemRepo.items[movedID] = &models.MediaItem{
			ContentID: movedID,
			Type:      "movie",
			Title:     "Film",
			Status:    "matched",
		}
		h.fileRepo.contentIDs[file.ID] = movedID
		return &ProcessResult{ContentID: movedID, Updated: true}, nil
	}

	hub := notifications.NewHub("test", nil)
	ch, unsub := hub.Subscribe()
	defer unsub()

	worker := NewMatchWorker(h.service, h.fileRepo, 1, 10, 0)
	worker.SetMovieFileClaimer(queue)
	worker.SetRealtimeHub(hub)

	if ok := worker.processQueuedMovieFile(t.Context(), models.MovieMatchJob{
		File:       file,
		LeaseToken: "lease-2",
	}, &sync.Map{}); !ok {
		t.Fatal("processQueuedMovieFile = false, want true on Updated:true")
	}
	assertCatalogNotificationContentID(t, ch, movedID)
}

func TestSeriesRootQueueMovedUpdatedPublishesCatalogNotification(t *testing.T) {
	branches := []struct {
		name         string
		prelinked    bool
		movedID      string
		observedRoot string
		filePath     string
	}{
		{"already linked pending skeleton", true, "series-tvdb-304", "/media/tv/Prelinked", "/media/tv/Prelinked/Season 01/Prelinked - S01E01.mkv"},
		{"new unlinked skeleton", false, "series-tvdb-305", "/media/tv/Fresh", "/media/tv/Fresh/Season 01/Fresh - S01E01.mkv"},
	}
	for _, branch := range branches {
		t.Run(branch.name, func(t *testing.T) {
			h := newTestHarness()
			h.service.folderRepo = &fakeWorkerFolderRepo{
				folders: map[int]*models.MediaFolder{
					1: {ID: 1, Enabled: true},
				},
			}
			file := &models.MediaFile{
				ID:               31,
				MediaFolderID:    1,
				FilePath:         branch.filePath,
				ObservedRootPath: branch.observedRoot,
				FileSize:         1024,
			}
			if branch.prelinked {
				const oldID = "local-prelinked-notify"
				file.ContentID = oldID
				h.fileRepo.contentIDs[file.ID] = oldID
				h.itemRepo.items[oldID] = &models.MediaItem{
					ContentID: oldID,
					Type:      "series",
					Title:     "Prelinked",
					Status:    "pending",
				}
			}
			h.fileRepo.groupFiles["1:"+branch.observedRoot] = []*models.MediaFile{file}
			job := models.SeriesRootMatchJob{
				MediaFolderID:    1,
				ObservedRootPath: branch.observedRoot,
				LeaseToken:       "lease-series-notify",
			}
			queue := newFakeSeriesQueueRepo(job)

			h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
				delete(h.itemRepo.items, req.ContentID)
				h.itemRepo.items[branch.movedID] = &models.MediaItem{
					ContentID: branch.movedID,
					Type:      "series",
					Title:     "Series",
					Status:    "matched",
				}
				h.fileRepo.contentIDs[file.ID] = branch.movedID
				return &ProcessResult{ContentID: branch.movedID, Updated: true}, nil
			}

			hub := notifications.NewHub("test", nil)
			ch, unsub := hub.Subscribe()
			defer unsub()

			worker := NewMatchWorker(h.service, h.fileRepo, 1, 10, 0)
			worker.SetSeriesRootClaimer(queue, true)
			worker.SetRealtimeHub(hub)

			if _, err := worker.processSeriesRoot(t.Context(), job, &sync.Map{}); err != nil {
				t.Fatalf("processSeriesRoot returned error: %v", err)
			}
			assertCatalogNotificationContentID(t, ch, branch.movedID)
		})
	}
}
