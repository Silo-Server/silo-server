package ingest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// tsStream is an open, validated transport stream: livetv.Stream. Every Read
// returns whole packets starting on a sync byte; sync lost in the middle of
// a stream is found again and the bytes between are dropped.
type tsStream struct {
	body   io.ReadCloser
	cancel context.CancelFunc
	info   livetv.StreamInfo

	// buf holds what was read and not yet passed on, from at on.
	buf     []byte
	at      int
	scratch []byte
	err     error
	once    sync.Once
	// idle closes the idle connections of the client the stream was read
	// with, when the stream closes; nil for none.
	idle func()
	// watch ends a stream that becomes scrambled, after what it was read from
	// was passed on.
	watch scrambleWatch
}

var _ livetv.Stream = (*tsStream)(nil)

// scratchBytes is how much of a body is read at a time, and maxHeldBytes the
// largest buffer a stream keeps: what is held never passes a read and the part
// of a packet or two before it.
const (
	scratchBytes = 64 << 10
	maxHeldBytes = 4 * scratchBytes
)

func newTSStream(body io.ReadCloser, cancel context.CancelFunc, p probe) *tsStream {
	return &tsStream{body: body, cancel: cancel, info: p.info, buf: p.buffered, scratch: make([]byte, scratchBytes)}
}

func (s *tsStream) Info() livetv.StreamInfo { return s.info }

func (s *tsStream) Close() error {
	s.once.Do(func() {
		s.cancel()
		_ = s.body.Close()
		if s.idle != nil {
			// What the stream ended on (a body read to its end, a redirect
			// before it) may have left a connection idle: a provider may
			// count one as a stream. Other channels' streams are not idle.
			s.idle()
		}
	})
	return nil
}

// Read fills p with whole packets. p must hold at least one.
func (s *tsStream) Read(p []byte) (int, error) {
	if len(p) < tsBytes {
		return 0, io.ErrShortBuffer
	}
	if s.watch.ended {
		return 0, errScrambled
	}
	for {
		held := s.buf[s.at:]
		if len(held) >= tsBytes && held[0] != tsSync {
			if i := resync(held); i >= 0 {
				held = held[i:]
			} else if len(held) > 2*tsBytes {
				// Keep what may begin the next packet.
				held = held[len(held)-2*tsBytes:]
			}
			s.at = len(s.buf) - len(held)
		}
		if len(held) >= tsBytes && held[0] == tsSync {
			n := 0
			for n+tsBytes <= len(held) && n+tsBytes <= len(p) && held[n] == tsSync {
				n += tsBytes
			}
			copy(p, held[:n])
			s.at += n
			s.watch.read(p[:n])
			return n, nil
		}
		if s.err != nil {
			if _, status := asStatusError(s.err); !status && s.watch.mostly() {
				return 0, errScrambled
			}
			return 0, s.err
		}
		n, err := s.body.Read(s.scratch)
		if cap(s.buf) > maxHeldBytes {
			// The probe's, all but its end passed on: megabytes, let go.
			s.buf = nil
		}
		s.buf, s.at = append(append(s.buf[:0], held...), s.scratch[:n]...), 0
		if err != nil {
			// The upstream's own error text is dropped: it can carry the
			// address.
			s.err = io.EOF
			if _, status := asStatusError(err); status {
				// Only the HLS reader produces these sanitized status errors.
				s.err = err
			} else if !errors.Is(err, io.EOF) {
				s.err = livetv.ErrUpstreamUnavailable
			}
		}
	}
}

// openStream sends the request that opens a stream and validates what comes
// back, all within timeout. The request outlives the call, until the
// stream's Close or ctx's end. statusErr maps a refusing answer to the
// contract's error.
//
// segmented, when set, lets the address answer with an HLS playlist instead
// of a transport stream: the answer is looked at, and a playlist is read
// segment by segment into the stream that is validated (hlsSource). It is
// nil for a tuner, whose channels are transport streams only.
func openStream(ctx context.Context, client *http.Client, req func(context.Context) (*http.Request, error), timeout time.Duration,
	statusErr func(*http.Response) error, segmented *hlsSource) (livetv.Stream, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(timeout, cancel)
	probeCtx, probed := context.WithTimeout(streamCtx, timeout)
	defer probed()
	fail := func(err error) (livetv.Stream, error) {
		timer.Stop()
		cancel()
		// A refusal drained, a page read to its end, a playlist that
		// could not be read: none leaves its connection idle.
		client.CloseIdleConnections()
		return nil, err
	}
	request, err := req(streamCtx)
	if err != nil {
		return fail(livetv.ErrBlockedAddress)
	}
	resp, err := client.Do(request)
	if err != nil {
		if !timer.Stop() {
			// The open's time ran out before the source answered.
			return fail(errOpenBudget)
		}
		return fail(livetv.RequestFailure(err))
	}
	if err := statusErr(resp); err != nil {
		after := retryAfter(resp.Header.Get("Retry-After"), time.Now())
		drain(resp.Body)
		return fail(&httpStatusError{code: resp.StatusCode, err: err, retryAfter: after})
	}
	body, err := segmentedBody(streamCtx, client, resp, segmented)
	if err != nil {
		_ = resp.Body.Close()
		if !timer.Stop() && !isPermanent(err) {
			err = errOpenBudget
		}
		return fail(err)
	}
	p, err := probeStream(probeCtx, body, enoughAtFirst(ctx))
	if segments, ok := body.(*hlsReader); ok && err != nil && !errors.Is(err, livetv.ErrUnsupportedSource) {
		// The reading failed before the stream was valid: its own reason
		// (a refused redirect, a status) is the open's.
		if failure := segments.failure(); failure != nil {
			err = failure
		}
	}
	expired := !timer.Stop()
	if err != nil || expired {
		_ = body.Close()
		if expired && !isPermanent(err) {
			// Out of time before the stream was valid: the feeder waits
			// slowDownMin at least before it tries again. One that sent
			// nothing but scrambled video for as long is not tried again.
			if errors.Is(err, errScrambled) {
				err = fmt.Errorf("%w: %w", errOpenBudget, errScrambled)
			} else {
				err = errOpenBudget
			}
		}
		return fail(err)
	}
	p.info.Input = livetv.InputTransportStream
	if _, ok := body.(*hlsReader); ok {
		p.info.Input = livetv.InputHLS
	}
	if resp.Request != nil && resp.Request.Response != nil {
		// Redirected: the stream is under way, and the connections of the
		// requests before it, idle since, are let go. One may be to the
		// stream's own host, which is asked anew after a redirect to http.
		client.CloseIdleConnections()
	}
	s := newTSStream(body, cancel, p)
	s.idle = client.CloseIdleConnections
	return s, nil
}

// segmentedBody is what to validate of an answer: the answer itself for a
// tuner; for a playlist source, the answer read through a buffer, or, when
// it is an HLS playlist, the stream its segments are read into.
func segmentedBody(ctx context.Context, client *http.Client, resp *http.Response, segmented *hlsSource) (io.ReadCloser, error) {
	if segmented == nil {
		return resp.Body, nil
	}
	buffered := bufio.NewReaderSize(resp.Body, probeSyncBytes)
	if looksLikeHLS(buffered) {
		segments, err := segmented.openHLS(ctx, client, resp, buffered)
		if err != nil {
			return nil, err
		}
		return segments, nil
	}
	return bufferedBody{Reader: buffered, Closer: resp.Body}, nil
}

// bufferedBody is a response body read through a buffer.
type bufferedBody struct {
	*bufio.Reader
	io.Closer
}
