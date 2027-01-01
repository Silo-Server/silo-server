package ingest

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// outageLog writes one server log line for each change of state of a feed's
// source, never one a dial: it stopped answering, and why; it keeps dropping
// its stream soon after it opens; the feed gave up on it; it answers again
// (a stream held StableAfter), with how long the outage lasted and how many
// dials it took. The outage is the source's, shared by every feed of the
// feeder (sourceStates): a refused source is logged once, not once a tune or
// once a channel, and an outage that two feeds met is measured whole. A line
// names the source and the channel by id and the cause by a reason code. It
// never holds the address, its host or path, a credential, the channel's
// name or an error's text.
type outageLog struct {
	log     *slog.Logger
	target  livetv.FeedTarget
	sources *sourceStates

	// mu orders the recovery line of a stream against what the feed logs
	// after the stream ends; it is held across that one line only.
	mu sync.Mutex
}

// sourceOutage is a source's outage: from its first failure, of any feed,
// until a stream holds again.
type sourceOutage struct {
	// id tells this outage from the source's next one: a recovery timer
	// ends only the outage it was started in.
	id uint64
	// generation is the config generation the outage was met under: an
	// edited source starts afresh, and a call of an older generation
	// leaves it alone.
	generation int64
	// touched is when a feed last did anything in the outage: past the
	// bound, the outage touched least recently goes.
	touched time.Time
	// state is the last line logged: "failing:<reason>",
	// "gave_up:<reason>", or flapping.
	state string
	// flapped is set once "keeps dropping" is logged in this outage.
	flapped bool
	since   time.Time
	dials   int
}

// The states of a source that the outage log tells apart.
const stateFlapping = "flapping"

// maxSourceOutages bounds the outages kept: the sources a server holds are
// few (livetv.MaxSources), but a deleted one's outage is never ended by a
// stream; past the bound the one touched least recently is dropped.
const maxSourceOutages = 4 * livetv.MaxSources

// sourceStates is the outage of each source, by id. A source not in it is
// up.
type sourceStates struct {
	mu      sync.Mutex
	outages map[string]*sourceOutage
	lastID  uint64
}

func newSourceStates() *sourceStates { return &sourceStates{outages: map[string]*sourceOutage{}} }

// lookupLocked is the source's outage under the target's config, touched;
// current is false for a target of an older config than the outage's, whose
// calls change nothing. An outage of an older config than the target's is
// dropped: the edited source starts afresh.
func (s *sourceStates) lookupLocked(target livetv.FeedTarget) (o *sourceOutage, current bool) {
	o = s.outages[target.Source.ID]
	switch {
	case o == nil:
		return nil, true
	case target.Source.ConfigGeneration < o.generation:
		return nil, false
	case target.Source.ConfigGeneration > o.generation:
		delete(s.outages, target.Source.ID)
		return nil, true
	}
	o.touched = time.Now()
	return o, true
}

// beginLocked starts the source's outage.
func (s *sourceStates) beginLocked(target livetv.FeedTarget, state string, dials int) *sourceOutage {
	if len(s.outages) >= maxSourceOutages {
		var stalest string
		for id, o := range s.outages {
			if stalest == "" || o.touched.Before(s.outages[stalest].touched) {
				stalest = id
			}
		}
		delete(s.outages, stalest)
	}
	s.lastID++
	now := time.Now()
	o := &sourceOutage{id: s.lastID, generation: target.Source.ConfigGeneration, state: state, since: now, touched: now, dials: dials}
	s.outages[target.Source.ID] = o
	return o
}

// dialed counts a dial made during the source's outage.
func (s *sourceStates) dialed(target livetv.FeedTarget) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o, _ := s.lookupLocked(target); o != nil {
		o.dials++
	}
}

// stop records a failed dial (dial) or a dropped stream, and reports
// whether it began the source's outage: the line to log. A failure during
// an outage, whatever its reason, is part of it.
func (s *sourceStates) stop(target livetv.FeedTarget, reason string, dial bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o, current := s.lookupLocked(target); o != nil || !current {
		return false
	}
	dials := 0
	if dial {
		dials = 1
	}
	s.beginLocked(target, "failing:"+reason, dials)
	return true
}

// flapping records the second short-lived stream in a row and reports
// whether to log it: once an outage.
func (s *sourceStates) flapping(target livetv.FeedTarget) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, current := s.lookupLocked(target)
	if !current {
		return false
	}
	if o == nil {
		o = s.beginLocked(target, stateFlapping, 0)
	}
	if o.flapped {
		return false
	}
	o.flapped, o.state = true, stateFlapping
	return true
}

// gaveUp records a feed that ended on its source and reports whether to log
// it: once for each reason in a row.
func (s *sourceStates) gaveUp(target livetv.FeedTarget, reason string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, current := s.lookupLocked(target)
	if !current {
		return false
	}
	if o == nil {
		s.beginLocked(target, "gave_up:"+reason, 1)
		return true
	}
	if o.state == "gave_up:"+reason {
		return false
	}
	o.state = "gave_up:" + reason
	return true
}

// failing reports whether the source is in an outage.
func (s *sourceStates) failing(target livetv.FeedTarget) bool {
	_, ok := s.outage(target)
	return ok
}

// outage answers the id of the source's outage, if it is in one.
func (s *sourceStates) outage(target livetv.FeedTarget) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o, _ := s.lookupLocked(target); o != nil {
		return o.id, true
	}
	return 0, false
}

// recover ends the source's outage id, if it is still in it, and answers
// when it began and its dials.
func (s *sourceStates) recover(target livetv.FeedTarget, id uint64) (since time.Time, dials int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, _ := s.lookupLocked(target)
	if o == nil || o.id != id {
		return time.Time{}, 0, false
	}
	delete(s.outages, target.Source.ID)
	return o.since, o.dials, true
}

// attrs are a line's attributes: the feed's ids, then more.
func (o *outageLog) attrs(more ...any) []any {
	return append([]any{"component", "tv", "source_id", o.target.Source.ID, "channel_id", o.target.ChannelID}, more...)
}

// dialed counts a dial made during an outage.
func (o *outageLog) dialed() { o.sources.dialed(o.target) }

// stopped records a failed dial or a dropped stream, and how long until
// the next dial; the one that begins the source's outage is logged.
func (o *outageLog) stopped(ctx context.Context, err error, next time.Duration) {
	reason := outageReason(err)
	// A stream that dropped is no dial: the outage's first dial is the
	// next.
	if o.sources.stop(o.target, reason, !errors.Is(err, errDropped)) {
		o.log.WarnContext(ctx, "a live source stopped answering", o.attrs("reason", reason, "next_dial_seconds", seconds(next))...)
	}
}

// seconds is a wait for a log line, to a tenth of a second.
func seconds(d time.Duration) float64 { return math.Round(d.Seconds()*10) / 10 }

// opened is a stream that opened at openedAt. During the source's outage it
// ends the outage once the stream holds StableAfter, and the outage is
// measured to openedAt: the hold is the proof, not part of the outage.
// stop is called when the stream ends, with whether the feeder counts it as
// held, and answers the one decision both keep: held, or the timer fired.
func (o *outageLog) opened(ctx context.Context, stableAfter time.Duration, openedAt time.Time) (stop func(held bool) bool) {
	outage, failing := o.sources.outage(o.target)
	if !failing {
		return func(held bool) bool { return held }
	}
	// ended is set when the stream ends; the timer's call that runs after
	// it (Stop does not wait for one already started) does nothing.
	ended := false
	timer := time.AfterFunc(stableAfter, func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if !ended {
			o.recoveredLocked(ctx, outage, openedAt)
		}
	})
	return func(held bool) bool {
		fired := !timer.Stop()
		o.mu.Lock()
		defer o.mu.Unlock()
		if fired || held {
			// The stream held StableAfter: its recovery is logged here,
			// before the caller records its end, whether or not the
			// timer's own call has run.
			o.recoveredLocked(ctx, outage, openedAt)
		}
		ended = true
		return fired || held
	}
}

// recoveredLocked ends the source's outage, once, if it is still the one
// the stream opened in. It writes its line under o.mu, so that the line
// comes before whatever the feed logs once the stream ends: the feed waits
// on o.mu for it.
func (o *outageLog) recoveredLocked(ctx context.Context, outage uint64, openedAt time.Time) {
	since, dials, ok := o.sources.recover(o.target, outage)
	if !ok {
		return
	}
	o.log.InfoContext(ctx, "a live source is answering again",
		o.attrs("outage_seconds", int(max(openedAt.Sub(since), 0).Seconds()), "dials", dials)...)
}

// flapping is the second stream in a row that dropped before StableAfter.
func (o *outageLog) flapping(ctx context.Context, streams int, next time.Duration) {
	if o.sources.flapping(o.target) {
		o.log.WarnContext(ctx, "a live source keeps dropping its stream soon after it opens",
			o.attrs("short_lived_streams", streams, "next_dial_seconds", seconds(next))...)
	}
}

// gaveUp is a feed that ended on its source.
func (o *outageLog) gaveUp(ctx context.Context, reason string) {
	if o.sources.gaveUp(o.target, reason) {
		o.log.WarnContext(ctx, "a live channel's feed gave up on its source", o.attrs("reason", reason)...)
	}
}

// httpStatusError is a source that answered an open with a status other
// than 2xx. It is the contract's error for that status (ErrUpstreamDenied,
// ErrUpstreamUnavailable, a *LimitError), with the status code kept for
// the log: a number, nothing of the address.
type httpStatusError struct {
	code int
	err  error
	// retryAfter is the answer's Retry-After, when it gave one.
	retryAfter time.Duration
}

func (e *httpStatusError) Error() string {
	return e.err.Error() + " (status " + strconv.Itoa(e.code) + ")"
}
func (e *httpStatusError) Unwrap() error { return e.err }

// Reason codes of the outage log beyond an HTTP status ("http_404").
const (
	reasonStalled      = "stalled"
	reasonStreamEnded  = "stream_ended"
	reasonShortLived   = "short_lived_streams"
	reasonUnreachable  = "unreachable"
	reasonOpenTimeout  = "open_timeout"
	reasonSourceLimit  = "source_limit"
	reasonUnsupported  = "unsupported"
	reasonChannelGone  = "channel_gone"
	reasonServerFailed = "failed"
	// reasonDocument is a source that answered with a page or a message
	// instead of a stream: a channel off the air, commonly.
	reasonDocument = "answered_document"
	// reasonUnreadable is one that answered with anything else that cannot
	// be played: a finished clip, a broken playlist.
	reasonUnreadable = "unreadable"
)

// outageReason is the reason code of an open's or a stream's failure.
func outageReason(err error) string {
	// A tuner's 503 is its source limit: the limit is the reason.
	if _, ok := errors.AsType[*livetv.LimitError](err); ok {
		return reasonSourceLimit
	}
	if status, ok := errors.AsType[*httpStatusError](err); ok {
		return "http_" + strconv.Itoa(status.code)
	}
	switch {
	case errors.Is(err, errScrambled):
		return reasonUnsupported
	case errors.Is(err, errStalled):
		return reasonStalled
	case errors.Is(err, errDropped):
		return reasonStreamEnded
	case errors.Is(err, livetv.ErrBlockedAddress):
		return livetv.FailureBlockedAddress
	case errors.Is(err, livetv.ErrUpstreamDenied):
		return livetv.FailureDenied
	case errors.Is(err, errOpenBudget):
		return reasonOpenTimeout
	case errors.Is(err, errDocument):
		return reasonDocument
	case errors.Is(err, livetv.ErrStreamUnreadable):
		return reasonUnreadable
	case errors.Is(err, livetv.ErrUnsupportedSource):
		return reasonUnsupported
	case errors.Is(err, livetv.ErrNotFound), errors.Is(err, livetv.ErrInvalid):
		return reasonChannelGone
	case errors.Is(err, livetv.ErrUpstreamUnavailable):
		return reasonUnreachable
	}
	return reasonServerFailed
}
