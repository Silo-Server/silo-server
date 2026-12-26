package worker

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hls"
)

var (
	_ livetv.Rendition         = (*remote)(nil)
	_ livetv.RenditionReporter = (*remote)(nil)
)

type remote struct {
	link   endpoint
	path   string
	job    Started
	plan   livetv.RenditionPlan
	ingest string
	began  time.Time
	// inLeft is set when the job took a place vacated gave.
	inLeft bool
	// lost is set when the worker gave the job up by itself.
	lost        atomic.Bool
	state       atomic.Pointer[Progress]
	ready, done chan struct{}
	cancel      context.CancelFunc
	failure     atomic.Pointer[error]
}

func newRemote(link endpoint, job Started, req livetv.PackageRequest, cancel context.CancelFunc) *remote {
	r := &remote{link: link, job: job, path: "/live/" + job.ID, plan: req.Plan, ingest: req.IngestID, began: time.Now(), ready: make(chan struct{}), done: make(chan struct{}), cancel: cancel}
	r.state.Store(&Progress{})
	return r
}

func (r *remote) ID() string                   { return r.job.ID }
func (r *remote) Plan() livetv.RenditionPlan   { return r.plan }
func (r *remote) Inventory() livetv.Inventory  { return r.state.Load().Inventory }
func (r *remote) Epoch() int64                 { return r.state.Load().Epoch }
func (r *remote) Master() []byte               { return r.state.Load().Master }
func (r *remote) Ready() <-chan struct{}       { return r.ready }
func (r *remote) Done() <-chan struct{}        { return r.done }
func (r *remote) RepeatingClip() bool          { return r.state.Load().Repeating }
func (r *remote) Stats() livetv.RenditionStats { return r.state.Load().Stats }
func (r *remote) Decision() livetv.Decision    { return r.job.Decision }
func (r *remote) Err() error {
	if e := r.failure.Load(); e != nil {
		return *e
	}
	return nil
}

func (r *remote) Stop(ctx context.Context) error {
	r.cancel()
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *remote) run(ctx context.Context, p *Router, req livetv.PackageRequest) {
	err := r.pump(ctx, p, req)
	if ctx.Err() == nil && err != nil {
		r.failure.Store(&err)
	}
	r.cancel()
	// Always stop the worker, even after the owner has canceled the ingest.
	// A lost DELETE is bounded by the worker's input lease.
	stop, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	_ = r.link.json(stop, http.MethodDelete, r.path, nil, nil)
	select {
	case <-r.ready:
	default:
		close(r.ready)
	}
}

func (r *remote) pump(ctx context.Context, p *Router, req livetv.PackageRequest) error {
	reader := req.Input()
	defer func() { reader.Close() }()
	var pending []byte
	buf := make([]byte, 0, BatchBytes)
	for seq := uint64(0); ; seq++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Bound both latency and size. A quiet source still renews the job and
		// learns about a new epoch or a process failure.
		until, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		buf = buf[:0]
		for len(buf) < BatchBytes && until.Err() == nil {
			if len(pending) == 0 {
				block, err := reader.Next(until)
				if errors.Is(err, context.DeadlineExceeded) {
					break
				}
				if errors.Is(err, livetv.ErrRingLapped) {
					// The node took the stream more slowly than it came. As for a
					// packager here, it goes on from the newest start, and the
					// worker's begins a new run there.
					reader.Close()
					reader = req.Input()
					continue
				}
				if err != nil {
					cancel()
					return livetv.ErrPackagerFailed
				}
				pending = block
			}
			n := min(len(pending), BatchBytes-len(buf))
			buf = append(buf, pending[:n]...)
			pending = pending[n:]
		}
		cancel()
		st, err := r.deliver(ctx, seq, p.budget(ctx), buf)
		if err != nil {
			r.lost.Store(ctx.Err() == nil)
			return err
		}
		prev := r.state.Load()
		if st.Epoch < prev.Epoch || (st.Epoch > 0 && st.Epoch <= req.AfterEpoch) || st.Epoch > max(req.AfterEpoch, prev.Epoch)+100 {
			return livetv.ErrPackagerFailed
		}
		r.state.Store(st)
		if st.End != "" {
			return st.reason(p.Planner, req.Info)
		}
		if prev.Ready && !st.Ready {
			return livetv.ErrPackagerFailed
		}
		if st.Ready && !prev.Ready {
			close(r.ready)
		}
	}
}

func (st *Progress) reason(planner *hls.Planner, info livetv.StreamInfo) error {
	var err error
	switch st.End {
	case Changed:
		err = livetv.ErrStreamChanged
		if st.Change == nil {
			planner.UnsafeBecause(info, st.UnsafeReason)
		} else if a := st.Change; a.AudioCoreProfile != "" && a.AudioProfile == "" {
			planner.AudioSeen(info, a.AudioCoreProfile, a.AudioSampleRate, a.AudioChannels)
		}
	case Unsupported:
		err = livetv.ErrUnsupportedSource
	case Full:
		return livetv.ErrScratchFull
	case Repeating:
		return errors.Join(livetv.ErrRepeatingClip, livetv.ErrPackagerFailed)
	case TooSlow:
		if st.MadeRoom {
			return livetv.ErrConversionMadeRoom
		}
		return livetv.ErrConversionTooSlow
	default:
		return livetv.ErrPackagerFailed
	}
	if st.Change != nil {
		change := *st.Change
		change.ChannelID, change.LocatorVersion = info.ChannelID, info.LocatorVersion
		return &livetv.StreamChangeError{Info: change, Cause: err}
	}
	return err
}
