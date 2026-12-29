// Package hub shares one upstream stream between every viewer of a live
// channel on this server, subject to the source limit and playback policy.
// It owns each ingest's feed, ring, outputs and claim (livetv.Owners).
//
// The rule every path keeps is that a claim, once taken, is given back
// exactly once, by the goroutine that runs the ingest, after its feed has
// returned and so after its upstream connection is closed. Every way an
// ingest ends (its last viewer's grace period, a failed start, a feed that
// failed for good, a channel switch at a full limit, a source change, the
// server stopping) only cancels that goroutine. The model check in
// formal/live-hub-slots describes this and the release-first switch, and
// formal/live-hub-outputs the two outputs of one ingest.
package hub

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

var _ livetv.Hub = (*Hub)(nil)

// Config is what a Hub is made of. Parts is read when a viewer joins, not
// when the hub is made: the parts are built in any order.
type Config struct {
	// Parts gives the hub its neighbors: Sources (a source's limit and
	// config generation), Feeder, Planner and Packager. A join while one of
	// them is missing is livetv.ErrNotAvailable.
	Parts *livetv.Parts
	// Owners counts the limits. Required.
	Owners livetv.Owners
	// OwnsLease checks the coordinator's local deadline under the hub
	// lock. It must not block. Nil is for a standalone hub.
	OwnsLease func() bool
	// NewRing makes an ingest's ring; NewRing (livetv.RingBytes) when nil.
	NewRing func() livetv.Ring
	// TranscodeCapacity reads the current playback policy before a new encode:
	// 0 disables transcoding. How many run at once is for the packager to say.
	// A standalone hub may transcode.
	TranscodeCapacity func() int
	// MayConvert, when set, is asked before a stream is converted: an
	// administrator can turn off what costs most, and a small server cannot
	// do all of it. Its error is the start's, or ends the output.
	MayConvert func(ctx context.Context, info livetv.StreamInfo, plan livetv.RenditionPlan) error
	// Settings supplies the timeshift window at startup.
	Settings func(context.Context) (tv.Settings, error)
	// OnCapacityChanged is told that the streams in use changed, at most
	// once a second however often they do (tv.Events.CapacityChanged).
	OnCapacityChanged func(context.Context)
	// Gaps keeps how unevenly channels arrive past the hub's life. Nil keeps
	// it in memory alone.
	Gaps GapStore
	// Grace and StartTimeout default to livetv.GracePeriod and
	// livetv.StartTimeout; tests shorten them.
	Grace, StartTimeout time.Duration
	// CapacityEvery is the least time between two capacity events; a
	// second by default.
	CapacityEvery time.Duration
	// CooldownBase, CooldownMax, MaxEpochsPerHour and EpochCheck default to
	// the package's constants (cooldown.go); tests shorten them.
	CooldownBase, CooldownMax time.Duration
	MaxEpochsPerHour          int
	EpochCheck                time.Duration
	// Now is the clock of the cooldown; time.Now when nil.
	Now func() time.Time
	// Allowance reads what an account may watch and its priority, when a source
	// is full: a start may then end a channel that ranks below it (outrank.go).
	// Nil ends no watched channel.
	Allowance func(ctx context.Context, userID int) (livetv.Allowance, error)
	// Logger takes a line when a channel begins and ends a rest, and when one
	// that arrived unevenly ends; nil is
	// slog.Default().
	Logger *slog.Logger
}

// Hub runs the ingests of the API server holding the live TV lease.
type Hub struct {
	cfg Config
	// life is what every ingest's context derives from; Close cancels it.
	life     context.Context //nolint:containedctx // the hub's own lifetime, which outlives every request that joins it.
	stop     context.CancelFunc
	capacity *folder
	ender    atomic.Pointer[SessionEnder]
	admitter atomic.Pointer[TranscodeAdmitter]
	// epochChecks counts the epoch checks of running ingests, for a test to
	// wait on.
	epochChecks atomic.Int64
	running     sync.WaitGroup

	mu         sync.Mutex
	closed     bool
	suspended  bool
	generation uint64
	byChannel  map[string]*ingest
	byID       map[string]*ingest
	sessions   map[string]*ingest
	// ending are the ingests that ended and still hold their claim: their
	// feed has not returned yet. By ingest id.
	ending map[string]*ingest
	// notifying retains why a session ended and what it played until the
	// session service records its end, even if the claim has already been
	// given back. By session id.
	notifying map[string]parting
	// released are the sessions a claim round ended to make room: those a switch
	// leaves, and those of a channel that was outranked.
	released []*farewell
	// joining are the starts on their way, by session id, and holds the
	// connections kept for those that ended a channel (outrank.go).
	joining map[string]watcher
	holds   map[string]*hold
	// cooldowns are the channels' outputs resting after their packager
	// failed (cooldown.go).
	cooldowns map[restKey]*cooldown
	// known is what each channel's stream was when it last ran here, by
	// channel id (known.go).
	known map[string]knownStream
	// gaps is how unevenly each channel was found to arrive by each of its
	// outputs (known.go).
	gaps map[restKey]livetv.ChannelGap
	// recalled are the channels whose kept gaps were read (Config.Gaps).
	recalled map[string]bool
	// logs are the rest lines made under mu, written once it is let go
	// (takeLogsLocked): a slow log must not hold every join and leave.
	logs []func()
}

// SessionEnder is told which attached sessions the hub ended, and why: a
// feed that failed for good, a source that changed, the server stopping. A
// session the viewer left, or one whose start failed, is not among them.
type SessionEnder func(ctx context.Context, sessionIDs []string, reason livetv.EndReason)

// TranscodeAdmitter admits and charges the transcode a running ingest is
// about to become, as a join that started one is (AccountLimits): it charges
// one of the ingest's attached sessions whose account may transcode, and
// answers the refusal when none may. An ingest planned again from a copy to
// a transcode while viewers watch asks it first.
type TranscodeAdmitter func(ctx context.Context, sessionIDs []string) error

// ingest is one channel's running upstream. Every field but the immutable
// ones is guarded by Hub.mu.
type ingest struct {
	id, channelID, sourceID string
	// source is as it was when the ingest was claimed: a rest it begins ends
	// once the source is edited.
	source    livetv.Source
	claimedAt time.Time
	ring      livetv.Ring
	window    time.Duration
	// life is what its outputs' contexts derive from, and cancel ends it.
	life   context.Context //nolint:containedctx // the ingest's own lifetime, which outlives the request that opened it.
	cancel context.CancelFunc
	// packaging counts its outputs' goroutines.
	packaging sync.WaitGroup

	viewers map[string]*viewer
	// opener is the session whose join claimed the ingest.
	opener string
	// outputs are its outputs, ended ones included until another of their
	// kind starts. encoder is the one that converts, also while its start waits
	// for a place and while it stops. lastEpoch is the last epoch each kind
	// served.
	outputs   map[livetv.Output]*output
	encoder   *output
	lastEpoch map[livetv.Output]int64
	// refused is what viewers who wait on a start are answered, when that is
	// theirs alone.
	refused map[string]error

	// info is what an output was last planned from, and latest what the feed,
	// or a packager, last said of the stream.
	info, latest livetv.StreamInfo
	// found is latest for who may not take h.mu.
	found        atomic.Pointer[livetv.StreamInfo]
	reconnecting bool
	// redials are when the feed lost its upstream and redialed it, over
	// the last hour: each may give the packager a new epoch (epochs).
	redials []time.Time
	ended   bool
	// stopped is an ingest an administrator stopped: nothing failed, and
	// the channel does not rest whatever its rendition ends with.
	stopped bool
	// outranked is an ingest that ended for a start that ranked above it.
	outranked  bool
	grace      *time.Timer
	graceSince time.Time

	// known is closed once the stream is, and every viewer who waited has an
	// output (placed), or the ingest ended first. startClosed is set once an
	// output started, and startErr is why none did.
	known       chan struct{}
	placed      bool
	startClosed bool
	startErr    error
	// answered is set once a viewer was let in, which one whose player takes parts is
	// before an output started.
	answered bool
	// packaged is set once an output has started, somebody was let in on one before
	// that, or none was wanted as the channel opened. Only a packager that opens it reads all the source opened with.
	packaged bool
	// done is closed once the ingest's claim is given back; feedClosed
	// once its feed returned, its upstream connection closed (connClosed
	// set under h.mu), which may be well before (its packager stopping).
	done       chan struct{}
	feedClosed chan struct{}
	connClosed bool
	// health is what the playback reports show (report.go).
	health ingestHealth
}

// New makes a hub. It starts nothing until a viewer joins.
func New(cfg Config) *Hub {
	if cfg.NewRing == nil {
		cfg.NewRing = NewRing
	}
	if cfg.Grace <= 0 {
		cfg.Grace = livetv.GracePeriod
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = livetv.StartTimeout
	}
	if cfg.CapacityEvery <= 0 {
		cfg.CapacityEvery = time.Second
	}
	if cfg.CooldownBase <= 0 {
		cfg.CooldownBase = CooldownBase
	}
	if cfg.CooldownMax <= 0 {
		cfg.CooldownMax = CooldownMax
	}
	if cfg.MaxEpochsPerHour <= 0 {
		cfg.MaxEpochsPerHour = MaxEpochsPerHour
	}
	if cfg.EpochCheck <= 0 {
		cfg.EpochCheck = epochCheckEvery
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	life, stop := context.WithCancel(context.Background())
	h := &Hub{cfg: cfg, life: life, stop: stop,
		byChannel: map[string]*ingest{}, byID: map[string]*ingest{}, sessions: map[string]*ingest{}, ending: map[string]*ingest{},
		joining: map[string]watcher{}, holds: map[string]*hold{},
		notifying: map[string]parting{}, cooldowns: map[restKey]*cooldown{}, known: map[string]knownStream{}, gaps: map[restKey]livetv.ChannelGap{}, recalled: map[string]bool{}}
	h.capacity = newFolder(cfg.CapacityEvery, func() {
		if cfg.OnCapacityChanged != nil {
			cfg.OnCapacityChanged(context.Background())
		}
	})
	return h
}

// SetTranscodeAdmitter sets who admits a running ingest's change to a
// transcode. With none, the change is not admitted by account.
func (h *Hub) SetTranscodeAdmitter(fn TranscodeAdmitter) {
	if fn == nil {
		h.admitter.Store(nil)
		return
	}
	h.admitter.Store(&fn)
}

// SetSessionEnder sets who is told of the sessions the hub ends.
func (h *Hub) SetSessionEnder(fn SessionEnder) {
	if fn == nil {
		h.ender.Store(nil)
		return
	}
	h.ender.Store(&fn)
}

// EndReason is why a session ended, while the session service has not recorded
// it yet. An empty reason leaves the records authoritative.
func (h *Hub) EndReason(sessionID string) livetv.EndReason {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.notifying[sessionID].reason
}

func (h *Hub) tell(ctx context.Context, ended ...*farewell) {
	for _, e := range ended {
		if e == nil {
			continue
		}
		if fn := h.ender.Load(); fn != nil {
			(*fn)(context.WithoutCancel(ctx), e.ids, e.reason)
		}
		h.mu.Lock()
		for _, id := range e.ids {
			delete(h.notifying, id)
		}
		h.mu.Unlock()
	}
}

func (h *Hub) ownsLeaseLocked() bool {
	return !h.suspended && (h.cfg.OwnsLease == nil || h.cfg.OwnsLease())
}

// maxClaimRounds bounds the claim loop of one join. Each round after the
// first waited for one ingest to give back the slot of a limit that refused
// it; past this the join gives up. maxClosingWaits bounds the waits for a
// channel of the source to close before the claim (closing, released first,
// or unwatched) or for a start that a connection is kept for (hold), which no
// limit refused: past it the join answers the source as unavailable for now.
const (
	maxClaimRounds  = 8
	maxClosingWaits = 64
)

// Join attaches a session to its channel's ingest, in the order
// livetv.Hub documents: join a running ingest, else claim (on a switch
// within one playlist source, after giving up the replaced session's own
// ingest when it is that ingest's only viewer; else giving up an ingest in
// its grace period, then, on a switch, the replaced session's own ingest,
// when that frees the limit that refused; else ending a watched ingest that
// ranks below this start, outrank.go), then plan once the feed is
// ready. It returns once the ingest has its rendition, or its start
// failed. A repeat of a join for a session already attached answers its
// attachment and takes nothing more.
//
// A conversion that is refused says why the player was not given the channel's
// H.265 instead, when that is copied for others (livetv.NotGivenHEVCError).
func (h *Hub) Join(ctx context.Context, req livetv.JoinRequest) (livetv.Attachment, error) {
	out, err := h.join(ctx, req)
	refused := livetv.ConversionRefused(err)
	if refused {
		if why := h.notGivenHEVC(req); why != "" {
			return out, &livetv.NotGivenHEVCError{Err: err, Why: why}
		}
	}
	// A rest of the whole channel holds for its copy as well. Of two outputs that
	// rest, the one that is back first is named.
	own, rests := errors.AsType[*CooldownError](err)
	if rests && !own.whole || refused && !rests {
		if rest := h.hevcRest(ctx, req); rest != nil && (!rests || rest.Until.Before(own.Until)) {
			err = rest
		}
	}
	return out, err
}

func (h *Hub) join(ctx context.Context, req livetv.JoinRequest) (livetv.Attachment, error) {
	if req.SessionID == "" || req.ChannelID == "" || req.SourceID == "" {
		return livetv.Attachment{}, livetv.ErrInvalid
	}
	parts := h.cfg.Parts
	if parts == nil || parts.Sources == nil || parts.Feeder == nil || parts.Planner == nil || parts.Packager == nil {
		return livetv.Attachment{}, livetv.ErrNotAvailable
	}
	var source livetv.Source
	var settings tv.Settings
	var generation uint64
	loaded := false
	var out livetv.Attachment
	// refused is the last limit a claim met, answered when the rounds run
	// out.
	var refused error
	// mayNot refuses the transcode a start of the channel would need. It
	// does not hold for one that somebody else started meanwhile.
	var mayNot error
	// full is what this start does about a source with no connection left.
	var full contest
	done := h.arriving(req)
	defer done()
	round, waits := 0, 0
	for {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return livetv.Attachment{}, livetv.ErrServerStopping
		}
		if err := ctx.Err(); err != nil {
			// A start that was given up claims nothing from then on: the
			// player's next one may already be claiming.
			h.mu.Unlock()
			return livetv.Attachment{}, err
		}
		if !h.ownsLeaseLocked() || (loaded && generation != h.generation) {
			h.mu.Unlock()
			return livetv.Attachment{}, livetv.ErrCoordination
		}
		if in := h.sessions[req.SessionID]; in != nil {
			h.letGoLocked(req.SessionID)
			h.mu.Unlock()
			out.Shared = true
			return h.finishJoin(ctx, in, req, out)
		}
		if in := h.byChannel[req.ChannelID]; in != nil {
			h.attachLocked(in, req)
			h.letGoLocked(req.SessionID)
			logs := h.takeLogsLocked()
			h.mu.Unlock()
			writeLogs(logs)
			h.capacity.Poke()
			out.Shared = true
			return h.finishJoin(ctx, in, req, out)
		}
		if mayNot != nil {
			h.mu.Unlock()
			return livetv.Attachment{}, mayNot
		}
		// Access has already been checked for this viewer. Only a claim
		// needs source configuration and limits. Release the lock while
		// reading them and check again for a concurrent starter.
		if !loaded {
			generation = h.generation
			h.mu.Unlock()
			var err error
			source, err = parts.Sources.GetPlaybackSource(ctx, req.SourceID)
			if err != nil {
				return livetv.Attachment{}, err
			}
			settings, err = h.cfg.Settings(ctx)
			if err != nil {
				return livetv.Attachment{}, err
			}
			mayNot = h.mayTranscode(ctx, req, source)
			loaded = true
			continue
		}
		// A start that ended a channel for its connection goes on to claim it.
		if round > maxClaimRounds && h.holds[req.SessionID] == nil {
			h.mu.Unlock()
			return livetv.Attachment{}, refused
		}
		if waits > maxClosingWaits {
			h.mu.Unlock()
			return livetv.Attachment{}, livetv.ErrUpstreamUnavailable
		}
		in, freeing, err := h.claimLocked(ctx, req, source, settings, &out)
		var before func(context.Context)
		if freeing == nil && sourceFull(err) {
			freeing, before = full.stepLocked(h, req, source, settings.LiveTieBreak, &out)
		}
		released := h.takeReleasedLocked()
		logs := h.takeLogsLocked()
		h.mu.Unlock()
		writeLogs(logs)
		h.tell(ctx, released...)
		if before != nil {
			before(ctx)
			continue
		}
		if freeing != nil {
			if err != nil {
				refused = err
				round++
			} else {
				waits++
			}
			if err := wait(ctx, freeing); err != nil {
				return livetv.Attachment{}, err
			}
			continue
		}
		if err != nil {
			return livetv.Attachment{}, err
		}
		h.capacity.Poke()
		return h.finishJoin(ctx, in, req, out)
	}
}

// claimLocked claims the channel and starts its ingest. When a slot is
// being given back first, it answers what to wait for before the next
// round (with the limit that refused, if one did); when nothing can be
// given back, the refusal. The caller holds h.mu.
func (h *Hub) claimLocked(ctx context.Context, req livetv.JoinRequest, source livetv.Source, settings tv.Settings, out *livetv.Attachment) (*ingest, <-chan struct{}, error) {
	if prior := h.endingChannelLocked(req.ChannelID); prior != nil {
		// The channel's last ingest is still closing its connection and
		// holds the claim: wait for it, then claim.
		return nil, prior.done, nil
	}
	resting := []livetv.Output{wholeChannel, h.expectedLocked(req, source)}
	if req.Capabilities.TakesDirect(h.known[req.ChannelID].info) {
		resting = resting[:1] // no output is needed
	}
	for _, rests := range resting {
		if err := h.coolingLocked(restKey{req.ChannelID, rests}, source, h.known[req.ChannelID].info); err != nil {
			return nil, nil, err
		}
	}
	// A playlist source's limit is the administrator's figure; the account
	// behind it may allow fewer streams. So a claim of one keeps to one
	// connection the account sees: it waits for a channel of the source
	// still closing its connection, gives the switching session's old
	// channel up first, and ends a channel of the source nobody watches. A
	// tuner's limit is its tuner count, read from the device: below it, its
	// channels keep their grace period, and a switch opens the new channel
	// first. Each waits for the connection to close only, not for the rest
	// of the teardown, which the source never sees.
	playlist := source.Kind == tv.SourceKindPlaylist
	if closing := h.closingConnLocked(req.SourceID); playlist && closing != nil {
		// On a switch, the channel it leaves may have ended on its own
		// just before.
		return nil, closing.feedClosed, nil
	}
	if old := h.switchWithinSourceLocked(req); playlist && old != nil && !out.ReleasedFirst {
		// A switch to another channel of the same playlist source releases
		// first, whatever the limit says: the source's limit is the
		// administrator's figure, and an account that allows fewer streams
		// than it would see the new connection beside the old one, and
		// drop one or refuse the other. The replaced session leaves, its
		// ingest ends, and the claim is made once its connection is closed.
		h.released = append(h.released, h.endViewersLocked(old, livetv.EndReplaced))
		out.ReleasedFirst = true
		return nil, old.feedClosed, nil
	}
	if idle := h.graceVictimLocked(req.SourceID); playlist && idle != nil {
		// A channel of the source nobody watches (in its grace period, or
		// a start every viewer gave up on) gives way to any new channel of
		// the source, whatever the limit says, as on a switch: it ends, and
		// the claim waits for its connection to close.
		h.endLocked(idle, nil)
		return nil, idle.feedClosed, nil
	}
	id := "ingest-" + uuid.NewString()
	limits := livetv.ClaimLimits{SourceID: req.SourceID, SourceLimit: source.StreamLimit}
	held, other := h.heldLocked(req.SourceID, req.SessionID)
	if held > 0 && held >= limits.SourceLimit {
		return nil, other.done, nil
	}
	limits.SourceLimit -= held
	if err := h.cfg.Owners.Claim(ctx, req.ChannelID, id, limits); err != nil {
		if _, full := errors.AsType[*livetv.LimitError](err); full {
			freeing := h.freeSlotLocked(req, out)
			if freeing == nil && other != nil {
				// Who holds it may still rank below this start once it plays.
				return nil, other.done, nil
			}
			return nil, freeing, err
		}
		return nil, nil, err
	}
	h.letGoLocked(req.SessionID)
	in := h.newIngestLocked(id, req, source, settings)
	h.attachLocked(in, req)
	target := livetv.FeedTarget{Source: livetv.SourceRef{ID: source.ID, ConfigGeneration: source.ConfigGeneration},
		Kind: source.Kind, ChannelID: req.ChannelID, Enough: func(info livetv.StreamInfo) bool { return h.allTakeDirect(in, info) }}
	h.running.Add(1)
	// The ingest outlives the request that started it: its context is the
	// hub's, and ending the ingest cancels it.
	go h.run(in.life, in, target)
	return in, nil, nil
}

// newIngestLocked registers a claimed ingest and makes the context its
// goroutines run under: ending the ingest from anywhere cancels it.
func (h *Hub) newIngestLocked(id string, req livetv.JoinRequest, source livetv.Source, settings tv.Settings) *ingest {
	life, cancel := context.WithCancel(h.life)
	in := &ingest{id: id, channelID: req.ChannelID, sourceID: req.SourceID, source: source, claimedAt: time.Now(), life: life, cancel: cancel,
		ring: h.cfg.NewRing(), window: time.Duration(settings.TimeshiftWindowSeconds) * time.Second,
		viewers: map[string]*viewer{}, opener: req.SessionID, outputs: map[livetv.Output]*output{}, lastEpoch: map[livetv.Output]int64{},
		refused: map[string]error{}, known: make(chan struct{}), done: make(chan struct{}), feedClosed: make(chan struct{})}
	h.byChannel[req.ChannelID], h.byID[id] = in, in
	return in
}

// finishJoin waits for the start of the session's output and answers the
// attachment.
func (h *Hub) finishJoin(ctx context.Context, in *ingest, req livetv.JoinRequest, out livetv.Attachment) (livetv.Attachment, error) {
	if req.Attached != nil {
		req.Attached()
	}
	for wait, moved := in.known, (chan struct{})(nil); ; {
		select {
		case <-wait:
		case <-moved:
		case <-ctx.Done():
			// Given up: a start nobody else waits for ends now.
			_ = h.Abandon(ctx, req.SessionID)
			return livetv.Attachment{}, ctx.Err()
		}
		h.mu.Lock()
		o, err := h.answerLocked(in, req.SessionID)
		if err != nil {
			h.mu.Unlock()
			return livetv.Attachment{}, err
		}
		if v := in.viewers[req.SessionID]; v.direct {
			out.IngestID, out.State, out.Direct = in.id, h.viewerStateLocked(in, v), true
			v.answered, v.replace = true, ""
			h.mu.Unlock()
			return out, nil
		}
		if !h.begunLocked(in, in.viewers[req.SessionID], o) || h.tooFastLocked(in, req.SessionID, o) {
			// It moved to the other output meanwhile, or has to now.
			v := in.viewers[req.SessionID]
			if wait, moved = v.on.started, v.moved; v.quick && !v.on.openClosed {
				wait = v.on.opened
			}
			h.mu.Unlock()
			continue
		}
		v := in.viewers[req.SessionID]
		out.IngestID, out.RenditionID, out.State = in.id, o.rendition.ID(), h.viewerStateLocked(in, v)
		out.StartedTranscode = in.encoder == o && !o.charged && (o.starter == "" || o.starter == req.SessionID)
		o.charged = o.charged || out.StartedTranscode
		out.InParts = v.quick && livetv.InParts(o.rendition)
		out.ReleasedFirst = out.ReleasedFirst || (o.starter == req.SessionID && o.releasedFirst)
		v.answered, v.replace = true, ""
		// Who was let in has seen what the source opened with: the next packager goes on
		// from the newest start.
		in.answered, in.packaged = true, true
		h.mu.Unlock()
		return out, nil
	}
}

// answerLocked is the output of a session whose start is waited for, nil for a
// direct viewer, or why it has none: a refusal of its own, the start's failure, or
// an end that came before the answer, for which an administrator's stop says so.
func (h *Hub) answerLocked(in *ingest, id string) (*output, error) {
	if err := in.refused[id]; err != nil {
		delete(in.refused, id)
		return nil, err
	}
	if in.startErr != nil {
		return nil, in.startErr
	}
	if v := in.viewers[id]; v != nil && h.sessions[id] == in {
		return v.on, nil
	}
	switch {
	case in.stopped:
		return nil, livetv.ErrStreamStopped
	case in.outranked:
		return nil, &livetv.LimitError{Scope: livetv.LimitSource}
	case h.closed:
		return nil, livetv.ErrServerStopping
	}
	return nil, livetv.ErrIngestEnded
}

// tooFastLocked moves a session whose player takes less than the H.265 copy
// has, which shows only once it runs, to the common output.
func (h *Hub) tooFastLocked(in *ingest, id string, o *output) bool {
	v := in.viewers[id]
	if o.kind != livetv.OutputHEVC || h.wantsLocked(in, v) == o.kind {
		return false
	}
	if err := h.moveLocked(in, id, livetv.OutputCommon); err != nil {
		return false // it rests: better too fast than nothing
	}
	return true
}

// attachLocked puts a session on an ingest, and on its output when the stream
// is known.
func (h *Hub) attachLocked(in *ingest, req livetv.JoinRequest) {
	id := req.SessionID
	in.viewers[id] = &viewer{who: h.watcherLocked(req), caps: req.Capabilities, check: req.MayTranscode, replace: req.ReplaceSessionID,
		quick: req.Capabilities.QuickStart, moved: make(chan struct{})}
	h.sessions[id] = in
	if in.grace != nil {
		in.grace.Stop()
		in.grace = nil
	}
	if !in.placed {
		return
	}
	if err := h.settleLocked(in, id); err != nil {
		in.refused[id] = err
		h.detachLocked(id)
	}
}

// detachLocked takes a session off its ingest. The last one out of a
// started ingest starts its grace period, and the last one out of an output
// that output's.
func (h *Hub) detachLocked(sessionID string) {
	in := h.sessions[sessionID]
	if in == nil {
		return
	}
	v := in.viewers[sessionID]
	delete(h.sessions, sessionID)
	delete(in.viewers, sessionID)
	v.stopReading()
	if in.opener == sessionID {
		// The start goes on for others: it has no switch to make room for.
		in.opener = ""
	}
	if v.on != nil {
		v.on.quit(sessionID)
		h.settleChargeLocked(in, v.on)
	}
	if len(in.viewers) == 0 && in.openLocked() && !in.ended {
		h.startGraceLocked(in)
		return
	}
	h.idleLocked(in)
}

func (h *Hub) startGraceLocked(in *ingest) {
	in.graceSince = time.Now()
	in.grace = time.AfterFunc(h.cfg.Grace, func() {
		h.mu.Lock()
		if !in.ended && len(in.viewers) == 0 {
			h.endLocked(in, nil)
		}
		h.mu.Unlock()
	})
}

// startErrorOf is what those who wait on a start are answered when the hub ends
// it for a reason; nil is livetv.ErrUpstreamUnavailable.
func startErrorOf(reason livetv.EndReason, closed bool) error {
	switch reason {
	case livetv.EndStoppedByAdmin:
		return livetv.ErrStreamStopped
	case livetv.EndOutranked:
		return &livetv.LimitError{Scope: livetv.LimitSource}
	case livetv.EndServerStopped:
		if closed {
			return livetv.ErrServerStopping
		}
		return livetv.ErrCoordination
	}
	return nil
}

// told leaves out who is not told of an end. A waiting starter records a
// refusal for a stop or a lost lease. Ending its session here could win the
// race and lose that refusal.
func told(left []parting, reason livetv.EndReason) []parting {
	if reason != livetv.EndStoppedByAdmin && reason != livetv.EndServerStopped && reason != livetv.EndOutranked {
		return left
	}
	return watching(left)
}

// watching leaves out those whose join is answered with the failure.
func watching(left []parting) []parting {
	return slices.DeleteFunc(left, func(p parting) bool { return !p.started })
}

// endViewersLocked ends an ingest for a reason its viewers are told.
func (h *Hub) endViewersLocked(in *ingest, reason livetv.EndReason) *farewell {
	if in.ended {
		return nil
	}
	return h.partLocked(told(h.endLocked(in, startErrorOf(reason, h.closed)), reason), reason)
}

// endLocked ends an ingest: it leaves the maps, its viewers are detached,
// and its goroutines are canceled, which gives its claim back once the feed
// has returned and its outputs have stopped. An ingest that had not started
// yet, or an output of it, fails its start with startErr
// (livetv.ErrUpstreamUnavailable when nil) and its waiting viewers get that.
// The caller decides which viewers to notify.
func (h *Hub) endLocked(in *ingest, startErr error) []parting {
	if in.ended {
		return nil
	}
	in.ended = true
	if h.byChannel[in.channelID] == in {
		delete(h.byChannel, in.channelID)
	}
	delete(h.byID, in.id)
	h.ending[in.id] = in
	if in.grace != nil {
		in.grace.Stop()
		in.grace = nil
	}
	in.cancel()
	if startErr == nil {
		startErr = livetv.ErrUpstreamUnavailable
	}
	var left []parting
	for _, o := range in.outputs {
		left = append(left, h.endOutputLocked(in, o, startErr)...)
	}
	for id, v := range in.viewers { // the stream was not known yet, or is given as it came
		left = append(left, v.parting(id, in, v.direct && v.answered))
		v.stopReading()
		delete(h.sessions, id)
	}
	clear(in.viewers)
	if !in.startClosed {
		in.startErr, in.startClosed = startErr, true
	}
	if !in.placed {
		in.placed = true
		close(in.known)
	}
	return left
}

// openLocked reports whether the ingest is past its start for a viewer: an output
// started, or somebody was let in on the first parts of one.
func (in *ingest) openLocked() bool { return in.startClosed || in.answered }

// stateLocked is the ingest's state as an administrator sees it.
func (in *ingest) stateLocked() livetv.IngestState {
	switch {
	case in.ended:
		return livetv.IngestEnded
	case !in.openLocked():
		return livetv.IngestStarting
	case len(in.viewers) == 0:
		return livetv.IngestGrace
	case in.reconnecting:
		return livetv.IngestReconnecting
	}
	for _, v := range in.viewers {
		if v.direct {
			return livetv.IngestReady
		}
	}
	for _, o := range in.outputs {
		if o.readyLocked() {
			return livetv.IngestReady
		}
	}
	return livetv.IngestStarting
}

// readyLocked reports an output players can fetch.
func (o *output) readyLocked() bool {
	if o.ended || !o.startClosed || o.rendition == nil {
		return false
	}
	select {
	case <-o.rendition.Ready():
		return true
	default:
		return false
	}
}

// openLocked reports an output that players which take parts can fetch.
func (o *output) openLocked() bool {
	if o.ended || o.rendition == nil {
		return false
	}
	quick, ok := o.rendition.(livetv.QuickRendition)
	if !ok {
		return false
	}
	select {
	case <-quick.Opened():
		return true
	default:
		return false
	}
}

// viewerStateLocked is the ingest's state for one viewer: that of the output
// they are on.
func (h *Hub) viewerStateLocked(in *ingest, v *viewer) livetv.IngestState {
	switch {
	case in.ended:
		return livetv.IngestEnded
	case !v.direct && (v.on == nil || !h.begunLocked(in, v, v.on)):
		return livetv.IngestStarting
	case in.reconnecting:
		return livetv.IngestReconnecting
	case v.direct, v.on.readyLocked(), v.quick && v.on.openLocked():
		return livetv.IngestReady
	}
	return livetv.IngestStarting
}

// Leave detaches a session. The last one out starts the grace period.
func (h *Hub) Leave(_ context.Context, sessionID string) error {
	h.mu.Lock()
	_, attached := h.sessions[sessionID]
	h.detachLocked(sessionID)
	h.mu.Unlock()
	if attached {
		h.capacity.Poke()
	}
	return nil
}

// Abandon detaches a session whose start was refused after it joined, and
// ends its ingest at once when nobody else watches it: what a refused
// starter opened is not kept for its grace period, where another session
// could share it uncharged. An ingest another viewer watches goes on, and so
// does an output.
func (h *Hub) Abandon(_ context.Context, sessionID string) error {
	h.mu.Lock()
	in := h.sessions[sessionID]
	var on *output
	if in != nil {
		on = in.viewers[sessionID].on
	}
	h.detachLocked(sessionID)
	switch {
	case in == nil:
	case len(in.viewers) == 0:
		h.endLocked(in, nil)
	case on != nil && len(on.viewers) == 0:
		h.endOutputLocked(in, on, nil)
	}
	h.mu.Unlock()
	if in != nil {
		h.capacity.Poke()
	}
	return nil
}

// EndIngestOf ends the output a session is on, whoever else watches it, and
// tells the session service that its viewers' sessions ended with reason. The
// ingest ends with it unless somebody watches the other. The session service
// calls it for a starter refused at its account's transcode limit: the
// transcode it started is not left running uncharged for those who joined it
// while it started.
func (h *Hub) EndIngestOf(ctx context.Context, sessionID string, reason livetv.EndReason) error {
	h.mu.Lock()
	in := h.sessions[sessionID]
	var ended *farewell
	if in != nil {
		if on := in.viewers[sessionID].on; on != nil {
			ended = h.endOutputViewersLocked(in, on, reason)
		} else {
			ended = h.endViewersLocked(in, reason)
		}
	}
	h.mu.Unlock()
	if in != nil {
		h.capacity.Poke()
		h.tell(ctx, ended)
	}
	return nil
}

// PassCharge has the account of another viewer charged for a transcode whose
// payer left before it was admitted (findPayer), as a replan to a transcode has.
func (h *Hub) PassCharge(ctx context.Context, ingestID string) {
	h.mu.Lock()
	in := h.byID[ingestID]
	var o *output
	if in != nil {
		o = in.encoder
	}
	h.mu.Unlock()
	if o != nil {
		h.findPayer(ctx, in, o)
	}
}

// EndChannel ends a channel's ingest now, grace period or not, and its
// sessions with source_changed. It returns once the ingest's claim is given
// back, or ctx ends.
func (h *Hub) EndChannel(ctx context.Context, channelID string) error {
	h.mu.Lock()
	in := h.byChannel[channelID]
	if in == nil {
		// One already ending still holds the slot until its feed returns.
		ending := h.endingChannelLocked(channelID)
		h.mu.Unlock()
		if ending == nil {
			return nil
		}
		return wait(ctx, ending.done)
	}
	ended := h.endViewersLocked(in, livetv.EndSourceChanged)
	h.mu.Unlock()
	h.tell(ctx, ended)
	return wait(ctx, in.done)
}

// Suspend fences joins, including claims waiting on a source read or a
// slot, and releases every feed after this server loses its lease.
func (h *Hub) Suspend(ctx context.Context) error {
	h.mu.Lock()
	h.suspended = true
	h.generation++
	ended := h.stopAllLocked()
	done := make([]<-chan struct{}, 0, len(h.ending))
	for _, in := range h.ending {
		done = append(done, in.done)
	}
	h.mu.Unlock()
	h.tell(ctx, ended...)
	for _, released := range done {
		if err := wait(ctx, released); err != nil {
			return err
		}
	}
	return nil
}

// Resume permits new joins when this server holds the lease again. Close
// remains permanent.
func (h *Hub) Resume() {
	h.mu.Lock()
	h.suspended = false
	if h.cfg.Gaps != nil {
		// Another server may have measured the channels since.
		clear(h.gaps)
		clear(h.recalled)
	}
	h.mu.Unlock()
}

func (h *Hub) stopAllLocked() []*farewell {
	ended := make([]*farewell, 0, len(h.byID))
	for _, in := range h.byID {
		ended = append(ended, h.endViewersLocked(in, livetv.EndServerStopped))
	}
	return ended
}

// Close ends every ingest, their sessions with server_stopping, and waits
// for every claim to be given back, or for ctx.
func (h *Hub) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	ended := h.stopAllLocked()
	h.mu.Unlock()
	h.stop()
	h.tell(ctx, ended...)
	done := make(chan struct{})
	go func() { h.running.Wait(); close(done) }()
	err := wait(ctx, done)
	h.capacity.Stop()
	return err
}

func wait(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StopIngest is livetv.Hub.StopIngest.
func (h *Hub) StopIngest(ctx context.Context, ingestID string) (livetv.IngestStatus, error) {
	h.mu.Lock()
	in := h.byID[ingestID]
	if in == nil || in.ended {
		h.mu.Unlock()
		return livetv.IngestStatus{}, livetv.ErrNotFound
	}
	status := livetv.IngestStatus{IngestID: in.id, ChannelID: in.channelID, SourceID: in.sourceID, State: in.stateLocked(),
		StartedAt: in.claimedAt, Viewers: len(in.viewers), Info: in.infoLocked(), Transcoding: in.encoder != nil, OwnerID: h.cfg.Owners.OwnerID()}
	in.stopped = true
	ended := h.endViewersLocked(in, livetv.EndStoppedByAdmin)
	h.mu.Unlock()
	h.capacity.Poke()
	h.tell(ctx, ended)
	// The claim is given back once the feed has returned: the stream's
	// place is free when this answers.
	return status, wait(ctx, in.done)
}
