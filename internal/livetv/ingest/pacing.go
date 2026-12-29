package ingest

import (
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// How a source is paced, across every feed of the feeder: a provider sees
// one account, however many of its channels are watched.
//
//   - A redial (any dial of a feed after its first) reserves one of the
//     source's: sourceRedialBurst at once, then one every
//     sourceRedialEvery, given in the order they are asked for. Twenty
//     channels of one source that all drop share the same few redials, not
//     twenty schedules.
//   - A source that asks to be slowed down (an answer of 429, 456 or 509, a
//     503 with Retry-After, a tuner with every tuner in use) gets no dial
//     from any feed until its slow-down ends: Retry-After when it gave one,
//     slowDownMin at least, slowDownMax at most. A refusal (401 or 403)
//     pauses the channel refused for deniedSlowDown, and the whole source
//     once a second channel of it is refused within that time: one channel
//     refused is that channel's (not entitled, gone), two are the
//     account's. A pause for a limit (every stream or tuner taken) ends
//     when a stream of the source closes and frees one. A segmented channel
//     that plays goes on through what other channels met, but for a rate
//     limit (429, or 503 with Retry-After), which holds its requests too.
//   - Every dial waits for the source's pause, checked again after every
//     wait, and for closeSettle after the source's last close. A feed that
//     starts during a pause longer than MinDialGap answers at once with
//     what the source said, without a dial (pausedError, which carries
//     how long).
//   - Streams open are kept, by feed, with when they opened, so that a feed
//     whose stream ends young just after another of the source opened can
//     tell it was most likely dropped for it: an account that allows fewer
//     streams than the source's limit.
const (
	sourceRedialBurst = 4
	sourceRedialEvery = 5 * time.Second
	slowDownMin       = 15 * time.Second
	slowDownMax       = 5 * time.Minute
	deniedSlowDown    = 30 * time.Second
	// closeSettle is how long a dial of a source waits after another of
	// its streams closed: the provider learns of a close a moment after
	// the server makes it, and an account that allows one stream would see
	// the next connection beside the last.
	closeSettle = 300 * time.Millisecond
	// maxPacedSources bounds the sources kept, as maxSourceOutages does.
	maxPacedSources = 4 * livetv.MaxSources
)

// pause is a slow-down: until when, what a feed that may not dial
// meanwhile answers, and why.
type pause struct {
	until  time.Time
	err    error
	reason string
}

// left is how long the pause lasts from now, and what to answer meanwhile.
func (p pause) left(now time.Time) (time.Duration, error) {
	if !now.Before(p.until) {
		return 0, nil
	}
	return p.until.Sub(now), &pausedError{err: p.err, wait: p.until.Sub(now)}
}

// channelPause is a channel's own pause.
type channelPause struct {
	channel string
	pause
}

// sourcePace is one source's pacing.
type sourcePace struct {
	generation int64
	// nextRedial is when the next redial may be made, were none left of
	// the burst: each one reserved moves it on by sourceRedialEvery
	// (the generic cell rate algorithm, in integer time).
	nextRedial time.Time
	// paused is the source's slow-down, limited its pause for a limit of
	// streams (which a close ends, and nothing else); refused, the one
	// channel paused on its own (refused): a second is the account's, and
	// pauses the source. throttled is the last rate limit among them.
	paused, limited, throttled pause
	refused                    channelPause
	// warned is set once a slow-down or a displaced stream was logged,
	// until a stream of the source holds again.
	warned, warnedDisplaced bool
	// open is the streams open, by feed, with when each opened; lastClosed
	// is when one last closed.
	open       map[uint64]time.Time
	lastClosed time.Time
	touched    time.Time
}

// sourcePacing is the pacing of each source, by id.
type sourcePacing struct {
	mu       sync.Mutex
	sources  map[string]*sourcePace
	lastFeed uint64
}

func newSourcePacing() *sourcePacing { return &sourcePacing{sources: map[string]*sourcePace{}} }

// feedID names a feed among the source's open streams.
func (s *sourcePacing) feedID() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastFeed++
	return s.lastFeed
}

// paceLocked is the source's pacing under the target's config: an edited
// source starts afresh. A feed of an older config, still ending, gets a
// record of its own that is not kept, so it changes nothing of the newer.
func (s *sourcePacing) paceLocked(target livetv.FeedTarget, now time.Time) *sourcePace {
	p := s.sources[target.Source.ID]
	if p != nil && target.Source.ConfigGeneration < p.generation {
		return &sourcePace{generation: target.Source.ConfigGeneration, open: map[uint64]time.Time{}}
	}
	if p == nil || p.generation != target.Source.ConfigGeneration {
		if p == nil && len(s.sources) >= maxPacedSources {
			var stalest string
			for id, other := range s.sources {
				if stalest == "" || other.touched.Before(s.sources[stalest].touched) {
					stalest = id
				}
			}
			delete(s.sources, stalest)
		}
		p = &sourcePace{generation: target.Source.ConfigGeneration, open: map[uint64]time.Time{}}
		s.sources[target.Source.ID] = p
	}
	p.touched = now
	return p
}

// takeRedial reserves one of the source's redials and answers how long
// from now it is: 0 when one of the burst is left. Each call reserves its
// own, in the order of the calls, so a caller waits the answer and dials,
// without asking again.
func (s *sourcePacing) takeRedial(target livetv.FeedTarget, now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := s.paceLocked(target, now).reserve(now)
	if at.Before(now) {
		return 0
	}
	return at.Sub(now)
}

// takeRedialAt reserves a redial for that time and reports whether the
// source has one left by then; without one it reserves nothing. Asking and
// reserving are one step, or feeds that ask together count on the same one.
func (s *sourcePacing) takeRedialAt(target livetv.FeedTarget, at time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.paceLocked(target, time.Now())
	if p.nextRedial.After(at) {
		return false
	}
	p.reserve(at)
	return true
}

// reserve takes the source's next redial, for a dial at now, and answers
// when it may be made at the earliest.
func (p *sourcePace) reserve(now time.Time) time.Time {
	// A source idle for long has its whole burst: the earliest a reserved
	// redial may be is a burst's worth of intervals before now.
	floor := now.Add(-(sourceRedialBurst - 1) * sourceRedialEvery)
	if p.nextRedial.Before(floor) {
		p.nextRedial = floor
	}
	at := p.nextRedial
	p.nextRedial = at.Add(sourceRedialEvery)
	return at
}

// slowedFor answers how long the target may not be dialed from now (the
// source's pause, or its channel's), and what a feed that may not dial
// meanwhile answers.
func (s *sourcePacing) slowedFor(target livetv.FeedTarget, now time.Time) (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.paceLocked(target, now)
	longest := p.paused
	if p.limited.until.After(longest.until) {
		longest = p.limited
	}
	if own := p.refused; own.channel == target.ChannelID && own.until.After(longest.until) {
		longest = own.pause
	}
	return longest.left(now)
}

// throttledFor is slowedFor for a stream that plays: only a rate limit of the
// source holds its requests back.
func (s *sourcePacing) throttledFor(target livetv.FeedTarget, now time.Time) (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paceLocked(target, now).throttled.left(now)
}

// slowDown pauses the source, or only the target's channel (channel set),
// for d from now, and reports whether the source is paused. A pause
// shorter than one under way leaves that one as it is. A refusal of a
// second channel while another is paused for one pauses the source. The
// source's redials resume one at a time when its pause ends: none is
// saved up meanwhile.
func (s *sourcePacing) slowDown(target livetv.FeedTarget, now time.Time, d time.Duration, err error, reason string, channel bool) (source bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.paceLocked(target, now)
	next := pause{until: now.Add(d), err: err, reason: reason}
	if channel && p.refused.channel != target.ChannelID && now.Before(p.refused.until) {
		// Two channels refused: the account's.
		channel = false
	}
	if channel {
		if p.refused.channel != target.ChannelID || next.until.After(p.refused.until) {
			p.refused = channelPause{channel: target.ChannelID, pause: next}
		}
		return false
	}
	held := &p.paused
	status, _ := asStatusError(err)
	// Closing a stream frees a slot. It cannot cancel an explicit wait
	// from an HTTP provider, including on a 456 or 509.
	if limitReason(reason) && (reason == reasonSourceLimit || status == nil || status.retryAfter == 0) {
		held = &p.limited
	}
	if next.until.After(held.until) {
		*held = next
	}
	if rateLimitReason(reason) && next.until.After(p.throttled.until) {
		p.throttled = next
	}
	if p.nextRedial.Before(held.until) {
		p.nextRedial = held.until
	}
	return true
}

// warnOnce reports whether to log a slow-down of the source: once, until a
// stream of the source holds again (recovered).
func (s *sourcePacing) warnOnce(target livetv.FeedTarget, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.paceLocked(target, now)
	log := !p.warned
	p.warned = true
	return log
}

// displacedOnce reports whether to log a displaced stream: once, until a
// stream of the source holds again.
func (s *sourcePacing) displacedOnce(target livetv.FeedTarget, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.paceLocked(target, now)
	log := !p.warnedDisplaced
	p.warnedDisplaced = true
	return log
}

// recovered is a stream of the source that held: what was logged of it
// may be logged again.
func (s *sourcePacing) recovered(target livetv.FeedTarget) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.sources[target.Source.ID]; p != nil {
		p.warned, p.warnedDisplaced = false, false
	}
}

// opened records a feed's stream as open from at; closed, as closed at at.
// A close frees one of the source's streams: a pause for its limit ends.
func (s *sourcePacing) opened(target livetv.FeedTarget, feed uint64, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paceLocked(target, at).open[feed] = at
}

func (s *sourcePacing) closed(target livetv.FeedTarget, feed uint64, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.sources[target.Source.ID]
	if p == nil || p.generation != target.Source.ConfigGeneration {
		return
	}
	delete(p.open, feed)
	p.lastClosed = at
	if at.Before(p.limited.until) {
		// One stream freed: one redial may go now, the rest in turn, unless
		// a throttle of the source still holds them.
		p.limited = pause{}
		if free := laterOf(at, p.paused.until); p.nextRedial.After(free) {
			p.nextRedial = free
		}
	}
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// limitReason is a pause's reason that is a limit of streams: one ends
// when a stream of the source closes.
func limitReason(reason string) bool {
	return reason == reasonSourceLimit || reason == "http_456" || reason == "http_509"
}

// rateLimitReason is a pause's reason that is a limit of requests, not of
// streams: 429, or 503 with Retry-After.
func rateLimitReason(reason string) bool {
	return reason == "http_429" || reason == "http_503"
}

// settle answers how long a dial of the source waits from now for its last
// close to settle (closeSettle).
func (s *sourcePacing) settle(target livetv.FeedTarget, now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.sources[target.Source.ID]
	if p == nil || p.lastClosed.IsZero() {
		return 0
	}
	return max(p.lastClosed.Add(closeSettle).Sub(now), 0)
}

// displaced reports whether another feed of the source opened a stream
// after since that is still open: the likeliest reason a stream that opened
// at since ended young.
func (s *sourcePacing) displaced(target livetv.FeedTarget, feed uint64, since time.Time) (bool, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.sources[target.Source.ID]
	if p == nil {
		return false, 0
	}
	newer := false
	for other, at := range p.open {
		if other != feed && at.After(since) {
			newer = true
		}
	}
	return newer, len(p.open)
}

// pausedError is what a feed answers when it may not dial because its
// source or channel is paused: what the source said, and how long the
// pause lasts, which the API passes on as Retry-After.
type pausedError struct {
	err  error
	wait time.Duration
}

func (e *pausedError) Error() string { return e.err.Error() }
func (e *pausedError) Unwrap() error { return e.err }

// RetryAfter is how long the pause lasts.
func (e *pausedError) RetryAfter() time.Duration { return e.wait }

// slowDownOf answers how long a failed open's answer pauses its source, or
// only its channel (channel), and the reason to log; 0 for an answer that
// does not.
func slowDownOf(err error) (wait time.Duration, reason string, channel bool) {
	status, _ := asStatusError(err)
	wait = slowDownMin
	if status != nil && status.retryAfter > 0 {
		wait = min(max(status.retryAfter, slowDownMin), slowDownMax)
	}
	if _, limit := errorsAsLimit(err); limit {
		return wait, reasonSourceLimit, false
	}
	if status != nil {
		switch {
		case status.code == http.StatusTooManyRequests, status.code == 456, status.code == 509,
			status.code == http.StatusServiceUnavailable && status.retryAfter > 0:
			return wait, "http_" + strconv.Itoa(status.code), false
		case status.code == http.StatusUnauthorized, status.code == http.StatusForbidden:
			return max(wait, deniedSlowDown), "http_" + strconv.Itoa(status.code), true
		}
	}
	if isDenied(err) {
		return deniedSlowDown, livetv.FailureDenied, true
	}
	return 0, "", false
}

func asStatusError(err error) (*httpStatusError, bool) { return errors.AsType[*httpStatusError](err) }

func errorsAsLimit(err error) (*livetv.LimitError, bool) {
	return errors.AsType[*livetv.LimitError](err)
}

// isDenied is a refusal by the source; an address the rule refuses is
// ErrUpstreamDenied too, and is no reason to slow the source down.
func isDenied(err error) bool {
	return errors.Is(err, livetv.ErrUpstreamDenied) && !errors.Is(err, livetv.ErrBlockedAddress)
}

// retryAfter reads a Retry-After header: seconds, or a date. It answers 0
// for none or one in the past, and never more than slowDownMax.
func retryAfter(header string, now time.Time) time.Duration {
	if header == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(header); err == nil {
		return time.Duration(min(max(seconds, 0), int(slowDownMax/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(header); err == nil {
		return min(max(at.Sub(now), 0), slowDownMax)
	}
	return 0
}
