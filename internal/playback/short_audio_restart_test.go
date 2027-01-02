package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A probe that keeps reading can outlive startup without triggering the stall
// detector. Leave time in the same stage for a start with just one input.
func TestStartupRetriesPendingAudioWithinStage(t *testing.T) {
	for _, outcome := range []string{"ready", "expired", "canceled"} {
		t.Run(outcome, func(t *testing.T) { testPendingAudioStartup(t, outcome) })
	}
}

func testPendingAudioStartup(t *testing.T, outcome string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := TranscodeOpts{FastStart: true, TargetCodecVideo: "h264", TargetCodecAudio: audioCodecAACV3, SegmentDuration: 2}
		starts := 0
		var previous *TranscodeSession
		start := func(_ context.Context, run TranscodeOpts) (*TranscodeSession, error) {
			starts++
			if starts > 2 || previous != nil && previous.IsRunning() {
				t.Fatal("duplicate encoder")
			}
			dir := t.TempDir()
			s := fakeStartupSession(t, run, dir, false, true)
			previous = s
			if !run.skipShortAudio {
				run.shortAudio = &shortAudio{audio: 1, videoEnd: 120}
				s.opts = run
				s.shortAudioRead = newShortAudioRead(run, dir)
				s.shortAudioRead.looked = make(chan struct{})
				if outcome == "canceled" {
					time.AfterFunc(time.Second, cancel)
				}
			} else if outcome == "expired" {
				return s, nil
			}
			producedRun(0, 1, time.Second, 0)(t, dir, time.Now())
			return s, nil
		}
		deadline := time.Now().Add(ManifestStartupTimeout)
		session, err := StartReadyTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{Start: start})
		if outcome == "canceled" {
			if !errors.Is(err, context.Canceled) || starts != 1 {
				t.Fatalf("got %d starts, %v after cancellation", starts, err)
			}
			return
		}
		if outcome == "expired" {
			if !errors.Is(err, ErrManifestNotReady) || starts != 2 || time.Now().After(deadline) {
				t.Fatalf("got %d starts, %v with %v left", starts, err, time.Until(deadline))
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = session.Close() }()
		if starts != 2 || !time.Now().Before(deadline) {
			t.Fatalf("got %d starts with %v left", starts, time.Until(deadline))
		}
	})
}

func TestRegisteredAudioRetryYieldsToNewerGeneration(t *testing.T) {
	for _, event := range []string{"seek in progress", "seek finished", "successor", "expired"} {
		t.Run(event, func(t *testing.T) {
			m := NewTranscodeManager()
			opts := TranscodeOpts{FastStart: true, TargetCodecVideo: "h264", TargetCodecAudio: audioCodecAACV3,
				SegmentDuration: 2, OutputDir: t.TempDir(), shortAudio: &shortAudio{audio: 1, videoEnd: 120}}
			s := fakeStartupSession(t, opts, opts.OutputDir, false, true)
			s.shortAudioRead = newShortAudioRead(opts, opts.OutputDir)
			producedRun(0, 1, time.Second, 0)(t, opts.OutputDir, time.Now())
			if _, err := s.getManifest(true); !errors.Is(err, errStartupAudioPending) {
				t.Fatalf("fixture did not hold back the ready media: %v", err)
			}
			live := s
			deadline := time.Now().Add(time.Minute)
			switch event {
			case "seek in progress":
				unlock := sync.OnceFunc(m.LockSessionLifecycle("play"))
				defer unlock()
				// Release even if a regression queues the retry behind us.
				release := time.AfterFunc(2*time.Second, unlock)
				defer release.Stop()
			case "seek finished":
				s.segmentGeneration++
			case "successor":
				live = fakeStartupSession(t, opts, t.TempDir(), false, true)
			case "expired":
				deadline = time.Now()
			}
			if !m.RegisterTranscodeSession("play", live) {
				t.Fatal("register fixture")
			}
			got, err := m.retryRegisteredAudio("play", s, deadline)
			if (event == "successor" && !errors.Is(err, ErrSessionSuperseded)) || (event != "successor" && err != nil) {
				t.Fatal(err)
			}
			if got != s || m.GetTranscodeSession("play") != live || s.closing || live.closing {
				t.Fatal("audio retry interfered with the current owner")
			}
		})
	}
}

func TestAudioSwitchCanceledWhileWaitingForRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		flight := &restartFlight{done: make(chan struct{})}
		s := &TranscodeSession{restarting: flight, opts: TranscodeOpts{AudioTrackIndex: 1}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			stopped, err := s.RestartWithAudioTrack(ctx, 0, 0, 0, 6, true)
			if stopped {
				t.Error("canceled waiter claimed the encoder")
			}
			result <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want cancellation", err)
			}
		default:
			close(flight.done)
			t.Fatal("canceled switch still waiting for the old command")
		}
		if opts := s.Opts(); opts.AudioTrackIndex != 1 || opts.RequireAudioTrack || opts.SourceAudioChannels != 0 || s.restarting != flight {
			t.Fatal("canceled switch changed the running restart or its audio")
		}
	})
}

// The lifecycle lock can be held by another seek. A canceled segment request
// must not wait for that seek to release it.
func TestCanceledSegmentDoesNotWaitForDroppedRunRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &TranscodeSession{outputDir: t.TempDir(), running: true, opts: TranscodeOpts{TargetCodecVideo: "h264", SegmentDuration: 2}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		held := make(chan struct{})
		defer close(held)
		entered := make(chan struct{})
		result := make(chan error, 1)
		go func() {
			_, err := fetchSegment(ctx, s, 0, func(ctx context.Context, _ int, _ time.Time) (SegmentRecoveryTarget, bool, error) {
				close(entered)
				<-held
				return SegmentRecoveryTarget{}, false, ctx.Err()
			})
			result <- err
		}()
		synctest.Wait()
		s.mu.Lock()
		s.running = false
		s.droppedAudioRead = &shortAudioRead{dropped: true}
		s.mu.Unlock()
		<-entered
		cancel()
		synctest.Wait()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want cancellation", err)
			}
		default:
			t.Fatal("canceled request still waiting on the restart")
		}
	})
}

// An ordinary seek can enter the restart callback on either side of a drop.
// Cancellation must release the request even while another seek owns the lock.
func TestCanceledSegmentAfterDropLeavesLifecycleLockWait(t *testing.T) {
	t.Run("already dropped", func(t *testing.T) { testCanceledSegmentAtDrop(t, true) })
	t.Run("drop while queued", func(t *testing.T) { testCanceledSegmentAtDrop(t, false) })
}

func testCanceledSegmentAtDrop(t *testing.T, alreadyDropped bool) {
	t.Helper()
	s, fail := droppedRunSession(t, 0)
	drop := func() {
		t.Helper()
		fail()
		select {
		case <-s.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("encoder did not exit")
		}
		if s.lastDroppedAudioRead() == nil {
			t.Fatal("failed run was not dropped")
		}
	}
	number := 40
	if alreadyDropped {
		drop()
		number = 1
	}
	m := NewTranscodeManager()
	id := s.Opts().SessionID
	m.RegisterTranscodeSession(id, s)
	release := sync.OnceFunc(m.LockSessionLifecycle(id))
	defer release()
	generation := s.SegmentProgress(time.Now()).GenerationStartedAt
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered, returned := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := fetchSegment(ctx, s, number, func(ctx context.Context, n int, seen time.Time) (SegmentRecoveryTarget, bool, error) {
			if n != number || seen.IsZero() || !seen.Equal(generation) || droppedRunOf(ctx) != nil {
				t.Errorf("ordinary seek changed target or generation: segment %d, generation %v", n, seen)
			}
			close(entered)
			defer close(returned)
			return m.RestartSegmentLocked(ctx, id, s, n, seen)
		})
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request never tried to restart")
	}
	if !alreadyDropped {
		drop()
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("request returned %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Error("canceled request waited for the lifecycle lock")
	}
	release()
	<-returned
	if s.IsRunning() {
		t.Fatal("queued request restarted the encoder after cancellation")
	}
}

// droppedRunSession is encodedFakeFFmpegSession for a file with short audio,
// with a run from the given segment. The runs that fill the audio write nothing
// and fail once the returned func is called. Those without the silence go on.
func droppedRunSession(t *testing.T, start int) (*TranscodeSession, func()) {
	t.Helper()
	s := encodedFakeFFmpegSession(t)
	failed := filepath.Join(s.outputDir, "failed")
	script := "#!/bin/sh\ncase \"$*\" in *'" + shortAudioPad + "'*)\n\twhile [ ! -e '" + failed + "' ]; do sleep 0.01; done\n\texit 1 ;;\nesac\nexec sleep 30\n"
	if err := os.WriteFile(s.opts.FFmpegPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s.opts.TargetCodecAudio = audioCodecAACV3
	s.opts.shortAudio = &shortAudio{audio: 1, audioEnd: 100, videoEnd: 120}
	if err := s.Restart(t.Context(), float64(2*start), start); err != nil {
		t.Fatal(err)
	}
	return s, func() { writeRecoverySegmentFile(t, s.outputDir, "failed", "") }
}

func until(ctx context.Context, t *testing.T, s *TranscodeSession, reached func() bool) {
	t.Helper()
	for {
		s.mu.Lock()
		done := reached()
		s.mu.Unlock()
		if done {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("the session did not get there")
		case <-time.After(time.Millisecond):
		}
	}
}

// requestSegment asks for a segment as a player does. before is called ahead of
// each restart that the request makes, and after once it is made. The run that
// replaces a dropped one writes five segments.
func requestSegment(ctx context.Context, t *testing.T, s *TranscodeSession, number int, before, after func(restarts int)) <-chan error {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		restarts := 0
		_, err := fetchSegment(ctx, s, number, func(ctx context.Context, segNum int, seen time.Time) (SegmentRecoveryTarget, bool, error) {
			restarts++
			before(restarts)
			target, ok, err := s.RestartSegmentSince(ctx, segNum, seen)
			if err == nil && ok && !target.Joined && s.lastDroppedAudioRead() != nil {
				for written := range 5 {
					name := fmt.Sprintf("seg_%05d.ts", target.StartSegmentNumber+written)
					if err := os.WriteFile(filepath.Join(s.outputDir, name), []byte("x"), 0o644); err != nil {
						t.Error(err)
					}
				}
			}
			after(restarts)
			return target, ok, err
		})
		result <- err
	}()
	return result
}

// When a seek's run is dropped, all requests that still wait see it at the same
// moment. In each case the one that is not the seek's gets to go first.
func TestDroppedSeekIsRestartedWhereItWas(t *testing.T) {
	for _, tc := range []struct {
		name string
		// first is where the run before the seek starts, other the segment of
		// the other request, and seek that of the seek.
		first, other, seek int
		restarts           int  // that the other request makes before the seek
		joins              bool // the other request comes after the seek, and waits for its run
	}{
		{name: "request that waited for the run before", first: 0, other: 1, seek: 10},
		{name: "seek overtaken by the next", first: 0, other: 4, seek: 20, restarts: 1},
		{name: "request from before a seek back", first: 20, other: 21, seek: 10},
		{name: "request further on in the same run", first: 0, other: 14, seek: 10, joins: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			s, fail := droppedRunSession(t, tc.first)
			nothing := func(int) {}
			var other <-chan error
			if !tc.joins {
				other = requestSegment(ctx, t, s, tc.other, nothing, nothing)
				until(ctx, t, s, func() bool {
					return s.restartCount == 1+tc.restarts && s.restarting == nil && s.requestFrontier >= tc.other
				})
			}
			sought, otherDone := make(chan struct{}), make(chan struct{})
			seek := requestSegment(ctx, t, s, tc.seek, func(restarts int) {
				if restarts == 2 {
					<-otherDone
				}
			}, func(restarts int) {
				if restarts == 1 {
					close(sought)
				}
			})
			select {
			case <-sought:
			case <-ctx.Done():
				t.Fatal("the seek did not restart FFmpeg")
			}
			if tc.joins {
				s.noteSegmentRequest(tc.other - 1) // which the player has given up since
				other = requestSegment(ctx, t, s, tc.other, nothing, nothing)
				until(ctx, t, s, func() bool { return s.requestFrontier >= tc.other })
			}

			fail()
			err := <-other
			close(otherDone)
			if tc.joins && err != nil {
				t.Errorf("the request further on got %v", err)
			}
			if !tc.joins && !errors.Is(err, ErrSegmentNotFound) {
				t.Errorf("the request from before the seek got %v, want ErrSegmentNotFound", err)
			}
			if err := <-seek; err != nil {
				t.Errorf("the seek got %v", err)
			}
			if start := s.Opts().StartSegmentNumber; start != tc.seek {
				t.Errorf("FFmpeg runs from segment %d, want %d", start, tc.seek)
			}
			if want := 3 + tc.restarts; s.restartCount != want {
				t.Errorf("FFmpeg was started %d times, want %d", s.restartCount, want)
			}
		})
	}
}

// A request goes on waiting when another run takes over at the same place, as
// after a change of the audio track. If that one is dropped, it is the request's.
func TestDroppedRunIsRestartedForARequestFromBeforeIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	s, fail := droppedRunSession(t, 0)
	nothing := func(int) {}
	request := requestSegment(ctx, t, s, 1, nothing, nothing)
	until(ctx, t, s, func() bool { return s.requestFrontier >= 1 })
	if err := s.Restart(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	fail()
	if err := <-request; err != nil {
		t.Fatal(err)
	}
}

// A restart in place of a dropped run can find another one under way. It waits
// for that, and then answers for its own run: replaced, or still to be replaced.
func TestDroppedRunRestartWaitsForAnother(t *testing.T) {
	failure := errors.New("the source has changed")
	for _, tc := range []struct {
		name string
		// gone is whether the dropped run was replaced already before the
		// restart under way began, which starts at segment start or fails.
		gone  bool
		start int
		err   error

		joined  bool
		wantErr error
	}{
		{name: "restart at the segment", start: 1, joined: true},
		{name: "restart elsewhere", start: 20},
		{name: "failed", err: failure, wantErr: failure},
		{name: "failed after the run was replaced", gone: true, err: failure},
	} {
		for _, retry := range []bool{false, true} {
			if retry && tc.gone {
				continue // a start that was replaced is not tried again
			}
			name := tc.name
			if retry {
				name += ", with a second attempt at the start"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					opts := TranscodeOpts{TargetCodecVideo: "h264", TargetCodecAudio: audioCodecAACV3, SegmentDuration: 2, OutputDir: t.TempDir(),
						shortAudio: &shortAudio{audio: 1, audioEnd: 100, videoEnd: 120}}
					dropped := newShortAudioRead(opts, opts.OutputDir)
					dropped.dropped = true
					s := &TranscodeSession{opts: opts, outputDir: opts.OutputDir, requestFrontier: 1, shortAudioRead: dropped}
					if tc.gone {
						s.shortAudioRead = nil
					}
					flight := &restartFlight{done: make(chan struct{}), startSegment: tc.start, replaces: s.shortAudioRead}
					s.restarting = flight

					if retry {
						if !s.retryDroppedStart(t.Context()) {
							t.Fatal("no second attempt")
						}
						synctest.Wait()
					}
					var target SegmentRecoveryTarget
					var ok bool
					var err error
					returned := make(chan struct{})
					go func() {
						defer close(returned)
						target, ok, err = s.RestartSegmentSince(withDroppedRun(t.Context(), dropped), 1, time.Time{})
					}()
					synctest.Wait()
					select {
					case <-returned:
						t.Fatalf("did not wait for the restart under way: %+v, %v, %v", target, ok, err)
					default:
					}

					s.mu.Lock()
					s.restarting = nil
					if flight.err = tc.err; tc.err == nil {
						s.opts.StartSegmentNumber, s.opts.shortAudio, s.shortAudioRead = tc.start, nil, nil
						s.running, s.generationStartedAt = true, time.Now()
					}
					s.mu.Unlock()
					close(flight.done)
					<-returned
					synctest.Wait()

					if !errors.Is(err, tc.wantErr) || tc.wantErr == nil && (ok != tc.joined || target.Joined != tc.joined) {
						t.Errorf("RestartSegmentSince = %+v, %v, %v; want joined %v, error %v", target, ok, err, tc.joined, tc.wantErr)
					}
					if s.restartCount != 0 {
						t.Errorf("FFmpeg was started %d times more", s.restartCount)
					}
				})
			})
		}
	}
}
