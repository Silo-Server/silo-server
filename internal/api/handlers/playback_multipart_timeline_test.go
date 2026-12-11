package handlers

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// splitEpisodeParts is a two-part split episode whose first part also has a
// second version: its files share the series' content ID, so only the episode
// finds them.
func splitEpisodeParts() map[int]*models.MediaFile {
	part := func(id, index, duration int, container string) *models.MediaFile {
		return &models.MediaFile{
			ID: id, ContentID: "series-1", EpisodeID: "episode-1", MediaFolderID: 7,
			FilePath: fmt.Sprintf("/tv/Show/Season 01/Show - S01E01 - part%d.%s", index, container),
			Duration: duration, PresentationKind: "split_episode", PresentationGroupKey: "show - s01e01",
			PresentationPartIndex: index, PresentationPartTotal: 2,
		}
	}
	return map[int]*models.MediaFile{
		41: part(41, 1, 120, "mkv"),
		50: part(50, 1, 120, "mp4"),
		42: part(42, 2, 120, "mkv"),
	}
}

func newMultipartPersistHandler(t *testing.T, files map[int]*models.MediaFile) (*PlaybackHandler, func(position float64, fileID int) (pos, dur float64, completed bool)) {
	t.Helper()
	store := newPlaybackTestStore(t)
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), mapPlaybackFileResolver{files: files})
	handler.StoreProvider = testUserStoreProvider{store: store}
	var episode []*models.MediaFile
	for _, file := range files {
		episode = append(episode, file)
	}
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byEpisode: map[string][]*models.MediaFile{"episode-1": episode}}
	stop := func(position float64, fileID int) (float64, float64, bool) {
		t.Helper()
		handler.persistStopAndHistory(context.Background(), &playback.Session{
			ID: "session-" + t.Name(), UserID: 1, ProfileID: "profile-1", MediaFileID: fileID, Position: position,
		})
		progress, err := store.GetProgress(context.Background(), "profile-1", "episode-1")
		if err != nil {
			t.Fatalf("get progress: %v", err)
		}
		if progress == nil {
			return -1, -1, false
		}
		return progress.PositionSeconds, progress.DurationSeconds, progress.Completed
	}
	return handler, stop
}

// A part's stop is saved on its episode's whole timeline: the earlier part's
// duration plus the position inside this part, and only the last part can
// finish the episode.
func TestPersistStopAndHistoryMultipartItemTimeline(t *testing.T) {
	t.Run("second part saves the whole-item position", func(t *testing.T) {
		_, stop := newMultipartPersistHandler(t, splitEpisodeParts())
		if pos, dur, completed := stop(35, 42); pos != 155 || dur != 240 || completed {
			t.Fatalf("progress = %v/%v completed=%v, want 155/240 in progress", pos, dur, completed)
		}
	})
	t.Run("finishing the first part leaves the episode unwatched", func(t *testing.T) {
		_, stop := newMultipartPersistHandler(t, splitEpisodeParts())
		if pos, dur, completed := stop(119, 41); pos != 119 || dur != 240 || completed {
			t.Fatalf("progress = %v/%v completed=%v, want 119/240 in progress", pos, dur, completed)
		}
	})
	t.Run("finishing the last part watches the episode", func(t *testing.T) {
		_, stop := newMultipartPersistHandler(t, splitEpisodeParts())
		if _, _, completed := stop(115, 42); !completed {
			t.Fatal("episode not watched after its last part finished")
		}
	})
	t.Run("a resume the server moved to the second part saves that part's position", func(t *testing.T) {
		handler, _ := newMultipartPersistHandler(t, splitEpisodeParts())
		handler.persistStopAndHistory(context.Background(), &playback.Session{
			ID: "session-moved", UserID: 1, ProfileID: "profile-1", RequestedMediaFileID: 41, MediaFileID: 42, Position: 35,
		})
		store, _ := handler.StoreProvider.ForUser(context.Background(), 1)
		progress, err := store.GetProgress(context.Background(), "profile-1", "episode-1")
		if err != nil || progress == nil || progress.PositionSeconds != 155 {
			t.Fatalf("progress = %+v (err %v), want 155 on the whole episode", progress, err)
		}
	})
	t.Run("a missing part saves nothing", func(t *testing.T) {
		files := splitEpisodeParts()
		delete(files, 41)
		delete(files, 50)
		_, stop := newMultipartPersistHandler(t, files)
		if pos, _, _ := stop(35, 42); pos != -1 {
			t.Fatalf("progress position = %v, want no row for an unplaceable part", pos)
		}
	})
}

// Resume maps the episode's whole-item position to the part it falls in, even
// though the parts share their series' content ID with every other episode.
func TestMultipartResumeFileV3SplitEpisode(t *testing.T) {
	files := splitEpisodeParts()
	handler, _ := newMultipartPersistHandler(t, files)
	part, local, err := handler.multipartResumeFileV3(context.Background(), files[41], 155, catalog.AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if part == nil || part.ID != 42 || local != 35 {
		t.Fatalf("resume = %v at %v, want file 42 at 35", part, local)
	}
}

type failingPlaybackFileVersionFetcher struct{}

func (failingPlaybackFileVersionFetcher) GetByContentID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, errors.New("database unavailable")
}

func (failingPlaybackFileVersionFetcher) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, errors.New("database unavailable")
}

// A stop that can be retried reports a failed read of the part's timeline
// instead of finishing without its history.
func TestPersistStopAndHistoryMultipartLookupFailureIsRetried(t *testing.T) {
	handler, _ := newMultipartPersistHandler(t, splitEpisodeParts())
	handler.FileVersionFetcher = failingPlaybackFileVersionFetcher{}
	result := handler.persistStopAndHistory(withNativeStopHistory(context.Background(), "session-1", "stop-1"), &playback.Session{
		ID: "session-1", UserID: 1, ProfileID: "profile-1", MediaFileID: 42, Position: 35,
	})
	if result.WatchStateErr == nil {
		t.Fatalf("result = %+v, want a retryable error", result)
	}
}
