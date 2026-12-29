package dialogue

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// holdingEnsurer reports each build it starts and holds it until released.
type holdingEnsurer struct {
	started  chan int
	finished chan struct{}
	release  chan struct{}

	mu    sync.Mutex
	calls map[int]int
}

func (h *holdingEnsurer) Ensure(ctx context.Context, file *models.MediaFile, _ string) error {
	h.mu.Lock()
	h.calls[file.ID]++
	h.mu.Unlock()
	h.started <- file.ID
	select {
	case <-h.release:
	case <-ctx.Done():
	}
	h.finished <- struct{}{}
	return nil
}

// builds returns how many keys have been built and how many times key was.
func (h *holdingEnsurer) builds(key int) (keys, times int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.calls), h.calls[key]
}

// TestNodeQueueBuildsEachKeyOnceAndRefusesWhenFull pins the queue's three
// guards: a key already queued or running is not queued again, so two workers
// never read one track at once; a full queue refuses at once instead of
// waiting; and a key whose build ended is queued again.
func TestNodeQueueBuildsEachKeyOnceAndRefusesWhenFull(t *testing.T) {
	// In a bubble, synctest.Wait returns once every worker is idle, so a build
	// that ended has released its key by then.
	synctest.Test(t, func(t *testing.T) {
		total := queueWorkers + queueSize
		h := &holdingEnsurer{
			started: make(chan int, total+1), finished: make(chan struct{}, total+1),
			release: make(chan struct{}), calls: map[int]int{},
		}
		root, stop := context.WithCancel(context.Background())
		defer stop()
		q := NewNodeQueue(root, h)
		enqueue := func(id int) error { return q.Enqueue(&models.MediaFile{ID: id}, "en", false) }

		// The workers take the first two keys; wait until both run.
		for id := 1; id <= queueWorkers; id++ {
			if err := enqueue(id); err != nil {
				t.Fatalf("Enqueue(%d) = %v, want nil", id, err)
			}
		}
		for range queueWorkers {
			<-h.started
		}
		// A key that is running is not queued again.
		if err := enqueue(1); err != nil {
			t.Fatalf("Enqueue(1) while it runs = %v, want nil", err)
		}
		// The queue holds queueSize more keys, once each.
		for id := queueWorkers + 1; id <= total; id++ {
			if err := enqueue(id); err != nil {
				t.Fatalf("Enqueue(%d) = %v, want nil: the queue admits %d keys", id, err, queueSize)
			}
		}
		if err := enqueue(total + 1); !errors.Is(err, ErrBusy) {
			t.Fatalf("Enqueue past a full queue = %v, want ErrBusy", err)
		}

		close(h.release)
		for range total {
			<-h.finished
		}
		synctest.Wait()
		if keys, key1 := h.builds(1); keys != total || key1 != 1 {
			t.Fatalf("builds = %d keys, key 1 built %d times; want %d keys, each once", keys, key1, total)
		}

		// A key whose build ended is queued again, and built again.
		err := enqueue(1)
		synctest.Wait()
		if _, key1 := h.builds(1); err != nil || key1 != 2 {
			t.Fatalf("key 1 queued again after its build ended: Enqueue = %v, built %d times; want nil and 2", err, key1)
		}
	})
}

// recordingStore is a BuildStore that grants or refuses claims as told and
// records what a build hands it. Like the database, Complete and
// RecordFailure refuse a context that has ended.
type recordingStore struct {
	row    *Row // what Status reports for the file, when set
	refuse bool // Claim answers false

	claims    []storeCall
	completes []storeCall
	failures  []storeCall
}

type storeCall struct {
	holder string
	src    Source
	cause  error
}

func (s *recordingStore) Status(_ context.Context, ids []int, _ string) (map[int]Row, time.Time, error) {
	rows := map[int]Row{}
	if s.row != nil {
		rows[ids[0]] = *s.row
	}
	return rows, time.Now(), nil
}

func (s *recordingStore) Claim(_ context.Context, _ Key, node string, _ Identity, src Source, _ time.Time) (bool, error) {
	s.claims = append(s.claims, storeCall{holder: node, src: src})
	return !s.refuse, nil
}

func (s *recordingStore) Complete(ctx context.Context, _ Key, node string, _ Identity, src Source, _ []byte, _ int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.completes = append(s.completes, storeCall{holder: node, src: src})
	return true, nil
}

func (s *recordingStore) RecordFailure(ctx context.Context, _ Key, node string, _ Identity, src Source, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.failures = append(s.failures, storeCall{holder: node, src: src, cause: cause})
	return nil
}

var (
	errIndexUnreadable  = errors.New("index read failed")
	errDownloadUnserved = errors.New("download not served")
)

// fakeIndex reads no track: it fails, or with block set runs until the
// context ends. An embedded read needs FFmpeg, so no test here completes one.
type fakeIndex struct {
	calls int
	block bool
}

func (f *fakeIndex) ReadText(ctx context.Context, _ string, _ playback.EmbeddedSubtitleRef) (*playback.SubtitlePacketInput, error) {
	f.calls++
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errIndexUnreadable
}

// fakeDownloads serves one SubRip file for any downloaded subtitle, or fails.
type fakeDownloads struct {
	calls int
	err   error
}

func (f *fakeDownloads) GetDeliveryContent(context.Context, *subtitles.DownloadedSubtitle) ([]byte, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return []byte("1\n00:00:01,000 --> 00:00:02,000\nHello there\n"), nil
}

// ensureRig is a Builder over a world with a recording store and fake reads.
type ensureRig struct {
	w         *world
	store     *recordingStore
	index     *fakeIndex
	downloads *fakeDownloads
	lister    *Lister
}

func newEnsureRig(w *world) *ensureRig {
	return &ensureRig{w: w, store: &recordingStore{}, index: &fakeIndex{}, downloads: &fakeDownloads{}, lister: w.lister()}
}

func (r *ensureRig) ensure(ctx context.Context) error {
	b := NewBuilder(BuilderConfig{Node: "n1", Store: r.store, Lister: r.lister, Index: r.index, Downloads: r.downloads})
	return b.Ensure(ctx, r.w.file, describeLanguage)
}

// embeddedSourceRef is the descriptor of the first track addEmbedded adds.
func embeddedSourceRef(w *world) SourceRef {
	return SourceRef{Kind: KindEmbedded, StreamIndex: 0, ContainerTrackID: "1", Codec: "subrip", FileModifiedAt: w.file.FileModifiedAt.UnixNano()}
}

// downloadedSourceRef is the descriptor of the subtitle addDownload adds.
func downloadedSourceRef(id int, revision int64) SourceRef {
	return SourceRef{Kind: KindDownloaded, DownloadID: id, ContentHash: "download-hash", Revision: revision}
}

// TestEnsureHandsTheStoreWhatItCaptured pins what a build gives the store: the
// descriptor captured before the read, one lease holder per build, and nothing
// read or written once a claim is refused.
func TestEnsureHandsTheStoreWhatItCaptured(t *testing.T) {
	t.Run("a sidecar rewritten after its stat is stored as it was statted", func(t *testing.T) {
		w := sidecarWorld(t)
		before, err := os.Stat(w.sidecar)
		if err != nil {
			t.Fatal(err)
		}
		rewritten := "1\n00:00:01,000 --> 00:00:02,000\nA longer line than the one statted\n"
		r := newEnsureRig(w)
		// The walk stats the sidecar, then the file changes, then the build reads it.
		changed := false
		r.lister.Stat = func(_ context.Context, path string) (os.FileInfo, error) {
			info, statErr := os.Stat(path)
			if !changed {
				changed = true
				w.writeSidecar(rewritten, time.Unix(1_700_000_900, 0))
			}
			return info, statErr
		}
		if err := r.ensure(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(r.store.claims) != 1 || len(r.store.completes) != 1 {
			t.Fatalf("claims = %d, completes = %d, want 1 each", len(r.store.claims), len(r.store.completes))
		}
		for name, call := range map[string]storeCall{"Claim": r.store.claims[0], "Complete": r.store.completes[0]} {
			got := call.src.Chosen
			if got == nil || got.Size != before.Size() || got.ModifiedAt != before.ModTime().UnixNano() {
				t.Fatalf("%s got %+v, want the sidecar as statted: size %d, modification time %d", name, got, before.Size(), before.ModTime().UnixNano())
			}
		}
		if got, want := r.store.completes[0].src.Chosen.ContentHash, subtitles.ContentSHA256([]byte(rewritten)); got != want {
			t.Fatalf("Complete got content hash %q, want the hash of the bytes read, %q", got, want)
		}
	})

	t.Run("each build holds its own lease", func(t *testing.T) {
		r := newEnsureRig(downloadedWorld(t))
		for range 2 {
			if err := r.ensure(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if len(r.store.claims) != 2 || len(r.store.completes) != 2 {
			t.Fatalf("claims = %d, completes = %d, want 2 each", len(r.store.claims), len(r.store.completes))
		}
		first, second := r.store.claims[0].holder, r.store.claims[1].holder
		if first == second || !strings.HasPrefix(first, "n1/") || !strings.HasPrefix(second, "n1/") {
			t.Fatalf("holders of two builds = %q and %q, want two different holders of node n1", first, second)
		}
		for i := range 2 {
			if r.store.claims[i].holder != r.store.completes[i].holder {
				t.Fatalf("build %d claimed as %q and completed as %q, want one holder", i, r.store.claims[i].holder, r.store.completes[i].holder)
			}
		}
	})

	t.Run("a refused claim reads and completes nothing", func(t *testing.T) {
		r := newEnsureRig(newWorld(t).addEmbedded(0).addDownload(5, 1))
		r.store.refuse = true
		if err := r.ensure(t.Context()); err != nil {
			t.Fatal(err)
		}
		if r.index.calls != 0 || r.downloads.calls != 0 || len(r.store.completes) != 0 || len(r.store.failures) != 0 {
			t.Fatalf("after a refused claim: %d index reads, %d downloads, %d completes, %d failures; want none",
				r.index.calls, r.downloads.calls, len(r.store.completes), len(r.store.failures))
		}
	})
}

// TestEnsureRecordsFailingSources pins the paths a build takes when a source
// fails: the fall to the next source, the failed sources a current row keeps,
// exhaustion, a file with no source, a build that ran out of time, and the 16
// MiB sidecar cap.
func TestEnsureRecordsFailingSources(t *testing.T) {
	t.Run("a failed source is skipped and the next one answers", ensureFallsToNextSource)
	t.Run("a current row skips the source that failed before", ensureKeepsFailedSourcesOfCurrentRow)
	t.Run("every source failing records no chosen source and all skipped", ensureRecordsExhaustion)
	t.Run("a file with no source is ErrNoSource", ensureWithNoSource)
	t.Run("a build that ran out of time records its failure", ensureOutOfTime)
	t.Run("a sidecar over 16 MiB is a failed source", ensureOversizedSidecar)
	t.Run("a transcript over the payload limit falls to the next source", ensureEncodeFailureFallsThrough)
	t.Run("a transcript over the payload limit with no next source records a failure", ensureEncodeFailureWithNoNextSource)
}

// longSidecar is a sidecar whose one cue encodes to over 200 bytes.
func longSidecar(w *world) {
	w.writeSidecar("1\n00:00:01,000 --> 00:00:02,000\n"+strings.Repeat("long line ", 40)+"\n", time.Unix(1_700_000_000, 0))
}

func ensureEncodeFailureFallsThrough(t *testing.T) {
	setEncodeLimit(t, 200)
	w := sidecarWorld(t).addDownload(5, 1)
	longSidecar(w)
	r := newEnsureRig(w)
	if err := r.ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.store.completes) != 1 || len(r.store.failures) != 0 {
		t.Fatalf("completes = %d, failures = %d, want 1 and 0: the lease must not be left to run out", len(r.store.completes), len(r.store.failures))
	}
	got := r.store.completes[0].src
	if got.Chosen == nil || got.Chosen.Kind != KindDownloaded || len(got.Skipped) != 1 || got.Skipped[0].Kind != KindSidecar {
		t.Fatalf("Complete got %+v, want the download chosen and the sidecar skipped", got)
	}
}

func ensureEncodeFailureWithNoNextSource(t *testing.T) {
	setEncodeLimit(t, 200)
	w := sidecarWorld(t)
	longSidecar(w)
	r := newEnsureRig(w)
	if err := r.ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.store.completes) != 0 || len(r.store.failures) != 1 {
		t.Fatalf("completes = %d, failures = %d, want 0 and 1", len(r.store.completes), len(r.store.failures))
	}
	failure := r.store.failures[0]
	if failure.src.Chosen != nil || len(failure.src.Skipped) != 1 || failure.src.Skipped[0].Kind != KindSidecar {
		t.Fatalf("RecordFailure got %+v, want no chosen source and the sidecar skipped", failure.src)
	}
	if failure.cause == nil || !strings.Contains(failure.cause.Error(), "limit") {
		t.Fatalf("RecordFailure cause = %v, want the encode limit", failure.cause)
	}
}

func ensureFallsToNextSource(t *testing.T) {
	w := newWorld(t).addEmbedded(0).addDownload(5, 1)
	r := newEnsureRig(w)
	if err := r.ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.store.completes) != 1 || len(r.store.failures) != 0 {
		t.Fatalf("completes = %d, failures = %d, want 1 and 0", len(r.store.completes), len(r.store.failures))
	}
	got := r.store.completes[0].src
	if got.Chosen == nil || *got.Chosen != downloadedSourceRef(5, 1) || !slices.Equal(got.Skipped, []SourceRef{embeddedSourceRef(w)}) {
		t.Fatalf("Complete got %+v, want the download chosen and the embedded track skipped", got)
	}
}

func ensureKeepsFailedSourcesOfCurrentRow(t *testing.T) {
	w := newWorld(t).addEmbedded(0).addDownload(5, 2)
	r := newEnsureRig(w)
	old := downloadedSourceRef(5, 1)
	r.store.row = &Row{
		State: StateComplete, Version: PayloadVersion, Identity: IdentityOf(w.file),
		Source: Source{Chosen: &old, Skipped: []SourceRef{embeddedSourceRef(w)}},
	}
	if err := r.ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.index.calls != 0 {
		t.Fatalf("the embedded track that failed before was read %d times, want 0", r.index.calls)
	}
	if len(r.store.claims) != 1 || !slices.Equal(r.store.claims[0].src.Skipped, []SourceRef{embeddedSourceRef(w)}) {
		t.Fatalf("Claim got %+v, want the embedded track skipped", r.store.claims)
	}
}

func ensureRecordsExhaustion(t *testing.T) {
	w := newWorld(t).addEmbedded(0).addDownload(5, 1)
	r := newEnsureRig(w)
	r.downloads.err = errDownloadUnserved
	if err := r.ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.index.calls != 1 || r.downloads.calls != 1 || len(r.store.completes) != 0 || len(r.store.failures) != 1 {
		t.Fatalf("index reads = %d, downloads = %d, completes = %d, failures = %d; want 1, 1, 0, 1",
			r.index.calls, r.downloads.calls, len(r.store.completes), len(r.store.failures))
	}
	failure := r.store.failures[0]
	if failure.src.Chosen != nil || !slices.Equal(failure.src.Skipped, []SourceRef{embeddedSourceRef(w), downloadedSourceRef(5, 1)}) {
		t.Fatalf("RecordFailure got %+v, want no chosen source and both sources skipped", failure.src)
	}
	if !errors.Is(failure.cause, errDownloadUnserved) {
		t.Fatalf("RecordFailure cause = %v, want the last source's error", failure.cause)
	}
}

func ensureWithNoSource(t *testing.T) {
	r := newEnsureRig(newWorld(t))
	if err := r.ensure(t.Context()); !errors.Is(err, ErrNoSource) {
		t.Fatalf("Ensure = %v, want ErrNoSource", err)
	}
	if len(r.store.claims) != 0 || len(r.store.failures) != 0 {
		t.Fatalf("claims = %d, failures = %d, want none", len(r.store.claims), len(r.store.failures))
	}
}

func ensureOutOfTime(t *testing.T) {
	// In a bubble the deadline passes as soon as the read is blocked.
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t).addEmbedded(0)
		r := newEnsureRig(w)
		r.index.block = true
		ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
		defer cancel()
		if err := r.ensure(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Ensure = %v, want the deadline error", err)
		}
		if len(r.store.completes) != 0 || len(r.store.failures) != 1 {
			t.Fatalf("completes = %d, failures = %d, want 0 and 1: the failure is written after the build's context ended", len(r.store.completes), len(r.store.failures))
		}
		if failure := r.store.failures[0]; failure.src.Chosen != nil || !slices.Equal(failure.src.Skipped, []SourceRef{embeddedSourceRef(w)}) {
			t.Fatalf("RecordFailure got %+v, want no chosen source and the embedded track skipped", failure.src)
		}
	})
}

func ensureOversizedSidecar(t *testing.T) {
	w := sidecarWorld(t)
	// One byte over the 16 MiB a sidecar may be, whatever the constant holds.
	if err := os.Truncate(w.sidecar, 16<<20+1); err != nil {
		t.Fatal(err)
	}
	r := newEnsureRig(w)
	if err := r.ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.store.completes) != 0 || len(r.store.failures) != 1 || !errors.Is(r.store.failures[0].cause, errSidecarTooLarge) {
		t.Fatalf("completes = %d, failures = %+v, want 0 and one failure caused by errSidecarTooLarge", len(r.store.completes), r.store.failures)
	}
}

// TestPictureBuildsLeaveRoomForText: pictures take far longer than text, so
// however many wait, a file with text is built at once, and one picture build
// runs at a time.
func TestPictureBuildsLeaveRoomForText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &holdingEnsurer{started: make(chan int, 9), finished: make(chan struct{}, 9), release: make(chan struct{}), calls: map[int]int{}}
		root, stop := context.WithCancel(context.Background())
		defer stop()
		q := NewNodeQueue(root, h)
		for id := 1; id <= 5; id++ {
			if err := q.Enqueue(&models.MediaFile{ID: id}, "en", true); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		if keys, _ := h.builds(1); keys != 1 {
			t.Fatalf("%d picture builds run at once, want 1", keys)
		}
		if err := q.Enqueue(&models.MediaFile{ID: 6}, "en", false); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if _, text := h.builds(6); text != 1 {
			t.Fatal("a file with text waits for pictures")
		}
		close(h.release)
		synctest.Wait()
	})
}
