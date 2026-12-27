package playback

import (
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// unchecked reports whether messages wait for an answer.
func unchecked(guard *audioConversionGuard) bool {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return len(guard.messages) > 0
}

// unansweredGuard watches a finished run whose ffprobe fails until ready
// exists, and counts how often it is asked. Call it in a synctest bubble.
func unansweredGuard(t *testing.T, ready string) (guard *audioConversionGuard, asked func() int) {
	t.Helper()
	ffmpeg, _ := standInConverter(t, "")
	calls := filepath.Join(filepath.Dir(ffmpeg), "asked")
	writeProbeScript(t, ffmpeg, "echo >>'"+calls+"'\n[ -e '"+ready+"' ] || exit 1\n")
	cmd := exec.CommandContext(t.Context(), "true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	guard = &audioConversionGuard{ctx: t.Context(), cmd: cmd, source: newConversionSource(t.Context(), ffmpeg, writeProbeFile(t, "xHE-AAC"), 0)}
	return guard, func() int {
		data, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "\n")
	}
}

// A mount that hangs for a while must not end the watch, even if FFmpeg logs
// nothing more. The audio is let through for ten seconds, and then the message
// is checked again.
func TestConversionChecksAMessageAfterAPause(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	synctest.Test(t, func(t *testing.T) {
		guard, _ := unansweredGuard(t, ready)
		damaged := time.Now()
		guard.suspect(damaged)
		if guard.failed() || guard.withholds(damaged) {
			t.Error("a message holds back segments after two failed checks")
		}
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * audioProfileProbeTimeout) //nolint:forbidigo // Advances synctest's fake clock.
		synctest.Wait()

		if !guard.failed() || !guard.withholds(damaged) {
			t.Error("the message was not checked after the pause")
		}
	})
}

// The checks belong to a run. One that outlives it would judge the segments of
// the next run. A file that hangs is asked once more, not once for each message:
// that would use up the time in which others can be found to be about another
// file.
func TestConversionEndsItsChecksWithTheRun(t *testing.T) {
	for _, joined := range []bool{false, true} {
		t.Run(fmt.Sprintf("joined=%v", joined), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				guard, asked := unansweredGuard(t, "/nonexistent")
				if joined {
					guard.source = transcodeConversionSource(t.Context(), standInHLSOpts(t, guard.source.bin, 0, writeProbeFile(t, "LC"), writeProbeFile(t, "LC")))
				}
				guard.suspect(time.Now())
				if guard.failed() {
					t.Fatal("failed without an answer")
				}
				for range 3 {
					time.Sleep(time.Second) //nolint:forbidigo // Advances synctest's fake clock.
					guard.suspect(time.Now())
				}

				if guard.verdict() {
					t.Error("failed without an answer")
				}
				ended := asked()
				guard.suspect(time.Now()) // from a copy of stderr that takes long
				time.Sleep(time.Minute)   //nolint:forbidigo // Advances synctest's fake clock.
				synctest.Wait()

				if ended != 3 {
					t.Errorf("asked ffprobe %d times by the end of the run, want 3", ended)
				}
				if later := asked() - ended; later != 0 {
					t.Errorf("asked ffprobe %d times after the run", later)
				}
			})
		})
	}
}

// A disk that hangs uses up a long lookup. Messages that wait for a short one
// must get it before the next long one, and FFmpeg logging on and on must not
// put that off forever.
func TestConversionTakesTurnsBetweenShortAndLongLookups(t *testing.T) {
	for _, test := range []struct {
		name string
		over bool
		want string
	}{
		// b and c come in while a is looked up, and d and e during its long
		// lookup. f is about a file that fails fast at first.
		{name: "while FFmpeg runs", want: "a b c A d e B f f C g A"},
		{name: "after the run", over: true, want: "a b c d e f g f A B C D"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				guard := &audioConversionGuard{ctx: t.Context(), settled: make(chan struct{}), checking: make(chan struct{})}
				started := time.Now()
				var names []string
				message := func(name string) {
					now := time.Now()
					names = append(names, name)
					guard.messages = append(guard.messages, &decoderMessageBatch{decoderMessages: decoderMessages{first: now, last: now}, due: now})
				}
				arrivals := map[int][]string{0: {"b", "c"}, 3: {"d", "e"}, 6: {"f"}, 9: {"g"}}
				message("a")
				if test.over {
					for _, name := range []string{"b", "c", "d", "e", "f", "g"} {
						time.Sleep(time.Millisecond) //nolint:forbidigo // Advances synctest's fake clock.
						message(name)
					}
					guard.over = time.Now()
				}

				var turns []string
				for len(turns) < len(strings.Fields(test.want)) {
					lookup, pause, more := guard.nextLookup()
					if !more {
						break
					}
					if pause > 0 {
						time.Sleep(pause) //nolint:forbidigo // Advances synctest's fake clock.
						continue
					}
					name := names[slices.Index(guard.messages, guard.asking)]
					took := 50 * time.Millisecond
					if lookup.long {
						name, took = strings.ToUpper(name), 2*time.Second
					}
					if !test.over {
						for _, arrived := range arrivals[len(turns)] {
							time.Sleep(time.Millisecond) //nolint:forbidigo // Advances synctest's fake clock.
							message(arrived)
						}
					}
					answer := audioSlow
					if name == "f" && !slices.Contains(turns, "f") {
						answer = audioUnanswered
					}
					turns = append(turns, name)
					time.Sleep(took) //nolint:forbidigo // Advances synctest's fake clock.
					guard.settle(lookup, time.Time{}, answer)
				}

				if got := strings.Join(turns, " "); got != test.want {
					t.Errorf("turns after %v: %s, want %s (long ones in capitals)", time.Since(started), got, test.want)
				}
			})
		})
	}
}

// A later message can settle the run while an earlier one, about a file on a
// slow disk, still holds back audio. That audio is not checked, so it must not
// be served. Audio that was let go before stays.
func TestConversionKeepsHoldingUncheckedAudioWhenItStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		letGo, held, settles := now.Add(-3*time.Second), now.Add(-2*time.Second), now.Add(-time.Second)
		guard := &audioConversionGuard{ctx: t.Context(), settled: make(chan struct{}), checking: make(chan struct{}), source: &conversionSource{files: make([]conversionFile, 3)}}
		for _, first := range []time.Time{letGo, held, settles} {
			guard.messages = append(guard.messages, &decoderMessageBatch{decoderMessages: decoderMessages{first: first, last: first}, due: first, letGo: first.Equal(letGo)})
		}
		guard.asking = guard.messages[2]
		guard.settle(decoderLookup{}, settles, audioUndecodable)
		if _, _, more := guard.nextLookup(); more {
			t.Error("another lookup follows")
		}

		if !guard.withholds(held) {
			t.Error("audio that waited for an answer is served")
		}
		if guard.withholds(held.Add(-time.Second / 2)) {
			t.Error("audio that was let go is held back again")
		}
	})
}

// Files on disks that hang come first in the book. They must not use up the ten
// seconds before a later file that failed once is asked again, whether FFmpeg
// goes on or ends during the first lookup.
func TestConversionFindsUnsupportedAudioBehindHangingFiles(t *testing.T) {
	for _, test := range []struct {
		name  string
		hangs int
		then  string // what FFmpeg does after the message
	}{
		{name: "while FFmpeg runs", hangs: 1, then: "sleep 0.1\necho late >seg_00009.ts\nexec sleep 60\n"},
		{name: "while FFmpeg logs more", hangs: 1, then: "sleep 0.1\necho late >seg_00009.ts\nwhile :; do sleep 0.2\n" + ffmpegMissingAACDecoder + "done\n"},
		{name: "after the run", hangs: 1, then: "sleep 0.1\necho late >seg_00009.ts\n"},
		{name: "two files, while FFmpeg runs", hangs: 2, then: "sleep 0.1\necho late >seg_00009.ts\nexec sleep 60\n"},
		{name: "two files, after the run", hangs: 2, then: "sleep 0.1\necho late >seg_00009.ts\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ffmpeg, _ := standInConverter(t, ffmpegMissingAACDecoder+test.then)
			writeProbeScript(t, ffmpeg, "grep -q hangs \"$input\" && exec sleep 60\necho >>\"$input.tries\"\n[ $(wc -l <\"$input.tries\") -gt 1 ] || exit 1\n")
			failEverySample(t, ffmpeg)
			opts := standInHLSOpts(t, ffmpeg, 54, writeProbeFile(t, "hangs"))
			if test.hangs == 2 {
				opts.AudiobookFiles = append(opts.AudiobookFiles, AudiobookFile{Path: writeProbeFile(t, "hangs"), Duration: 3})
			}
			opts.AudiobookFiles = append(opts.AudiobookFiles, AudiobookFile{Path: writeProbeFile(t, "xHE-AAC"), Duration: 60})
			s, err := StartTranscode(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })

			lease, err := s.WaitForOpenSegmentContext(t.Context(), "seg_00009.ts", 20*time.Second)
			if err == nil {
				_ = lease.Close()
			}
			if !errors.Is(err, ErrTranscodeFailed) || !errors.Is(err, errAudioUndecodable) {
				t.Errorf("segment after the message: %v, want %v", err, errConversionRefused)
			}
		})
	}
}

// Checks can queue up behind a slow disk. None holds back audio for more than
// ten seconds after its message.
func TestConversionHoldsAudioForTenSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logged := time.Now()
		guard := &audioConversionGuard{settled: make(chan struct{}), messages: []*decoderMessageBatch{{decoderMessages: decoderMessages{first: logged, last: logged}}}}
		if !guard.withholds(logged) || guard.withholds(logged.Add(-time.Second)) {
			t.Error("the message does not hold back the audio after it")
		}

		if guard.failed() {
			t.Error("failed without an answer")
		}

		if held := time.Since(logged); held != 10*time.Second {
			t.Errorf("held back for %v", held)
		}
		if guard.withholds(logged) {
			t.Error("the segment is still held back")
		}
	})
}

// awaitLetGo waits until a run of s has some batches of messages without an
// answer and holds back audio for none of them. Then it tells the stand-in
// FFmpeg, which waits for asked.ts.
func awaitLetGo(t *testing.T, s *TranscodeSession, batches int) {
	t.Helper()
	letGo := func(guard *audioConversionGuard) bool {
		guard.mu.Lock()
		defer guard.mu.Unlock()
		return len(guard.messages) >= batches && !slices.ContainsFunc(guard.messages, func(batch *decoderMessageBatch) bool { return !batch.letGo })
	}
	for deadline := time.Now().Add(20 * time.Second); ; {
		guard := s.currentAudioGuard()
		if guard == nil {
			t.Fatal("the stand-in FFmpeg ended early")
		}
		if letGo(guard) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the messages still hold back audio")
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // Polls observable state: the check runs in processes of its own.
	}
	if err := os.WriteFile(filepath.Join(s.Opts().OutputDir, "asked.ts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A file ffprobe cannot read must not hide unsupported audio in a later one,
// which FFmpeg logs about while the first message still has no answer.
func TestConversionChecksLaterMessagesDespiteAnUnansweredOne(t *testing.T) {
	ffmpeg, _ := standInConverter(t, ffmpegMissingAACDecoder+"until [ -e asked.ts ]; do sleep 0.01; done\necho good >seg_00009.ts\necho good >seg_00010.ts\nsleep 0.2\n"+
		ffmpegMissingAACDecoder+"sleep 0.1\necho late >seg_00011.ts\nexec sleep 60\n")
	writeProbeScript(t, ffmpeg, "grep -q unreadable \"$input\" && exit 1\n")
	failSample(t, ffmpeg, 6, 12) // of the second file, from segment 11 on
	s := startStandInHLS(t, ffmpeg, 0, writeProbeFile(t, "unreadable"), writeProbeFile(t, "xHE-AAC"))
	awaitLetGo(t, s, 1)

	if err := awaitExit(t, s); !errors.Is(err, errAudioUndecodable) {
		t.Errorf("the run ended with %v, want %v", err, errAudioUndecodable)
	}
	if err := openWithRecovery(t, s, "seg_00011.ts"); !errors.Is(err, ErrTranscodeFailed) {
		t.Errorf("segment after the second message: %v, want %v", err, ErrTranscodeFailed)
	}
	if err := openWithRecovery(t, s, "seg_00010.ts"); err != nil {
		t.Errorf("segment from before the second message: %v", err)
	}
}

// FFmpeg can log every packet of a file ffprobe cannot read, up to the start of
// one whose audio it does not support. The messages about that one must be
// checked at once, however many wait already.
func TestConversionChecksMessagesBehindAQueue(t *testing.T) {
	for _, test := range []struct {
		name, pause string
		batches     int
	}{
		{name: "without a pause", pause: "0.02", batches: 1},
		{name: "in bursts", pause: "0.1", batches: maxDecoderMessageBatches},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, "until [ -e asked.ts ]; do "+ffmpegMissingAACDecoder+"sleep "+test.pause+"; done\n"+
				"echo good >seg_00009.ts\n"+ffmpegMissingAACDecoder+"sleep 0.1\necho late >seg_00010.ts\nexec sleep 60\n")
			writeProbeScript(t, ffmpeg, "grep -q unreadable \"$input\" && exit 1\n")
			failEverySample(t, ffmpeg)
			s := startStandInHLS(t, ffmpeg, 0, writeProbeFile(t, "unreadable"), writeProbeFile(t, "xHE-AAC"))
			awaitLetGo(t, s, test.batches)

			// Not with a recovery, which could end the run before the segment.
			lease, err := s.WaitForOpenSegmentContext(t.Context(), "seg_00010.ts", 20*time.Second)
			if err == nil {
				_ = lease.Close()
			}
			if !errors.Is(err, ErrTranscodeFailed) {
				t.Errorf("segment of the unsupported file: %v, want %v", err, ErrTranscodeFailed)
			}
		})
	}
}

// Later messages must not replace the ones that have no answer yet. Once
// ffprobe answers, all of them count.
func TestConversionKeepsEveryUnansweredMessage(t *testing.T) {
	for _, test := range []struct {
		profile string
		fails   bool
	}{{profile: "LC"}, {profile: "xHE-AAC", fails: true}} {
		t.Run(test.profile, func(t *testing.T) {
			ready := filepath.Join(t.TempDir(), "ready")
			synctest.Test(t, func(t *testing.T) {
				guard, asked := unansweredGuard(t, ready)
				files := standInHLSOpts(t, guard.source.bin, 0, writeProbeFile(t, test.profile), writeProbeFile(t, "LC"))
				guard.source = transcodeConversionSource(t.Context(), files)
				first := time.Now()
				guard.suspect(first)
				if guard.failed() {
					t.Fatal("failed without an answer")
				}
				for range maxDecoderMessageBatches + 2 {
					time.Sleep(2 * decoderMessageLag) //nolint:forbidigo // Advances synctest's fake clock.
					guard.suspect(time.Now())
					if guard.withholds(first) {
						t.Fatal("a later message holds back the audio before it")
					}
					if guard.failed() { // waits for the later message's lookup
						t.Fatal("failed without an answer")
					}
				}
				if got := asked(); got != audioLookupTries {
					t.Errorf("asked ffprobe %d times about one file, want %d", got, audioLookupTries)
				}

				if err := os.WriteFile(ready, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * audioLookupPause) //nolint:forbidigo // Advances synctest's fake clock.
				synctest.Wait()

				if unchecked(guard) {
					t.Error("messages still wait after ffprobe answers")
				}
				if guard.withholds(first) != test.fails {
					t.Errorf("audio since the first message is withheld: %v, want %v", !test.fails, test.fails)
				}
				guard.verdict()
			})
		})
	}
}

// A request can time out while its segment is held back. Restarting FFmpeg for
// it would only write it again, and a check that fails is an error of the run,
// not a missing segment.
func TestSegmentWaitOutlastsTheAudioCheck(t *testing.T) {
	for _, test := range []struct {
		profile string
		want    error
	}{{profile: "LC"}, {profile: "xHE-AAC", want: errConversionRefused}} {
		t.Run(test.profile, func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, ffmpegMissingAACDecoder+"until [ -e read.ts ]; do sleep 0.01; done\necho good >seg_00000.ts\nexec sleep 60\n")
			release := holdProbe(t, ffmpeg)
			s := startStandInHLS(t, ffmpeg, 0, writeProbeFile(t, test.profile))
			for deadline := time.Now().Add(20 * time.Second); !unchecked(s.currentAudioGuard()); {
				if time.Now().After(deadline) {
					t.Fatal("the message was not read")
				}
				time.Sleep(5 * time.Millisecond) //nolint:forbidigo // Polls observable state: the stand-in FFmpeg logs from its own process.
			}
			if err := os.WriteFile(filepath.Join(s.Opts().OutputDir, "read.ts"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			awaitFile(t, s, "seg_00000.ts")
			time.AfterFunc(300*time.Millisecond, release)

			lease, err := s.WaitForOpenSegmentContext(t.Context(), "seg_00000.ts", 50*time.Millisecond)
			if err == nil {
				_ = lease.Close()
			}
			if test.want == nil && err != nil {
				t.Errorf("the segment did not open: %v", err)
			}
			if test.want != nil && (!errors.Is(err, ErrTranscodeFailed) || !errors.Is(err, errAudioUndecodable)) {
				t.Errorf("the request ended with %v, want %v", err, test.want)
			}
		})
	}
}

// A run stopped for its audio deletes the damaged segments before it counts as
// ended. A request that times out in between still gets the run's error.
func TestSegmentWaitOutlastsAStoppedRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &TranscodeSession{outputDir: t.TempDir(), running: true, stderrWriter: &ffmpegStderrWriter{audioGuard: &audioConversionGuard{undecodable: true}}}
		time.AfterFunc(time.Second, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.running, s.waitErr = false, errAudioUndecodable
		})

		_, err := s.WaitForOpenSegmentContext(t.Context(), "seg_00000.ts", 100*time.Millisecond)

		if !errors.Is(err, ErrTranscodeFailed) || !errors.Is(err, errAudioUndecodable) {
			t.Errorf("the request ended with %v, want %v", err, errConversionRefused)
		}
	})
}

// A segment can become ready as the run ends, or be hidden during a restart.
// Even a rejected restart can hide a good segment from a failed run.
func TestSegmentWaitOpensWhatAnEndedRunLeft(t *testing.T) {
	for _, test := range []struct {
		name       string
		waitErr    error
		restart    bool
		inProgress bool
		rejected   bool
	}{
		{name: "finished"},
		{name: "failed", waitErr: errAudioUndecodable},
		{name: "restarting", restart: true, inProgress: true},
		{name: "restarted", restart: true},
		{name: "restart rejected", restart: true, rejected: true},
	} {
		run := func(t *testing.T) {
			const name = "seg_00000.m4s"
			s := &TranscodeSession{outputDir: t.TempDir(), running: true, opts: TranscodeOpts{VideoBitstreamFilter: DV7ToDV81BitstreamFilter}}
			if test.restart {
				s.running, s.waitErr = false, errAudioUndecodable
			}
			if test.rejected {
				s.opts.InputPath = writeProbeFile(t, "xHE-AAC")
				source := transcodeConversionSource(t.Context(), s.opts)
				source.rememberUndecodable(&source.files[0])
			}
			writeRecoverySegmentFile(t, s.outputDir, name, "good")
			// Without its init.mp4 a Dolby Vision segment is not ready. That is
			// logged on the way out, so the log can stop the request there.
			handler := &blockingLog{
				Handler: slog.DiscardHandler, message: "playback: dolby vision 8.1 init segment not convertible yet",
				reached: make(chan struct{}), release: make(chan struct{}),
			}
			logger, writer, flags := slog.Default(), log.Writer(), log.Flags()
			slog.SetDefault(slog.New(handler))
			t.Cleanup(func() {
				slog.SetDefault(logger)
				log.SetOutput(writer)
				log.SetFlags(flags)
			})
			opened := make(chan error, 1)
			go func() {
				lease, err := s.WaitForOpenSegmentContext(t.Context(), name, 20*time.Second)
				if err == nil {
					_ = lease.Close()
				}
				opened <- err
			}()
			select {
			case <-handler.reached:
			case err := <-opened:
				t.Fatalf("the segment was not missing at first: %v", err)
			}

			if test.rejected {
				// Validation ends before the miss reaches the waiter. The
				// failed run and its good segment are still the current ones.
				if err := s.Restart(t.Context(), 6, 1); !errors.Is(err, errConversionRefused) {
					t.Errorf("restart returned %v, want %v", err, errConversionRefused)
				}
			}
			s.mu.Lock()
			if test.restart && !test.rejected {
				s.restartAttempts++
			}
			if test.inProgress {
				s.restarting = &restartFlight{done: make(chan struct{})}
				s.mu.Unlock()
				close(handler.release)
				synctest.Wait() // The request has now seen the restart.
				s.mu.Lock()
				close(s.restarting.done)
				s.restarting = nil
			}
			if test.restart && !test.rejected {
				s.segmentGeneration++
			}
			s.dv81Converted = map[string]uint64{name: s.segmentGeneration + 1} // ready
			if !test.rejected {
				s.running, s.waitErr = false, test.waitErr
			}
			s.mu.Unlock()
			if !test.inProgress {
				close(handler.release)
			}

			if err := <-opened; err != nil {
				t.Errorf("the segment did not open: %v", err)
			}
		}
		t.Run(test.name, func(t *testing.T) { synctest.Test(t, run) })
	}
}
