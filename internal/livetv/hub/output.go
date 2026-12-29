package hub

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A channel is packaged in up to two outputs from one upstream: the one every
// client plays, and the H.265 video as it came for players that take it. Each
// starts when a viewer needs it, has a goroutine, a packager and a start of its
// own, and stops when its last viewer is gone. What happens to one never
// reaches the viewers of the other. Only the upstream, its end and the claim
// are shared (run).

// output is one output of an ingest while it runs. Every field but the
// immutable ones is guarded by Hub.mu.
type output struct {
	kind   livetv.Output
	cancel context.CancelFunc
	// deadline is when its start has taken too long.
	deadline time.Time
	// check, when set, asks whether the account of the viewer it starts for
	// may convert, before anything is claimed.
	check func(context.Context) error

	viewers map[string]struct{}
	// starter is the session it was started for, "" once that left before it
	// was charged for a transcode. charged is set once somebody pays, until
	// nobody watches.
	starter string
	charged bool
	// admit is an output started for viewers who were watching another: the
	// admitter picks who pays, as for a running output planned again.
	admit bool
	// releasedFirst reports that its start ended the starter's old channel to
	// make room for a conversion.
	releasedFirst bool

	// info is what the plan was made from.
	info      livetv.StreamInfo
	plan      livetv.RenditionPlan
	rendition livetv.Rendition
	replans   []time.Time
	// replanned wakes the goroutine for a stream that came back changed.
	replanned chan struct{}
	health    outputHealth

	idle  *time.Timer
	ended bool
	// started is closed once the start finished, well or not. Those who waited
	// on one that failed find why in ingest.refused.
	started     chan struct{}
	startClosed bool
	// opened is closed once a player that takes parts of segments can begin,
	// and with started at the latest.
	opened     chan struct{}
	openClosed bool
	// done is closed once its packager is gone.
	done chan struct{}
}

// viewer is one session on an ingest.
type viewer struct {
	who  watcher
	caps livetv.ClientCapabilities
	// check is JoinRequest.MayTranscode.
	check func(context.Context) error
	// replace is the session its join replaces, "" once it was answered.
	replace  string
	answered bool
	// quick is a player that takes parts of segments.
	quick bool
	on    *output // nil until the stream is known, and for a direct viewer
	// direct is a viewer who reads the ring over a connection of their own. The
	// ingest runs for them as for any other, and no output does.
	direct bool
	// given is the stream that a direct viewer's reader last began with. A reader
	// sets it, without h.mu.
	given atomic.Pointer[livetv.StreamInfo]
	// reading is its reader. The next one ends it, and so does the session's end.
	reading livetv.RingReader
	// moved is closed when it is taken off an output whose start it waits for,
	// and made anew.
	moved chan struct{}
}

// parting is a session that an ending output or ingest had.
type parting struct {
	id string
	in *ingest
	on *output
	// direct is one that was given the stream as it came: this one (given), read
	// by its last reader, which knows its player's buffer.
	direct  bool
	given   livetv.StreamInfo
	reading livetv.RingReader
	// started is false for one whose join still waits on the start.
	started bool
	reason  livetv.EndReason
}

// farewell is the sessions of one end, to be told once h.mu is let go.
type farewell struct {
	ids    []string
	reason livetv.EndReason
}

// wants is the output a player is given of a stream: the H.265 as it came when
// the player said it takes it, in that range, size and rate, and the common one
// otherwise, with why when there is a copy. bitrate is what that was last
// measured at, 0 when never.
func (h *Hub) wants(info livetv.StreamInfo, caps livetv.ClientCapabilities, bitrate int64) (kind livetv.Output, why string) {
	plan, ok := h.cfg.Parts.Planner.PlanHEVC(info)
	switch {
	case !ok:
	case !slices.Contains(caps.VideoCodecs, livetv.VideoHEVC):
		why = livetv.NotDeclared
	case info.DynamicRange != "" && !slices.Contains(caps.DynamicRanges, info.DynamicRange):
		why = livetv.NotHDR
	case (caps.MaxWidth > 0 && plan.Width > caps.MaxWidth) || (caps.MaxHeight > 0 && plan.Height > caps.MaxHeight):
		why = livetv.NotThatLarge
	case caps.MaxBitrate > 0 && bitrate > caps.MaxBitrate:
		why = livetv.NotThatFast
	default:
		return livetv.OutputHEVC, ""
	}
	return livetv.OutputCommon, why
}

func (h *Hub) wantsLocked(in *ingest, v *viewer) livetv.Output {
	kind, _ := h.wants(in.latest, v.caps, h.known[in.channelID].hevcBitrate)
	if o := in.outputs[kind]; kind == livetv.OutputHEVC && (o == nil || o.ended) && h.hevcRestLocked(in.channelID, in.source) != nil {
		return livetv.OutputCommon
	}
	return kind
}

// hevcRestLocked is the rest of a channel's H.265 copy after it failed, nil when
// there is none. Until it is over its viewers are given the common output.
func (h *Hub) hevcRestLocked(channelID string, source livetv.Source) *CooldownError {
	return h.restOfLocked(restKey{channelID, livetv.OutputHEVC}, source)
}

func (h *Hub) restOfLocked(key restKey, source livetv.Source) *CooldownError {
	c := h.cooldowns[key]
	if now := h.cfg.Now(); c != nil && !restLifted(c, source) && now.Before(c.until) {
		return &CooldownError{Until: c.until, After: c.until.Sub(now), Reason: c.reason}
	}
	return nil
}

// settleLocked gives a session what it is to play, by the stream as it is now: the
// stream itself where its player takes that, or else an output.
func (h *Hub) settleLocked(in *ingest, id string) error {
	v := in.viewers[id]
	if fitsDirect(in, v) {
		v.direct = true
		v.given.Store(new(in.latest))
		// The channel plays, whether or not it is packaged for others.
		in.startClosed = true
		h.idleLocked(in)
		return nil
	}
	return h.moveLocked(in, id, h.wantsLocked(in, v))
}

// moveLocked puts a session on an output of its ingest, starting the output
// when it does not run. It is refused while that output rests.
func (h *Hub) moveLocked(in *ingest, id string, kind livetv.Output) error {
	v := in.viewers[id]
	o := in.outputs[kind]
	if o == nil || o.ended {
		if err := h.coolingLocked(restKey{in.channelID, kind}, in.source, in.latest); err != nil {
			return err
		}
		o = h.startOutputLocked(in, kind, id, v)
	}
	if v.on == o {
		return nil
	}
	if v.on != nil {
		v.on.quit(id)
		close(v.moved)
		v.moved = make(chan struct{})
	}
	v.on = o
	o.viewers[id] = struct{}{}
	if o.idle != nil {
		o.idle.Stop()
		o.idle = nil
	}
	h.idleLocked(in)
	h.settleChargeLocked(in, o)
	return nil
}

// startOutputLocked starts an output for a session.
func (h *Hub) startOutputLocked(in *ingest, kind livetv.Output, id string, v *viewer) *output {
	ctx, cancel := context.WithCancel(in.life)
	o := &output{kind: kind, cancel: cancel, deadline: time.Now().Add(h.cfg.StartTimeout), viewers: map[string]struct{}{},
		replanned: make(chan struct{}, 1), started: make(chan struct{}), opened: make(chan struct{}), done: make(chan struct{})}
	if !in.placed {
		// For those who waited for the stream, which took some of their time.
		o.deadline = in.claimedAt.Add(h.cfg.StartTimeout)
	} else {
		o.check = v.check
	}
	if v.answered {
		o.admit = true
	} else {
		o.starter = id
	}
	// One of its kind that still stops converts until then.
	var before <-chan struct{}
	if last := in.outputs[kind]; last != nil {
		before = last.done
	}
	in.outputs[kind] = o
	in.packaging.Add(1)
	go h.runOutput(ctx, in, o, before)
	return o
}

// quit takes a session off the output. A starter that leaves before it was
// charged passes the charge to the next to be answered.
func (o *output) quit(id string) {
	delete(o.viewers, id)
	if len(o.viewers) == 0 {
		// Nobody pays for a transcode nobody watches: whoever is next does.
		o.charged, o.starter = false, ""
	}
	if id == o.starter && !o.charged {
		o.starter = ""
	}
}

// settleChargeLocked has the admitter find who pays for a conversion that
// nobody is charged for, and nobody who joins will be: its starter left before
// it was answered, and only viewers who were watching already are on it. One
// that no account may pay for ends for them.
func (h *Hub) settleChargeLocked(in *ingest, o *output) {
	if in.ended || o.ended || in.encoder != o || !o.startClosed || o.charged || len(o.viewers) == 0 {
		return
	}
	for id := range o.viewers {
		if !in.viewers[id].answered {
			return // the next to be answered is charged
		}
	}
	o.charged = true
	in.packaging.Add(1)
	go func() {
		defer in.packaging.Done()
		h.findPayer(in.life, in, o)
	}()
}

// findPayer has the account of one of a conversion's viewers charged for it.
// When none may be, the output ends for all of them: a transcode nobody may
// start does not run on because its starter was quick to leave. Those who join
// while the others are asked are asked in turn. With no viewer left, the next to
// join is the one to pay.
func (h *Hub) findPayer(ctx context.Context, in *ingest, o *output) {
	admit := h.admitter.Load()
	if admit == nil {
		return
	}
	for asked := map[string]bool{}; ; {
		h.mu.Lock()
		if in.ended || o.ended {
			h.mu.Unlock()
			return
		}
		if len(o.viewers) == 0 {
			o.charged, o.starter = false, ""
			h.mu.Unlock()
			return
		}
		viewers := o.unaskedLocked(asked)
		if len(viewers) == 0 {
			ended := h.endOutputViewersLocked(in, o, livetv.EndIngestEnded)
			h.mu.Unlock()
			h.capacity.Poke()
			h.tell(context.WithoutCancel(ctx), ended)
			return
		}
		h.mu.Unlock()
		if (*admit)(ctx, viewers) == nil {
			return
		}
	}
}

// unaskedLocked are the output's viewers who are not in asked, in order, and
// adds them to it.
func (o *output) unaskedLocked(asked map[string]bool) []string {
	var out []string
	for id := range o.viewers {
		if !asked[id] {
			asked[id] = true
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// idleLocked gives each output that nobody watches, on an ingest that somebody
// does, the grace period before it stops. One still starting stops at once.
func (h *Hub) idleLocked(in *ingest) {
	if in.ended || len(in.viewers) == 0 {
		return // the ingest's own grace period, or its end
	}
	for _, o := range in.outputs {
		switch {
		case o.ended || len(o.viewers) > 0 || o.idle != nil:
		case !o.startClosed:
			h.endOutputLocked(in, o, nil)
		default:
			o.idle = time.AfterFunc(h.cfg.Grace, func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				o.idle = nil
				if len(o.viewers) == 0 && len(in.viewers) > 0 {
					h.endOutputLocked(in, o, nil)
				}
			})
		}
	}
}

// regroupLocked moves the viewers of an output whom the stream, as it is now,
// puts on the other. Those it is refused are ended, and answered here. epochs is
// how many the output's rendition served.
func (h *Hub) regroupLocked(in *ingest, o *output, epochs int) *farewell {
	var refused []parting
	for _, id := range slices.Sorted(maps.Keys(o.viewers)) {
		v := in.viewers[id]
		kind := h.wantsLocked(in, v)
		if kind == o.kind {
			continue
		}
		if err := h.moveLocked(in, id, kind); err != nil {
			if v.answered {
				refused = append(refused, parting{id: id, in: in, on: o, started: true})
			} else {
				in.refused[id] = err
			}
			h.detachLocked(id)
			continue
		}
		if next := v.on; next.health.replanned == nil && next.health.replans == 0 && o.rendition != nil {
			next.health.replanned = &livetv.Replan{From: livetv.MethodOf(o.plan), Reason: livetv.ReplanStreamChanged, At: time.Now()}
			next.health.replans, next.health.pastEpochs = 1, o.health.pastEpochs+epochs
			if why := h.cfg.Parts.Planner.CopyUnsafeReason(in.latest); why != "" {
				next.health.replanned.Reason, next.health.replanned.Value = livetv.ReasonCopyUnsafe, why
			}
		}
	}
	return h.partLocked(refused, livetv.EndIngestEnded)
}

// endOutputLocked ends one output and takes its viewers off the ingest. An
// output that had not started fails its start with startErr
// (livetv.ErrUpstreamUnavailable when nil).
func (h *Hub) endOutputLocked(in *ingest, o *output, startErr error) []parting {
	if o.ended {
		return nil
	}
	o.ended = true
	o.cancel()
	if o.idle != nil {
		o.idle.Stop()
		o.idle = nil
	}
	if startErr == nil {
		startErr = livetv.ErrUpstreamUnavailable
	}
	left := make([]parting, 0, len(o.viewers))
	for _, id := range slices.Sorted(maps.Keys(o.viewers)) {
		// One who was watching the other output is told of this one's failed
		// start as of any end: no request of theirs waits for it.
		started := o.startClosed || in.viewers[id].answered
		left = append(left, parting{id: id, in: in, on: o, started: started})
		if !started {
			in.refused[id] = startErr
		}
		delete(in.viewers, id)
		delete(h.sessions, id)
	}
	clear(o.viewers)
	o.startedLocked()
	if !slices.ContainsFunc(slices.Collect(maps.Values(in.outputs)), func(o *output) bool { return !o.ended }) {
		// The channel may go on for direct viewers: the next output joins it.
		in.packaged = true
	}
	return left
}

// openedLocked lets the players that take parts begin, and startedLocked
// everybody.
func (o *output) openedLocked() {
	if !o.openClosed {
		o.openClosed = true
		close(o.opened)
	}
}

// reopenLocked has who joins from now on wait for a part again: the rendition that
// had one was given up before the channel was ready.
func (o *output) reopenLocked() {
	if o.openClosed && !o.startClosed {
		o.opened, o.openClosed = make(chan struct{}), false
	}
}

// watchedLocked reports whether somebody was let in on an output already, which a
// player that takes parts is before the channel is ready.
func (h *Hub) watchedLocked(in *ingest, o *output) bool {
	for id := range o.viewers {
		if v := in.viewers[id]; v != nil && v.answered {
			return true
		}
	}
	return false
}

func (o *output) startedLocked() {
	o.openedLocked()
	if !o.startClosed {
		o.startClosed = true
		close(o.started)
	}
}

// begunLocked reports whether a viewer of an output has nothing to wait for any
// more. One whose player takes no more than so many bits a second is not given the
// H.265 copy before it is known how many that has: what it had the last time can differ.
func (h *Hub) begunLocked(in *ingest, v *viewer, o *output) bool {
	if o.startClosed || !v.quick || !o.openClosed {
		return o.startClosed
	}
	return v.answered || o.kind != livetv.OutputHEVC || v.caps.MaxBitrate == 0
}

// dropLocked ends an output, and its ingest too when nobody watches another.
func (h *Hub) dropLocked(in *ingest, o *output, startErr error) []parting {
	if o.ended {
		return nil
	}
	if len(in.viewers) > len(o.viewers) {
		return h.endOutputLocked(in, o, startErr)
	}
	return h.endLocked(in, startErr)
}

// partLocked keeps what sessions had, and why it ended, until they are told: a
// heartbeat can see the decision before that.
func (h *Hub) partLocked(left []parting, reason livetv.EndReason) *farewell {
	if len(left) == 0 {
		return nil
	}
	out := &farewell{reason: reason}
	for _, p := range left {
		p.reason = reason
		h.notifying[p.id] = p
		out.ids = append(out.ids, p.id)
	}
	slices.Sort(out.ids)
	return out
}

// endOutputViewersLocked ends an output for a reason its viewers are told.
func (h *Hub) endOutputViewersLocked(in *ingest, o *output, reason livetv.EndReason) *farewell {
	if o.ended {
		return nil
	}
	if len(in.viewers) == len(o.viewers) {
		return h.endViewersLocked(in, reason)
	}
	return h.partLocked(told(h.endOutputLocked(in, o, startErrorOf(reason, h.closed)), reason), reason)
}

// runOutput is an output's life: plan, package, and watch until it ends.
func (h *Hub) runOutput(ctx context.Context, in *ingest, o *output, before <-chan struct{}) {
	defer in.packaging.Done()
	r := &runner{h: h, in: in, o: o, parts: h.cfg.Parts}
	defer r.finish()
	if before != nil {
		// Also when nobody wants this one any more: the next waits only for
		// this one, and has to wait for all before it.
		<-before
	}
	if ctx.Err() == nil && r.start(ctx) {
		r.watch(ctx)
	}
}

// finish is the end of every output: its packager stops, and only then it no
// longer counts as its ingest's conversion.
func (r *runner) finish() {
	h, in, o := r.h, r.in, r.o
	o.cancel()
	r.stop()
	h.mu.Lock()
	if in.encoder == o && !in.ended {
		in.encoder = nil
	}
	h.mu.Unlock()
	close(o.done)
	h.capacity.Poke()
}

// stop stops the packager, and notes the last epoch it served.
func (r *runner) stop() {
	if r.rendition == nil {
		return
	}
	stopping, stopped := context.WithTimeout(context.Background(), stopTimeout)
	defer stopped()
	_ = r.rendition.Stop(stopping)
	r.h.rememberGap(r.in, r.o.kind, r.rendition)
	r.h.mu.Lock()
	r.in.lastEpoch[r.o.kind] = max(r.in.lastEpoch[r.o.kind], r.rendition.Epoch())
	r.h.mu.Unlock()
}

// errOutputLeft ends an output whose viewers all moved to the other.
var errOutputLeft = errors.New("hub: every viewer moved to the channel's other output")
