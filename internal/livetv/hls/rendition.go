package hls

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
	"github.com/Silo-Server/silo-server/internal/procgroup"
)

// checkedEpochPath is an epoch's directory path, refused unless it is the
// directory the scratch made, which the epoch holds as an os.Root.
func checkedEpochPath(ep *epochState) (string, []*os.File, error) {
	byPath, err := os.Lstat(ep.dir)
	if err != nil {
		return "", nil, err
	}
	held, err := ep.root.Stat(".")
	if err != nil {
		return "", nil, err
	}
	if !byPath.IsDir() || !os.SameFile(byPath, held) {
		return "", nil, fmt.Errorf("%s is no longer the directory the scratch made", ep.dir)
	}
	return ep.dir, nil, nil
}

// errStopRequested is the cause a Stop cancels with; the rendition then
// ends with no error.
var errStopRequested = errors.New("rendition stopped")

// A copy is cut at the stream's own keyframes, so its epoch's target
// duration is learned when its first segment is done, before any playlist
// of the epoch is served (learnCopyTarget). A later segment longer than the
// target ends the epoch, and the next epoch's target makes room for it.
//
// copyTargetMax is the longest segment validated for live playback.
// Longer segments need testing across clients before this limit changes.
// A copy that needs more once (a splice) gets a new epoch at the cap.
// One that needs more again within overCapSpan is
// planned again as a transcode, which cuts every two seconds.
const copyTargetMax = 6

const overCapSpan = 10 * time.Minute

// errKeyframesTooFar is a copy whose keyframes are too far apart to be cut
// into segments players follow live.
var errKeyframesTooFar = errors.New("keyframes too far apart to copy live")

// keyframeJitter is how far apart the gaps between a stream's keyframes may
// be and still count as even: a few frames.
const keyframeJitter = 0.15

// recentKeyframeGaps is how many of the latest gaps between keyframes a
// rendition remembers: a minute or two of a broadcast, so one wide gap long
// ago (a slate, a burst of loss) does not hold every later epoch's target up.
const recentKeyframeGaps = 32

// keyframeGaps are the latest gaps between a copied stream's keyframes, in
// seconds, over the rendition's epochs.
type keyframeGaps struct {
	gaps []float64 // oldest first, at most recentKeyframeGaps
}

func (k *keyframeGaps) add(gaps []float64) {
	k.gaps = append(k.gaps, gaps...)
	if over := len(k.gaps) - recentKeyframeGaps; over > 0 {
		k.gaps = slices.Delete(k.gaps, 0, over)
	}
}

// widest is the widest recent gap, 0 for none.
func (k *keyframeGaps) widest() float64 {
	if len(k.gaps) == 0 {
		return 0
	}
	return slices.Max(k.gaps)
}

func (k *keyframeGaps) uneven() bool {
	return len(k.gaps) > 1 && slices.Max(k.gaps)-slices.Min(k.gaps) > keyframeJitter
}

// room is a target duration no copy segment outgrows while no gap is wider
// than the widest recent one: a segment is that gap when no gap is shorter
// than copyCut, and otherwise shorter than copyCut plus it.
func (k *keyframeGaps) room() int {
	if len(k.gaps) == 0 {
		return copyCut
	}
	widest := slices.Max(k.gaps)
	if slices.Min(k.gaps) < copyCut-keyframeJitter {
		widest += copyCut
	}
	return int(math.Ceil(widest - 0.05))
}

// cut is how long a segment gets that is cut as copyCut says, 0 before two
// keyframes were seen.
func (k *keyframeGaps) cut() float64 {
	if len(k.gaps) == 0 {
		return 0
	}
	total := 0.0
	for _, gap := range k.gaps {
		total += gap
	}
	even := total / float64(len(k.gaps))
	return math.Ceil(copyCut/even-1e-6) * even
}

// clone is a copy the caller may keep.
func (k *keyframeGaps) clone() keyframeGaps { return keyframeGaps{gaps: slices.Clone(k.gaps)} }

// learnCopyTarget is a copy epoch's target duration once its first segment, of
// first seconds, is done. With evenly spaced keyframes every segment is at
// most as long as the first (copyCut): then the first sets the target, as
// close to live as the segments allow. Uneven keyframes seen by then make
// room for the widest gap, which a later segment can otherwise outgrow and
// so end the epoch: one longer gap after the first segment still does.
func learnCopyTarget(first float64, keys keyframeGaps) int {
	target := max(copyCut, int(math.Ceil(min(first, copyTargetMax+1)-0.05)))
	if keys.uneven() {
		target = max(target, keys.room())
	}
	// A segment past the cap then ends the epoch (overCap).
	return min(target, copyTargetMax)
}

// leavingSegment is a segment out of the playlist and still on disk, until
// at.
type leavingSegment struct {
	segment
	at time.Time
}

// runDir is the directory of one run of FFmpeg. It goes once the run is over
// and nothing it wrote is served any more, which may be long after.
type runDir struct {
	number int64 // the directory's, one a run
	dir    string
	root   *os.Root
	// held counts its segments in a playlist or on their way out of one.
	held int
	over bool
	// dated is the wall clock at the run's first media (settleDates).
	dated time.Time
}

// epochState is one epoch, the address and the timeline a player follows,
// and the run that writes it now. An epoch begins with one run and goes on
// with the next when that one's segments fit it (goesOn), each run after a
// discontinuity in the same playlist.
type epochState struct {
	// n is the epoch's number, given once the run has a segment.
	n int64
	*runDir
	segs   []segment
	going  []leavingSegment // out of the playlist, fetchable until their time
	last   int64            // the newest segment's sequence number
	splice int64            // the newest segment's discontinuity sequence number
	target int              // target duration, seconds, fixed once told; 0 until learned
	told   bool             // a player was given a playlist that names target
	segmentFormat
	// cut makes this run's segments; nil in an H.265 copy, whose FFmpeg does.
	// opening is what its first part said of the stream. split is an epoch that
	// was begun on that part, and opened in how many its first segment then came
	// (quick.go).
	cut     *cutter
	opening segmentFormat
	split   bool
	opened  int
	// given is the highest number of a segment that players were given parts of while
	// it was written.
	given int64
	// shorts is how many of its segments were too short for a part, and tails how many
	// only players that take parts are given.
	shorts, tails int64
	// whole is once it had a segment that ended at a keyframe, which tells how long they are.
	whole bool
	// wentOn is a run that went on in the epoch before it from its first part.
	wentOn bool
	// broken is an epoch no other run can go on with: players have parts of a
	// segment that never came to be.
	broken bool
	// read is the highest number a segment of this run had when it was taken
	// in, and media the seconds this run has made.
	read  int64
	media float64
	// tracks follows this run's tracks, in an H.265 copy.
	tracks *runTracks
	// arrivals measure this run; gap is what they found, and hold the start
	// position its playlists give, in seconds from their end, 0 for none.
	arrivals arrivals
	gap      float64
	hold     int
	// version counts changes to segs; rendered holds the playlists rendered
	// at it, by window, which delivery reads on every segment fetch too.
	version, renderedAt int64
	rendered            map[time.Duration]livetv.Playlist
	// quick holds the playlists with parts, rendered at quickFor.
	quick    map[time.Duration]livetv.Playlist
	quickFor quickVersion
}

// rendition is livetv.Rendition: a run of epochs, one FFmpeg each, reading
// the ring through the request's Input.
type rendition struct {
	p        *Packager
	id       string
	number   int64 // counts the packager's renditions, in the order they began
	req      livetv.PackageRequest
	captions livetv.CaptionServices
	began    time.Time
	logger   *slog.Logger

	// pictureless is when the feed last found its input without pictures.
	pictureless atomic.Int64

	encoder        Encoder
	releaseEncoder func()
	software       atomic.Bool // the hardware encoder failed; encode on the CPU
	pace           *paceMeter  // whether a conversion keeps up with the channel
	toneMap        string      // the filter the plan's ToneMap is done with, set before the first run
	soundGone      int64       // how long the sound was gone when the last run ended, by the program's clock; the feed's
	sound          soundGap    // that of the last run; the feed's

	// ctx is the rendition's life (Packager.Start): it ends on Stop, on the
	// caller's context and on Packager.Close, with the reason as its cause.
	ctx    context.Context //nolint:containedctx // the rendition outlives the call that starts it; this is its life
	cancel context.CancelCauseFunc

	readyOnce, openOnce sync.Once
	ready, opened       chan struct{}
	done                chan struct{}

	// quickAt is when a player that takes parts was last given a playlist. The cutter
	// reads it without the lock.
	quickAt atomic.Pointer[time.Time]

	mu         sync.Mutex
	cur        *epochState  // served
	pending    *epochState  // running, no segment yet
	dirs       []*runDir    // on disk
	nextRun    int64        // the last number given to a run, and to its directory
	firstEpoch int64        // the first epoch this rendition numbers; lower ones are an earlier rendition's
	copyTarget int          // the next copy epoch's target duration; 0 learns it
	keys       keyframeGaps // a copy's keyframe spacing, measured as the stream is fed
	jumps      jumpLog      // clock jumps ridden through, for the log
	loop       loopWatch    // the clock's jumps back, to explain a failure (loop.go)
	// carried is the clock sample before a seam an epoch ended at with no
	// sample of its own, -1 when none: the next epoch measures across it.
	carried int64
	rides   []time.Time // ride-throughs in the last restartWindow
	newSets []time.Time // runs begun for a changed parameter set, in the last restartWindow
	losses  []time.Time // runs begun for lost pictures, in the last restartWindow
	returns []time.Time // runs begun for a sound that was back, in the last restartWindow
	lossy   bool        // no more runs are begun for those (takeLoss)
	// mend is what an H.264 copy goes through before that, nil for anything else. Only the
	// feed has it.
	mend      *mender
	overCaps  []overCapAt   // runs whose copy needed a target past the cap, in the last overCapSpan
	capWindow time.Duration // the sweeper's cut; 0 is none
	ended     bool
	err       error
	restarts  []time.Time
	stats     renditionStats
	counts    packetCounts  // where the newest segment's packets leave off
	changed   chan struct{} // closed, and made anew, when a playlist has more
}

var _ livetv.Rendition = (*rendition)(nil)

func newRendition(ctx context.Context, p *Packager, req livetv.PackageRequest) *rendition {
	r := &rendition{p: p, id: newRenditionID(), req: req, began: time.Now(), firstEpoch: 1, carried: -1,
		pace:  newPaceMeter(req.Plan.VideoCopy),
		ready: make(chan struct{}), opened: make(chan struct{}), done: make(chan struct{}), changed: make(chan struct{})}
	r.ctx, r.cancel = context.WithCancelCause(ctx) //nolint:fatcontext // set once, when the rendition is made
	r.captions = req.Info.Captions
	r.logger = p.cfg.Logger.With("component", "tv", "ingest", req.IngestID, "rendition", r.id)
	r.decide()
	if req.Plan.VideoCopy && req.Plan.Output() != livetv.OutputHEVC && !p.unmended {
		r.mend = newMender()
	}
	return r
}

// begin makes the first epoch's directory and starts the run. When it
// cannot, or the rendition was stopped meanwhile, the rendition is finished
// here and Start fails.
func (r *rendition) begin() error {
	if r.ctx.Err() != nil {
		err := r.stopCause()
		if err == nil {
			err = livetv.ErrNotAvailable
		}
		r.finish(err)
		return err
	}
	first, err := r.newEpoch()
	if err != nil {
		r.finish(err)
		return err
	}
	r.p.cfg.Scratch.register(r)
	go r.run(first)
	return nil
}

func (r *rendition) newEpoch() (*epochState, error) {
	r.mu.Lock()
	r.nextRun++
	n := r.nextRun
	// The room a segment that ended the last epoch asked for is the next
	// epoch's alone; a later one learns again, from the recent gaps.
	target := r.copyTarget
	r.copyTarget = 0
	r.mu.Unlock()
	if !r.req.Plan.VideoCopy {
		target = transcodeTarget
	}
	root, dir, err := r.p.cfg.Scratch.openEpoch(r.req.IngestID, r.id, n)
	if err != nil {
		if errors.Is(err, livetv.ErrInvalid) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", livetv.ErrScratchFull, err)
	}
	e := &epochState{runDir: &runDir{number: n, dir: dir, root: root}, target: target, arrivals: arrivals{known: r.req.Gap.Seconds()}}
	if r.req.Plan.Output() != livetv.OutputHEVC {
		e.cut = newCutter(root, func(n int64) string { return segmentFile(r.req.Plan, n) }, cutEvery, r.counts)
	}
	r.mu.Lock()
	r.pending = e
	r.dirs = append(r.dirs, e.runDir)
	r.mu.Unlock()
	return e, nil
}

// outcome is how an epoch ended.
type outcome uint8

const (
	outStopped outcome = iota
	outEOF
	outLapped
	outDiscontinuity
	outProgramChanged
	outNotTS
	outExited
	outStalled
	outDiskFull
	outReadFailed
	outTargetExceeded
	outCopyUnsafe
	outAudioChanged
	outSetsChanged
	outSoundReturned
	outPicturesLost
	outTooSlow
)

type epochResult struct {
	out      outcome
	rest     []byte // what starts the next epoch, read past the event
	err      error
	segments bool      // the epoch finished a segment
	starved  bool      // it stalled for want of pictures in its input
	fromFeed bool      // the feed's result was taken
	exited   bool      // the process's exit was taken
	jump     clockJump // for outDiscontinuity
	audio    adtsFacts
}

// run is the rendition's life: epochs until one ends it. Whatever ended an
// epoch, a rendition that has been stopped starts no other.
func (r *rendition) run(first *epochState) {
	var endErr error
	defer func() { r.finish(endErr) }()
	reader := r.req.Input()
	defer func() { reader.Close() }()
	ep := first
	var carry []byte
	for {
		res := r.runEpoch(ep, reader, carry)
		carry = nil
		r.retire(ep)
		if r.ctx.Err() != nil {
			endErr = r.stopCause()
			return
		}
		freshReader := false
		switch res.out {
		case outStopped:
			endErr = r.stopCause()
			return
		case outEOF:
			endErr = livetv.ErrIngestEnded
			return
		case outNotTS:
			endErr = fmt.Errorf("%w: its input is not a transport stream", livetv.ErrPackagerFailed)
			return
		case outDiskFull:
			endErr = livetv.ErrScratchFull
			return
		case outReadFailed:
			endErr = errors.Join(livetv.ErrPackagerFailed, res.err)
			return
		case outAudioChanged:
			// The audio a copy was planned for is not what may be passed
			// now: the hub plans again, and the planner now says why.
			a := res.audio
			r.p.cfg.Planner.AudioSeen(r.req.Info, a.profile, a.rate, a.channels)
			r.logger.InfoContext(r.ctx, "live channel's audio can no longer be copied; it is planned again",
				"audio_profile", a.profile, "audio_sample_rate", a.rate, "audio_channels", a.channels)
			info := r.req.Info
			info.AudioProfile, info.AudioCoreProfile = "", a.profile
			info.AudioSampleRate, info.AudioChannels = a.rate, a.channels
			endErr = &livetv.StreamChangeError{Info: info, Cause: livetv.ErrStreamChanged}
			return
		case outSetsChanged:
			// The init file players hold no longer fits: a new run writes one.
			// A stream that changes them all the time is no copy.
			if !r.setsMayChange() {
				res.err = errors.New(reasonSets)
				endErr = r.copyUnsafe(res.err)
				return
			}
			r.logger.InfoContext(r.ctx, "live channel's video parameters changed; restarting the packager")
			res.err = errors.New(reasonSets)
			freshReader = true
		case outCopyUnsafe:
			endErr = r.copyUnsafe(res.err)
			return
		case outTooSlow:
			r.logger.WarnContext(r.ctx, "this server cannot convert the live channel as fast as it comes", "run", ep.number, "error", res.err)
			endErr = livetv.ErrConversionTooSlow
			return
		case outProgramChanged:
			// Another program's keyframes are its own.
			r.mu.Lock()
			r.keys = keyframeGaps{}
			r.mu.Unlock()
			if res.err != nil {
				endErr = res.err
				return
			}
			r.logger.InfoContext(r.ctx, "live stream's program changed; restarting the packager")
			res.err = errors.New("the stream's program kept changing")
			carry = res.rest
		case outDiscontinuity:
			r.logger.InfoContext(r.ctx, "live stream's clock jumped; restarting the packager", res.jump.attrs()...)
			res.err = errors.New("the stream's clock kept jumping")
			carry = res.rest
			r.mu.Lock()
			r.carried = -1
			if res.jump.to < 0 {
				// A flag with no clock sample: the next epoch measures
				// across it.
				r.carried = res.jump.from
			}
			r.mu.Unlock()
		case outTargetExceeded:
			r.logger.InfoContext(r.ctx, "live segment longer than its playlist allows; restarting the packager", "error", res.err)
			freshReader = true
		case outSoundReturned:
			r.logger.InfoContext(r.ctx, "live channel's sound is back after a long time; restarting the packager")
			carry = res.rest
		case outPicturesLost:
			r.logger.InfoContext(r.ctx, "live channel's video lacks packets; restarting the packager")
			carry = res.rest
			r.mu.Lock()
			r.carried = res.jump.from
			r.mu.Unlock()
		case outLapped:
			r.logger.WarnContext(r.ctx, "live packager fell behind its ring; restarting it")
			res.err = errors.New("the packager fell behind its ring")
			freshReader = true
		case outExited, outStalled:
			r.logger.WarnContext(r.ctx, "live packager failed; starting it again", "run", ep.number, "error", res.err)
			switch enc := r.currentEncoder(); {
			case res.segments || res.starved:
			case !enc.hardware():
				// The CPU makes nothing of this input either.
				r.p.hardwareCleared(r.encoder, r.req.Info.ChannelID)
			default:
				r.software.Store(true)
				r.pace.again()
				r.p.hardwareFailed(enc, r.req.Info.ChannelID)
				// The device is not used from now on: its slot goes back.
				r.releaseEncoderOnce()
				r.logger.WarnContext(r.ctx, "live transcode on the hardware encoder failed; encoding on the CPU from now on",
					"backend", enc.Backend)
			}
			freshReader = true
		}
		if r.brokenOff() > maxBrokenOff {
			endErr = r.restartedTooOften(errors.New("none of its last runs finished a segment"))
			return
		}
		var wait time.Duration
		if cause := epochCause(res.out); cause != "" {
			r.countEpoch(cause)
			var ok bool
			if wait, ok = r.recordRestart(); !ok {
				endErr = r.restartedTooOften(res.err)
				return
			}
		}
		if wait > 0 {
			select {
			case <-r.ctx.Done():
				endErr = r.stopCause()
				return
			case <-time.After(wait):
			}
		}
		if r.ctx.Err() != nil {
			endErr = r.stopCause()
			return
		}
		if freshReader {
			reader.Close()
			reader = r.req.Input()
			carry = nil
			if r.mend != nil {
				r.mend.again()
			}
		}
		next, err := r.newEpoch()
		if err != nil {
			endErr = err
			return
		}
		ep = next
	}
}

// maxBrokenOff is how many runs in a row may leave no more than a tail. What a run ends
// for is not always counted as a restart, and tails are kept until a whole segment follows.
const maxBrokenOff = 20

func (r *rendition) brokenOff() (runs int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur == nil {
		return 0
	}
	for _, s := range slices.Backward(r.cur.segs) {
		if !s.tail {
			break
		}
		runs++
	}
	return runs
}

// copyUnsafe ends a copy whose stream turned out not to be one a copy can
// pass: the hub plans again, and the planner now says so.
func (r *rendition) copyUnsafe(why error) error {
	r.p.cfg.Planner.UnsafeBecause(r.req.Info, unsafeCode(why))
	r.logger.WarnContext(r.ctx, "live channel's video cannot be copied; it is planned again", "error", why)
	return fmt.Errorf("%w: %w", livetv.ErrStreamChanged, why)
}

// maxNewSets is how many runs in restartWindow a copy may begin for changed
// parameter sets.
const maxNewSets = 3

func (r *rendition) setsMayChange() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.newSets = append(slices.DeleteFunc(r.newSets, func(t time.Time) bool { return now.Sub(t) > restartWindow }), now)
	return len(r.newSets) <= maxNewSets
}

// ridesThrough says whether the epoch may go on through a discontinuity,
// with FFmpeg given the stream as it comes, rather than a new epoch
// starting at it. A redialed upstream or a playout that restarted makes one.
//
// Only a transcode's, and only where FFmpeg keeps one timeline itself. It
// moves its own timestamps past a jump back, or ahead by more than ten
// seconds (its -dts_delta_threshold), and both streams run on with no
// hole. A smaller jump ahead it leaves as a hole, which a new run does not
// have. A copy's segment over the splice is as long as the keyframe gap
// across it. A flag whose clock did not move rides through too: an encoder
// takes in what changed under it (a size, a profile), which would reach the
// players of a copy unseen.
func (r *rendition) ridesThrough(j clockJump) bool {
	if r.req.Plan.VideoCopy {
		return false
	}
	return j.seconds < -rebasedBack || j.seconds > rebasedAhead ||
		(j.flagged && j.seconds >= 0 && j.seconds <= steadyClockStep)
}

// The jumps FFmpeg rebases, with a margin: it compares packet times, which
// the program clock leads by a little.
const (
	rebasedBack  = 0.5                   // seconds
	rebasedAhead = dtsDeltaThreshold + 2 // seconds
	// steadyClockStep is the most a clock that went on as before moves
	// between two samples.
	steadyClockStep = 0.5
)

// Ride-throughs are bounded. rideBudget in restartWindow, then each
// discontinuity starts a new epoch and counts against the restart budget,
// so a source that jumps without end still ends with ErrPackagerFailed.
// hiddenWallMax bounds the wall time an epoch hides: a segment is dated from
// when its run began plus the lengths before it, so an upstream that was
// silent before a jump leaves every later date behind by that silence; a new
// run is dated afresh.
const rideBudget = 6

var hiddenWallMax = 10 * time.Second

// overCap records that a run's copy needed a target past the cap, once a
// run however often its segments are read, and says whether that has
// happened in another run within overCapSpan.
func (r *rendition) overCap(run int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.overCaps = slices.DeleteFunc(r.overCaps, func(o overCapAt) bool { return now.Sub(o.at) > overCapSpan })
	if !slices.ContainsFunc(r.overCaps, func(o overCapAt) bool { return o.run == run }) {
		r.overCaps = append(r.overCaps, overCapAt{run: run, at: now})
	}
	return len(r.overCaps) > 1
}

type overCapAt struct {
	run int64
	at  time.Time
}

// maxLosses is how many runs in restartWindow a copy may begin because pictures
// were lost.
const maxLosses = 4

// maxReturns is how many runs in restartWindow a channel may begin because its sound
// was back: as many holes of soundGoneMax as fit in it. That is counted by the
// program's clock, and a source's can run faster than time.
const maxReturns = 13

func (r *rendition) takeReturn() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.returns = slices.DeleteFunc(r.returns, func(t time.Time) bool { return now.Sub(t) > restartWindow })
	if len(r.returns) >= maxReturns {
		return false
	}
	r.returns = append(r.returns, now)
	return true
}

// takeLoss counts a loss of pictures that a new run begins for. The pictures up
// to the next keyframe refer to them. Chrome's decoder can stop at those, of H.264
// as of H.265, and others show rubbish. Without a new run, a lost keyframe also
// makes a segment too long for the epoch, which costs viewers their place. A
// source with more losses is a bad one, or doesn't count its packets as it should.
// From then on the copy takes it as it comes.
func (r *rendition) takeLoss() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.losses = slices.DeleteFunc(r.losses, func(t time.Time) bool { return now.Sub(t) > restartWindow })
	r.lossy = r.lossy || len(r.losses) >= maxLosses
	if r.lossy {
		return false
	}
	r.losses = append(r.losses, now)
	return true
}

// takeRide counts a ride-through, or says the budget is spent.
func (r *rendition) takeRide() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.rides = slices.DeleteFunc(r.rides, func(t time.Time) bool { return now.Sub(t) > restartWindow })
	if len(r.rides) >= rideBudget {
		return false
	}
	r.rides = append(r.rides, now)
	return true
}

// rideThrough decides at a discontinuity the watcher stopped at: rode is
// true when the epoch goes on past its packet, and otherwise ev is what
// ends the epoch there. hidden is the wall time the epoch's ride-throughs
// have hidden so far, and silent how long the input was silent before the
// block, which a ride-through hides once: it is then 0 for the rest of the
// block.
func (r *rendition) rideThrough(w *tsWatcher, hidden, silent *time.Duration) (ev tsEvent, rode bool) {
	r.sawJump(w.jump)
	if !r.ridesThrough(w.jump) || *hidden+*silent > hiddenWallMax {
		return tsDiscontinuity, false
	}
	// The packet that jumped is read whole first: a change it carries ends
	// the epoch as it would anywhere.
	if found := w.pass(); found != tsNothing {
		return found, false
	}
	if !r.takeRide() {
		return tsDiscontinuity, false
	}
	if *silent > 0 {
		r.mu.Lock()
		if ep := cmp.Or(r.pending, r.cur); ep != nil {
			ep.outage()
		}
		r.mu.Unlock()
	}
	*hidden += *silent
	*silent = 0
	r.rodeThrough(w.jump)
	return tsNothing, true
}

// sawJump gives a jump of the clock to the loop watch, which only keeps
// it: nothing is ended for it.
func (r *rendition) sawJump(j clockJump) {
	r.mu.Lock()
	r.loop.saw(j)
	r.mu.Unlock()
}

// watchClock readies an epoch's watcher for the loop watch: the seam the
// epoch before ended at with no clock sample is measured across.
func (r *rendition) watchClock(w *tsWatcher) {
	r.mu.Lock()
	w.carried, r.carried = r.carried, -1
	r.mu.Unlock()
	w.onSeam = r.sawJump
}

// RepeatingClip says whether the clock's jumps so far look like a source
// sending a short clip in a loop (loop.go). It is asked of a rendition that
// failed, or of a start that timed out, to say why.
func (r *rendition) RepeatingClip() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.loop.clip()
	return ok
}

// restartedTooOften is the failure of a rendition whose restart budget is
// spent, the last restart for cause: the packager's, and a repeating clip
// too when the clock's jumps look like one.
func (r *rendition) restartedTooOften(cause error) error {
	r.mu.Lock()
	clip, looks := r.loop.clip()
	r.mu.Unlock()
	if looks {
		r.logger.ErrorContext(r.ctx, "live channel ended: its packager restarted too often, and its source looks to be sending a repeating clip, as an expired account or one at its connection limit often does",
			"error", cause, "clip_seconds", math.Round(clip*1000)/1000)
		return errors.Join(livetv.ErrRepeatingClip, livetv.ErrPackagerFailed, cause)
	}
	r.logger.ErrorContext(r.ctx, "live channel ended: its packager restarted too often", "error", cause)
	return errors.Join(livetv.ErrPackagerFailed, cause)
}

// jumpLog keeps the log of jumps ridden through to a line a minute.
type jumpLog struct {
	logged time.Time
	since  int // ridden through since the last line
}

// jumpLogEvery is how often a rendition logs the jumps it rode through.
const jumpLogEvery = time.Minute

func (r *rendition) rodeThrough(j clockJump) {
	r.mu.Lock()
	r.jumps.since++
	now := time.Now()
	if !r.jumps.logged.IsZero() && now.Sub(r.jumps.logged) < jumpLogEvery {
		r.mu.Unlock()
		return
	}
	n := r.jumps.since
	r.jumps.logged, r.jumps.since = now, 0
	r.mu.Unlock()
	r.logger.InfoContext(r.ctx, "live stream's clock jumped; the epoch goes on through it",
		append(j.attrs(), "jumps", n)...)
}

// attrs are a jump's log attributes.
func (j clockJump) attrs() []any {
	return []any{"jump_seconds", math.Round(j.seconds*1000) / 1000, "flagged", j.flagged}
}

// programChange checks the first PMT of each epoch too. The first packet
// in the ring can already name a different program than the probe saw.
func (r *rendition) programChange(prog mpegts.Program) error {
	info := prog.Update(r.req.Info)
	info.OtherPrograms = r.req.Info.OtherPrograms // only a direct viewer minds them
	plan := r.req.Plan
	switch {
	case info.VideoCodec == "" && !prog.Encrypted:
		// The picture may come back: it says nothing lasting of the channel.
		return fmt.Errorf("%w: its input has no video", livetv.ErrPackagerFailed)
	case prog.Encrypted || !transcodableVideo[info.VideoCodec] || (info.AudioCodec != "" && !decodableAudio[info.AudioCodec]):
		return &livetv.StreamChangeError{Info: info, Cause: livetv.ErrUnsupportedSource}
	case r.req.Info.ProgramNumber != 0 && info != r.req.Info:
		// An explicit stream selection is part of FFmpeg's input. A new
		// PID or framing requires new arguments or a new copy decision.
	case plan.VideoCopy && info.VideoCodec != plan.VideoCodec:
	case plan.AudioCopy && info.AudioCodec != "" && prog.Audio.Type != mpegts.ADTS:
	case plan.AudioCodec == "" && info.AudioCodec != "":
	default:
		return nil
	}
	return &livetv.StreamChangeError{Info: info, Cause: livetv.ErrStreamChanged}
}

func (r *rendition) stopCause() error {
	cause := context.Cause(r.ctx)
	switch {
	case errors.Is(cause, errStopRequested):
		return nil
	case cause != nil:
		return cause
	}
	return r.ctx.Err()
}

// recordRestart counts a restart and says how long to wait before it, or
// false when the budget is spent.
func (r *rendition) recordRestart() (time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.restarts = slices.DeleteFunc(r.restarts, func(t time.Time) bool { return now.Sub(t) > restartWindow })
	r.restarts = append(r.restarts, now)
	if len(r.restarts) > restartBudget {
		return 0, false
	}
	return restartBackoff[min(len(r.restarts)-1, len(restartBackoff)-1)], true
}

func (r *rendition) currentEncoder() Encoder {
	if r.software.Load() {
		return Encoder{Backend: BackendNone}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.encoder
}

// feedResult is how feeding an epoch ended.
type feedResult struct {
	out   outcome
	rest  []byte
	err   error
	jump  clockJump
	audio adtsFacts
}

// runEpoch runs one FFmpeg on ep until something ends it, and leaves no
// process behind.
func (r *rendition) runEpoch(ep *epochState, reader livetv.RingReader, carry []byte) epochResult {
	ectx, ecancel := context.WithCancel(r.ctx)
	defer ecancel()
	attrs := []any{"component", "tv", "ingest", r.req.IngestID, "rendition", r.id, "run", ep.number}
	stderr := newStderrLog(r.p.cfg.Logger, attrs...)
	defer stderr.close()

	var out string
	var files []*os.File
	var cut *cutting
	var err error
	if ep.cut != nil {
		cut, err = ep.cut.begin()
	} else {
		out, files, err = epochOutput(ep)
	}
	if err != nil {
		return epochResult{out: outExited, err: fmt.Errorf("the epoch's output: %w", err)}
	}
	defer cut.stop()
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()
	// FFmpeg on a media input is launched through fspath, as every such
	// launch is (fspath's launch guard test holds the server to it): the one
	// place that restricts what an input may make FFmpeg open. This input
	// is the ring on standard input and the arguments name nothing but the
	// epoch's own directory, so there is nothing for it to restrict today;
	// it is the same process group launch underneath.
	cmd := fspath.CommandContext(ectx, r.p.cfg.FFmpegPath(), ffmpegArgs(r.req.Plan, r.req.Info, r.currentEncoder(), r.toneMap, ep.number, out)...)
	cmd.ExtraFiles = files
	cmd.Stderr = stderr
	if cut != nil {
		cmd.Stdout = cut.to
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return epochResult{out: outExited, err: err}
	}
	if err := cmd.Start(); err != nil {
		if r.ctx.Err() != nil {
			return epochResult{out: outStopped}
		}
		return epochResult{out: outExited, err: fmt.Errorf("starting the packager: %w", err)}
	}
	cut.started()
	exited := make(chan error, 1)
	go func() {
		// A process that ended by itself may leave children of its group
		// (a wrapper script's): kill the group while the process is still
		// unreaped and holds the group's id, then reap it.
		if waitUnreaped(cmd.Process.Pid) {
			_ = procgroup.Kill(cmd)
		}
		exited <- cmd.Wait()
	}()

	var lastInput, writeStart atomic.Int64
	r.pace.newRun()
	fed := make(chan feedResult, 1)
	go func() { fed <- r.feed(ectx, stdin, reader, carry, &lastInput, &writeStart) }()

	res := r.watchEpoch(ep, cut, exited, fed, stderr, &lastInput, &writeStart)

	// Whatever ended it, the process group goes now: cancel kills it (the
	// command's Cancel kills the whole group), and Wait reaps it.
	ecancel()
	_ = stdin.Close()
	if !res.exited {
		r.waitExited(exited)
	}
	// The feed ends too: its context is canceled and its pipe closed. When
	// it already ended, watchEpoch took its result and fed is empty.
	if !res.fromFeed {
		<-fed
	}
	res.out = endOf(res.out, cut, stderr)
	r.mu.Lock()
	res.segments = ep.read > 0 // not those of a run it went on after
	r.mu.Unlock()
	return res
}

// endOf is what a run ended for, once nothing of it is left. Which of its ends was seen
// first says nothing about the disk.
func endOf(seen outcome, cut *cutting, stderr *stderrLog) outcome {
	cut.stop()
	if stderr.diskFull() || cut.diskFull() {
		return outDiskFull
	}
	return seen
}

func (r *rendition) waitExited(exited <-chan error) {
	select {
	case err := <-exited:
		_ = err // it was killed: why it ended says nothing more
	case <-time.After(killGrace):
		r.logger.ErrorContext(r.ctx, "live packager did not end when killed")
	}
}

// watchEpoch waits on the process, the feed and the playlist.
func (r *rendition) watchEpoch(ep *epochState, cut *cutting, exited <-chan error, fed <-chan feedResult, stderr *stderrLog, lastInput, writeStart *atomic.Int64) epochResult {
	every := pollInterval
	if cut == nil {
		// FFmpeg makes the segments, and nothing tells when.
		every = min(every, playlistInterval)
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	news, cutDone := cut.watched()
	// The stall clock runs only while input arrives: it starts again from
	// the moment input resumes after a pause of the upstream.
	stallFrom := time.Now()
	for {
		select {
		case <-r.ctx.Done():
			return epochResult{out: outStopped}
		case err := <-exited:
			if r.ctx.Err() != nil {
				return epochResult{out: outStopped, exited: true}
			}
			if err == nil {
				err = errors.New("the packager exited")
			}
			cut.wait()
			_, _ = r.poll(ep)
			return epochResult{out: outExited, err: fmt.Errorf("%w: %s", err, stderr.lastLines()), exited: true}
		case f := <-fed:
			if r.ctx.Err() != nil {
				return epochResult{out: outStopped, fromFeed: true}
			}
			if f.out == outExited {
				// The pipe broke: the process is ending; its exit says why.
				select {
				case err := <-exited:
					if r.ctx.Err() != nil {
						return epochResult{out: outStopped, fromFeed: true, exited: true}
					}
					cut.wait()
					_, _ = r.poll(ep)
					return epochResult{out: outExited, err: fmt.Errorf("%w: %s", err, stderr.lastLines()), fromFeed: true, exited: true}
				case <-time.After(killGrace):
					return epochResult{out: outStalled, err: f.err, fromFeed: true}
				}
			}
			_, _ = r.poll(ep)
			if f.out == outLapped {
				r.pace.fellOut()
			}
			return epochResult{out: f.out, rest: f.rest, err: f.err, fromFeed: true, jump: f.jump, audio: f.audio}
		case <-cutDone:
			cutDone = nil
			if cut.err != nil && r.ctx.Err() == nil {
				return epochResult{out: outExited, err: fmt.Errorf("cutting segments: %w", cut.err)}
			}
		case <-news:
			// A part or a segment came: look at once, not at the next tick.
			if err := r.look(ep, &stallFrom); err != nil {
				return epochResult{out: outOf(err), err: err}
			}
		case <-ticker.C:
			grew, err := r.poll(ep)
			if enc := r.currentEncoder(); grew && enc.hardware() {
				r.p.hardwareWorked(enc)
			}
			if err != nil {
				return epochResult{out: outOf(err), err: err}
			}
			now := time.Now()
			stalled := func() epochResult {
				return epochResult{out: outStalled, err: fmt.Errorf("no segment for %s of input: %s", firstSegmentTimeout, stderr.lastLines()),
					starved: now.Sub(time.Unix(0, r.pictureless.Load())) < firstSegmentTimeout/2}
			}
			if seconds(ep.grownParts().seconds()) > firstSegmentTimeout {
				// Pauses in its input do not make up for a keyframe that never comes, and
				// players are given what there is until then.
				return stalled()
			}
			// A hardware encoder that makes nothing at all is broken, not slow:
			// the stall below finds it, and the CPU takes over.
			if ep.media > 0 || !r.currentEncoder().hardware() {
				speed, slow := r.pace.tooSlow(now, ep.media, r.p.crowded(r))
				if slow && !r.p.makeRoom(r) {
					return epochResult{out: outTooSlow, err: fmt.Errorf("it runs at %.2f times the channel's speed", speed)}
				}
			}
			writing := writeStart.Load()
			blocked := writing != 0 && now.Sub(time.Unix(0, writing)) > idleInput
			idle := now.Sub(time.Unix(0, lastInput.Load())) > idleInput && !blocked
			if grew || idle {
				stallFrom = now
				continue
			}
			if now.Sub(stallFrom) > firstSegmentTimeout {
				return stalled()
			}
		}
	}
}

// look takes in what a run has just finished, and what it has of the next.
func (r *rendition) look(ep *epochState, stallFrom *time.Time) error {
	grew, err := r.poll(ep)
	if enc := r.currentEncoder(); grew && enc.hardware() {
		r.p.hardwareWorked(enc)
	}
	if grew {
		*stallFrom = time.Now()
	}
	return err
}

// outOf is how a run ends whose segments poll found too long.
func outOf(err error) outcome {
	if errors.Is(err, errKeyframesTooFar) {
		return outCopyUnsafe
	}
	return outTargetExceeded
}

// watcher is what reads a run's input for its plan.
func (r *rendition) watcher() *tsWatcher {
	w := newTSWatcher()
	r.watchClock(w)
	w.checkCopy = r.req.Plan.VideoCopy
	w.video.picture = r.req.Info
	w.checkPictures = r.req.Plan.VideoCopy
	w.checkAudio = r.req.Plan.AudioCopy
	w.fillSound = r.req.Plan.AudioCodec != ""
	// A copied sound must be there from the start, or FFmpeg fails, and that of
	// H.265 is mended in its segments.
	w.skipSound = w.fillSound && r.req.Plan.VideoCopy && !r.req.Plan.AudioCopy && r.req.Plan.Output() != livetv.OutputHEVC
	w.fillStart = w.fillSound && r.req.Plan.Output() != livetv.OutputHEVC
	w.checkSound = r.req.Plan.Output() == livetv.OutputHEVC
	w.sound = newSoundGap(r.req.Info.AudioSampleRate, r.req.Info.AudioChannels, r.req.Plan.AudioCopy, r.soundGone)
	w.sound.follow(&r.sound)
	return w
}

// feed copies the ring to FFmpeg's standard input, watching what passes.
func (r *rendition) feed(ctx context.Context, stdin io.WriteCloser, reader livetv.RingReader, carry []byte, lastInput, writeStart *atomic.Int64) feedResult {
	watcher := r.watcher()
	defer func() { r.soundGone, r.sound = watcher.sound.gone(watcher.lastPCR), watcher.sound }()
	checked, unread := false, watcher.sound.says == saidOther
	var reported livetv.CaptionServices
	// hidden is the wall time this epoch's ride-throughs hid: how long the
	// input had been silent before each (hiddenWallMax). silent is the
	// silence not yet decided on, and samplesAtSilence the watcher's steady
	// clock samples when it was seen.
	var hidden, silent time.Duration
	samplesAtSilence := 0
	// write passes a block on, stopping at what ends the epoch; it goes on
	// past a discontinuity the epoch rides through, and writes what it
	// passes in one piece.
	write := func(block []byte) (feedResult, bool) {
		written, at := 0, 0
		// A silence counts when the input stopped, not the ordinary wait
		// between blocks of a slow stream. It is kept until the clock says
		// what came after it, which may be blocks later: a steady sample
		// makes it a pause, a discontinuity a jump it would hide.
		if last := lastInput.Load(); last != 0 {
			if since := time.Since(time.Unix(0, last)); since > idleInput {
				silent, samplesAtSilence = since, watcher.steadySamples
			}
		}
		send := func(packets []byte) (feedResult, bool) {
			if len(packets) == 0 {
				return feedResult{}, false
			}
			writeStart.Store(time.Now().UnixNano())
			_, err := stdin.Write(packets)
			writeStart.Store(0)
			if err != nil {
				if ctx.Err() != nil {
					return feedResult{out: outStopped}, true
				}
				return feedResult{out: outExited, err: err}, true
			}
			lastInput.Store(time.Now().UnixNano())
			return feedResult{}, false
		}
		flush := func(to int) (feedResult, bool) {
			from := written
			written = max(written, to)
			return send(block[from:written])
		}
		for {
			ev, off := watcher.inspect(block[at:])
			off += at
			if seen := watcher.captions.Services; seen != reported {
				r.mu.Lock()
				r.captions.CEA608 |= seen.CEA608
				r.captions.CEA708 |= seen.CEA708
				r.mu.Unlock()
				reported = seen
			}
			if watcher.sound.says == saidOther && !unread {
				unread = true
				r.logger.InfoContext(r.ctx, "live channel's sound doesn't say its layout; it gets no silence while it is gone", "codec", watcher.current.Audio.Codec)
			}
			if gaps := watcher.takeKeyframeGaps(); len(gaps) > 0 {
				// Before FFmpeg has the keyframes: poll learns a target from
				// what was measured.
				r.mu.Lock()
				r.keys.add(gaps)
				r.mu.Unlock()
			}
			if !checked && watcher.baseline {
				// The epoch's first program map, which the watcher takes as
				// its baseline: it must fit the plan as a later change must.
				checked = true
				if err := r.programChange(watcher.current); err != nil {
					return feedResult{out: outProgramChanged, err: err}, true
				}
			}
			if watcher.steadySamples > samplesAtSilence {
				silent = 0
			}
			if ev == tsSoundGone || ev == tsSoundLeftOut {
				if res, done := flush(off); done {
					return res, true
				}
				if ev == tsSoundLeftOut {
					written = off + 188
				} else if res, done := send(watcher.silence()); done {
					return res, true
				}
			}
			if ev == tsSoundGone || ev == tsSoundLeftOut || ev == tsPicturesLost && !r.takeLoss() || ev == tsSoundReturned && !r.takeReturn() {
				if ev = watcher.pass(); ev == tsNothing {
					if at = off + 188; at < len(block) {
						continue
					}
					off = len(block)
				}
			}
			if ev == tsDiscontinuity {
				var rode bool
				if ev, rode = r.rideThrough(watcher, &hidden, &silent); rode {
					at = off + 188
					if at < len(block) {
						continue
					}
					off = len(block)
				}
			}
			if res, done := flush(off); done {
				return res, true
			}
			switch ev {
			case tsDiscontinuity:
				return feedResult{out: outDiscontinuity, rest: slices.Concat(watcher.tables.Head(), block[off:]), jump: watcher.jump}, true
			case tsProgramChanged:
				// The packet at off completed the new map, which head holds whole.
				return feedResult{out: outProgramChanged, rest: slices.Concat(watcher.tables.Head(), block[off+188:]), err: r.programChange(watcher.current)}, true
			case tsPictureChanged:
				info, picture := r.req.Info, watcher.video.picture
				info.Width, info.Height, info.FrameRate = picture.Width, picture.Height, picture.FrameRate
				info.VideoProfile, info.VideoLevel = picture.VideoProfile, picture.VideoLevel
				info.Chroma, info.BitDepth, info.Interlaced = picture.Chroma, picture.BitDepth, picture.Interlaced
				info.DynamicRange = picture.DynamicRange
				return feedResult{out: outProgramChanged, err: &livetv.StreamChangeError{Info: info, Cause: livetv.ErrStreamChanged}}, true
			case tsSetsChanged:
				return feedResult{out: outSetsChanged}, true
			case tsSoundReturned:
				return feedResult{out: outSoundReturned, rest: slices.Concat(watcher.tables.Head(), block[off:])}, true
			case tsPicturesLost:
				// The next epoch measures the clock across it.
				return feedResult{out: outPicturesLost, rest: slices.Concat(watcher.tables.Head(), block[off:]), jump: clockJump{from: watcher.lastPCR, to: -1}}, true
			case tsNotTransportStream:
				return feedResult{out: outNotTS}, true
			case tsCopyUnsafe:
				return feedResult{out: outCopyUnsafe, err: errors.New(watcher.copyUnsafe)}, true
			case tsAudioChanged:
				return feedResult{out: outAudioChanged, audio: watcher.audioSeen}, true
			}
			return feedResult{}, false
		}
	}
	gate := &keyGate{open: true}
	if r.req.Plan.Output() == livetv.OutputHEVC {
		gate = newKeyGate()
	}
	if carry = gate.pass(carry); len(carry) > 0 {
		if res, done := write(carry); done {
			return res
		}
	}
	mended := 0
	if r.mend != nil {
		mended = r.mend.repairs
	}
	var pictured time.Time // when a picture last began
	pictures := 0
	for {
		r.pace.waits()
		block, err := reader.Next(ctx)
		r.pace.got()
		switch {
		case ctx.Err() != nil:
			return feedResult{out: outStopped}
		case errors.Is(err, livetv.ErrRingLapped):
			return feedResult{out: outLapped}
		case errors.Is(err, io.EOF):
			if r.mend != nil {
				if res, done := write(gate.pass(r.mend.flush(nil))); done {
					return res
				}
			}
			return feedResult{out: outEOF}
		case err != nil:
			return feedResult{out: outReadFailed, err: err}
		}
		if r.mend != nil {
			block = r.mend.pass(block)
			if r.mend.repairs != mended {
				mended = r.mend.repairs
				r.logger.InfoContext(r.ctx, "live channel's video lacks packets; its picture stands still until the next keyframe", "times", mended)
			}
		}
		if gate.overdue(time.Now()) {
			return feedResult{out: outCopyUnsafe, err: errKeyframesTooFar}
		}
		if block = gate.pass(block); len(block) == 0 {
			continue
		}
		if res, done := write(block); done {
			return res
		}
		switch now := time.Now(); {
		case watcher.pictures != pictures:
			pictured, pictures = now, watcher.pictures
		case now.Sub(pictured) > firstSegmentTimeout/4:
			r.pictureless.Store(now.UnixNano())
		}
	}
}

// errTargetExceeded is a segment longer than its epoch's target duration,
// which a playlist may never change.
var errTargetExceeded = errors.New("segment longer than the target duration")

// poll takes in the segments a run finished (listed). It reports whether there was
// a new one, and errTargetExceeded for a segment longer than the epoch's target,
// which is not taken in.
func (r *rendition) poll(ep *epochState) (bool, error) {
	r.dropGone(ep)
	listed, err := r.listed(ep)
	if err != nil {
		return false, nil
	}

	r.mu.Lock()
	// The feed measured the keyframes before FFmpeg had them: keys covers
	// every segment FFmpeg has listed.
	last, target, keys := ep.read, ep.target, r.keys.clone()
	least := 0
	if r.req.Plan.VideoCopy && !ep.whole {
		// What is left of runs before it is no whole segment to learn from.
		least, target = target, 0
	}
	var served *runTracks // of the run before this one, if it is this one's first segment
	if r.cur != nil {
		served = r.cur.tracks
	}
	wentOn := ep.wentOn && last == 0 && r.req.Plan.VideoCopy // a conversion cuts as it is told
	r.mu.Unlock()
	starting := true // no player of whole segments has begun
	select {
	case <-r.ready:
		starting = false
	default:
	}
	learned, leaves := 0, false
	var format segmentFormat
	var fresh []segment
	var exceeded error
	for _, s := range listed {
		if s.seq <= last {
			continue
		}
		// Segments that left FFmpeg's playlist before it was read were
		// never served; their files go now rather than with the epoch.
		for missed := max(last+1, s.seq-ffmpegListSize*100); missed < s.seq; missed++ {
			_ = ep.root.Remove(segmentFile(r.req.Plan, missed))
		}
		// A segment that can't be read is not passed over, which would leave
		// a hole no player is told of: the run ends when it stays that way.
		if s.mp4() {
			if s.as, s.duration, err = ep.nextTracks(s.name, r.req.Plan.AudioChannels, served); err != nil {
				break
			}
		}
		if ep.codecs == "" && format.codecs == "" {
			format = r.readFirstSegment(ep, s)
		}
		if target == 0 {
			// A copy's first whole segment. The target is never more than
			// copyTargetMax, whatever a stream claims: a longer segment ends
			// the epoch, as it would any other.
			first := s.duration
			if s.mp4() {
				first = max(first, keys.cut()) // it was cut early (openingCut)
			}
			target = max(least, cmp.Or(r.servedTarget(ep, format, s), learnCopyTarget(first, keys)))
			learned = target
		}
		if s.rounded() > target {
			target = r.roomier(ep, target, max(s.rounded(), keys.room()))
		}
		if keys.uneven() && (s.mp4() || starting) {
			// The first ones of an H.265 copy end at each keyframe, and say little of those
			// that are cut later. And with a source that sends blocks, the first of any copy
			// is taken in before the feed has read far.
			target = r.roomier(ep, target, keys.room())
		}
		if s.rounded() > target && wentOn && len(fresh) == 0 {
			// It is the first of a run that went on in the epoch from its first part
			// (goOnLocked). It is the first of the next instead, as it is when nobody
			// takes parts.
			target = learnCopyTarget(s.duration, keys)
			learned, leaves = target, true
		}
		if learned > 0 {
			learned = target
		}
		if s.rounded() > target {
			exceeded = fmt.Errorf("%w: %.3f s against %d s", errTargetExceeded, s.duration, target)
			if r.req.Plan.VideoCopy {
				// The next epoch declares the cap: room for any gap between
				// keyframes a copy can hold, so a source whose gaps vary
				// costs one epoch, not one for each wider gap. A source that
				// needed more than the cap twice is given up (overCap).
				// A first epoch that measured a gap between keyframes past the
				// cap is given up at once: the source is spaced so, and a
				// second copy epoch would only spend the start's time.
				spaced := ep.number == 1 && keys.widest() > copyTargetMax+keyframeJitter
				if needed := max(int(math.Ceil(s.duration-0.05)), keys.room()); needed > copyTargetMax && (spaced || r.overCap(ep.number)) {
					exceeded = fmt.Errorf("%w: a segment of %.3f s needs a target of %d s, over %d s", errKeyframesTooFar, s.duration, needed, copyTargetMax)
				}
				r.mu.Lock()
				r.copyTarget = copyTargetMax
				r.mu.Unlock()
			}
			break
		}
		info, err := ep.root.Stat(s.name)
		if err != nil || !info.Mode().IsRegular() {
			break
		}
		s.size, s.file, s.run = info.Size()-s.lead.bytes, s.name, ep.runDir
		fresh = append(fresh, s)
		last = s.seq
	}
	if len(fresh) == 0 {
		r.mu.Lock()
		r.openLocked(ep)
		r.readyLocked(ep)
		r.changedLocked()
		r.mu.Unlock()
		return false, exceeded
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if format.codecs != "" {
		ep.segmentFormat = format
	}
	if leaves {
		r.nextEpochLocked(ep)
	}
	if learned > 0 {
		ep.target = learned
	}
	ep.read = last
	if r.pending == ep {
		// The run has a segment: what it writes is served from now on, as
		// more of the epoch before it or as the next.
		old := r.cur
		r.cur, r.pending = ep, nil
		switch {
		case old == nil:
			ep.n = r.firstEpoch
		case ep.goesOn(old):
			ep.takeOver(old)
		default:
			ep.n = old.n + 1
			r.leaveEpochLocked(old)
		}
	}
	ep.take(fresh, time.Now())
	r.counts = fresh[len(fresh)-1].counts
	r.tookSegmentsLocked(ep, fresh)
	r.pruneLocked(ep)
	r.openLocked(ep)
	r.readyLocked(ep)
	r.changedLocked()
	return true, exceeded
}

// listed are the segments a run finished: those its cutter made since they were
// last read, or what FFmpeg's own playlist lists.
func (r *rendition) listed(ep *epochState) ([]segment, error) {
	if ep.cut != nil {
		return ep.cut.after(ep.read), nil
	}
	f, err := ep.root.Open(ffmpegPlaylist)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return parseFFmpegPlaylist(io.LimitReader(f, 1<<20)), nil
}

// readyMedia is what the segments a player begins on an H.265 copy with last at least, but
// for pictures that come a little early. The first ones can be shorter than others
// (openingCut), and two of them less than a target duration.
const readyMedia = livetv.ReadySegments*copyCut*time.Second - 50*time.Millisecond

// readyLocked closes ready once a player can begin on the epoch: it has the
// segments, one of them of this run, and what lasts the gap known of the channel.
func (r *rendition) readyLocked(ep *epochState) {
	if r.cur != ep || ep.media == 0 {
		return
	}
	if segs := ep.wholes(); len(segs) < livetv.ReadySegments || segs[0].mp4() && durationOf(segs) < readyMedia {
		return
	}
	if now := time.Now(); now.Sub(r.began) >= maxCushionWait || ep.arrivals.cushioned(ep.target, now) {
		r.readyOnce.Do(func() { close(r.ready) })
		r.openOnce.Do(func() { close(r.opened) })
	}
}

// roomier raises an epoch's target duration for a longer segment to fit, and answers
// what it is then. It may while no player was told it, nor that of the epoch this run
// would go on in: those that take parts are told the longest there could be.
func (r *rendition) roomier(ep *epochState, target, needed int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ep.told || r.cur != nil && r.cur.told || !r.req.Plan.VideoCopy {
		return target
	}
	target = min(max(target, needed), copyTargetMax)
	if ep.target > 0 {
		ep.target = target
	}
	return target
}

// goesOn reports whether a run's segments can follow old's in one playlist:
// what a player set up for them fits, and they keep to the target duration,
// which a playlist may never change.
func (e *epochState) goesOn(old *epochState) bool {
	return !old.broken && e.plays(old.segmentFormat) && (!old.told || e.target <= old.target)
}

// servedTarget is the target duration of the epoch served now, for a copy's
// run whose first segment can go on in it, and 0 otherwise. What the run
// would learn by itself is often more, since more gaps between keyframes
// have been seen by now, and would cost the viewers their rewind window. A
// later segment that is too long after all ends the run, as any does.
func (r *rendition) servedTarget(ep *epochState, format segmentFormat, first segment) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending != ep || r.cur == nil || r.cur.broken || !format.plays(r.cur.segmentFormat) || first.rounded() > r.cur.target {
		return 0
	}
	return r.cur.target
}

// takeOver makes the epoch old's: its number, its segments and the start
// position its players were given. What the run writes comes after a
// discontinuity.
func (e *epochState) takeOver(old *epochState) {
	e.n, e.segs, e.going, e.last, e.splice = old.n, old.segs, old.going, old.last, old.splice
	if n := len(old.segs); n == 0 || old.segs[n-1].splice == old.splice {
		e.splice++ // or old left nothing, and there is none before it
	}
	e.target = max(e.target, old.target)
	e.told, e.whole = old.told, old.whole
	e.split, e.opened, e.given = old.split, old.opened, old.given
	e.shorts, e.tails = old.shorts, old.tails
	e.hold, e.gap = old.hold, old.gap
	e.version, e.rendered, e.renderedAt = old.version, old.rendered, old.renderedAt
	old.segs, old.going = nil, nil
}

// nextEpochLocked has a run that went on in the epoch before it begin one of its own, as
// if it had not.
func (r *rendition) nextEpochLocked(ep *epochState) {
	before := &epochState{runDir: ep.runDir, segs: ep.segs, going: ep.going}
	*ep = epochState{
		runDir: ep.runDir, n: ep.n + 1, segmentFormat: ep.segmentFormat,
		cut: ep.cut, opening: ep.opening, arrivals: ep.arrivals,
	}
	r.leaveEpochLocked(before)
}

// take puts segments that came just now at the end of the playlist.
func (e *epochState) take(fresh []segment, now time.Time) {
	e.put(fresh, now)
	e.whole = true
	for _, s := range fresh {
		e.arrivals.took(s.duration, now)
	}
	gap := e.arrivals.gap()
	need := holdBack(gap, e.target)
	if need > e.hold || (need < e.hold-holdDrop && e.arrivals.settled(now)) {
		e.hold, e.gap = need, gap
	}
}

// put puts finished segments at the end of the playlist, numbered on from the last
// whatever FFmpeg called them.
func (e *epochState) put(fresh []segment, now time.Time) {
	for i := range fresh {
		s := &fresh[i]
		e.last++
		s.seq, s.name, s.splice = e.last, fmt.Sprintf(segmentPattern, e.last)+filepath.Ext(s.file), e.splice
		s.start = e.media
		e.media += s.duration
		if e.last == 1 {
			e.opened = len(s.parts)
		}
		s.shorts, s.tails = e.shorts, e.tails
		if e.cut != nil && len(s.parts) == 0 {
			e.shorts++
		}
		if s.tail {
			e.tails++
		}
	}
	e.settleDates(now)
	e.segs = append(e.segs, fresh...)
	e.held += len(fresh)
	e.version++
}

// outage has the source measured afresh after an outage its run goes on
// over: that is not how the source sends.
func (e *epochState) outage() {
	e.arrivals = arrivals{known: e.arrivals.known}
	e.cut.measureAnew()
}

// measured is the longest gap in how the run's media came, and how often there was
// one to last. Whole segments come as far apart as they are long, from a channel that
// is sent evenly too, and only the parts of them tell the two apart.
func (e *epochState) measured() (gap float64, falls int) {
	gap, falls = min(e.arrivals.measured(), maxHoldGap), e.arrivals.falls(livetv.UnevenGap.Seconds())
	if e.cut == nil {
		return gap, falls
	}
	sent, times := e.cut.gap()
	if holdBack(sent, copyCut) == 0 {
		return min(gap, sent), times
	}
	return gap, min(falls, times)
}

// settleDates dates the run's first media, so that no segment is said to
// end after it came. A source begins with a burst of what it already had,
// and may send the same again when it is redialed: dated from the first
// segment on, the newest would lie half a minute ahead of the clock. How
// large a burst is shows as it comes, so the dates move back while it does.
func (e *epochState) settleDates(now time.Time) {
	if from := now.Add(-seconds(e.media)); e.dated.IsZero() || from.Before(e.dated) {
		e.dated = from
	}
}

// edge is the least a session that may rewind is given, whatever its
// window. A source that comes in bursts needs more than the live edge: a
// player that starts at the hold-back just before one is that much further
// from the end just after.
func (e *epochState) edge() time.Duration {
	edge := edgeOf(e.target)
	if e.hold > 0 {
		edge = max(edge, time.Duration(2*e.hold)*time.Second)
	}
	return edge
}

// wholes are the segments a playlist of whole segments can list. They are not the caller's.
func (e *epochState) wholes() []segment { return e.wholesOf(e.segs) }

func (e *epochState) wholesOf(segs []segment) []segment {
	if e.tails == 0 {
		return segs
	}
	return slices.DeleteFunc(slices.Clone(segs), func(s segment) bool { return s.tail })
}

// past is how many of the oldest segments a window of the whole ones leaves out.
func (e *epochState) past(window time.Duration) int {
	wholes := e.wholes()
	gone := len(wholes) - len(windowOf(wholes, window, e.target))
	if gone == 0 {
		return 0
	}
	return 1 + slices.IndexFunc(e.segs, func(s segment) bool { return s.seq == wholes[gone-1].seq })
}

// view is what of the epoch a session with this window is given, and where
// in it a player should start.
//
// A window of 0 is the live edge alone, and a permission: a profile held to
// it may not look back at what was on before. So it never grows for an
// uneven source, and it is held to the clock as well as to the length of
// the segments, which after an outage would reach back over it. The start
// position is fitted into it instead, where the next burst still leaves the
// player inside.
func (e *epochState) view(window time.Duration) (segs []segment, start time.Duration) {
	return e.viewOf(window, 0, false)
}

// viewOf is view, with the tails among the segments or without them, and never less than
// least where there is so much.
func (e *epochState) viewOf(window, least time.Duration, tails bool) (segs []segment, start time.Duration) {
	if window > 0 {
		window = max(window, e.edge())
	}
	if segs = e.segs[e.past(max(window, least)):]; !tails {
		segs = e.wholesOf(segs)
	}
	if window > 0 {
		return segs, startOffset(segs, e.hold, e.target)
	}
	edge := max(edgeOf(e.target), least)
	if n := len(segs); n > 0 {
		oldest := segs[n-1].end().Add(-edge - time.Second)
		for i, s := range slices.Backward(segs) {
			if s.date().Before(oldest) {
				segs = segs[i+1:]
				break
			}
		}
	}
	return segs, startOffset(segs, min(e.hold, int(edge.Seconds()-e.gap)), e.target)
}

func (r *rendition) readFirstSegment(ep *epochState, s segment) segmentFormat {
	f, err := ep.root.Open(s.name)
	if err != nil {
		return segmentFormat{}
	}
	defer func() { _ = f.Close() }()
	if s.mp4() {
		init, _ := readBounded(ep.root, ffmpegInit)
		return mp4FormatOf(init, f, s.duration)
	}
	head, _ := io.ReadAll(io.LimitReader(f, 16<<20))
	return formatOf(head, s.duration)
}

// readBounded is a small file of a run.
func readBounded(root *os.Root, name string) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxBoxBytes))
}

// keepWindowLocked is what the rendition holds: the server's window, cut by
// the sweeper.
func (r *rendition) keepWindowLocked() time.Duration {
	window := r.req.Window
	if r.capWindow > 0 && (window <= 0 || r.capWindow < window) {
		window = r.capWindow
	}
	return window
}

// pruneLocked takes the segments that fell out of the window out of the
// playlist; their files go after the grace.
func (r *rendition) pruneLocked(ep *epochState) {
	r.leaveLocked(ep, ep.past(max(r.keepWindowLocked(), ep.edge(), r.quickEdge(ep))))
}

// leaveLocked takes the n oldest segments out of the playlist, to be
// deleted after the grace, and returns their bytes.
func (r *rendition) leaveLocked(ep *epochState, n int) int64 {
	if n <= 0 {
		return 0
	}
	at := time.Now().Add(time.Duration(leavingGrace*ep.target) * time.Second)
	var bytes int64
	for _, s := range ep.segs[:n] {
		ep.going = append(ep.going, leavingSegment{segment: s, at: at})
		bytes += s.onDisk()
	}
	ep.segs = slices.Delete(ep.segs, 0, n)
	ep.version++
	return bytes
}

// dropGone deletes the segments whose grace has passed.
func (r *rendition) dropGone(ep *epochState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	keep := ep.going[:0]
	for _, g := range ep.going {
		if now.Before(g.at) {
			keep = append(keep, g)
			continue
		}
		r.removeLocked(g.segment)
	}
	ep.going = keep
}

// removeLocked deletes a segment that is not served any more, and with the
// last of a run that is over, the run's directory.
func (r *rendition) removeLocked(s segment) {
	_ = s.run.root.Remove(s.file)
	s.run.held--
	r.settleDirLocked(s.run)
}

// settleDirLocked lets a run's directory go once nothing needs it.
func (r *rendition) settleDirLocked(d *runDir) {
	if !d.over || d.held > 0 {
		return
	}
	if i := slices.Index(r.dirs, d); i >= 0 {
		r.dirs = slices.Delete(r.dirs, i, i+1)
		_ = d.root.Close()
		r.p.cfg.Scratch.RetireEpoch(r.req.IngestID, r.id, d.number)
	}
}

// retire notes that a run is over. The segments it made are served until a
// run that begins another epoch has one.
func (r *rendition) retire(ep *epochState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeGrowingLocked(ep)
	if r.pending == ep {
		r.pending = nil
	}
	if !ep.broken {
		ep.cut = nil // what it had of the next segment will never be whole
	}
	ep.over = true
	r.settleDirLocked(ep.runDir)
}

// leaveEpochLocked stops serving an epoch: the directories go with all that
// is in them.
func (r *rendition) leaveEpochLocked(ep *epochState) {
	gone := ep.segs
	for _, g := range ep.going {
		gone = append(gone, g.segment)
	}
	ep.segs, ep.going = nil, nil
	if ep.broken {
		ep.cut = nil
		ep.held--
		r.settleDirLocked(ep.runDir)
	}
	for _, s := range gone {
		s.run.held--
		r.settleDirLocked(s.run)
	}
}

// finish ends the rendition: no process is left (runEpoch saw to it), and
// its files go.
func (r *rendition) finish(err error) {
	r.cancel(errStopRequested)
	r.mu.Lock()
	r.ended = true
	r.err = err
	for _, d := range r.dirs {
		_ = d.root.Close()
	}
	r.dirs = nil
	r.mu.Unlock()
	r.p.cfg.Scratch.unregister(r)
	if rmErr := r.p.cfg.Scratch.removeRendition(r.req.IngestID, r.id); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
		r.logger.WarnContext(context.WithoutCancel(r.ctx), "live segments could not be removed", "error", rmErr)
	}
	r.releaseEncoderOnce()
	r.p.forget(r)
	r.readyOnce.Do(func() { close(r.ready) })
	r.openOnce.Do(func() { close(r.opened) })
	r.mu.Lock()
	r.changedLocked()
	r.mu.Unlock()
	close(r.done)
}

func (r *rendition) releaseEncoderOnce() {
	r.mu.Lock()
	release := r.releaseEncoder
	r.releaseEncoder = nil
	r.mu.Unlock()
	if release != nil {
		release()
	}
}

// ID is livetv.Rendition.ID.
func (r *rendition) ID() string { return r.id }

// Plan is livetv.Rendition.Plan.
func (r *rendition) Plan() livetv.RenditionPlan { return r.req.Plan }

// Inventory is livetv.Rendition.Inventory.
func (r *rendition) Inventory() livetv.Inventory {
	r.mu.Lock()
	defer r.mu.Unlock()
	return livetv.Inventory{Captions: r.captionNamesLocked()}
}

// Epoch is livetv.Rendition.Epoch.
func (r *rendition) Epoch() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur == nil {
		return 0
	}
	return r.cur.n
}

// Ready is livetv.Rendition.Ready.
func (r *rendition) Ready() <-chan struct{} { return r.ready }

// Done is livetv.Rendition.Done.
func (r *rendition) Done() <-chan struct{} { return r.done }

// Err is livetv.Rendition.Err: nil after Stop.
func (r *rendition) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Master is livetv.Rendition.Master; nil until the first segment exists.
func (r *rendition) Master() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur == nil || r.ended || len(r.cur.segs) == 0 {
		return nil
	}
	return r.masterLocked(r.cur.segmentFormat)
}

func (r *rendition) masterLocked(format segmentFormat) []byte {
	plan := r.req.Plan
	if format.codecs == "" {
		format.codecs = defaultVideoCodecs
		if plan.Output() == livetv.OutputHEVC {
			format.codecs = defaultHEVCCodecs
		}
		if plan.AudioCodec != "" {
			format.codecs += audioCodecs
		}
	}
	if format.width <= 0 || format.height <= 0 {
		format.width, format.height = plan.Width, plan.Height
	}
	return masterPlaylist(r.cur.n, format, r.bandwidthLocked(), plan, r.captionNamesLocked())
}

// captionNamesLocked are the captions the rendition carries: the stream's, but
// for a conversion that drops pictures.
func (r *rendition) captionNamesLocked() []string {
	if r.req.Plan.HalfRate {
		return nil
	}
	return captionNames(r.captions)
}

// bandwidthLocked is the peak bitrate of the epoch's segments, or the
// plan's ceiling before there is one.
func (r *rendition) bandwidthLocked() int64 {
	peak := 0.0
	for _, s := range r.cur.segs {
		if s.duration > 0.5 {
			peak = max(peak, float64(s.size)*8/s.duration)
		}
	}
	if peak > 0 {
		return int64(peak)
	}
	plan := r.req.Plan
	if plan.VideoCopy {
		return 8_000_000 + max(plan.AudioBitrate, AudioBitrate)
	}
	return plan.VideoBitrate + max(plan.AudioBitrate, AudioBitrate)
}

// servedLocked is the epoch a fetch names, or why it cannot be served.
func (r *rendition) servedLocked(epoch int64) (*epochState, error) {
	switch {
	case r.ended:
		return nil, livetv.ErrIngestEnded
	case epoch > 0 && !r.req.Plan.Output().HasEpoch(epoch):
		// The channel's other output's, which this player left.
		return nil, livetv.ErrEpochRetired
	case epoch > 0 && epoch < r.firstEpoch:
		// An earlier rendition's on the same ingest: retired, so a player
		// loads the master again rather than finding another timeline.
		return nil, livetv.ErrEpochRetired
	case r.cur == nil || epoch <= 0 || epoch > r.cur.n:
		return nil, livetv.ErrNotFound
	case epoch < r.cur.n:
		return nil, livetv.ErrEpochRetired
	}
	return r.cur, nil
}

// Playlist is livetv.Rendition.Playlist.
func (r *rendition) Playlist(_ context.Context, epoch int64, window time.Duration) (livetv.Playlist, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ep, err := r.servedLocked(epoch)
	if err != nil {
		return livetv.Playlist{}, err
	}
	if !ep.whole {
		// Only parts of a first segment, or what runs that ended within theirs left. For who
		// asks for this one that is nothing yet: the target duration it names may not change.
		return livetv.Playlist{}, livetv.ErrNotFound
	}
	if window > 0 && r.capWindow > 0 {
		window = min(window, r.capWindow)
	}
	return r.playlistLocked(ep, window), nil
}

func (r *rendition) playlistLocked(ep *epochState, window time.Duration) livetv.Playlist {
	ep.told = true
	if ep.renderedAt != ep.version {
		ep.rendered, ep.renderedAt = nil, ep.version
	}
	if out, ok := ep.rendered[window]; ok {
		return out
	}
	segs, start := ep.view(window)
	out := livetv.Playlist{StartOffset: start, Hold: time.Duration(ep.hold) * time.Second}
	out.Body = renderPlaylist(segs, ep.target, out.StartOffset)
	if len(segs) > 0 {
		out.WindowStart, out.LiveEdge = segs[0].date(), segs[len(segs)-1].date()
	}
	if ep.rendered == nil {
		ep.rendered = map[time.Duration]livetv.Playlist{}
	}
	// A few windows at most: the server's, the live edge, and a restricted
	// profile's.
	ep.rendered[window] = out
	return out
}

// OpenSegment is livetv.Rendition.OpenSegment. A segment that left the
// playlist is still served during its grace.
func (r *rendition) OpenSegment(_ context.Context, epoch int64, name string) (livetv.Segment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ep, err := r.servedLocked(epoch)
	if err != nil {
		return livetv.Segment{}, err
	}
	if quickName.MatchString(name) {
		return r.openQuickLocked(ep, name)
	}
	picture, track := trackOf(name)
	run, file, as, known := ep.locate(picture)
	if !known {
		return livetv.Segment{}, livetv.ErrNotFound
	}
	if filepath.Ext(file) != ".ts" {
		f, size, err := openTrack(run.root, file, track, as)
		if err != nil {
			return livetv.Segment{}, livetv.ErrNotFound
		}
		return livetv.Segment{ReadSeekCloser: f, Size: size, ContentType: livetv.SegmentContentType(name)}, nil
	}
	if s, _ := ep.find(picture); s.lead.bytes > 0 {
		return openBytes(run.root, file, s.lead.bytes, s.lead.bytes+s.size)
	}
	f, err := run.root.Open(file)
	if err != nil {
		return livetv.Segment{}, livetv.ErrNotFound
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return livetv.Segment{}, livetv.ErrNotFound
	}
	return livetv.Segment{ReadSeekCloser: f, Size: info.Size(), ContentType: livetv.SegmentContentType(name)}, nil
}

// locate is the run and the file of a name a playlist of the epoch gave: a
// segment's, with how its tracks are served, or the init file of a run it still
// has segments of.
func (e *epochState) locate(name string) (run *runDir, file string, as servedTracks, known bool) {
	if segmentName.MatchString(name) {
		s, known := e.find(name)
		return s.run, s.file, s.as, known && !s.tail
	}
	if !initNames.MatchString(name) {
		return nil, "", servedTracks{}, false
	}
	has := func(s segment) bool { return s.mp4() && initName(s.run.number) == name }
	if i := slices.IndexFunc(e.segs, has); i >= 0 {
		return e.segs[i].run, ffmpegInit, servedTracks{}, true
	}
	if i := slices.IndexFunc(e.going, func(g leavingSegment) bool { return has(g.segment) }); i >= 0 {
		return e.going[i].run, ffmpegInit, servedTracks{}, true
	}
	return nil, "", servedTracks{}, false
}

// nextTracks takes the next segment of the run, in an H.265 copy, and says how
// its tracks are served and how long it is. FFmpeg counts that from keyframe to
// keyframe, and players from the first picture shown to the last. after is the
// run before this one, nil for none.
func (e *epochState) nextTracks(file string, channels int, after *runTracks) (as servedTracks, length float64, err error) {
	if e.tracks == nil {
		init, err := readBounded(e.root, ffmpegInit)
		if err != nil {
			return as, 0, err
		}
		if e.tracks, err = newRunTracks(init, channels, after); err != nil {
			return as, 0, err
		}
	}
	return e.tracks.next(e.root, file)
}

// find is the segment a playlist of the epoch gave name.
func (e *epochState) find(name string) (segment, bool) {
	if i := slices.IndexFunc(e.segs, func(s segment) bool { return s.name == name }); i >= 0 {
		return e.segs[i], true
	}
	if i := slices.IndexFunc(e.going, func(g leavingSegment) bool { return g.name == name }); i >= 0 {
		return e.going[i].segment, true
	}
	return segment{}, false
}

// Stop is livetv.Rendition.Stop.
func (r *rendition) Stop(ctx context.Context) error {
	r.cancel(errStopRequested)
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// The scratch's view (tenant).

func (r *rendition) renditionID() string  { return r.id }
func (r *rendition) startedAt() time.Time { return r.began }

func (r *rendition) dirBytes() int64 {
	return r.p.cfg.Scratch.renditionBytes(r.req.IngestID, r.id)
}

func (r *rendition) leaving() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for _, e := range []*epochState{r.cur, r.pending} {
		if e == nil {
			continue
		}
		for _, g := range e.going {
			n += g.onDisk()
		}
	}
	return n
}

// hurry deletes the segments on their way out now: the disk is short.
func (r *rendition) hurry() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ep := range []*epochState{r.cur, r.pending} {
		if ep == nil {
			continue
		}
		for _, g := range ep.going {
			r.removeLocked(g.segment)
		}
		ep.going = nil
	}
}

// shed takes the oldest segments out of the playlist, keeping the live
// edge, until want bytes are on their way out, and serves the window that
// is left from now on.
func (r *rendition) shed(want int64) (freed int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ep := r.cur
	if ep == nil || r.ended {
		return 0
	}
	most, drop := ep.past(max(ep.edge(), r.quickEdge(ep))), 0
	for drop < most && freed < want {
		freed += ep.segs[drop].onDisk()
		drop++
	}
	if drop == 0 {
		return 0
	}
	r.leaveLocked(ep, drop)
	r.capWindow = max(durationOf(ep.wholes()), ep.edge())
	return freed
}

// relax gives back the window the sweeper cut: the playlist grows back to
// the server's window as segments come.
func (r *rendition) relax() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.capWindow = 0
}

func (r *rendition) evict(err error) {
	r.cancel(err)
}
