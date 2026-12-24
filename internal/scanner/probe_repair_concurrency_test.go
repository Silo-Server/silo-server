package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

type probeRepairTestRepository struct {
	mu          sync.Mutex
	files       map[int]*models.MediaFile
	upsertCalls int
	markCalls   int
}

func (r *probeRepairTestRepository) GetByID(_ context.Context, id int) (*models.MediaFile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	file, ok := r.files[id]
	if !ok {
		return nil, errors.New("media file not found")
	}
	copy := *file
	return &copy, nil
}

func (r *probeRepairTestRepository) SaveProbeRepair(
	_ context.Context,
	fileID int,
	build func(latest *models.MediaFile) (*models.MediaFile, bool),
) (*models.MediaFile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	file, ok := r.files[fileID]
	if !ok {
		return nil, ErrFileNotFound
	}
	latest := *file
	if file.VideoTracks != nil {
		latest.VideoTracks = make([]models.VideoTrack, len(file.VideoTracks))
		copy(latest.VideoTracks, file.VideoTracks)
	}
	if file.Chapters != nil {
		latest.Chapters = make([]models.MediaChapter, len(file.Chapters))
		copy(latest.Chapters, file.Chapters)
	}
	updated, apply := build(&latest)
	if !apply || updated == nil {
		result := latest
		return &result, nil
	}
	r.upsertCalls++
	stored := *updated
	if updated.VideoTracks != nil {
		stored.VideoTracks = make([]models.VideoTrack, len(updated.VideoTracks))
		copy(stored.VideoTracks, updated.VideoTracks)
	}
	if updated.Chapters != nil {
		stored.Chapters = make([]models.MediaChapter, len(updated.Chapters))
		copy(stored.Chapters, updated.Chapters)
	}
	r.files[stored.ID] = &stored
	result := stored
	return &result, nil
}

func (r *probeRepairTestRepository) MarkProbeFailed(_ context.Context, id int, probedSize int64, probedMtime *time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.markCalls++
	file, ok := r.files[id]
	if !ok || file.ProbeUpdatedAt != nil || file.ProbeFailedAt != nil {
		return nil
	}
	if file.FileSize != probedSize || !sameProbeMtime(file.FileModifiedAt, probedMtime) {
		return nil
	}
	now := time.Now().UTC()
	file.ProbeFailedAt = &now
	return nil
}

func (r *probeRepairTestRepository) upserts() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.upsertCalls
}

func TestPlaybackProbeEnsurerCoalescesRepairWithoutLeaderCancellationPoison(t *testing.T) {
	modified := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	stale := &models.MediaFile{
		ID:             42,
		FilePath:       "/library/movie.mkv",
		FileSize:       1_000_000,
		FileModifiedAt: &modified,
		FileHash:       "source-hash",
	}
	repo := &probeRepairTestRepository{files: map[int]*models.MediaFile{stale.ID: stale}}
	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	var probeCalls atomic.Int32
	ensurer := &PlaybackProbeEnsurer{
		fileRepo:    repo,
		ffprobePath: "ffprobe",
		timeout:     time.Second,
		probeFile: func(ctx context.Context, _, _ string) (*ProbeData, error) {
			if probeCalls.Add(1) == 1 {
				close(probeStarted)
			}
			select {
			case <-releaseProbe:
				return completeProbeRepairTestData(), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderResult := make(chan error, 1)
	go func() {
		_, err := ensurer.Ensure(leaderCtx, stale)
		leaderResult <- err
	}()
	select {
	case <-probeStarted:
	case <-time.After(time.Second):
		t.Fatal("leader did not start probe repair")
	}

	// An already-canceled caller must join the existing operation without
	// starting another FFprobe process.
	canceledCtx, cancelWaiter := context.WithCancel(context.Background())
	cancelWaiter()
	if _, err := ensurer.Ensure(canceledCtx, stale); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter error = %v, want context.Canceled", err)
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("probe calls with identical revision = %d, want 1", got)
	}

	cancelLeader()
	if err := <-leaderResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want context.Canceled", err)
	}

	followerResult := make(chan struct {
		file *models.MediaFile
		err  error
	}, 1)
	go func() {
		file, err := ensurer.Ensure(context.Background(), stale)
		followerResult <- struct {
			file *models.MediaFile
			err  error
		}{file: file, err: err}
	}()
	close(releaseProbe)

	result := <-followerResult
	if result.err != nil {
		t.Fatalf("follower error = %v", result.err)
	}
	if NeedsCriticalProbeRepair(result.file) {
		t.Fatal("follower received stale probe metadata")
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("probe calls after leader cancellation = %d, want 1", got)
	}
	if got := repo.upserts(); got != 1 {
		t.Fatalf("upsert calls = %d, want 1", got)
	}
}

// An HDR10 file that replaced an HDR10+ one since the last scan must not be
// announced as HDR10+, even when their streams look alike. A file that was not
// replaced keeps its status: no scan would read its frame again.
func TestPlaybackProbeEnsurerKeepsFrameMetadataToItsFile(t *testing.T) {
	modified := time.Date(2026, time.August, 14, 12, 0, 0, 750_000_000, time.UTC)
	for _, tt := range []struct {
		name               string
		replacedWhileProbe bool
		removedWhileProbe  bool
		size               int
		modifiedAt         time.Time
		wantKept           bool
	}{
		{name: "replaced before the probe, with the same modification time", size: 2000, modifiedAt: modified},
		{name: "replaced during the probe, with the same size", replacedWhileProbe: true, size: 1000, modifiedAt: modified.Add(time.Minute)},
		{name: "unchanged, on a mount that drops fractions of a second", size: 1000, modifiedAt: modified.Truncate(time.Second), wantKept: true},
		{name: "cannot be checked after the probe", removedWhileProbe: true, size: 1000, modifiedAt: modified, wantKept: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "movie.mkv")
			write := func(size int, modifiedAt time.Time) error {
				return errors.Join(os.WriteFile(path, make([]byte, size), 0o600), os.Chtimes(path, modifiedAt, modifiedAt))
			}
			if err := write(1000, modified); err != nil {
				t.Fatal(err)
			}
			row := &models.MediaFile{
				ID: 42, FilePath: path, FileSize: 1000, FileModifiedAt: &modified,
				VideoTracks: []models.VideoTrack{{Codec: "hevc", HDR10Plus: true, FrameColorRange: "pc"}},
			}
			if !tt.replacedWhileProbe {
				if err := write(tt.size, tt.modifiedAt); err != nil {
					t.Fatal(err)
				}
			}
			ensurer := &PlaybackProbeEnsurer{
				fileRepo:    &probeRepairTestRepository{files: map[int]*models.MediaFile{row.ID: row}},
				ffprobePath: "ffprobe",
				probeFile: func(context.Context, string, string) (*ProbeData, error) {
					if tt.replacedWhileProbe {
						if err := write(tt.size, tt.modifiedAt); err != nil {
							return nil, err
						}
					}
					if tt.removedWhileProbe {
						if err := os.Remove(path); err != nil {
							return nil, err
						}
					}
					probe := completeProbeRepairTestData()
					probe.VideoTracks[0].HDR10PlusUnchecked = true
					return probe, nil
				},
			}
			got, err := ensurer.EnsureProbeOnly(t.Context(), row)
			if err != nil {
				t.Fatal(err)
			}
			if NeedsCriticalProbeRepair(got) {
				t.Fatalf("file was not repaired: %+v", got)
			}
			track := got.VideoTracks[0]
			if track.HDR10Plus != tt.wantKept || track.HDR10PlusUnchecked == tt.wantKept || (track.FrameColorRange == "pc") != tt.wantKept {
				t.Errorf("frame metadata kept = %+v, want kept %v", track, tt.wantKept)
			}
		})
	}
}

func completeProbeRepairTestData() *ProbeData {
	return &ProbeData{
		CodecVideo:  "hevc",
		CodecAudio:  "aac",
		Resolution:  "1080p",
		Container:   "mkv",
		Duration:    7_200,
		VideoTracks: []VideoTrackInfo{{Codec: "hevc", ColorRange: "tv"}},
		AudioTracks: []AudioTrackInfo{{Codec: "aac"}},
		Chapters:    []ChapterInfo{},
	}
}

func sameProbeMtime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return models.NormalizeFileModifiedAt(*a).Equal(models.NormalizeFileModifiedAt(*b))
}
