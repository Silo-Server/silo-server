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

// writeProbeRepairMedia writes a file with the size and modification time file
// records, as a scan would have found it.
func writeProbeRepairMedia(t *testing.T, file *models.MediaFile) {
	t.Helper()
	if err := os.WriteFile(file.FilePath, make([]byte, file.FileSize), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file.FilePath, *file.FileModifiedAt, *file.FileModifiedAt); err != nil {
		t.Fatal(err)
	}
}

func TestPlaybackProbeEnsurerCoalescesRepairWithoutLeaderCancellationPoison(t *testing.T) {
	modified := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	stale := &models.MediaFile{
		ID:             42,
		FilePath:       filepath.Join(t.TempDir(), "movie.mkv"),
		FileSize:       1_000_000,
		FileModifiedAt: &modified,
		FileHash:       "source-hash",
	}
	writeProbeRepairMedia(t, stale)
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

// A file replaced since its scan plays from its own probe, without the old
// file's frame metadata. Its row never pairs one file's probe with another's
// identity, and the next scan reads the replacement as changed.
func TestPlaybackProbeEnsurerRepairsReplacedFile(t *testing.T) {
	modified := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	const scannedSize, replacedSize = 1000, 2000
	tests := []struct {
		name             string
		rowWithoutMtime  bool
		onDisk           int64
		onDiskModifiedAt time.Time
		// replaceDuring grows the file during this many probes.
		replaceDuring  int
		hashUnreadable bool
		wantCarried    bool
		wantSaved      bool
	}{
		{name: "unchanged, with a finer mtime than the row stores", onDisk: scannedSize, onDiskModifiedAt: modified.Add(123), wantCarried: true, wantSaved: true},
		{name: "row without an mtime", rowWithoutMtime: true, onDisk: scannedSize, onDiskModifiedAt: modified, wantSaved: true},
		{name: "replaced before the probe", onDisk: replacedSize, onDiskModifiedAt: modified, wantSaved: true},
		{name: "replaced by a file of the same size", onDisk: scannedSize, onDiskModifiedAt: modified.Add(time.Minute), wantSaved: true},
		{name: "replaced during the probe", onDisk: scannedSize, onDiskModifiedAt: modified, replaceDuring: 1, wantSaved: true},
		{name: "replaced by a file that cannot be hashed", onDisk: oshashMinFileSize, onDiskModifiedAt: modified, hashUnreadable: true},
		{name: "still being written", onDisk: scannedSize, onDiskModifiedAt: modified, replaceDuring: 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probedAt := modified.Add(time.Hour)
			row := &models.MediaFile{
				ID: 42, FilePath: filepath.Join(t.TempDir(), "movie.mkv"), FileSize: scannedSize, FileModifiedAt: &modified, FileHash: "scanned",
				ProbeSource: "local", ProbeUpdatedAt: &probedAt, Duration: 3600, Container: "mkv", CodecVideo: "hevc",
				VideoTracks: []models.VideoTrack{{Codec: "hevc", HDR10Plus: true, FrameColorRange: "pc"}},
				Chapters:    []models.MediaChapter{},
			}
			if tt.rowWithoutMtime {
				row.FileModifiedAt = nil
			}
			if tt.hashUnreadable {
				savedSlots := containerProbeReadSlots
				containerProbeReadSlots = make(chan struct{})
				t.Cleanup(func() { containerProbeReadSlots = savedSlots })
			}
			size := tt.onDisk
			writeProbeRepairMedia(t, &models.MediaFile{FilePath: row.FilePath, FileSize: size, FileModifiedAt: &tt.onDiskModifiedAt})
			repo := &probeRepairTestRepository{files: map[int]*models.MediaFile{row.ID: row}}
			probes := 0
			ensurer := &PlaybackProbeEnsurer{
				fileRepo: repo, ffprobePath: "ffprobe", timeout: 5 * time.Second,
				probeFile: func(context.Context, string, string) (*ProbeData, error) {
					// The duration tells which file was read.
					probe := completeProbeRepairTestData()
					probe.Duration = int(size)
					probe.VideoTracks[0].HDR10PlusUnchecked = true
					if probes++; probes <= tt.replaceDuring {
						size += scannedSize
						writeProbeRepairMedia(t, &models.MediaFile{FilePath: row.FilePath, FileSize: size, FileModifiedAt: &modified})
					}
					return probe, nil
				},
			}

			got, err := ensurer.EnsureProbeOnly(t.Context(), row)
			if err != nil {
				t.Fatalf("EnsureProbeOnly: %v", err)
			}
			if NeedsCriticalProbeRepair(got) {
				t.Fatalf("file on disk is not playable: %+v", got)
			}
			track := got.VideoTracks[0]
			if track.HDR10Plus != tt.wantCarried || track.HDR10PlusUnchecked == tt.wantCarried || (track.FrameColorRange == "pc") != tt.wantCarried {
				t.Errorf("frame metadata carried = %+v, want carried %v", track, tt.wantCarried)
			}
			stored := repo.files[row.ID]
			if !tt.wantSaved {
				if stored != row {
					t.Errorf("stored %+v, want the row untouched", stored)
				}
				return
			}
			if int64(stored.Duration) != size || stored.FileSize != size {
				t.Errorf("stored probe of a %d byte file with size %d, want both from the %d byte file on disk", stored.Duration, stored.FileSize, size)
			}
			info, err := os.Stat(row.FilePath)
			if err != nil {
				t.Fatal(err)
			}
			if unchanged := sameFileModifiedAt(stored.FileModifiedAt, info.ModTime()); unchanged != tt.wantCarried {
				t.Errorf("next scan reads the file as unchanged = %v, want %v", unchanged, tt.wantCarried)
			}
			if (stored.FileHash == "") != (!tt.wantCarried && !tt.rowWithoutMtime) {
				t.Errorf("stored hash = %q", stored.FileHash)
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
