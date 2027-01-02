package ingest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A stream that becomes scrambled while it plays ends, so that it is dialed
// again. One that is scrambled for a moment goes on.
func TestStreamEndsWhenItsVideoBecomesScrambled(t *testing.T) {
	for name, c := range map[string]struct {
		clear, scrambled, rounds, tail int // tail is clear packets at the end
		want                           error
	}{
		"for good":              {clear: scrambleWindow / 2, scrambled: 3 * scrambleWindow, rounds: 1, want: errScrambled},
		"but for a few packets": {clear: 1, scrambled: 9, rounds: scrambleWindow / 5, want: errScrambled},
		"until it is cut short": {clear: 1, scrambled: 500, rounds: 1, want: errScrambled},
		"for a moment":          {clear: scrambleWindow, scrambled: scrambleWindow / 4, rounds: 4, tail: scrambleWindow / 4, want: io.EOF},
	} {
		w := &packetWriter{cc: map[uint16]byte{}}
		w.out = makeTS(tsStreamSpec{videoType: streamH264, programDesc: conditionalAccess, sps: spsProgressive720()})
		for range c.rounds {
			for i := range c.clear + c.scrambled {
				w.packet(testVideoPID, false, i >= c.clear, bytes.Repeat([]byte{0x5A}, 184))
			}
		}
		for range c.tail {
			w.packet(testVideoPID, false, false, bytes.Repeat([]byte{0x5A}, 184))
		}
		r := bytes.NewReader(w.out)
		p, err := probeStream(t.Context(), r, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s := newTSStream(io.NopCloser(r), func() {}, p)
		var read int
		buf := make([]byte, 348*tsBytes)
		for err == nil {
			var n int
			n, err = s.Read(buf)
			read += n
		}
		if !errors.Is(err, c.want) {
			t.Errorf("scrambled %s: %v, want %v", name, err, c.want)
		}
		if limit := (c.clear + 2*scrambleWindow) * tsBytes; errors.Is(c.want, errScrambled) && read > limit {
			t.Errorf("scrambled %s: ended after %d bytes, want %d at most", name, read, limit)
		}
	}
}

// scrambling plays for d and then becomes scrambled.
func scrambling(d time.Duration) func() (livetv.Stream, error) {
	return func() (livetv.Stream, error) {
		s, err := lasting(d)()
		return &endsScrambled{s}, err
	}
}

// scrambledThroughout is an open whose probe reads scrambled video to its bound.
func scrambledThroughout() (livetv.Stream, error) {
	_, err := probeStream(context.Background(), bytes.NewReader(scrambledStream(2*probeHeaderBytes/tsBytes)), nil)
	return nil, err
}

// stalledScrambled opens an address that sends a little scrambled video and then
// nothing, with the connection left open.
func stalledScrambled() (livetv.Stream, error) {
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		r, w := io.Pipe()
		go func() { _, _ = w.Write(scrambledStream(500)[:400*tsBytes]) }()
		context.AfterFunc(req.Context(), func() { _ = w.CloseWithError(req.Context().Err()) })
		return &http.Response{StatusCode: http.StatusOK, Body: r, Request: req}, nil
	})}
	return openStream(context.Background(), client, func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, "http://tuner.example/auto/v1", nil)
	}, 15*time.Second, func(*http.Response) error { return nil }, nil)
}

// scrambledThenSilent opens a stream that plays a packet, becomes scrambled and
// then sends nothing, with the connection left open.
func scrambledThenSilent() (livetv.Stream, error) {
	w := &packetWriter{cc: map[uint16]byte{}}
	w.out = makeTS(tsStreamSpec{videoType: streamH264, sps: spsProgressive720()})
	for range scrambleWindow / 2 {
		w.packet(testVideoPID, false, true, bytes.Repeat([]byte{0x5A}, 184))
	}
	r := bytes.NewReader(w.out)
	p, err := probeStream(context.Background(), r, nil)
	if err != nil {
		return nil, err
	}
	rest, hold := io.Pipe()
	body := struct {
		io.Reader
		io.Closer
	}{io.MultiReader(r, rest), hold}
	return newTSStream(body, func() {}, p), nil
}

// scrambledSlowly opens a stream whose video is scrambled from its second packet
// on and comes so slowly that it ends after StableAfter with no window full.
func scrambledSlowly() (livetv.Stream, error) {
	w := &packetWriter{cc: map[uint16]byte{}}
	w.out = makeTS(tsStreamSpec{videoType: streamH264, sps: spsProgressive720()})
	r := bytes.NewReader(w.out)
	p, err := probeStream(context.Background(), r, nil)
	if err != nil {
		return nil, err
	}
	rest, out := io.Pipe()
	go func() {
		for range int((StableAfter + 10*time.Second) / time.Second) {
			time.Sleep(time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
			w.out = w.out[:0]
			for range 100 {
				w.packet(testVideoPID, false, true, bytes.Repeat([]byte{0x5A}, 184))
			}
			if _, err := out.Write(w.out); err != nil {
				return
			}
		}
		_ = out.Close()
	}()
	body := struct {
		io.Reader
		io.Closer
	}{io.MultiReader(r, rest), rest}
	return newTSStream(body, func() {}, p), nil
}

type endsScrambled struct{ livetv.Stream }

func (s *endsScrambled) Read(p []byte) (int, error) {
	n, err := s.Stream.Read(p)
	if errors.Is(err, io.EOF) {
		err = errScrambled
	}
	return n, err
}

// A channel that stays scrambled is refused as one that cannot be played within
// seconds. It is not marked: it has played, or no dial read enough to say it of
// a whole day.
func TestFeederRefusesAChannelThatStaysScrambled(t *testing.T) {
	for name, c := range map[string]struct {
		results []func() (livetv.Stream, error)
		opens   int
	}{
		"cut short at each dial":          {[]func() (livetv.Stream, error){failing(errScrambled)}, 3},
		"clear at the start of each dial": {[]func() (livetv.Stream, error){scrambling(time.Second)}, 2},
		"clear at first, then cut short":  {[]func() (livetv.Stream, error){scrambling(time.Minute), failing(errScrambled)}, 2},
		"clear at first":                  {[]func() (livetv.Stream, error){scrambling(time.Minute), scrambledThroughout}, 2},
		"from a redial on":                {[]func() (livetv.Stream, error){lasting(time.Minute), scrambledThroughout}, 3},
		"and then goes silent":            {[]func() (livetv.Stream, error){scrambledThenSilent}, 2},
		"for as long as one that held":    {[]func() (livetv.Stream, error){scrambledSlowly}, 2},
		"for all of an open's time":       {[]func() (livetv.Stream, error){stalledScrambled}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, adapter, target := feedFixture(t, c.results...)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
				defer cancel()
				err := f.Feed(ctx, target, &blockSink{}, nil)
				if !errors.Is(err, livetv.ErrUnsupportedSource) || adapter.opens != c.opens {
					t.Errorf("%v after %d opens, want unsupported after %d", err, adapter.opens, c.opens)
				}
				if took := adapter.at[len(adapter.at)-1].Sub(adapter.at[0]); took > time.Minute+10*time.Second {
					t.Errorf("the last dial came after %v", took)
				}
				if _, marked, _ := f.Store().(livetv.Playability).Unplayable(t.Context(), target.ChannelID, time.Now()); marked {
					t.Error("the channel was marked")
				}
			})
		})
	}
	// Scrambled once, as until a tuner is authorized: the next dial plays.
	for name, results := range map[string][]func() (livetv.Stream, error){
		"once while it plays": {scrambling(time.Second), lasting(time.Hour)},
		"at one redial":       {lasting(time.Second), stalledScrambled, lasting(time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, adapter, target := feedFixture(t, results...)
				ctx, cancel := context.WithCancel(t.Context())
				log, done := &stateLog{}, make(chan error, 1)
				go func() { done <- f.Feed(ctx, target, &blockSink{}, log.notify) }()
				time.Sleep(50 * time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
				synctest.Wait()
				if got := log.get(); adapter.opens < len(results) || got[len(got)-1] != livetv.FeedReady {
					t.Errorf("%d opens, states %v; want the last to play", adapter.opens, got)
				}
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			})
		})
	}
	// Any other verdict on a redial marks the channel as it always did.
	synctest.Test(t, func(t *testing.T) {
		f, _, target := feedFixture(t, scrambling(time.Second), failing(&UnsupportedStreamError{Video: "hevc", Audio: codecAC4}))
		if err := f.Feed(t.Context(), target, &blockSink{}, nil); !errors.Is(err, livetv.ErrUnsupportedSource) {
			t.Error(err)
		}
		if _, marked, _ := f.Store().(livetv.Playability).Unplayable(t.Context(), target.ChannelID, time.Now()); !marked {
			t.Error("a channel with AC-4 was not marked")
		}
	})
}

// A stream ended for being scrambled was not dropped by its source for another
// channel that opened meanwhile, and is dialed again as soon as any other.
func TestAScrambledStreamIsNotTakenForOneDroppedForAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, adapter, targets := pacedFixture(t, 2, func(locator string, _ int) (livetv.Stream, error) {
			if locator == "ch0" {
				return scrambling(3 * time.Second)()
			}
			return silentStream(), nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ended := make(chan error, 1)
		go func() { ended <- f.Feed(ctx, targets[0], &blockSink{}, nil) }()
		time.Sleep(time.Second) //nolint:forbidigo // synctest: moves the bubble's fake clock
		go func() { _ = f.Feed(ctx, targets[1], &blockSink{}, nil) }()
		if err := <-ended; !errors.Is(err, livetv.ErrUnsupportedSource) {
			t.Error(err)
		}
		if dials := adapter.of("ch0"); len(dials) != 2 || dials[1].Sub(dials[0]) >= slowDownMin {
			t.Errorf("dialed at %v", dials)
		}
	})
}
