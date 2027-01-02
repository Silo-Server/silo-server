package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Watchdog is how long a stream may send nothing before it is treated as
// dropped.
const Watchdog = 10 * time.Second

// How hard a feed may press a source, so that an account at its connection
// limit, or a provider that answers with a short clip and hangs up, is not
// redialed without end:
//
//   - one connection at a time, always;
//   - no two dials less than MinDialGap apart;
//   - a stream counts as recovered only once it has run StableAfter: until
//     then the redial schedule (livetv.RedialWaits, jittered) keeps climbing,
//     two steps at a time for a stream that died young, and RedialBudget
//     keeps running from the first drop;
//   - MaxShortLived streams in a row that each end before StableAfter end
//     the feed for good, as does RedialBudget spent;
//   - an open that ran out of its time, or a channel that answered a page or
//     something else that is not a channel, waits slowDownMin,
//     unless the feed ends because its video stays scrambled;
//   - a channel that has not run yet and whose source gives a definite
//     answer (it is not there, something else is, or its video is
//     scrambled) is tried twice more,
//     as firstRetries says, and then ends: a viewer waits on it, and some
//     sources answer so for a few seconds while they start a channel. A
//     retry the source has no redial left for is left out, as when a viewer
//     looks through many dead channels;
//   - a channel that has run ends the feed once two dials in a row are
//     scrambled, and is not marked;
//   - every dial keeps to its source's pacing (pacing.go): the source's few
//     redials, its pauses, and the settle after its last close.
//
// So a source that never holds a stream for StableAfter sees a few dials of a
// feed before the feed ends: MaxShortLived at most when its streams open and
// die, and eight when its opens fail. A viewer's next start begins a new feed.
const (
	MinDialGap    = 2 * time.Second
	StableAfter   = 30 * time.Second
	MaxShortLived = 5
)

// firstRetries is how long after a dial that got a definite answer to a
// first open the next one is: two and five seconds after the first.
var firstRetries = [...]time.Duration{MinDialGap, 3 * time.Second}

// Adapters is the adapter of each source kind: livetv.Adapters.
type Adapters map[tv.SourceKind]livetv.Adapter

func (a Adapters) Adapter(kind tv.SourceKind) (livetv.Adapter, bool) {
	adapter, ok := a[kind]
	return adapter, ok
}

// Feeder runs one channel's upstream: livetv.Feeder. It reads the source's
// config and the channel's address from the source store on every dial, so
// a refresh that replaced the address is picked up by the next redial.
type Feeder struct {
	// Store and Adapters are read on each dial; nil is a part not in the
	// build, and the feed fails with livetv.ErrNotAvailable.
	Store    func() livetv.SourceStore
	Adapters func() livetv.Adapters
	// Playability, when set and not nil, is where a channel the server
	// cannot play is marked at open, and read before a feed dials.
	Playability func() livetv.Playability

	budget        time.Duration
	watchdog      time.Duration
	minDialGap    time.Duration
	stableAfter   time.Duration
	maxShortLived int
	// logger takes the outage log; nil is slog.Default(). sources is the
	// state the log last wrote of each source, shared by every feed.
	logger  *slog.Logger
	sources *sourceStates
	// pacing is each source's pacing, shared by every feed (pacing.go);
	// jitter answers a number in [0, 1), rand's by default.
	pacing *sourcePacing
	jitter func() float64
}

var _ livetv.Feeder = (*Feeder)(nil)

func NewFeeder(store func() livetv.SourceStore, adapters func() livetv.Adapters) *Feeder {
	return &Feeder{Store: store, Adapters: adapters, budget: livetv.RedialBudget, watchdog: Watchdog,
		minDialGap: MinDialGap, stableAfter: StableAfter, maxShortLived: MaxShortLived, sources: newSourceStates(), pacing: newSourcePacing(),
		jitter: rand.Float64}
}

// VersionedLocators is livetv.SourceStore.
type VersionedLocators = livetv.SourceStore

// isPermanent reports an open failure that no redial cures: a channel the
// server cannot package, a refusal or a blocked address, or a channel or
// source that is gone.
func isPermanent(err error) bool {
	return errors.Is(err, livetv.ErrUnsupportedSource) || errors.Is(err, livetv.ErrUpstreamDenied) ||
		errors.Is(err, livetv.ErrNotFound) || errors.Is(err, livetv.ErrNotAvailable) || errors.Is(err, livetv.ErrInvalid)
}

// isDefinite reports an answer that more waiting is not likely to change:
// the source has no such stream, answers with a page or with something
// else that is not a channel, or sends scrambled video.
func isDefinite(err error) bool {
	if status, ok := asStatusError(err); ok && (status.code == http.StatusNotFound || status.code == http.StatusGone) {
		return true
	}
	return notAChannel(err) || errors.Is(err, errScrambled)
}

// notAChannel is a source that answered with something else in the channel's
// place, or with nothing for it: a page, a finished clip, a tuner's "no
// signal".
func notAChannel(err error) bool {
	return errors.Is(err, errDocument) || errors.Is(err, livetv.ErrStreamUnreadable)
}

// errDropped is a stream that ended, failed or went silent; errStalled is
// one that went silent for Watchdog.
var (
	errDropped = errors.New("ingest: stream dropped")
	errStalled = fmt.Errorf("%w: silent", errDropped)
)

// Feed is livetv.Feeder.Feed, under the bounds above. The first open's
// source limit is returned at once, so the hub can report it; after a
// stream has run, a limit (the device's tuners taken meanwhile by another
// application) is redialed like any other drop.
func (f *Feeder) Feed(ctx context.Context, target livetv.FeedTarget, w livetv.BlockWriter, notify func(livetv.FeedState, livetv.StreamInfo)) error {
	if notify == nil {
		notify = func(livetv.FeedState, livetv.StreamInfo) {}
	}
	notify(livetv.FeedStarting, livetv.StreamInfo{})
	outage := &outageLog{log: f.log(), target: target, sources: f.sources}
	end := func(err error) error {
		notify(livetv.FeedEnded, livetv.StreamInfo{})
		return err
	}
	// A channel found unplayable spends no connection to learn it again.
	if record := f.playability(); record != nil {
		if _, marked, err := record.Unplayable(ctx, target.ChannelID, time.Now()); err == nil && marked {
			return end(livetv.ErrUnsupportedSource)
		}
	}
	r := &feedRun{f: f, ctx: ctx, target: target, w: w, notify: notify, outage: outage, pacing: f.pacing, jitter: f.jitter,
		first: true, failingSince: time.Now()}
	r.feed = r.pacing.feedID()
	for {
		if stop, budgetSpent, why := r.pace(); stop {
			if budgetSpent {
				outage.gaveUp(ctx, outageReason(r.last))
				return end(r.spent())
			}
			return end(why)
		}
		r.first = false
		r.dialed = time.Now()
		outage.dialed()
		stream, version, err := r.open()
		var done bool
		switch {
		case ctx.Err() != nil:
			if stream != nil {
				_ = stream.Close()
			}
			// Without a stream too: the source may have begun to serve a
			// request that was given up, and learns of it a moment later.
			r.pacing.closed(target, r.feed, time.Now())
			return end(nil)
		case err == nil:
			done, err = r.streamed(stream, version)
		default:
			done, err = r.failed(err, version)
		}
		if !done {
			done, err = r.await()
		}
		if done {
			return end(err)
		}
	}
}

// feedRun is one feed's state between its dials.
type feedRun struct {
	f      *Feeder
	ctx    context.Context //nolint:containedctx // one feed's lifetime
	target livetv.FeedTarget
	w      livetv.BlockWriter
	notify func(livetv.FeedState, livetv.StreamInfo)
	outage *outageLog
	pacing *sourcePacing
	jitter func() float64
	feed   uint64

	ran, first bool
	// failingSince is when the source last stopped giving a stream that
	// held; attempt climbs the redial schedule and shortLived counts the
	// streams since then that ended before StableAfter. A stream that
	// holds StableAfter resets all three.
	failingSince        time.Time
	attempt, shortLived int
	last                error
	// refused counts the definite answers (isDefinite) to a first open.
	refused int
	// reserved is set while the next dial has its redial of the source.
	reserved bool
	dialed   time.Time
	// next is how long to wait before the next dial, by what the last did;
	// stopped is what to log of it, and flapped whether it was the second
	// stream in a row to die young.
	next    time.Duration
	stopped error
	flapped bool
}

func (r *feedRun) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-r.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// streamed runs a stream that opened until it ends, and says what to wait
// before the next dial. done is set, with the error to end with, when the
// feed ends.
func (r *feedRun) streamed(stream livetv.Stream, version time.Time) (done bool, err error) {
	f, ctx, target := r.f, r.ctx, r.target
	r.ran = true
	info := stream.Info()
	info.LocatorVersion = version
	r.notify(livetv.FeedReady, info)
	// Beside the stream, which does not wait for the database.
	cleared := make(chan struct{})
	go func() {
		defer close(cleared)
		f.clearUnplayable(ctx, target.ChannelID, info)
	}()
	defer func() { <-cleared }()
	up := time.Now()
	r.pacing.opened(target, r.feed, up)
	stopOutage := r.outage.opened(ctx, f.stableAfter, up)
	err = f.copy(ctx, stream, r.w)
	// One decision on whether the stream held, for the redial schedule and
	// the outage log alike: the log's timer may have fired just before the
	// feeder looked.
	held := stopOutage(time.Since(up) >= f.stableAfter)
	_ = stream.Close()
	r.pacing.closed(target, r.feed, time.Now())
	if held {
		// The source answered, whether the stream then dropped or its
		// viewer left: what was logged of it may be logged again.
		r.pacing.recovered(target)
	}
	if ctx.Err() != nil {
		return true, nil //nolint:nilerr // a context that ended ends the feed without an error
	}
	if !errors.Is(err, errDropped) {
		// The writer refused: the hub is done with this feed.
		return true, err
	}
	if _, ok := asStatusError(err); ok {
		// A segmented stream can be refused after it has opened.
		f.slowDown(ctx, r.pacing, r.outage, target, err, false)
		if isPermanent(err) {
			r.outage.gaveUp(ctx, outageReason(err))
			return true, r.paused(err)
		}
	}
	switch displaced, open := r.pacing.displaced(target, r.feed, up); {
	case r.staysScrambled(err):
		// However long it lasted: one scrambled all along can last too.
		r.outage.gaveUp(ctx, reasonUnsupported)
		return true, livetv.ErrUnsupportedSource
	case held:
		// A one-off drop: redial almost at once.
		r.failingSince, r.attempt, r.shortLived = time.Now(), 0, 0
		r.next = time.Duration(float64(redialAfterHeld) * (0.5 + r.jitter()))
	case r.shortLived+1 >= f.maxShortLived:
		r.outage.gaveUp(ctx, reasonShortLived)
		return true, livetv.ErrUpstreamUnavailable
	case displaced && !errors.Is(err, errScrambled):
		// Dropped for another channel of the source that opened since:
		// dialing straight back would drop that one in turn.
		r.shortLived++
		r.next = slowDownMin
		if r.pacing.displacedOnce(target, time.Now()) {
			f.log().WarnContext(ctx, "a live source dropped a stream when another of its channels opened; its account may allow fewer streams than the source's limit",
				r.outage.attrs("streams_open", open, "next_dial_seconds", int(r.next.Seconds()))...)
		}
	default:
		// A stream that died young: the schedule climbs twice as fast.
		r.shortLived++
		r.attempt += 2
		r.next = redialWait(r.attempt, r.jitter())
	}
	// What the stream did, for the log; spent answers it as
	// unavailable, or unsupported when it was scrambled.
	r.stopped, r.flapped, r.last = err, r.shortLived == 2, err
	r.notify(livetv.FeedReconnecting, livetv.StreamInfo{})
	return false, nil
}

// failed takes a failed open: the feed ends on what no redial cures, and
// otherwise waits by the schedule and the source's pacing.
func (r *feedRun) failed(err error, version time.Time) (done bool, end error) {
	f, ctx := r.f, r.ctx
	if r.staysScrambled(err) {
		r.outage.gaveUp(ctx, reasonUnsupported)
		return true, livetv.ErrUnsupportedSource
	}
	// A channel that has played is not judged by one scrambled dial.
	if isPermanent(err) && (!r.ran || !errors.Is(err, errScrambled)) {
		f.slowDown(ctx, r.pacing, r.outage, r.target, err, false)
		if errors.Is(err, livetv.ErrUnsupportedSource) {
			f.markUnplayable(ctx, r.target.ChannelID, version, err)
		}
		r.outage.gaveUp(ctx, outageReason(err))
		return true, r.paused(err)
	}
	_, limit := errors.AsType[*livetv.LimitError](err)
	// A start that finds every stream taken is told so, and slows the
	// source down without a line: it is no outage.
	f.slowDown(ctx, r.pacing, r.outage, r.target, err, limit && !r.ran)
	if limit && !r.ran {
		// Every stream the source serves is taken: the viewer is told, and
		// the source has not stopped answering.
		return true, err
	}
	r.stopped, r.flapped, r.last = err, false, err
	if !r.ran && isDefinite(err) {
		if r.refused == len(firstRetries) || !r.pacing.takeRedialAt(r.target, r.dialed.Add(firstRetries[r.refused])) {
			r.outage.gaveUp(ctx, outageReason(err))
			return true, r.spent()
		}
		r.next, r.reserved = time.Until(r.dialed.Add(firstRetries[r.refused])), true
		r.refused++
		return false, nil
	}
	r.next = redialWait(r.attempt, r.jitter())
	r.attempt++
	if errors.Is(err, errOpenBudget) || notAChannel(err) {
		// An open out of time, or a channel off the air: not soon.
		r.next = max(r.next, slowDownMin)
	}
	return false, nil
}

// staysScrambled reports a channel to refuse for now because its video is
// scrambled: at two dials in a row once it has played in this feed, or else at
// an open that ran out of its time. It is not marked, whatever the dials read:
// a tuner can need longer to be authorized again.
func (r *feedRun) staysScrambled(err error) bool {
	if !errors.Is(err, errScrambled) {
		return false
	}
	if r.ran {
		return errors.Is(r.last, errScrambled)
	}
	return errors.Is(err, errOpenBudget)
}

// await logs what the last dial did and waits until the next, within the
// budget and the source's pacing.
func (r *feedRun) await() (done bool, err error) {
	f, ctx := r.f, r.ctx
	if ctx.Err() != nil {
		// The hub ended the feed as its stream dropped (nobody watches
		// it): no outage to log.
		return true, nil //nolint:nilerr // a context that ended ends the feed without an error
	}
	wait := max(r.next, f.minDialGap-time.Since(r.dialed), r.pacing.settle(r.target, time.Now()))
	if slowed, _ := r.pacing.slowedFor(r.target, time.Now()); slowed > wait {
		wait = slowed
	}
	if r.stopped != nil {
		r.outage.stopped(ctx, r.stopped, wait)
		if r.flapped {
			r.outage.flapping(ctx, r.shortLived, wait)
		}
	}
	// The next dial would start past the budget: none does. Checked again
	// after the wait, which can end later than it was set for.
	if time.Since(r.failingSince)+wait >= f.budget {
		r.outage.gaveUp(ctx, outageReason(r.last))
		return true, r.spent()
	}
	if !r.sleep(wait) {
		return true, nil
	}
	if time.Since(r.failingSince) >= f.budget {
		r.outage.gaveUp(ctx, outageReason(r.last))
		return true, r.spent()
	}
	return false, nil
}

// pace waits for the source's pacing before a dial, checking it again
// after every wait: a pause of the source or of the channel, a redial of
// the source's (reserved once, for a redial that has none yet, and again
// after a pause), and the settle after the source's last close. A start
// while a pause longer than MinDialGap is under way answers at once with
// what the source said (stop, why) and dials nothing. It answers stop as
// well when the context ended, and budgetSpent when a wait would pass the
// feed's budget.
func (r *feedRun) pace() (stop, budgetSpent bool, why error) {
	f, target := r.f, r.target
	reserved := r.first || r.reserved
	r.reserved = false
	for {
		now := time.Now()
		var wait time.Duration
		if slowed, paused := r.pacing.slowedFor(target, now); slowed > 0 {
			if r.first && slowed > f.minDialGap {
				return true, false, paused
			}
			// A redial reserved before the pause is void: the feeds of the
			// source go back through its redials, in turn, once it ends.
			reserved = r.first
			wait = slowed
		} else if !reserved {
			reserved = true
			wait = r.pacing.takeRedial(target, now)
		}
		if wait == 0 {
			// Every dial, a redial of the burst included, waits for the
			// source's last close to settle.
			wait = r.pacing.settle(target, now)
		}
		switch {
		case wait == 0:
			return false, false, nil
		case !r.first && time.Since(r.failingSince)+wait >= f.budget:
			return true, true, nil
		case !r.sleep(wait):
			return true, false, nil
		}
	}
}

// redialAfterHeld is the wait before redialing a stream that held
// StableAfter and dropped, before jitter (half again either way).
const redialAfterHeld = 250 * time.Millisecond

// redialWait is the wait of the redial schedule at attempt, with jitter:
// livetv.RedialWaits, its last for every attempt past it, each between half
// and all of its value.
func redialWait(attempt int, jitter float64) time.Duration {
	base := livetv.RedialWaits[min(attempt, len(livetv.RedialWaits)-1)]
	return time.Duration(float64(base) * (0.5 + 0.5*jitter))
}

// slowDown slows the source, or the channel, down when a failed open's
// answer asks for it (slowDownOf). A pause of the source is logged once
// unless quiet; a channel's is not (its feed's end is).
func (f *Feeder) slowDown(ctx context.Context, pacing *sourcePacing, outage *outageLog, target livetv.FeedTarget, err error, quiet bool) time.Duration {
	if _, paused := errors.AsType[*pausedError](err); paused {
		// The HLS fetcher already registered this pause when it received
		// the response. Draining queued media must not extend it.
		return 0
	}
	wait, reason, channel := slowDownOf(err)
	if wait == 0 {
		return 0
	}
	now := time.Now()
	if pacing.slowDown(target, now, wait, err, reason, channel) && !quiet && pacing.warnOnce(target, now) {
		f.log().WarnContext(ctx, "a live source is being slowed down", outage.attrs("reason", reason, "wait_seconds", int(wait.Seconds()))...)
	}
	return wait
}

func (f *Feeder) log() *slog.Logger {
	if f.logger != nil {
		return f.logger
	}
	return slog.Default()
}

// spent preserves a limit or an outstanding pause, including its remaining
// Retry-After, and an answer that cannot be played, for which the hub rests
// the channel. A channel last seen scrambled is unsupported. Other drops end as unavailable.
func (r *feedRun) spent() error {
	if _, limit := errors.AsType[*livetv.LimitError](r.last); limit {
		return r.last
	}
	if wait, paused := r.pacing.slowedFor(r.target, time.Now()); wait > 0 {
		return paused
	}
	if errors.Is(r.last, livetv.ErrStreamUnreadable) {
		return livetv.ErrStreamUnreadable
	}
	if errors.Is(r.last, errScrambled) {
		return livetv.ErrUnsupportedSource
	}
	return livetv.ErrUpstreamUnavailable
}

// paused is err with how long the pause it put its channel or source under
// lasts, so that whoever is refused is told when a start may dial again. An
// error that pauses nothing is itself.
func (r *feedRun) paused(err error) error {
	if isDenied(err) {
		if wait, paused := r.pacing.slowedFor(r.target, time.Now()); wait > 0 {
			return paused
		}
	}
	return err
}

// enoughAtFirst is the feed's livetv.FeedTarget.Enough while nothing was read
// yet. A redial learns all there is: the plans of those who watch by then are
// made from it.
func enoughAtFirst(ctx context.Context) func(livetv.StreamInfo) bool {
	run, _ := ctx.Value(hlsFeedKey{}).(*feedRun)
	if run == nil || run.ran {
		return nil
	}
	return run.target.Enough
}

// open reads the config and the address and opens the stream. A config of
// another generation than the feed's is a source that changed under it: the
// feed ends. An address stored under an older generation than the config is
// one a refresh has not replaced yet: unavailable for now.
func (r *feedRun) open() (livetv.Stream, time.Time, error) {
	f, ctx, target := r.f, r.ctx, r.target
	if f.Store == nil || f.Adapters == nil {
		return nil, time.Time{}, livetv.ErrNotAvailable
	}
	store, adapters := f.Store(), f.Adapters()
	if store == nil || adapters == nil {
		return nil, time.Time{}, livetv.ErrNotAvailable
	}
	adapter, ok := adapters.Adapter(target.Kind)
	if !ok {
		return nil, time.Time{}, livetv.ErrNotAvailable
	}
	config, generation, err := store.Config(ctx, target.Source.ID)
	if err != nil {
		return nil, time.Time{}, err
	}
	if target.Source.ConfigGeneration != 0 && generation != target.Source.ConfigGeneration {
		return nil, time.Time{}, livetv.ErrNotFound
	}
	locator, locatorGeneration, version, err := store.LocatorVersion(ctx, target.ChannelID)
	if err != nil {
		return nil, version, err
	}
	if locatorGeneration != generation {
		return nil, version, livetv.ErrUpstreamUnavailable
	}
	// An HLS stream makes further requests under this context, sometimes
	// before Open returns. They share this feed's source and channel pauses.
	// The probe asks whom it is for.
	ctx = context.WithValue(ctx, hlsFeedKey{}, r)
	stream, err := adapter.Open(ctx, livetv.SourceRef{ID: target.Source.ID, ConfigGeneration: generation}, config, locator)
	return stream, version, err
}

// copy passes blocks from stream to w until ctx ends (nil), the writer
// refuses (its error), or the stream ends, fails or sends nothing for the
// watchdog's time (errDropped).
func (f *Feeder) copy(ctx context.Context, stream livetv.Stream, w livetv.BlockWriter) error {
	stopOnDone := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stopOnDone()
	var silent atomic.Bool
	watchdog := time.AfterFunc(f.watchdog, func() { silent.Store(true); _ = stream.Close() })
	defer watchdog.Stop()
	buf := make([]byte, 348*livetv.TSPacketBytes)
	for {
		n, err := stream.Read(buf)
		if n > 0 {
			watchdog.Reset(f.watchdog)
			if werr := w.WriteBlocks(buf[:n]); werr != nil {
				return werr
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, errScrambled) {
				// Also when it then went silent: why it cannot be played.
				return fmt.Errorf("%w: %w", errDropped, err)
			}
			if silent.Load() {
				return errStalled
			}
			if _, ok := asStatusError(err); ok {
				return fmt.Errorf("%w: %w", errDropped, err)
			}
			return errDropped
		}
	}
}

func (f *Feeder) playability() livetv.Playability {
	if f.Playability == nil {
		return nil
	}
	return f.Playability()
}

// markUnplayable marks the channel that an open read and refused, with the
// codecs the probe found and when (livetv.Playability), if the channel still
// has the address of version, the one that open read. The mark is a
// convenience: when it cannot be written, the next start opens and refuses
// again, and nothing else is lost.
func (f *Feeder) markUnplayable(ctx context.Context, channelID string, version time.Time, err error) {
	mark := livetv.Unplayable{Reason: livetv.UnsupportedSource, Since: time.Now()}
	var codecs *UnsupportedStreamError
	if errors.As(err, &codecs) {
		mark.VideoCodec, mark.AudioCodec = codecs.Video, codecs.Audio
	}
	if err := f.Store().MarkUnplayableIf(ctx, channelID, mark, version); err != nil {
		slog.WarnContext(ctx, "a live channel the server cannot play was not marked", "component", "tv", "channel_id", channelID, "error", err)
	}
}

// clearUnplayable clears a mark made at open on a channel whose stream has
// just opened and validated: a lapsed mark, or one a newer stream proved
// wrong.
func (f *Feeder) clearUnplayable(ctx context.Context, channelID string, info livetv.StreamInfo) {
	if err := f.Store().ClearUnplayable(ctx, channelID, info.VideoCodec, info.AudioCodec, info.LocatorVersion); err != nil {
		slog.WarnContext(ctx, "a live channel's unplayable mark was not cleared", "component", "tv", "channel_id", channelID, "error", err)
	}
}
