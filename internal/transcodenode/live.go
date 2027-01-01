package transcodenode

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hls"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/worker"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// The API renews this lease with ordered batches, even during a source
// reconnect. A viewer fetching old segments cannot keep an orphan job alive.
const liveInputLease = 15 * time.Second

type liveJobs struct {
	mu       sync.Mutex
	jobs     map[string]*liveJob
	packager *hls.Packager
	scratch  *hls.Scratch
	planner  *hls.Planner
	budget   atomic.Int64
	cancel   context.CancelFunc
	swept    chan struct{}
}

type liveJob struct {
	scratch   *hls.Scratch
	planner   *hls.Planner
	info      livetv.StreamInfo
	timer     *time.Timer
	rendition livetv.Rendition
	ring      livetv.Ring
	cancel    context.CancelFunc
	released  chan struct{}
	mu        sync.Mutex
	next      uint64
	expires   time.Time
	// epoch is the last one that had a whole segment, which is what the server is told
	// of. One that has parts alone can begin again, and the server ends a rendition whose
	// epoch goes back.
	epoch atomic.Int64
}

// Initialize lazily so an unavailable live volume cannot block library
// playback. The reload gate excludes shutdown while a job is being started.
func (s *Server) livePackager(budget int64) (*hls.Packager, error) {
	l := &s.live
	l.mu.Lock()
	defer l.mu.Unlock()
	l.budget.Store(budget)
	if l.packager != nil {
		return l.packager, nil
	}
	scratch := hls.NewScratch(hls.DefaultScratchRoot(s.transcodeDir), func(context.Context) int64 { return l.budget.Load() }, nil)
	if err := scratch.WipeOrphans(); err != nil {
		_ = scratch.Close()
		return nil, err
	}
	l.jobs = make(map[string]*liveJob)
	l.scratch = scratch
	l.planner = hls.NewPlanner()
	l.packager = hls.NewPackager(hls.Config{
		Scratch: scratch, Planner: l.planner,
		FFmpegPath: func() string { return playback.ResolveFFmpegPath(s.watcher.Config().Playback.FFmpegPath) },
		Encoder: func(ctx context.Context) (hls.Encoder, func()) {
			cfg := s.watcher.Config().Playback
			return hls.ResolveEncoder(ctx, s.jobHWAccel(cfg.HWAccel, false), cfg.HWDevice, playback.ResolveFFmpegPath(cfg.FFmpegPath))
		},
		ToneMap: func(ctx context.Context, dynamicRange string) string {
			return hls.ResolveToneMap(ctx, dynamicRange, playback.ResolveFFmpegPath(s.watcher.Config().Playback.FFmpegPath))
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = cancel
	l.swept = make(chan struct{})
	go func(done chan struct{}) {
		defer close(done)
		scratch.RunSweeper(ctx, livetv.SegmentSeconds*time.Second)
	}(l.swept)
	return l.packager, nil
}

func (s *Server) handleLiveStart(w http.ResponseWriter, r *http.Request) {
	finish := s.trackInFlight()
	defer finish()
	var in worker.StartRequest
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Window < 0 || in.Window > tv.MaxTimeshiftWindowSeconds*time.Second ||
		in.Budget < tv.MinScratchBytes || in.Budget > tv.MaxScratchBytes || in.AfterEpoch < 0 || in.AfterEpoch > 1<<40 ||
		(in.Plan.VideoCodec != "h264" && (in.Plan.VideoCodec != livetv.VideoHEVC || !in.Plan.VideoCopy)) {
		http.Error(w, "invalid live rendition", http.StatusBadRequest)
		return
	}
	s.reloadMu.RLock()
	defer s.reloadMu.RUnlock()
	if s.shuttingDown || s.watcher == nil || s.watcher.Config() == nil || s.draining() || !s.gpu.beginWork() {
		http.Error(w, "worker unavailable", http.StatusServiceUnavailable)
		return
	}
	defer s.gpu.endWork()
	kind := nodepool.StreamJobKind(in.Plan.Transcodes(), in.Plan.AudioCodec != "" && !in.Plan.AudioCopy)
	slot, ok := s.admitJob(kind)
	if !ok {
		writeAtCapacity(w)
		return
	}
	defer slot.release()
	packager, err := s.livePackager(in.Budget)
	if err != nil {
		http.Error(w, "live storage unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &liveJob{scratch: s.live.scratch, planner: s.live.planner, info: in.Info, ring: hub.NewRing(), cancel: cancel, released: make(chan struct{})}
	rendition, err := packager.Start(ctx, livetv.PackageRequest{IngestID: in.IngestID, Plan: in.Plan, Info: in.Info, Window: in.Window, AfterEpoch: in.AfterEpoch, Gap: in.Gap, Input: job.ring.Reader})
	if err != nil {
		cancel()
		job.ring.Close()
		if errors.Is(err, livetv.ErrTooLargeToConvert) {
			writeLiveJSON(w, worker.Started{HEVC: true, TooLarge: true})
			return
		}
		http.Error(w, "live packaging unavailable", http.StatusServiceUnavailable)
		return
	}
	job.rendition = rendition
	job.expires = time.Now().Add(liveInputLease)
	s.countJob(slot, kind)
	s.live.mu.Lock()
	job.timer = time.AfterFunc(liveInputLease, func() { s.live.expire(job) })
	s.live.jobs[rendition.ID()] = job
	s.live.mu.Unlock()
	go func() {
		<-rendition.Done()
		job.ring.Close()
		s.endJob(kind)
		close(job.released)
	}()

	decision, _, _ := livetv.ReportOf(rendition)
	writeLiveJSON(w, worker.Started{ID: rendition.ID(), Decision: decision, HEVC: true})
}

func writeLiveJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		return
	}
}

func (l *liveJobs) expire(j *liveJob) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.expires.IsZero() {
		return
	}
	if left := time.Until(j.expires); left > 0 {
		j.timer.Reset(left)
		return
	}
	l.remove(j)
}

// remove holds the job mutex. The job stays addressable after FFmpeg ends
// until the owner reads its terminal status and stops it, or its lease expires.
func (l *liveJobs) remove(j *liveJob) {
	j.expires = time.Time{}
	j.timer.Stop()
	j.cancel()
	l.mu.Lock()
	if l.jobs[j.rendition.ID()] == j {
		delete(l.jobs, j.rendition.ID())
	}
	l.mu.Unlock()
}

func (l *liveJobs) lookup(r *http.Request) *liveJob {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.jobs[chi.URLParam(r, "job_id")]
}

func (s *Server) handleLiveStop(w http.ResponseWriter, r *http.Request) {
	if j := s.live.lookup(r); j != nil {
		j.mu.Lock()
		s.live.remove(j)
		j.mu.Unlock()
		select {
		case <-j.released:
		case <-r.Context().Done():
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// Called under the reload gate. A force reload may create a new packager
// on the next request. No viewer can acquire the old job after removal.
func (l *liveJobs) close(ctx context.Context) error {
	l.mu.Lock()
	if l.packager == nil {
		l.mu.Unlock()
		return nil
	}
	jobs, p, scratch, done := l.jobs, l.packager, l.scratch, l.swept
	l.jobs, l.packager = nil, nil
	l.cancel()
	l.mu.Unlock()
	for _, j := range jobs {
		j.mu.Lock()
		j.expires = time.Time{}
		j.timer.Stop()
		j.cancel()
		j.mu.Unlock()
	}
	if err := p.Close(ctx); err != nil {
		return err
	}
	for _, j := range jobs {
		select {
		case <-j.released:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case <-done:
		return scratch.Close()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) handleLiveFeed(w http.ResponseWriter, r *http.Request) {
	j := s.live.lookup(r)
	if j == nil {
		w.WriteHeader(http.StatusGone)
		return
	}
	q := r.URL.Query()
	seq, e1 := strconv.ParseUint(q.Get("seq"), 10, 64)
	budget, e2 := strconv.ParseInt(q.Get("budget"), 10, 64)
	data, err := io.ReadAll(io.LimitReader(r.Body, worker.BatchBytes+1))
	if e1 != nil || e2 != nil || budget < tv.MinScratchBytes || budget > tv.MaxScratchBytes || err != nil || len(data) > worker.BatchBytes {
		http.Error(w, "invalid live batch", http.StatusBadRequest)
		return
	}
	j.mu.Lock()
	if j.next != seq || !time.Now().Before(j.expires) {
		j.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		return
	}
	err = j.ring.WriteBlocks(data)
	if err != nil && !errors.Is(err, io.ErrClosedPipe) {
		j.mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	j.next++
	j.expires = time.Now().Add(liveInputLease)
	s.live.budget.Store(budget)
	j.mu.Unlock()
	writeLiveJSON(w, j.progress())
}

func (j *liveJob) progress() worker.Progress {
	r := j.rendition
	// Before the rest: what the server hears of a channel that is ready is what it was
	// ready with, or newer.
	ready := false
	select {
	case <-r.Ready():
		ready = true
	default:
	}
	_, stats, _ := livetv.ReportOf(r)
	st := worker.Progress{Ready: ready, Stats: stats, Master: r.Master(), Inventory: r.Inventory(), Repeating: r.RepeatingClip(), Usage: j.scratch.Usage()}
	if len(st.Master) > 0 {
		j.epoch.Store(r.Epoch())
	}
	st.Epoch = j.epoch.Load()
	select {
	case <-r.Done():
	default:
		return st
	}
	err := r.Err()
	switch {
	case errors.Is(err, livetv.ErrStreamChanged):
		st.End = worker.Changed
		st.UnsafeReason = j.planner.CopyUnsafeReason(j.info)
	case errors.Is(err, livetv.ErrConversionTooSlow):
		st.End, st.MadeRoom = worker.TooSlow, errors.Is(err, livetv.ErrConversionMadeRoom)
	case errors.Is(err, livetv.ErrUnsupportedSource):
		st.End = worker.Unsupported
	case errors.Is(err, livetv.ErrScratchFull):
		st.End = worker.Full
	case errors.Is(err, livetv.ErrRepeatingClip):
		st.End = worker.Repeating
	default:
		st.End = worker.Failed
	}
	if change, ok := errors.AsType[*livetv.StreamChangeError](err); ok {
		st.Change = &change.Info
	}
	return st
}

func (s *Server) liveMedia(w http.ResponseWriter, r *http.Request) (livetv.Rendition, int64) {
	epoch, err := strconv.ParseInt(r.URL.Query().Get("epoch"), 10, 64)
	if err != nil || epoch < 1 {
		w.WriteHeader(http.StatusBadRequest)
		return nil, 0
	}
	j := s.live.lookup(r)
	if j == nil {
		w.WriteHeader(http.StatusGone)
		return nil, 0
	}
	return j.rendition, epoch
}

func liveMediaFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, livetv.ErrEpochRetired), errors.Is(err, livetv.ErrIngestEnded):
		w.WriteHeader(http.StatusGone)
	case errors.Is(err, livetv.ErrNotFound):
		w.WriteHeader(http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

func (s *Server) handleLivePlaylist(w http.ResponseWriter, r *http.Request) {
	rendition, epoch := s.liveMedia(w, r)
	if rendition == nil {
		return
	}
	window, err := strconv.ParseInt(r.URL.Query().Get("window"), 10, 64)
	if err != nil || window < 0 || time.Duration(window) > tv.MaxTimeshiftWindowSeconds*time.Second {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	playlist, err := rendition.Playlist(r.Context(), epoch, time.Duration(window))
	if err != nil {
		liveMediaFailure(w, err)
		return
	}
	writeLiveJSON(w, playlist)
}

func (s *Server) handleLiveSegment(w http.ResponseWriter, r *http.Request) {
	rendition, epoch := s.liveMedia(w, r)
	if rendition == nil {
		return
	}
	name := r.URL.Query().Get("name")
	seg, err := rendition.OpenSegment(r.Context(), epoch, name)
	if err != nil {
		liveMediaFailure(w, err)
		return
	}
	defer func() { _ = seg.Close() }()
	w.Header().Set("Content-Type", livetv.SegmentContentType(name))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", time.Time{}, seg)
}
