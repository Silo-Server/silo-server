package ingest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// How a segmented channel is read.
//
// Two goroutines read it. The fetcher makes one request at a time: a reload
// of the media playlist, then each new segment once, in order, into a
// queue. The writer passes the queue to the stream at the segments' own
// pace. So a watched channel is one stream against its source's limit, as
// the hub counts it, however many requests it takes, and the feeder gets
// one continuous transport stream as a plain stream address gives it.
//
// The feeder's watchdog (Watchdog) is the one rule on silence: a stream
// that sends nothing for it is dropped. The writer keeps sending while it
// holds media, which is the start's three segments less what went at once
// (the lead): a slow segment, a failed reload or a source late by less than
// that is not silence. Only a source further behind than that leaves the
// stream silent, and then the watchdog ends it. The fetcher's own limits
// (request timeouts, skipped segments, failed reloads) bound how long it
// keeps trying meanwhile.
const (
	// liveStartSegments is how far from the live edge reading starts, and
	// where it starts again after a jump: the newest three segments, as a
	// player starts (the HLS specification's three target durations).
	liveStartSegments = 3
	// maxBehindSegments is how far behind the live edge reading may fall
	// before it jumps to liveStartSegments from the edge, rather than
	// replaying the window.
	maxBehindSegments = 10
	// maxSegmentBytes bounds one segment: ten seconds of a 25 Mbit/s
	// stream. A larger one is skipped.
	maxSegmentBytes = 32 << 20
	// maxQueuedBytes bounds the memory of the segments fetched and not yet
	// passed on: no segment is fetched while they reach it. With the segment
	// being fetched, a channel holds at most this and maxSegmentBytes (in
	// pieces of segmentPiece, so the memory is what the bytes are).
	maxQueuedBytes = 16 << 20
	// maxSkippedSegments is how many segments in a row may be skipped (not
	// found, cut off, too large) before the stream ends; a refused one (401,
	// 403) is never skipped (loop). Before any segment was passed on, the
	// start's liveStartSegments failing is enough: the open then fails with
	// what the source said, within its time, rather than waiting for the
	// next segment to fail as well.
	maxSkippedSegments = 3
	// maxReloadFailures is how many reloads of the media playlist in a row
	// may fail before the stream ends and the feeder redials.
	maxReloadFailures = 3
	// hlsPlaylistTimeout bounds one playlist request, its body included.
	hlsPlaylistTimeout = 10 * time.Second
	// minSegmentTimeout and maxSegmentTimeout bound one segment request,
	// its body included: twice the segment's duration, within these.
	minSegmentTimeout = 10 * time.Second
	maxSegmentTimeout = 60 * time.Second
	// minSegmentDuration is the shortest a segment is taken to last: one
	// listed shorter (or longer than twice the target duration) is taken
	// to last the target duration, so that a duration next to nothing
	// does not pass it at once.
	minSegmentDuration = 250 * time.Millisecond
	// paceLead is the most of the stream that may run ahead of real time:
	// what is passed at once when reading starts, so the packager has its
	// first segments without waiting for the source's clock, and the most
	// that is passed at once after the source was late. At the start it is
	// half the start's media at most, so that the writer keeps the other
	// half to send while the fetcher waits. It is a few seconds of any
	// stream worth reading, well within livetv.RingBytes.
	paceLead = 6 * time.Second
	// minReloadGap is the least time between a playlist's answer and the
	// next request for it.
	minReloadGap = 500 * time.Millisecond
	// recentSegments is how many segments' addresses are remembered, to
	// tell a renumbered playlist from a stale copy of it.
	recentSegments = 64
	// maxCachedKeys is how many segment keys are kept, by their address: a
	// source that changes its key now and then fetches each once, and one
	// that changes it at every segment costs a request a segment.
	maxCachedKeys = 8
	// paceChunk is the most of a segment written at a time, and paceStep
	// the most of its media: a long segment with little in it (a slate, a
	// still frame) is passed on a packet or a few at a time, not all at
	// once and then nothing for its whole length.
	paceChunk = 348 * tsBytes
	paceStep  = time.Second
)

var (
	// errReaderGone is a stream whose reader closed it: the reading stops
	// without an error of its own.
	errReaderGone = errors.New("ingest: the stream was closed")
	// errSessionOver is a refusal (401, 403) somewhere the channel's own
	// address led, of a stream that has played: most likely a session or a
	// signed address that ran out. loop answers it by asking the channel's
	// own address again.
	errSessionOver = errors.New("ingest: the session was refused")
)

// hlsSource is what reading a segmented channel needs beyond the client:
// the channel's own address, whose scheme, host and port alone get the
// source's headers, and the headers. A tuner has none: its channels are
// transport streams only.
type hlsSource struct {
	origin  *url.URL
	headers map[string]livetv.Secret
	// now and sleep are the clock; the real one when nil.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
	// timeout, when set, replaces every request's own bound: tests.
	timeout time.Duration
}

// requestTimeout is a request's bound: own, unless the tests set one.
func (s *hlsSource) requestTimeout(own time.Duration) time.Duration {
	if s.timeout > 0 {
		return s.timeout
	}
	return own
}

// hlsReader is the transport stream a segmented channel is read into: the
// read side of the pipe the writer writes.
type hlsReader struct {
	*io.PipeReader
	input *hlsInput
}

// failure is what ended the reading, when it ended on an error.
func (r *hlsReader) failure() error { return r.input.failure() }

// Close stops the reading and returns once both goroutines have ended, so
// no request of this channel is still open when the source's next stream
// is dialed.
func (r *hlsReader) Close() error {
	r.input.cancel()
	err := r.PipeReader.Close()
	<-r.input.done
	// Its segments' connections, kept for the next segment, go too: a
	// provider may count an idle connection against the account. Other
	// channels' connections in use are not idle and stay.
	r.input.client.CloseIdleConnections()
	return err
}

// fetched is a segment fetched whole and how long it lasts.
type fetched struct {
	data     segmentData
	duration time.Duration
}

// segmentPiece is the size of the pieces a segment is read into.
const segmentPiece = 256 << 10

// segmentData is a segment's bytes in pieces of segmentPiece, so that a
// segment holds what it carries, however it was sent: a buffer grown to fit
// a body of unknown length would hold up to twice that.
type segmentData struct {
	parts [][]byte
	size  int
}

// held is the memory the segment holds.
func (d segmentData) held() int64 {
	var n int64
	for _, part := range d.parts {
		n += int64(cap(part))
	}
	return n
}

// hlsInput reads one segmented channel.
type hlsInput struct {
	client *http.Client
	src    *hlsSource
	// address is the media playlist's: the channel's own, or a master's
	// variant.
	address hlsAddress
	// sound reads the variant's sound when that has a playlist of its own,
	// nil otherwise.
	sound *hlsSound
	out   *io.PipeWriter
	pace  pacer

	// The fetcher's state.
	next    int64
	started bool
	// keys are the segment keys fetched, by their address, and their
	// order, oldest first.
	keys     map[string][16]byte
	keyOrder []string
	// recent are the addresses, without their query, of the segments last
	// passed on; seen those of the segments the last loads listed.
	recent, seen recentSet
	// renewable is set while a refusal may be a session that ran out: a
	// segment was passed on since the channel's own address was last asked.
	// renewing is set while the next load asks there.
	renewable, renewing bool

	// queue carries segments from the fetcher to the writer; queued is the
	// bytes in it, and drained tells the fetcher it went down.
	queue   chan fetched
	queued  atomic.Int64
	drained chan struct{}

	// downgraded is set once a playlist of the session came by a redirect
	// from https to http: what it lists is held to public addresses, as the
	// redirect was.
	downgraded atomic.Bool

	cancel context.CancelFunc
	done   chan struct{}

	mu  sync.Mutex
	err error
}

// openHLS reads the playlist the channel's address answered with (body, of
// resp) and starts reading the channel. A master playlist is followed to
// one variant (chooseVariant). It returns once reading has begun, with the
// stream to validate; what it reads before then counts against ctx, the
// open's. The request for the master or the media playlist resp answered
// is read and closed here.
func (s *hlsSource) openHLS(ctx context.Context, client *http.Client, resp *http.Response, body *bufio.Reader) (*hlsReader, error) {
	in := &hlsInput{client: client, src: s, address: hlsAddress{first: s.origin, playlist: resp.Request.URL},
		recent: newRecentSet(recentSegments), seen: newRecentSet(2 * recentSegments),
		queue: make(chan fetched, hlsKeptSegments), drained: make(chan struct{}, 1), done: make(chan struct{})}
	in.downgraded.Store(livetv.Downgraded(resp.Request))
	p, err := parseHLS(body, resp.Request.URL)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	p.stamp(in.now())
	if p, err = in.follow(ctx, p); err != nil {
		return nil, err
	}
	if p.media.ended {
		// A finished recording, not a channel.
		return nil, livetv.ErrStreamUnreadable
	}
	pr, pw := io.Pipe()
	in.out = pw
	ctx, in.cancel = context.WithCancel(ctx)
	go in.run(ctx, p.media)
	return &hlsReader{PipeReader: pr, input: in}, nil
}

// unreadVariants is why a master playlist has no variant to read: the
// channel's codecs when each variant names one the packager does not take.
func unreadVariants(p *hlsPlaylist) error {
	for _, v := range p.variants {
		if playable, _, _ := codecSupport(v.codecs); playable {
			return livetv.ErrStreamUnreadable
		}
	}
	return livetv.ErrUnsupportedSource
}

// follow is the media playlist p leads to: p itself, or the variant to read
// of a master, with the playlist of its sound.
func (in *hlsInput) follow(ctx context.Context, p *hlsPlaylist) (*hlsPlaylist, error) {
	if p.media != nil {
		in.sound = nil
		return p, nil
	}
	variant, ok := chooseVariant(p)
	if !ok {
		return nil, unreadVariants(p)
	}
	in.address = addressOf(variant.uri)
	p, err := in.load(ctx)
	if variant.sound == nil {
		in.sound = nil
		return p, err
	}
	if err != nil {
		return nil, err
	}
	if in.sound == nil {
		in.sound = &hlsSound{}
	}
	in.sound.hlsAddress, in.sound.media = addressOf(variant.sound), nil
	in.sound.lose()
	return p, in.sound.load(ctx, in)
}

// renew fetches the media playlist from the channel's own address, as the
// open did: a new session, where the last one ran out.
func (in *hlsInput) renew(ctx context.Context) (*hlsPlaylist, error) {
	in.address = addressOf(in.src.origin)
	// Nothing of the last session is fetched from here on: until a renewal
	// succeeds, the loop asks for no segment.
	in.downgraded.Store(false)
	p, err := in.fetch(ctx, &in.address)
	if err != nil {
		return nil, err
	}
	return in.follow(ctx, p)
}

// load fetches the media playlist.
func (in *hlsInput) load(ctx context.Context) (*hlsPlaylist, error) {
	p, err := in.fetch(ctx, &in.address)
	if err == nil && p.media == nil {
		// A master that leads to another master.
		return nil, livetv.ErrStreamUnreadable
	}
	return p, err
}

// fetch fetches the playlist at an address. One that fails is tried as it was
// listed next time.
func (in *hlsInput) fetch(ctx context.Context, from *hlsAddress) (*hlsPlaylist, error) {
	resp, cancel, err := in.request(ctx, from.playlist, hlsPlaylistTimeout)
	if err != nil {
		from.playlist = from.first
		return nil, err
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()
	if livetv.Downgraded(resp.Request) {
		in.downgraded.Store(true)
	}
	if resp.Request.Response != nil {
		// Reloads go where the redirect led: what is idle before it is let
		// go, as openStream does. A segment's redirect is left alone, since
		// the next segment asks the same host again.
		in.client.CloseIdleConnections()
	}
	final := resp.Request.URL
	body := bufio.NewReaderSize(resp.Body, manifestSniffBytes)
	if err := sniffPlaylist(body); err != nil {
		from.playlist = from.first
		return nil, err
	}
	p, err := parseHLS(body, final)
	if err != nil {
		from.playlist = from.first
		return nil, err
	}
	from.playlist = final
	p.stamp(in.now())
	return p, nil
}

// hlsFeedKey identifies the feed an open is for: the one responsible for child
// HTTP requests, and which knows what the open has to find out (enoughAtFirst).
type hlsFeedKey struct{}

// clientName is the one configured header that goes to another host, as it
// does on a redirect (livetv.GuardedClient): the player the source is asked
// as. Any other may be a credential.
func clientName(headers map[string]livetv.Secret) map[string]livetv.Secret {
	for name, value := range headers {
		if http.CanonicalHeaderKey(name) == "User-Agent" {
			return map[string]livetv.Secret{name: value}
		}
	}
	return nil
}

// request sends one GET under its own timeout, through the source's
// guarded client. The source's headers go only to the channel address's
// own scheme, host and port, as on a plain stream address, where the guard
// strips them from a redirect elsewhere; a request that starts elsewhere
// has the client's name alone. The caller closes the body and calls cancel.
//
// A rate limit of the source holds it back, whichever channel met it. Another
// channel's refusal, or a limit of streams it met, does not: this one plays.
func (in *hlsInput) request(ctx context.Context, u *url.URL, timeout time.Duration) (*http.Response, context.CancelFunc, error) {
	if u == nil {
		return nil, nil, livetv.ErrBlockedAddress
	}
	if err := livetv.CheckURL(u); err != nil {
		return nil, nil, err
	}
	run, _ := ctx.Value(hlsFeedKey{}).(*feedRun)
	if run != nil {
		if wait, err := run.pacing.throttledFor(run.target, time.Now()); wait > 0 {
			return nil, nil, err
		}
	}
	// The channel's own address is the administrator's, and a reload may ask
	// for it again. Compared as a pointer: one a playlist lists is not it.
	if in.downgraded.Load() && u != in.src.origin {
		ctx = livetv.PublicOnly(ctx)
	}
	reqCtx, cancel := context.WithTimeout(ctx, in.src.requestTimeout(timeout))
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		cancel()
		return nil, nil, livetv.ErrBlockedAddress
	}
	headers := in.src.headers
	if !livetv.SameOrigin(in.src.origin, u) {
		headers = clientName(headers)
	}
	setSourceHeaders(req, headers)
	resp, err := in.client.Do(req)
	if err != nil {
		cancel()
		return nil, nil, livetv.RequestFailure(err)
	}
	if err := statusError(resp); err != nil {
		status := &httpStatusError{code: resp.StatusCode, err: err, retryAfter: retryAfter(resp.Header.Get("Retry-After"), in.now())}
		err = status
		switch {
		case in.renewable && isDenied(status) && u.String() != in.src.origin.String():
			// Not published: the channel's own address has the last word.
			err = errSessionOver
		case run != nil:
			// Publish before draining this response or the segment queue.
			// Another viewer may start while the writer still has media.
			if wait := run.f.slowDown(ctx, run.pacing, run.outage, run.target, status, false); wait > 0 {
				err = &pausedError{err: status, wait: wait}
			}
		}
		drain(resp.Body)
		cancel()
		return nil, nil, err
	}
	return resp, cancel, nil
}

func (in *hlsInput) failure() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.err
}

// run reads the channel until ctx ends, the reader goes, the playlist ends
// or reading fails, and closes the stream with what ended it, once what
// was fetched is passed on.
func (in *hlsInput) run(ctx context.Context, media *hlsMedia) {
	defer close(in.done)
	// A context that ends while the writer waits for a reader that is not
	// reading, nor closing the stream, ends the wait.
	stop := context.AfterFunc(ctx, func() { _ = in.out.CloseWithError(errReaderGone) })
	defer stop()
	var fetchErr error
	go func() {
		fetchErr = in.loop(ctx, media)
		close(in.queue)
	}()
	gone := false
	for f := range in.queue {
		if !gone && in.write(ctx, f.data, f.duration) != nil {
			// The reader went: the fetcher is stopped and the queue drained
			// until it closes.
			gone = true
			in.cancel()
		}
		in.queued.Add(-f.data.held())
		select {
		case in.drained <- struct{}{}:
		default:
		}
	}
	err := fetchErr
	if errors.Is(err, errReaderGone) || ctx.Err() != nil || gone {
		err = nil
	}
	if err != nil {
		in.mu.Lock()
		in.err = err
		in.mu.Unlock()
		_ = in.out.CloseWithError(err)
		return
	}
	_ = in.out.Close()
}

func (in *hlsInput) now() time.Time {
	if in.src.now != nil {
		return in.src.now()
	}
	return time.Now()
}

func (in *hlsInput) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	if in.src.sleep != nil {
		return in.src.sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// segmentDuration is how long a segment is taken to last: its listed
// duration, or the target duration for one listed shorter than
// minSegmentDuration or longer than twice the target.
func segmentDuration(seg hlsSegment, target time.Duration) time.Duration {
	if seg.duration < minSegmentDuration || seg.duration > 2*target {
		return target
	}
	return seg.duration
}

// reloadInterval is how long after a load the next one is due: the target
// duration, or the newest segment's duration when shorter (a source may
// declare a target well above its segments' length, and waiting for it
// would leave the stream without media); half of that after a load that
// brought nothing new (the HLS specification's reload rule).
func reloadInterval(m *hlsMedia, advanced bool) time.Duration {
	interval := m.target
	if n := len(m.segments); n > 0 {
		interval = min(interval, max(segmentDuration(m.segments[n-1], m.target), minTargetDuration))
	}
	if !advanced {
		interval /= 2
	}
	return interval
}

// loop fetches each new segment into the queue and reloads the playlist
// when due (reloadInterval), never sooner than minReloadGap after its last
// answer. A playlist whose loads bring no new segment for three target
// durations, Watchdog at least, has stopped; time spent fetching segments
// between loads is not held against it.
//
// A refusal (401, 403) ends the reading, but for one that may be a session
// that ran out (errSessionOver): the next load then asks the channel's own
// address, and a refusal there, or of what it leads to, is final.
func (in *hlsInput) loop(ctx context.Context, media *hlsMedia) error {
	// loaded is when the window in hand was asked for; lastNew when the
	// last one that brought a segment not passed on before was.
	loaded := in.now()
	lastNew := loaded
	reloadAt := loaded.Add(reloadInterval(media, true))
	skipped, failures := 0, 0
	passed := false
	for {
		var queue []hlsSegment
		if !in.renewing {
			queue = in.pending(media)
		}
		switch {
		case len(queue) > 0:
			lastNew = loaded
		case loaded.Sub(lastNew) > max(3*media.target, Watchdog):
			// Loads that bring nothing new, for that long: the playlist
			// has stopped.
			return livetv.ErrUpstreamUnavailable
		}
		for _, seg := range queue {
			var err error
			if !seg.gap {
				err = in.segment(ctx, seg, media.target)
			}
			if errors.Is(err, errSessionOver) {
				// The segment stays the next one to pass on.
				in.renewing = true
				reloadAt = in.now().Add(minReloadGap)
				break
			}
			in.next = seg.seq + 1
			if seg.uri != nil {
				in.recent.add(seg.uri)
			}
			switch {
			case seg.gap:
				// Listed as missing: nothing to fetch, nothing wrong.
				continue
			case err == nil:
				skipped, passed, in.renewable = 0, true, true
			case errors.Is(err, errReaderGone), ctx.Err() != nil:
				return errReaderGone
			case endsReading(err), errors.As(err, new(*lostSoundError)):
				// A blocked address or pause also stops segment and key requests.
				return err
			default:
				skipped++
				if skipped > maxSkippedSegments || !passed && skipped >= liveStartSegments {
					return err
				}
			}
			if !media.ended && !in.now().Before(reloadAt) {
				break
			}
		}
		if media.ended && !in.renewing {
			// The source ended the channel: what it listed is passed on,
			// and the stream ends.
			return nil
		}
		if err := in.sleep(ctx, reloadAt.Sub(in.now())); err != nil {
			return errReaderGone
		}
		start := in.now()
		load := in.load
		if in.renewing {
			load, in.renewable = in.renew, false
		}
		p, err := load(ctx)
		if err == nil {
			loaded, in.renewing = start, false
		}
		switch {
		case ctx.Err() != nil:
			return errReaderGone
		case errors.Is(err, errSessionOver):
			in.renewing = true
			reloadAt = in.now().Add(minReloadGap)
			continue
		case endsReading(err):
			// A redirect the rule refuses, or segments now encrypted or
			// fragmented: no reload cures either.
			return err
		case err != nil:
			if failures++; failures > maxReloadFailures {
				return err
			}
			reloadAt = in.now().Add(max(reloadInterval(media, false), minReloadGap))
			continue
		}
		failures = 0
		advanced := p.media.last() != media.last() || p.media.count > 0 && media.count == 0
		media = p.media
		reloadAt = start.Add(reloadInterval(media, advanced))
		if floor := in.now().Add(minReloadGap); reloadAt.Before(floor) {
			reloadAt = floor
		}
	}
}

// A provider pause ends the fetch loop. The feeder decides when to redial.
func stopsHLSRequests(err error) bool {
	if err == nil {
		return false
	}
	wait, _, _ := slowDownOf(err)
	return wait > 0
}

// startSegments is how far from the live edge reading starts: liveStartSegments,
// or more where the sound comes in longer segments of its own. The picture waits
// for each of those, and what it has in hand has to last meanwhile.
func (in *hlsInput) startSegments(m *hlsMedia) int64 {
	if in.sound == nil {
		return liveStartSegments
	}
	lasts := (liveStartSegments*in.sound.target() + m.target - 1) / m.target
	return min(max(int64(lasts), liveStartSegments), maxBehindSegments-1)
}

// pending is the segments of a window to pass on, in order, from in.next,
// after placing in.next in the window:
//
//   - at the start, startSegments from the live edge;
//   - when the window has left in.next behind (segments lost), or is more
//     than maxBehindSegments ahead of it, at the same place: near the edge
//     rather than replaying the window;
//   - when the window's newest segment is numbered before in.next and no
//     window read before listed it, the source renumbered its segments (a
//     restart, or a sequence number that never advances): at the same
//     place, passing over segments already passed on. A window whose
//     newest segment an earlier window listed is a stale copy, or the same
//     window: nothing new.
func (in *hlsInput) pending(m *hlsMedia) []hlsSegment {
	if len(m.segments) == 0 {
		return nil
	}
	defer func() {
		for _, seg := range m.segments {
			if seg.uri != nil {
				in.seen.add(seg.uri)
			}
		}
	}()
	kept := m.segments[0].seq
	edge := max(kept, m.last()+1-in.startSegments(m))
	renumbered := false
	switch {
	case !in.started:
		in.next, in.started = edge, true
		// Half the start's media may go at once, paceLead at most.
		var media time.Duration
		for _, seg := range m.segments[edge-kept:] {
			media += segmentDuration(seg, m.target)
		}
		in.pace.lead = min(paceLead, media/2)
	case in.next > m.last():
		newest := m.segments[len(m.segments)-1]
		if newest.uri == nil || in.recent.has(newest.uri) || in.seen.has(newest.uri) {
			return nil
		}
		in.next, renumbered = edge, true
	case in.next < kept, m.last()+1-in.next > maxBehindSegments:
		in.next = edge
	}
	var out []hlsSegment
	for _, seg := range m.segments {
		if seg.seq < in.next || renumbered && seg.uri != nil && in.recent.has(seg.uri) {
			continue
		}
		out = append(out, seg)
	}
	return out
}

// segment fetches one segment whole, with its sound when that is apart, and
// queues it for the writer, once the queue has room. A segment cut off or too
// large is skipped by the caller; what was read of it is not passed on.
func (in *hlsInput) segment(ctx context.Context, seg hlsSegment, target time.Duration) error {
	for in.queued.Load() >= maxQueuedBytes {
		select {
		case <-in.drained:
		case <-ctx.Done():
			return errReaderGone
		}
	}
	data, err := in.get(ctx, seg, target)
	if err == nil && in.sound != nil {
		data, err = in.sound.mix(ctx, in, seg, target, data)
	}
	if err != nil {
		return err
	}
	duration := segmentDuration(seg, target)
	in.queued.Add(data.held())
	select {
	case in.queue <- fetched{data: data, duration: duration}:
		return nil
	case <-ctx.Done():
		in.queued.Add(-data.held())
		return errReaderGone
	}
}

// get fetches one segment whole and decrypts it.
func (in *hlsInput) get(ctx context.Context, seg hlsSegment, target time.Duration) (segmentData, error) {
	duration := segmentDuration(seg, target)
	resp, cancel, err := in.request(ctx, seg.uri, min(max(2*duration, minSegmentTimeout), maxSegmentTimeout))
	if err != nil {
		return segmentData{}, err
	}
	data, err := readSegment(resp.Body, resp.ContentLength)
	_ = resp.Body.Close()
	cancel()
	if err != nil {
		return segmentData{}, err
	}
	if seg.key != nil {
		// A page answered for an encrypted segment (a channel off the air)
		// is an outage, as it is for a clear one, which the stream's
		// validation finds: ciphertext is never text.
		if len(data.parts) > 0 && isDocument(data.parts[0]) {
			return segmentData{}, errDocument
		}
		return in.decrypt(ctx, seg, data)
	}
	return data, nil
}

// decrypt decrypts a segment encrypted with AES-128 in CBC mode, in place:
// its key fetched (or found in the cache), its initialization vector the
// tag's or else its media sequence number, and its padding checked. A key
// that is not 16 bytes, or a segment that does not decrypt to whole
// padding, is livetv.ErrStreamUnreadable, and the segment is skipped.
func (in *hlsInput) decrypt(ctx context.Context, seg hlsSegment, data segmentData) (segmentData, error) {
	key, err := in.key(ctx, seg.key.uri)
	if err != nil {
		return segmentData{}, err
	}
	iv := seg.key.iv
	if !seg.key.hasIV {
		iv = [16]byte{}
		binary.BigEndian.PutUint64(iv[8:], uint64(seg.seq)) //nolint:gosec // a sequence number is never negative (parseHLS)
	}
	// Every piece but the last is a whole number of blocks, so the last
	// holds a block at least and the padding with it.
	if data.size == 0 || data.size%aes.BlockSize != 0 {
		return segmentData{}, livetv.ErrStreamUnreadable
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return segmentData{}, livetv.ErrStreamUnreadable
	}
	mode := cipher.NewCBCDecrypter(block, iv[:])
	for _, part := range data.parts {
		mode.CryptBlocks(part, part)
	}
	last := data.parts[len(data.parts)-1]
	pad := int(last[len(last)-1])
	if pad == 0 || pad > aes.BlockSize || !bytes.Equal(last[len(last)-pad:], bytes.Repeat([]byte{byte(pad)}, pad)) {
		return segmentData{}, livetv.ErrStreamUnreadable
	}
	data.parts[len(data.parts)-1] = last[:len(last)-pad]
	data.size -= pad
	return data, nil
}

// key returns a segment key: from the cache, or fetched through the
// source's guarded client under the same rule as every other request, the
// headers included. The key's address is a secret like any other: no
// error names it.
func (in *hlsInput) key(ctx context.Context, u *url.URL) ([16]byte, error) {
	address := u.String()
	if key, ok := in.keys[address]; ok {
		return key, nil
	}
	resp, cancel, err := in.request(ctx, u, hlsPlaylistTimeout)
	if err != nil {
		return [16]byte{}, err
	}
	// A key is 16 bytes; more is read only to tell a page (a channel off
	// the air) from something else.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, documentSniffBytes))
	_ = resp.Body.Close()
	cancel()
	var key [16]byte
	switch {
	case err != nil:
		return key, livetv.ErrUpstreamUnavailable
	case len(raw) != len(key) && isDocument(raw):
		return key, errDocument
	case len(raw) != len(key):
		return key, livetv.ErrStreamUnreadable
	}
	copy(key[:], raw)
	if in.keys == nil {
		in.keys = map[string][16]byte{}
	}
	if len(in.keyOrder) == maxCachedKeys {
		delete(in.keys, in.keyOrder[0])
		in.keyOrder = in.keyOrder[1:]
	}
	in.keys[address] = key
	in.keyOrder = append(in.keyOrder, address)
	return key, nil
}

// readSegment reads a segment's body, of the length it declared (or -1),
// into pieces of its own, which go when the segment has been passed on. A
// body that declares more than maxSegmentBytes is refused before any of it
// is read; one that sends more is refused once it has.
func readSegment(body io.Reader, length int64) (segmentData, error) {
	if length > maxSegmentBytes {
		return segmentData{}, livetv.ErrStreamUnreadable
	}
	var data segmentData
	for {
		piece := make([]byte, segmentPiece)
		n, err := fillPiece(body, piece)
		if n > 0 {
			if data.size += n; data.size > maxSegmentBytes {
				return segmentData{}, livetv.ErrStreamUnreadable
			}
			if n < segmentPiece/2 {
				// A short last piece holds no more than it carries.
				piece = bytes.Clone(piece[:n])
			}
			data.parts = append(data.parts, piece[:n])
		}
		switch {
		case errors.Is(err, io.EOF):
			return data, nil
		case err != nil:
			// A body cut short (a connection that closed before its length
			// was sent) is not a segment to pass on.
			return segmentData{}, livetv.ErrUpstreamUnavailable
		}
	}
}

// fillPiece reads body into piece until it is full or the body ends. It
// answers io.EOF only for a body that ended as it should, and the body's
// own error for one that did not (io.ErrUnexpectedEOF for one cut short),
// which io.ReadFull would answer alike.
func fillPiece(body io.Reader, piece []byte) (int, error) {
	n := 0
	for n < len(piece) {
		k, err := body.Read(piece[n:])
		n += k
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// write passes data, of the given duration, to the stream, a chunk at a
// time as the pacer allows: paceChunk bytes, or paceStep of its media, at
// most.
func (in *hlsInput) write(ctx context.Context, data segmentData, duration time.Duration) error {
	chunk := paceChunk
	if duration > paceStep {
		step := int(float64(data.size) * float64(paceStep) / float64(duration))
		chunk = min(chunk, max(step/tsBytes*tsBytes, tsBytes))
	}
	left := data.size
	for _, part := range data.parts {
		for len(part) > 0 {
			n := min(len(part), chunk)
			share := time.Duration(float64(duration) * float64(n) / float64(left))
			duration, left = duration-share, left-n
			if err := in.sleep(ctx, in.pace.delay(in.now(), share)); err != nil {
				return errReaderGone
			}
			if _, err := in.out.Write(part[:n]); err != nil {
				return errReaderGone
			}
			part = part[n:]
		}
	}
	return nil
}

// pacer keeps a stream within lead of real time: media may be written up
// to lead ahead of the time since the stream began. A writer that fell
// behind (a late source) catches up by lead at most, so a burst is never
// more than lead of media.
type pacer struct {
	lead    time.Duration
	origin  time.Time
	media   time.Duration
	started bool
}

// delay is how long to wait at now before writing the next chunk, of the
// given duration; the chunk is counted as written.
func (p *pacer) delay(now time.Time, chunk time.Duration) time.Duration {
	if !p.started {
		p.origin, p.started = now, true
	}
	due := p.origin.Add(p.media - p.lead)
	if late := now.Sub(due); late > p.lead {
		p.origin = p.origin.Add(late - p.lead)
		due = p.origin.Add(p.media - p.lead)
	}
	p.media += chunk
	if now.Before(due) {
		return due.Sub(now)
	}
	return 0
}

// recentSet remembers the last few segment addresses, without their query,
// which commonly carries a token that changes from one load to the next.
type recentSet struct {
	order []string
	set   map[string]bool
	limit int
}

func newRecentSet(limit int) recentSet {
	return recentSet{set: map[string]bool{}, limit: limit}
}

func recentKey(u *url.URL) string {
	return u.Scheme + "://" + u.Host + u.EscapedPath()
}

func (r *recentSet) add(u *url.URL) {
	key := recentKey(u)
	if r.set[key] {
		return
	}
	if len(r.order) == r.limit {
		delete(r.set, r.order[0])
		r.order = r.order[1:]
	}
	r.order = append(r.order, key)
	r.set[key] = true
}

func (r *recentSet) has(u *url.URL) bool { return r.set[recentKey(u)] }
