package hub

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// An ingest's goroutine, which has its feed and its end, and an output's, which
// has its plan and its rendition, as livetv.Hub describes them.

// stopTimeout bounds how long an ending ingest waits for its rendition to
// stop.
const stopTimeout = 10 * time.Second

// feedRun is an ingest's feed goroutine as run sees it.
type feedRun struct {
	done     chan error
	returned bool
}

// wait waits for the feed to return, if it has not been seen to, and
// answers what it returned then.
func (f *feedRun) wait() error {
	if f.returned {
		return nil
	}
	f.returned = true
	return <-f.done
}

// run is an ingest's life: its feed, and the outputs once the stream is known,
// until it ends. It is the only code that gives the ingest's claim back.
func (h *Hub) run(ctx context.Context, in *ingest, target livetv.FeedTarget) {
	defer h.running.Done()
	feed := &feedRun{done: make(chan error, 1)}
	ready := make(chan struct{}, 1)
	meter := newByteMeter()
	h.mu.Lock()
	in.health.meter = meter
	h.mu.Unlock()
	feeder := h.cfg.Parts.Feeder
	go func() {
		feed.done <- feeder.Feed(ctx, target, meterWriter{BlockWriter: in.ring, meter: meter}, func(state livetv.FeedState, info livetv.StreamInfo) {
			h.feedState(in, state, info, ready)
		})
	}()
	defer func() { h.finish(in, feed) }()
	timeout := time.NewTimer(h.cfg.StartTimeout)
	defer timeout.Stop()
	select {
	case <-ready:
	case err := <-feed.done:
		feed.returned = true
		h.feedFailed(in, err)
		return
	case <-timeout.C:
		h.feedFailed(in, nil)
		return
	case <-ctx.Done():
		h.feedFailed(in, nil)
		return
	}
	h.place(in)
	select {
	case err := <-feed.done:
		feed.returned = true
		if ctx.Err() == nil {
			h.feedFailed(in, err)
		}
	case <-ctx.Done():
	}
}

// place gives every viewer who waited for the stream their output. The one who
// opened the channel comes first, and pays for a conversion.
func (h *Hub) place(in *ingest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if in.ended {
		return
	}
	h.rememberLocked(in)
	ids := slices.Sorted(maps.Keys(in.viewers))
	if i := slices.Index(ids, in.opener); i > 0 {
		ids = slices.Insert(slices.Delete(ids, i, i+1), 0, in.opener)
	}
	for _, id := range ids {
		if err := h.settleLocked(in, id); err != nil {
			in.refused[id] = err
			h.detachLocked(id)
		}
	}
	in.placed = true
	if len(in.outputs) == 0 {
		// Whoever needs a packager later begins at live, as one who joins does.
		in.packaged = true
	}
	switch {
	case len(in.viewers) > 0:
	case len(in.refused) > 0:
		h.endLocked(in, nil)
	default:
		// Every viewer that waited gave up: nobody is watching.
		in.startClosed = true
		h.startGraceLocked(in)
	}
	close(in.known)
}

// feedFailed ends an ingest whose feed has ended for good, with err or because
// it took too long. Those who were watching are told, and those who wait on a
// start are answered why.
func (h *Hub) feedFailed(in *ingest, err error) {
	reason := livetv.EndUpstreamLost
	if errors.Is(err, livetv.ErrUnsupportedSource) {
		reason = livetv.EndUnsupported
	}
	h.mu.Lock()
	if errors.Is(err, livetv.ErrStreamUnreadable) && !in.placed && !in.stopped && !in.outranked {
		h.failedLocked(restKey{in.channelID, wholeChannel}, in.sourceID, livetv.RestPackagerFailed, in.source.Revision)
	}
	ended := h.partLocked(watching(h.endLocked(in, cmp.Or(err, livetv.ErrUpstreamUnavailable))), reason)
	logs := h.takeLogsLocked()
	h.mu.Unlock()
	writeLogs(logs)
	h.tell(context.Background(), ended)
}

// runner is one output's goroutine.
type runner struct {
	h     *Hub
	in    *ingest
	o     *output
	parts *livetv.Parts
	// rendition is the current one, begun at began.
	rendition livetv.Rendition
	began     time.Time
	// observed is the program this runner is planning or just learned
	// about. A later redial must not change which locator it can mark.
	observed livetv.StreamInfo
}

// feedState receives the feed's state changes. The ready signal is only a
// wakeup. The first plan and every replan read the latest facts under mu.
func (h *Hub) feedState(in *ingest, state livetv.FeedState, info livetv.StreamInfo, ready chan<- struct{}) {
	info.ChannelID = in.channelID
	switch state {
	case livetv.FeedReconnecting:
		if ring, ok := in.ring.(*Ring); ok {
			ring.resetStart()
		}
		h.setReconnecting(in, true, info)
		h.endUnwatched(in)
	case livetv.FeedReady:
		h.setReconnecting(in, false, info)
		h.endMisfits(in)
		wake(ready)
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, o := range in.outputs {
			if o.ended || !o.startClosed {
				continue
			}
			if plan, err := h.planOf(o.kind, info); err != nil || plan != o.plan {
				wake(o.replanned)
			}
		}
	}
}

func wake(c chan<- struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// planOf is the plan of one output of a stream. A stream that has no H.265 a
// copy may pass is errOutputLeft for that output.
func (h *Hub) planOf(kind livetv.Output, info livetv.StreamInfo) (livetv.RenditionPlan, error) {
	if kind != livetv.OutputHEVC {
		return h.cfg.Parts.Planner.Plan(info)
	}
	plan, ok := h.cfg.Parts.Planner.PlanHEVC(info)
	if !ok {
		return plan, errOutputLeft
	}
	return plan, nil
}

// renditionError incorporates a change observed inside one open stream.
// A newer FeedReady takes precedence over an old reader's final report.
func (r *runner) renditionError() error {
	err := r.rendition.Err()
	change, ok := errors.AsType[*livetv.StreamChangeError](err)
	if !ok {
		return err
	}
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	if r.in.latest != r.o.info {
		return livetv.ErrStreamChanged
	}
	r.in.setLatestLocked(change.Info)
	r.observed = change.Info
	return err
}

// start plans, starts the packager, and waits for the rendition to be Ready,
// all within the output's deadline. A rendition whose stream changed before it
// was ready is planned again. It reports whether the output started; when it did
// not, every waiting viewer has been answered why, or has moved to the other
// output.
func (r *runner) start(ctx context.Context) bool {
	h, in, o := r.h, r.in, r.o
	fail := func(err error) bool {
		reason := livetv.EndIngestEnded
		if errors.Is(err, livetv.ErrUnsupportedSource) {
			reason = livetv.EndUnsupported
		}
		h.mu.Lock()
		ended := h.partLocked(watching(h.dropLocked(in, o, err)), reason)
		h.mu.Unlock()
		h.tell(context.Background(), ended)
		return false
	}
	timeout := time.NewTimer(time.Until(o.deadline))
	defer timeout.Stop()
	for {
		switch err := r.startRendition(ctx, timeout.C); {
		case errors.Is(err, errOutputLeft):
			return false
		case err != nil:
			return fail(r.startError(err))
		}
		var opened <-chan struct{}
		if quick, ok := r.rendition.(livetv.QuickRendition); ok {
			opened = quick.Opened()
		}
		for ready := false; !ready; {
			select {
			case <-opened:
				opened = nil
				h.mu.Lock()
				if !o.ended && r.rendition.Err() == nil {
					o.openedLocked()
				}
				h.mu.Unlock()
			case <-r.rendition.Ready():
				ready = true
			case <-timeout.C:
				return fail(r.timedOut())
			case <-ctx.Done():
				return fail(livetv.ErrUpstreamUnavailable)
			}
		}
		// Ready also closes for a rendition that ended first.
		if err := r.renditionError(); err != nil {
			if errors.Is(err, livetv.ErrStreamChanged) && r.replanAllowed() {
				h.mu.Lock()
				o.reopenLocked()
				h.mu.Unlock()
				continue
			}
			return fail(r.startError(err))
		}
		_, stats, measured := livetv.ReportOf(r.rendition)
		h.mu.Lock()
		if o.ended {
			h.mu.Unlock()
			return false
		}
		// None is said by a worker from before a burst was measured too.
		if measured && stats.OutputBitrate > 0 && o.kind == livetv.OutputHEVC {
			h.rememberRateLocked(in, stats.OutputBitrate)
		}
		in.startClosed, in.packaged = true, true
		o.startedLocked()
		if len(in.viewers) == 0 && in.grace == nil {
			// Every viewer that waited gave up: nobody is watching.
			h.startGraceLocked(in)
		}
		h.idleLocked(in)
		h.settleChargeLocked(in, o)
		h.mu.Unlock()
		h.capacity.Poke()
		return true
	}
}

// timedOut is what the viewers of a start whose rendition never became
// ready are answered: unreachable, and a repeating clip, which rests the
// channel, when the rendition's clock looks like one. A copied clip whose
// every seam restarts the packager before it has written the segments a
// start waits for times out so.
func (r *runner) timedOut() error {
	if r.rendition != nil && r.rendition.RepeatingClip() {
		return r.startError(livetv.ErrRepeatingClip)
	}
	return livetv.ErrUpstreamUnavailable
}

// startError is what the viewers waiting on a start are answered for why it
// failed: a stream the server cannot play is unsupported (and the channel
// is marked so that the next start does not dial it), a packager that
// failed, a source that sent nothing to play, a scratch space that is full or a
// worker that was lost is a 503 to retry, and a limit is itself.
func (r *runner) startError(err error) error {
	switch {
	case errors.Is(err, livetv.ErrTooLargeToConvert):
		return err
	case errors.Is(err, livetv.ErrConversionTooSlow):
		// No time is left to try a smaller picture. The next start does.
		r.makesLess()
		if until := r.failed(livetv.RestTooSlow); !until.IsZero() {
			return &CooldownError{Until: until, After: until.Sub(r.h.cfg.Now()), Reason: livetv.RestTooSlow}
		}
		return err
	case errors.Is(err, livetv.ErrUnsupportedSource):
		r.mark(err)
		return livetv.ErrUnsupportedSource
	case errors.Is(err, livetv.ErrRepeatingClip):
		// A source that sends a clip in a loop: the channel rests, and its
		// viewers are told why and for how long.
		if until := r.failed(livetv.RestRepeatingClip); !until.IsZero() {
			return &CooldownError{Until: until, After: until.Sub(r.h.cfg.Now()), Reason: livetv.RestRepeatingClip}
		}
		return livetv.ErrRepeatingClip
	case errors.Is(err, livetv.ErrPackagerFailed), errors.Is(err, livetv.ErrStreamChanged), errors.Is(err, livetv.ErrStreamUnreadable):
		// A packager that failed, a stream past the replan limit, or none
		// that can be played: the channel rests (cooldown.go).
		r.failed(livetv.RestPackagerFailed)
		return livetv.ErrUpstreamUnavailable
	case errors.Is(err, livetv.ErrScratchFull), errors.Is(err, livetv.ErrNotAvailable):
		return livetv.ErrUpstreamUnavailable
	}
	return err
}

// makesLess tells the planner that the rendition was too slow, and reports
// whether the next is planned smaller.
func (r *runner) makesLess() bool {
	r.h.mu.Lock()
	info, plan := r.o.info, r.o.plan
	r.h.mu.Unlock()
	return r.h.cfg.Parts.Planner.TooSlow(info, plan)
}

// failed records that the channel failed, and why: its next starts are
// refused for a while. An ingest that an administrator stopped, or that ended for
// a stream that ranks above it, failed at nothing.
func (r *runner) failed(reason livetv.RestReason) time.Time {
	r.h.mu.Lock()
	if r.in.stopped || r.in.outranked {
		r.h.mu.Unlock()
		return time.Time{}
	}
	until := r.h.failedLocked(restKey{r.in.channelID, r.o.kind}, r.in.sourceID, reason, r.in.source.Revision)
	logs := r.h.takeLogsLocked()
	r.h.mu.Unlock()
	writeLogs(logs)
	return until
}

// mark records that the channel cannot be played (Parts.Playability), with
// the codecs the stream carried. One that only this server cannot convert is
// not marked: a player that takes it as it is plays it.
func (r *runner) mark(err error) {
	if r.parts.Playability == nil || livetv.ConversionRefused(err) {
		return
	}
	info := r.observed
	ctx, cancel := context.WithTimeout(context.Background(), markTimeout)
	defer cancel()
	mark := livetv.Unplayable{Reason: livetv.UnsupportedSource, VideoCodec: info.VideoCodec, AudioCodec: info.AudioCodec, Since: time.Now()}
	if store, ok := r.parts.Playability.(interface {
		MarkUnplayableIf(context.Context, string, livetv.Unplayable, time.Time) error
	}); ok {
		_ = store.MarkUnplayableIf(ctx, r.in.channelID, mark, info.LocatorVersion)
		return
	}
	_ = r.parts.Playability.MarkUnplayable(ctx, r.in.channelID, mark)
}

const markTimeout = 5 * time.Second

// Replans: a stream that changes beyond its plan more often than this in
// replanWindow ends its ingest, rather than restart its packager for ever.
const (
	maxReplans   = 3
	replanWindow = time.Minute
)

func (r *runner) replanAllowed() bool {
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	now := time.Now()
	kept := r.o.replans[:0]
	for _, at := range r.o.replans {
		if now.Sub(at) < replanWindow {
			kept = append(kept, at)
		}
	}
	r.o.replans = append(kept, now)
	return len(r.o.replans) <= maxReplans
}

// startRendition plans the feed's latest stream and starts a rendition of it,
// stopping the one that ran. A plan that newly transcodes is admitted first
// (takeSlot). Viewers whom the stream puts on the other output go there before
// that; with none left it is errOutputLeft. The rendition runs under ctx, the
// output's own context, never a request's.
func (r *runner) startRendition(ctx context.Context, timeout <-chan time.Time) error {
	h, in, o := r.h, r.in, r.o
	replaced := r.rendition
	r.stop()
	previousEpochs := epochsOf(replaced)
	h.mu.Lock()
	refused := h.regroupLocked(in, o, previousEpochs)
	left := o.rendition != nil || o.kind == livetv.OutputHEVC
	if left = left && len(o.viewers) == 0 && len(in.viewers) > 0; left {
		h.endOutputLocked(in, o, nil)
	}
	info, holds, previous, running := in.latest, in.encoder == o, o.plan, o.startClosed || o.admit || h.watchedLocked(in, o)
	opening := !in.packaged && (in.info == (livetv.StreamInfo{}) || info == in.info)
	h.mu.Unlock()
	h.tell(context.Background(), refused)
	if left {
		return errOutputLeft
	}
	r.observed = info
	plan, err := h.planOf(o.kind, info)
	h.mu.Lock()
	if errors.Is(err, errOutputLeft) {
		h.endOutputLocked(in, o, nil) // nobody was watching it either
	}
	if err == nil {
		h.rememberLocked(in)
	}
	h.mu.Unlock()
	if err != nil {
		return err
	}
	switch {
	case plan.Transcodes():
		if err := h.mayConvert(ctx, info, plan); err != nil {
			return err
		}
		if holds {
			break
		}
		if err := r.takeSlot(ctx, running); err != nil {
			return err
		}
	case holds:
		h.mu.Lock()
		in.encoder, o.charged = nil, false
		h.mu.Unlock()
	}
	r.began = time.Now()
	h.mu.Lock()
	after, starting := o.kind.EpochsAfter(in.lastEpoch[o.kind]), !o.startClosed
	h.mu.Unlock()
	h.recallGaps(ctx, in.channelID)
	gap := h.knownGap(in, o.kind)
	if starting && (time.Until(o.deadline) < h.cfg.StartTimeout/2 || h.hasFixedDelay(ctx, in.channelID)) {
		// The start has no time left to wait for more to begin on, or an
		// administrator set where it begins, and the sessions see to that.
		gap = 0
	}
	rendition, err := r.startPackager(ctx, livetv.PackageRequest{AfterEpoch: after, IngestID: in.id, Plan: plan, Info: info, Input: r.input(opening),
		Window: in.window, Gap: gap}, timeout)
	if errors.Is(err, livetv.ErrTooLargeToConvert) {
		h.rememberTooLarge(in)
	}
	if err != nil {
		return err
	}
	r.rendition = rendition
	var replanned *livetv.Replan
	if replaced != nil {
		replanned = replanOf(previous, replaced, rendition, time.Now())
	}
	h.mu.Lock()
	in.info = info
	o.info, o.plan, o.rendition = info, plan, rendition
	if replaced != nil {
		o.noteReplanLocked(replanned, previousEpochs)
	}
	h.mu.Unlock()
	return nil
}

// startPackager starts the packager. When there is no place for another
// conversion, only it can tell, and whose end would make one: a conversion that
// can go does (freeTranscodeLocked), and it is asked again, within the start's
// timeout.
func (r *runner) startPackager(ctx context.Context, req livetv.PackageRequest, timeout <-chan time.Time) (livetv.Rendition, error) {
	for round := 0; ; round++ {
		rendition, err := r.parts.Packager.Start(ctx, req)
		full, ok := errors.AsType[*livetv.FullError](err)
		if !ok || round > maxClaimRounds {
			return rendition, err
		}
		r.h.mu.Lock()
		var freeing <-chan struct{}
		if !r.o.ended {
			freeing = r.h.freeTranscodeLocked(r.in, r.o, full.Frees)
		}
		released := r.h.takeReleasedLocked()
		r.h.mu.Unlock()
		r.h.tell(ctx, released...)
		if freeing == nil {
			return nil, err
		}
		select {
		case <-freeing:
		case <-timeout:
			return nil, err
		case <-ctx.Done():
			return nil, err
		}
	}
}

// takeSlot makes an output that converted nothing its ingest's conversion.
// Viewers who are watching already are charged for it first, by the admitter;
// for one who is joining, the session service does that once the rendition is
// ready, and is only asked here, when another output of the channel runs already.
func (r *runner) takeSlot(ctx context.Context, running bool) error {
	h, o := r.h, r.o
	if admit := h.admitter.Load(); running && admit != nil {
		if err := h.admitReplan(ctx, o, *admit); err != nil {
			return err
		}
	} else if !running && o.check != nil {
		if err := o.check(ctx); err != nil {
			return err
		}
	}
	// A copy can run for hours before it needs a transcode.
	if h.cfg.TranscodeCapacity != nil && h.cfg.TranscodeCapacity() <= 0 {
		return &livetv.LimitError{Scope: livetv.LimitConversionOff}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case o.ended:
		return livetv.ErrIngestEnded
	case !h.ownsLeaseLocked():
		return livetv.ErrCoordination
	}
	r.in.encoder = o
	// One that runs was charged by the admitter, not by the next to join.
	o.charged = o.charged || running
	return nil
}

// input gives a rendition's packager its readers. One that opens the channel,
// alone or beside that of the other output, reads all the source gave when it was
// dialed, also when it is planned again for the same stream, as a copy that was
// refused is: its first viewer has that much more ahead of them. A packager that
// begins again goes on from the newest start, since what came before was seen.
func (r *runner) input(opening bool) func() livetv.RingReader {
	ring, ok := r.in.ring.(*Ring)
	if !ok || !opening {
		return r.in.ring.Reader
	}
	var began atomic.Bool
	return func() livetv.RingReader {
		if began.Swap(true) {
			return ring.Reader()
		}
		return ring.OpeningReader()
	}
}

// admitReplan has one of the viewers of an output that is planned again as a
// transcode charged for it. Those who join while the others are asked are asked
// in turn; the last refusal is answered once all were.
func (h *Hub) admitReplan(ctx context.Context, o *output, admit TranscodeAdmitter) error {
	for asked, refused := map[string]bool{}, error(nil); ; {
		h.mu.Lock()
		viewers := o.unaskedLocked(asked)
		h.mu.Unlock()
		if len(viewers) == 0 && refused != nil {
			return refused
		}
		if refused = admit(ctx, viewers); refused == nil {
			return nil
		}
	}
}

// watch follows a started output until it ends, and does what the contract
// says for each way a rendition ends by itself: a stream that changed is
// planned again on the same ingest and ring, and the sessions stay, and so is a
// conversion that is too slow while a smaller picture is left to try; one the
// server cannot play ends its sessions as unsupported and marks the
// channel; a packager that failed or a full scratch space ends them as
// ingest_ended.
func (r *runner) watch(ctx context.Context) {
	h, in, o := r.h, r.in, r.o
	check := time.NewTicker(h.cfg.EpochCheck)
	defer check.Stop()
	var count epochs
	count.tooMany(r.rendition, r.began, h.cfg.MaxEpochsPerHour, r.redialsSince)
	for {
		var reason livetv.EndReason
		select {
		case <-check.C:
			h.epochChecks.Add(1)
			// A stream whose packager restarts slowly enough to stay under
			// its own budget would cycle for ever: past MaxEpochsPerHour the
			// ingest ends as a packager failure.
			if count.tooMany(r.rendition, r.began, h.cfg.MaxEpochsPerHour, r.redialsSince) {
				reason = r.cycled()
			}
		case <-r.rendition.Done():
			reason = r.ended(ctx, r.renditionError())
		case <-o.replanned:
			// The rendition may already have ended for this same change.
			h.mu.Lock()
			stale := in.latest == o.info
			h.mu.Unlock()
			if !stale {
				reason = r.ended(ctx, livetv.ErrStreamChanged)
			}
		case <-ctx.Done():
			return
		}
		if reason == "" {
			continue
		}
		h.mu.Lock()
		ended := h.endOutputViewersLocked(in, o, reason)
		h.mu.Unlock()
		h.tell(context.Background(), ended)
		return
	}
}

// ended handles a rendition that ended by itself with err, and answers why
// the output ends, or "" when it goes on with a new rendition or has none left
// to tell.
func (r *runner) ended(ctx context.Context, err error) livetv.EndReason {
	// One that made room for another goes on smaller with its next start only.
	smaller := errors.Is(err, livetv.ErrConversionTooSlow) && r.makesLess() && !errors.Is(err, livetv.ErrConversionMadeRoom)
	switch {
	case ctx.Err() != nil:
		return ""
	case err == nil:
		// The packager accepts a clean stop only on shutdown.
		return livetv.EndServerStopped
	case errors.Is(err, livetv.ErrStreamChanged), smaller:
		if !r.replanAllowed() {
			if smaller {
				r.failed(livetv.RestTooSlow)
			} else {
				r.failed(livetv.RestPackagerFailed)
			}
			return livetv.EndIngestEnded
		}
		timeout := time.NewTimer(r.h.cfg.StartTimeout)
		defer timeout.Stop()
		switch err := r.startRendition(ctx, timeout.C); {
		case errors.Is(err, errOutputLeft):
			return "" // its context has ended
		case errors.Is(err, livetv.ErrUnsupportedSource):
			r.mark(err)
			return livetv.EndUnsupported
		case err != nil:
			return livetv.EndIngestEnded
		}
		r.h.capacity.Poke()
		return ""
	case errors.Is(err, livetv.ErrConversionTooSlow):
		// The next start is refused with the reason.
		r.failed(livetv.RestTooSlow)
	case errors.Is(err, livetv.ErrUnsupportedSource):
		r.mark(err)
		return livetv.EndUnsupported
	case errors.Is(err, livetv.ErrRepeatingClip):
		r.failed(livetv.RestRepeatingClip)
		return livetv.EndRepeatingClip
	case errors.Is(err, livetv.ErrPackagerFailed):
		r.failed(livetv.RestPackagerFailed)
	}
	return livetv.EndIngestEnded
}

// cycled ends a stream whose packager restarted too often over the hour:
// the channel rests, and its viewers are told its source sends a repeating
// clip when the rendition's clock looks like one.
func (r *runner) cycled() livetv.EndReason {
	if r.rendition.RepeatingClip() {
		r.failed(livetv.RestRepeatingClip)
		return livetv.EndRepeatingClip
	}
	r.failed(livetv.RestPackagerFailed)
	return livetv.EndIngestEnded
}

// epochs counts the restarts of a rendition's packager over the last hour.
type epochs struct {
	rendition livetv.Rendition
	since     time.Time
	last      int64
	at        []time.Time
}

// tooMany reports that the current rendition's packager restarted more than
// limit times in the last hour that no redial of the feed explains: a
// redialed upstream comes back on another clock, and the packager rightly
// begins again for it, as often as the source drops (the feeder bounds
// that). A rendition planned again starts its count over, from began:
// restarts it made before it was first counted count, and so do the redials
// that explain them. A restart need not begin an epoch, so the rendition's
// own count is read where it keeps one.
func (e *epochs) tooMany(rendition livetv.Rendition, began time.Time, limit int, redialsSince func(time.Time) int) bool {
	now := time.Now()
	current := rendition.Epoch()
	_, stats, counted := livetv.ReportOf(rendition)
	if counted {
		current = int64(stats.Epochs)
	}
	if e.rendition != rendition {
		// The packager numbers a rendition planned again on from the last
		// epoch the one before served, and those of a copy begin far on: its
		// first is not a restart.
		first := int64(1)
		if !counted {
			first = rendition.Plan().Output().EpochsAfter(0) + 1
			if e.rendition != nil {
				first = e.rendition.Epoch() + 1
			}
		}
		e.rendition, e.since, e.last, e.at = rendition, began, first, nil
	}
	for ; e.last < current; e.last++ {
		e.at = append(e.at, now)
	}
	for len(e.at) > 0 && now.Sub(e.at[0]) > time.Hour {
		e.at = e.at[1:]
	}
	if len(e.at) <= limit {
		return false
	}
	from := now.Add(-time.Hour)
	if e.since.After(from) {
		from = e.since
	}
	return len(e.at)-redialsSince(from) > limit
}

// redialsSince is how many times the feed redialed since at (at most an
// hour ago).
func (r *runner) redialsSince(at time.Time) int {
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	n := 0
	for _, t := range r.in.redials {
		if !t.Before(at) {
			n++
		}
	}
	return n
}

// finish is the end of every ingest: the feed has returned, so its
// connection is closed; then its outputs stop, the ring closes, and the claim
// is given back, once.
func (h *Hub) finish(in *ingest, feed *feedRun) {
	in.cancel()
	// What a feed that failed returned was read where it mattered; here
	// only its return is waited for. Its upstream connection is closed: a
	// claim of the source waiting for that goes on, while the packagers
	// stop.
	_ = feed.wait()
	h.mu.Lock()
	in.connClosed = true
	h.mu.Unlock()
	close(in.feedClosed)
	in.packaging.Wait()
	in.ring.Close()
	_ = h.cfg.Owners.Release(context.Background(), in.channelID, in.id)
	h.mu.Lock()
	delete(h.ending, in.id)
	h.mu.Unlock()
	close(in.done)
	h.capacity.Poke()
}

// endUnwatched ends a started ingest nobody watches whose upstream
// dropped: it does not redial for nobody, which, on an account that allows
// fewer streams than its source's limit, would drop a channel somebody
// watches.
func (h *Hub) endUnwatched(in *ingest) {
	h.mu.Lock()
	ended := !in.ended && in.openLocked() && len(in.viewers) == 0
	if ended {
		h.endLocked(in, nil)
	}
	logs := h.takeLogsLocked()
	h.mu.Unlock()
	writeLogs(logs)
	if ended {
		h.capacity.Poke()
	}
}

// setReconnecting records the feed's state and what it said of its stream.
func (h *Hub) setReconnecting(in *ingest, reconnecting bool, info livetv.StreamInfo) {
	h.mu.Lock()
	defer h.mu.Unlock()
	in.reconnecting = reconnecting
	in.noteFeedLocked(reconnecting, time.Now())
	if reconnecting {
		now := time.Now()
		in.redials = append(slices.DeleteFunc(in.redials, func(at time.Time) bool { return now.Sub(at) > time.Hour }), now)
	} else {
		in.setLatestLocked(info)
	}
}

// setLatestLocked keeps what the stream was last found to be.
func (in *ingest) setLatestLocked(info livetv.StreamInfo) {
	in.latest = info
	in.found.Store(&info)
}
