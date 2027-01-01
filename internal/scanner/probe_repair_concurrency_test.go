package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// pageRepairHarness opens pages of files whose probe behaves as probe says.
type pageRepairHarness struct {
	*PlaybackProbeEnsurer
	repo  *probeRepairTestRepository
	probe func(context.Context) (*ProbeData, error)
}

func newPageRepairHarness(files int) *pageRepairHarness {
	h := &pageRepairHarness{repo: &probeRepairTestRepository{files: map[int]*models.MediaFile{}}}
	for id := 1; id <= files; id++ {
		h.repo.files[id] = &models.MediaFile{ID: id, FilePath: "/library/movie.mkv", FileSize: int64(id)}
	}
	h.PlaybackProbeEnsurer = NewPlaybackProbeEnsurer(nil, "ffprobe", "", 10*time.Second)
	h.fileRepo = h.repo
	h.probeFile = func(ctx context.Context, _, _ string) (*ProbeData, error) { return h.probe(ctx) }
	return h
}

// open opens the page of a stored file and reports whether its details are
// complete and how long the page waited for them.
func (h *pageRepairHarness) open(t *testing.T, id int) (complete bool, waited time.Duration) {
	t.Helper()
	row, err := h.repo.GetByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got, _ := h.EnsureProbeForPage(t.Context(), row)
	return !NeedsCriticalProbeRepair(got), time.Since(start)
}

// letRun gives repairs behind pages d of fake time and waits until they rest.
func letRun(d time.Duration) {
	time.Sleep(d) //nolint:forbidigo // synctest's fake clock
	synctest.Wait()
}

func probeTaking(d time.Duration) func(context.Context) (*ProbeData, error) {
	return func(ctx context.Context) (*ProbeData, error) {
		select {
		case <-time.After(d):
			return completeProbeRepairTestData(), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// A file that cannot be probed holds up one page, not every later one, and a
// probe that succeeds behind a page is saved.
func TestPageWaitsOnceForAProbeThatFails(t *testing.T) {
	replacement := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(replacement, make([]byte, 5), 0o600); err != nil {
		t.Fatal(err)
	}
	outlasts := probeTaking(time.Minute)
	for name, tc := range map[string]struct {
		probe func(context.Context) (*ProbeData, error)
		setup func(*pageRepairHarness)
	}{
		"probe outlasts its deadline": {probe: outlasts},
		"probe cannot be killed": {probe: func(context.Context) (*ProbeData, error) {
			time.Sleep(time.Minute) //nolint:forbidigo // synctest's fake clock
			return nil, errProbeTimeout
		}},
		"probe saves a row without a duration": {probe: func(context.Context) (*ProbeData, error) {
			time.Sleep(8 * time.Second) //nolint:forbidigo // synctest's fake clock
			data := completeProbeRepairTestData()
			data.Duration = 0
			return data, nil
		}},
		"no probe slot comes free": {probe: outlasts, setup: func(h *pageRepairHarness) {
			for range cap(h.probeSlots) {
				h.probeSlots <- struct{}{}
			}
		}},
		"damaged file replaced by another one": {probe: outlasts, setup: func(h *pageRepairHarness) {
			marked := time.Now()
			h.repo.files[1].FilePath, h.repo.files[1].ProbeFailedAt = replacement, &marked
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPageRepairHarness(1)
				h.probe = tc.probe
				if tc.setup != nil {
					tc.setup(h)
				}
				if _, waited := h.open(t, 1); waited == 0 || waited > pageProbeTimeout {
					t.Fatalf("first page waited %v, want one probe and at most %v", waited, pageProbeTimeout)
				}
				if _, waited := h.open(t, 1); waited != 0 {
					t.Fatalf("later page waited %v, want the stored row at once", waited)
				}
				letRun(5 * time.Minute)
				h.probe = probeTaking(5 * time.Second)
				for range len(h.probeSlots) {
					<-h.probeSlots
				}
				h.open(t, 1)
				letRun(time.Minute)
				if complete, waited := h.open(t, 1); waited != 0 || !complete {
					t.Fatalf("page after a good probe waited %v, complete = %v; want its details at once", waited, complete)
				}
			})
		})
	}
}

// Storage that returned wrong data can mark a good file damaged. Pages have the
// mark of an unchanged file checked behind them, not behind each of them.
func TestPagesRecheckADamagedMark(t *testing.T) {
	media := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(media, make([]byte, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		h := newPageRepairHarness(1)
		marked, probes := time.Now(), 0
		h.repo.files[1].FilePath, h.repo.files[1].ProbeFailedAt = media, &marked
		h.probe = func(context.Context) (*ProbeData, error) { probes++; return nil, errTailUnsettled }
		for range 3 {
			if _, waited := h.open(t, 1); waited != 0 {
				t.Fatalf("page waited %v for the check of a mark", waited)
			}
			letRun(time.Minute)
		}
		if probes != 1 {
			t.Fatalf("three pages within minutes checked the mark %d times, want once", probes)
		}
		letRun(markRecheckInterval)
		h.probe = probeTaking(time.Second)
		h.open(t, 1)
		letRun(time.Minute)
		if complete, waited := h.open(t, 1); !complete || waited != 0 {
			t.Fatalf("page after the check waited %v, complete = %v; want the details of the good file", waited, complete)
		}
	})
}

// A file marked damaged can be replaced more than once before a scan. That one
// replacement could not be probed must not hide the details of the next.
func TestPageProbesEachReplacementOfADamagedFile(t *testing.T) {
	media := filepath.Join(t.TempDir(), "movie.mkv")
	synctest.Test(t, func(t *testing.T) {
		h := newPageRepairHarness(1)
		marked := time.Now()
		h.repo.files[1].FilePath, h.repo.files[1].ProbeFailedAt = media, &marked
		for size, probe := range []func(context.Context) (*ProbeData, error){probeTaking(time.Minute), probeTaking(time.Second)} {
			if err := os.WriteFile(media, make([]byte, 5+size), 0o600); err != nil {
				t.Fatal(err)
			}
			h.probe = probe
			if complete, waited := h.open(t, 1); waited == 0 || complete != (size == 1) {
				t.Errorf("replacement %d: page waited %v, complete = %v; want one probe and details only from the second", size+1, waited, complete)
			}
			letRun(time.Minute)
		}
	})
}

// Repairs behind pages run one at a time, so a page full of files that could
// not be probed does not take the probe slots a play needs, even when hung
// storage keeps the probes from being killed.
func TestRepairsBehindPagesLeaveSlotsForPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const broken = 12
		h := newPageRepairHarness(broken + 1)
		h.probe = probeTaking(time.Minute)
		for id := 1; id <= broken; id++ {
			h.open(t, id)
		}
		h.probe = func(context.Context) (*ProbeData, error) {
			time.Sleep(10 * time.Minute) //nolint:forbidigo // synctest's fake clock
			return nil, errProbeTimeout
		}
		for id := 1; id <= broken; id++ {
			h.open(t, id)
		}
		letRun(9 * time.Minute)
		h.probe = probeTaking(6 * time.Second)

		start := time.Now()
		if _, err := h.EnsureCopySafetyCached(t.Context(), h.repo.files[broken+1]); err != nil || time.Since(start) != 6*time.Second {
			t.Fatalf("play of another file took %v, error = %v; want only its own probe", time.Since(start), err)
		}
		letRun(5 * time.Minute)
		for id := 1; id <= broken; id++ {
			h.open(t, id) // queues the file of the hung probe again
		}
		letRun(time.Minute)
		for id := 1; id <= broken; id++ {
			if complete, _ := h.open(t, id); !complete {
				t.Errorf("file %d was not repaired behind its page", id)
			}
		}
	})
}

// Pages opened over a whole library on failing storage don't pile up repairs.
func TestRepairsBehindPagesAreBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const broken = 3 * maxBehindPages
		h := newPageRepairHarness(broken)
		h.probe = func(context.Context) (*ProbeData, error) { return nil, errProbeTimeout }
		for id := 1; id <= broken; id++ {
			h.open(t, id)
		}
		probes := 0
		h.probe = func(ctx context.Context) (*ProbeData, error) { probes++; return probeTaking(time.Second)(ctx) }
		for id := 1; id <= broken; id++ {
			h.open(t, id)
		}
		letRun(5 * time.Minute)
		if probes != maxBehindPages {
			t.Fatalf("%d repairs ran behind %d pages, want %d", probes, broken, maxBehindPages)
		}
		h.open(t, broken)
		letRun(time.Minute)
		if complete, _ := h.open(t, broken); !complete {
			t.Fatal("a page opened once the queue drained did not get its repair")
		}
	})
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
