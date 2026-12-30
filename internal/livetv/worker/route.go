package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hls"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
)

// Router runs at the hub, once per shared rendition. The API still owns
// viewer authorization, source connections, and the public media endpoints.
type Router struct {
	Local *hls.Packager
	*hls.Scratch
	Planner  *hls.Planner
	Nodes    *nodepool.Planner
	Keys     nodeauth.Keyring
	Playback func() config.PlaybackConfig
	Budget   func(context.Context) int64

	mu     sync.Mutex
	active map[*remote]struct{}
	// left are the jobs of this router that ended on each worker since its last
	// health report, by address (vacated).
	left map[string][]departure
	// starting counts the jobs being started in places vacated gave, by address.
	starting map[string]int
}

// departure is a job that ended on a worker: when, and whether the worker's last
// health report still counts it.
type departure struct {
	at      time.Time
	counted bool
}

// budgetTimeout bounds a read of the budget, which is a setting's: a database
// connection that hangs must not hold the input of every worker.
const budgetTimeout = 2 * time.Second

func (p *Router) budget(ctx context.Context) int64 {
	ctx, cancel := context.WithTimeout(ctx, budgetTimeout)
	defer cancel()
	return p.Budget(ctx)
}

// ended notes that a job of this router is over.
func (p *Router) ended(job *remote) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.active, job)
	url := job.link.url
	node, ok := p.Nodes.TranscodeNodeByURL(url)
	if !ok {
		delete(p.left, url)
		return
	}
	p.dropReportedLocked(node, url)
	if p.left == nil {
		p.left = map[string][]departure{}
	}
	// A report made after the worker lost the job did not count it. When that was
	// is not known, so its place is free with the next report.
	counted := !job.lost.Load() && reported(node, job.began)
	p.left[url] = append(p.left[url], departure{at: time.Now(), counted: counted})
}

// dropReportedLocked forgets the jobs that ended on a worker before its last
// health report.
func (p *Router) dropReportedLocked(node *nodepool.Node, url string) {
	left := slices.DeleteFunc(p.left[url], func(was departure) bool { return reported(node, was.at) })
	if len(left) == 0 {
		delete(p.left, url)
		return
	}
	p.left[url] = left
}

// open is the worker at url when it takes new work, a full one included, and
// nil when it does not.
func (p *Router) open(url string) *nodepool.Node {
	node, ok := p.Nodes.TranscodeNodeByURL(url)
	if !ok || !p.Nodes.TranscodeNodeHealthy(url) || node.Draining() {
		return nil
	}
	return node
}

// reported is whether a worker's last health report counts a job begun at from.
func reported(node *nodepool.Node, from time.Time) bool {
	return node.LastHealthCheck != nil && node.LastHealthCheck.After(from)
}

// roomLocked reports whether a worker is below its cap once so many more of its
// jobs end. Its last health report, up to half a minute old, is brought up to
// date with what this router began and ended there since, and with the places
// the node pool gave to others, as to a film.
func (p *Router) roomLocked(node *nodepool.Node, url string, ending int) bool {
	if node.MaxJobs == nil {
		return true
	}
	jobs := node.ActiveJobs
	for _, was := range p.left[url] {
		if was.counted {
			jobs--
		}
	}
	jobs = max(jobs, 0) + p.starting[url]
	own := map[string]bool{}
	for job := range p.active {
		if job.link.url == url && !reported(node, job.began) {
			own[job.ingest] = true
			jobs++
		}
	}
	jobs += p.Nodes.PendingJobs(node, func(ingest string) bool { return own[ingest] })
	return jobs-ending < *node.MaxJobs
}

// leftLocked counts the places jobs of this router left on a worker that its last
// health report still counts, less those vacated gave since. Any other place the
// node pool gives itself, and keeps account of.
func (p *Router) leftLocked(node *nodepool.Node, url string) int {
	places := -p.starting[url]
	for _, was := range p.left[url] {
		if was.counted {
			places++
		}
	}
	for job := range p.active {
		if job.link.url == url && job.inLeft && !reported(node, job.began) {
			places--
		}
	}
	return places
}

// vacated is a worker with a place for a conversion that the node pool does not
// know of, nil for none. The pool goes by a worker's last health report. But the
// hub ends a conversion to make room for the one that starts now. The place is
// held until settledLocked. The worker has the last word: it refuses what it has
// no place for.
func (p *Router) vacated(tried map[string]bool) *nodepool.Node {
	p.mu.Lock()
	defer p.mu.Unlock()
	for url := range p.left {
		node := p.open(url)
		if node == nil {
			delete(p.left, url)
			continue
		}
		p.dropReportedLocked(node, url)
		if !tried[url] && p.leftLocked(node, url) > 0 && p.roomLocked(node, url, 0) {
			if p.starting == nil {
				p.starting = map[string]int{}
			}
			p.starting[url]++
			return node
		}
	}
	return nil
}

// settledLocked gives back a place vacated held: the start came to a job, or to
// nothing.
func (p *Router) settledLocked(url string) {
	if p.starting[url]--; p.starting[url] <= 0 {
		delete(p.starting, url)
	}
}

// frees reports whether the end of a job leaves a place on its worker for a
// conversion that this router found none for: the worker takes new work, and was
// passed over only because it is at its cap.
func (p *Router) frees(job *remote) bool {
	url := job.link.url
	node := p.open(url)
	if node == nil || p.Nodes.TranscodeWorkAvailableWith(func(n *nodepool.Node) bool { return n.URL == node.URL }) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropReportedLocked(node, url)
	return p.roomLocked(node, url, 1)
}

func (p *Router) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	if req.Input == nil {
		return nil, livetv.ErrInvalid
	}
	// A worker's epochs are checked against where they were to begin.
	req.AfterEpoch = req.Plan.Output().EpochsAfter(req.AfterEpoch)
	cfg := p.Playback()
	kind := nodepool.StreamJobKind(req.Plan.Transcodes(), req.Plan.AudioCodec != "" && !req.Plan.AudioCopy)
	tried, tooSmall := map[string]bool{}, map[string]bool{}
	full := &livetv.FullError{Frees: func(r livetv.Rendition) bool {
		job, ok := r.(*remote)
		return ok && !tooSmall[job.link.url] && p.frees(job)
	}}
	// Bound remote attempts together, leaving time for the packager to fill
	// its first playlist within the hub's startup deadline.
	start, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	for {
		// A worker that is busy or away now may convert the channel later: then
		// it is not too large.
		later := false
		choice, err := noderouting.ResolveLive(p.Nodes, req.IngestID, cfg.Routing, kind, func(n *nodepool.Node) bool {
			later = later || !tooSmall[n.URL]
			return p.Keys != nil && !tried[n.URL] && start.Err() == nil
		})
		node, placed := choice.Plan.TranscodeNode, err == nil && choice.Selected()
		held := false // a place vacated gave
		if !placed && req.Plan.Transcodes() && start.Err() == nil {
			node = p.vacated(tried)
			held = node != nil
			placed = held
		}
		if !placed {
			if len(tooSmall) > 0 && !later {
				return nil, livetv.ErrTooLargeToConvert
			}
			if req.Plan.Transcodes() {
				return nil, full
			}
			return nil, &livetv.LimitError{Scope: livetv.LimitServer}
		}
		if node == nil {
			if p.Local == nil {
				return nil, livetv.ErrNotAvailable
			}
			r, err := p.Local.Start(ctx, req)
			if later && errors.Is(err, livetv.ErrTooLargeToConvert) {
				return nil, full
			}
			return r, err
		}
		release := func() { p.Nodes.ReleaseReservation(req.IngestID, choice.Plan.Reservation) }
		refused := func() {
			release()
			if held {
				p.mu.Lock()
				p.settledLocked(node.URL)
				p.mu.Unlock()
			}
		}
		link := endpoint{node.URL, p.Keys, p.Nodes}
		body, err := json.Marshal(StartRequest{IngestID: req.IngestID, Info: req.Info, Plan: req.Plan, AfterEpoch: req.AfterEpoch, Window: req.Window, Gap: req.Gap, Budget: p.budget(start)})
		if err != nil {
			refused()
			return nil, livetv.ErrInvalid
		}
		var job Started
		err = link.json(start, http.MethodPost, "/live/start", body, &job)
		started := err == nil && validID.MatchString(job.ID)
		if started && !job.HEVC && req.Info.VideoCodec == livetv.VideoHEVC {
			// Its lease would end the job too, but only after seconds of work.
			_ = link.json(start, http.MethodDelete, "/live/"+job.ID, nil, nil)
			started = false
		}
		if started {
			running, stop := context.WithCancel(ctx)
			r := newRemote(link, job, req, stop)
			r.inLeft = held
			p.mu.Lock()
			if p.active == nil {
				p.active = make(map[*remote]struct{})
			}
			p.active[r] = struct{}{}
			if held {
				p.settledLocked(node.URL)
			}
			p.mu.Unlock()
			go func() {
				r.run(running, p, req)
				release()
				p.ended(r)
				close(r.done)
			}()
			return r, nil
		}
		refused()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		tried[node.URL], tooSmall[node.URL] = true, err == nil && job.TooLarge
	}
}

// Usage combines the last reported totals once per worker, even if it
// packages several channels. Local and remote disks have independent budgets.
func (p *Router) Usage() livetv.ScratchUsage {
	var u livetv.ScratchUsage
	if p.Scratch != nil {
		u = p.Scratch.Usage()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]bool{}
	for r := range p.active {
		if seen[r.link.url] {
			continue
		}
		seen[r.link.url] = true
		st := r.state.Load().Usage
		u.Bytes += st.Bytes
		u.Epochs += st.Epochs
		u.BudgetBytes += st.BudgetBytes
	}
	return u
}
