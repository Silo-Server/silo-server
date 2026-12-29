//go:build unix

package hls

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A jump of the program clock that FFmpeg rebases itself, as a redialed
// upstream makes, keeps a transcode's run: its output runs on as one
// timeline. A copy starts a new run at any discontinuity: what changed under
// a flag would reach players unseen.
func TestAJumpOfTheClockKeepsTheRunItCan(t *testing.T) {
	transcode := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
	for _, tc := range []struct {
		name   string
		plan   livetv.RenditionPlan
		steady bool // the flag comes over a clock that goes on
		newRun bool
	}{
		{name: "a transcode, the clock jumps a minute", plan: transcode},
		{name: "a transcode, a flag over a steady clock", plan: transcode, steady: true},
		{name: "a copy, a flag over a steady clock", plan: copyPlan(), steady: true, newRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, "")
			p, _ := testPackager(t, ffmpeg.path, 0)
			ring := newBoundedRing(1 << 20)
			src := newTSSource()
			for range livetv.LiveEdgeSegments {
				_ = ring.WriteBlocks(src.block(false))
			}
			r := startRendition(t, p, ring, tc.plan, time.Hour)
			waitFor(t, "the first epoch", func() bool { return r.Epoch() == 1 })
			if tc.steady {
				// The flag without the jump block makes.
				src.pcr -= 60 * pcrHz
			}
			_ = ring.WriteBlocks(src.block(true))
			feedRing(t.Context(), ring, src, 40*time.Millisecond)
			if tc.newRun {
				waitFor(t, "a new run", func() bool { return servedRun(r) == 2 })
				return
			}
			r.mu.Lock()
			before := r.cur.last
			r.mu.Unlock()
			waitFor(t, "segments after the jump", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.cur.last >= before+5
			})
			if epoch := r.Epoch(); epoch != 1 || ffmpeg.starts() != 1 {
				t.Fatalf("epoch %d, %d FFmpeg starts", epoch, ffmpeg.starts())
			}
		})
	}
}

// A source whose clock keeps jumping ends on the restart budget whatever
// the jump: the epoch rides through a few, and then they count as restarts.
func TestATranscodeWhoseClockKeepsJumpingEnds(t *testing.T) {
	transcode := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
	for _, tc := range []struct {
		name string
		step int64 // how far the clock jumps at each block
	}{
		{name: "a minute ahead each time, which FFmpeg rebases", step: 60 * pcrHz},
		{name: "nine seconds ahead each time, which it does not", step: 9 * pcrHz},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, "")
			p, _ := testPackager(t, ffmpeg.path, 0)
			restartBackoff = []time.Duration{0}
			ring := newBoundedRing(1 << 20)
			src := newTSSource()
			r := startRendition(t, p, ring, transcode, time.Minute)
			go func() {
				for !isClosed(r.Done()) {
					src.pcr += tc.step
					_ = ring.WriteBlocks(src.block(false))
					time.Sleep(5 * time.Millisecond) //nolint:forbidigo // paces the input
				}
			}()
			waitDone(t, r)
			if !errors.Is(r.Err(), livetv.ErrPackagerFailed) {
				t.Fatalf("ended with %v", r.Err())
			}
		})
	}
}

// A ride-through hides the silence before it from the playlist's dates,
// which FFmpeg takes from the epoch's start: past hiddenWallMax of it, the
// discontinuity starts a new run, dated afresh.
func TestAJumpAfterALongSilenceStartsANewRun(t *testing.T) {
	old := hiddenWallMax
	hiddenWallMax = 2 * time.Second
	t.Cleanup(func() { hiddenWallMax = old })
	// Set before the packager, so it is put back after the packager stops.
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	transcode := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
	r := startRendition(t, p, ring, transcode, time.Hour)
	// The input flows, then pauses for silence, then jumps.
	jumpAfter := func(silence time.Duration) {
		stopped, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stopped:
					return
				case <-time.After(40 * time.Millisecond):
					_ = ring.WriteBlocks(src.block(false))
				}
			}
		}()
		r.mu.Lock()
		before := int64(0)
		if r.cur != nil {
			before = r.cur.last
		}
		r.mu.Unlock()
		waitFor(t, "segments", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.cur != nil && r.cur.last >= before+3
		})
		close(stopped)
		<-done
		time.Sleep(silence) //nolint:forbidigo // the upstream's silence is what is tested
		_ = ring.WriteBlocks(src.block(true))
	}
	// A short silence: ridden through.
	jumpAfter(100 * time.Millisecond)
	jumpAfter(0)
	if run := servedRun(r); run != 1 {
		t.Fatalf("a jump after a short silence: run %d", run)
	}
	// A longer one, past what is left to hide: a new run.
	jumpAfter(2500 * time.Millisecond)
	feedRing(t.Context(), ring, src, 40*time.Millisecond)
	waitFor(t, "a new run", func() bool { return servedRun(r) == 2 })
}

// A silence counts when the input stopped, once a block: the ordinary wait
// between blocks of a slow stream is no silence, and a block with several
// jumps after one silence hides it once.
func TestOnlyARealSilenceIsHiddenAndOnce(t *testing.T) {
	old := hiddenWallMax
	hiddenWallMax = idleInput + idleInput/2
	t.Cleanup(func() { hiddenWallMax = old })
	// Set before the packager, so it is put back after the packager stops.
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	transcode := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
	for range livetv.LiveEdgeSegments {
		_ = ring.WriteBlocks(src.block(false))
	}
	r := startRendition(t, p, ring, transcode, time.Hour)
	waitFor(t, "the first epoch", func() bool { return r.Epoch() == 1 })
	segmentAfter := func() {
		r.mu.Lock()
		before := r.cur.last
		r.mu.Unlock()
		waitFor(t, "a segment", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.cur.last > before
		})
	}
	// Jumps after waits shorter than idleInput, more of them than the
	// limit holds: none is a silence.
	for range 4 {
		time.Sleep(idleInput / 2) //nolint:forbidigo // the wait between blocks is what is tested
		_ = ring.WriteBlocks(src.block(true))
		segmentAfter()
	}
	// How the source sends is measured on through them, and afresh after an
	// outage.
	measuredFrom := func() time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cur.arrivals.began
	}
	stopped := time.Now()
	if from := measuredFrom(); stopped.Sub(from) < 2*idleInput {
		t.Fatalf("measured for %v after four jumps without a silence", stopped.Sub(from))
	}
	// One silence past idleInput, then a block with two jumps: hidden once.
	time.Sleep(idleInput + idleInput/4) //nolint:forbidigo // the upstream's silence is what is tested
	twice := src.block(true)
	twice = append(twice, src.block(true)...)
	_ = ring.WriteBlocks(twice)
	segmentAfter()
	if run := servedRun(r); run != 1 {
		t.Fatalf("run %d", run)
	}
	if !measuredFrom().After(stopped) {
		t.Fatal("the silence is measured as how the source sends")
	}
}

// A ridden-through packet that carries a change still ends the run: here
// the program map, on a stream whose clock is on the map's own PID.
func TestAChangeInARiddenThroughPacketEndsTheRun(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	pcr := int64(pcrHz)
	// A block: the tables, the map carrying the clock in its adaptation
	// field, then padding.
	block := func(streams []testStream, flagged bool) []byte {
		body := []byte{0, 1, 0xC1, 0, 0, 0xE0 | byte(testPMTPID>>8), byte(testPMTPID & 0xFF), 0xF0, 0}
		for _, st := range streams {
			body = append(body, st.ptype, 0xE0|byte(st.pid>>8), byte(st.pid), 0xF0, 0)
		}
		sec := append([]byte{tableIDPMT, 0xB0, byte(len(body) + 4)}, body...)
		sec = append(sec, 0, 0, 0, 0)
		af := pcrPacket(pcr, flagged)[5 : 5+7]
		b := slices.Concat(patPacket(), tsPacket(testPMTPID, true, af, append([]byte{0}, sec...)))
		for len(b) < 100*188 {
			b = append(b, tsPacket(testVideoPID, false, nil, nil)...)
		}
		pcr += pcrHz / 10
		return b
	}
	transcode := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
	for range livetv.LiveEdgeSegments {
		_ = ring.WriteBlocks(block(h264Program(), false))
	}
	r := startRendition(t, p, ring, transcode, time.Hour)
	// Samples of the clock to measure the jump from.
	waitFor(t, "segments", func() bool {
		_ = ring.WriteBlocks(block(h264Program(), false))
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cur != nil && r.cur.last >= 3
	})
	// A minute ahead, which a transcode rides through, in the packet that
	// also maps another video codec.
	pcr += 60 * pcrHz
	mpeg2 := []testStream{{ptype: 0x02, pid: testVideoPID}, {ptype: 0x0F, pid: testAudioPID}}
	_ = ring.WriteBlocks(block(mpeg2, false))
	for range 20 {
		_ = ring.WriteBlocks(block(mpeg2, false))
	}
	waitFor(t, "a new run", func() bool { return servedRun(r) == 2 })
}

// A program change forgets the old program's keyframe gaps.
func TestAProgramChangeForgetsTheKeyframeGaps(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	idr := h264AccessUnit(spsFrames, true, false)
	at := int64(pcrHz)
	timed := func() []byte {
		b := src.block(false)
		// The block's first padding packet carries a timed keyframe.
		copy(b[3*188:4*188], videoPES(at, idr))
		at += 3 * pcrHz
		return b
	}
	r := startRendition(t, p, ring, copyPlan(), time.Hour)
	waitFor(t, "keyframe gaps", func() bool {
		_ = ring.WriteBlocks(timed())
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.keys.gaps) > 0
	})
	src.streams = []testStream{{ptype: 0x1B, pid: testVideoPID}} // the audio goes
	feedRing(t.Context(), ring, src, 40*time.Millisecond)
	waitFor(t, "a new run", func() bool { return servedRun(r) == 2 })
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.keys.gaps) != 0 {
		t.Fatalf("the old program's gaps: %v", r.keys.gaps)
	}
}

// A silence is kept until the clock says what followed it, which may be
// blocks later: a jump after blocks with no clock sample still hides it,
// and a steady sample in between makes it a pause.
func TestASilenceIsKeptUntilTheClockSpeaks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		between func(src *tsSource) []byte
		newRun  bool
	}{
		{name: "no clock sample before the jump", newRun: true, between: func(*tsSource) []byte {
			var b []byte
			for len(b) < 100*188 {
				b = append(b, tsPacket(testAudioPID, false, nil, nil)...)
			}
			return b
		}},
		{name: "a steady sample before the jump", between: func(src *tsSource) []byte { return src.block(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := hiddenWallMax
			hiddenWallMax = idleInput + idleInput/4
			t.Cleanup(func() { hiddenWallMax = old })
			// Set before the packager, so it is put back after the packager stops.
			ffmpeg := useFakeFFmpeg(t, "")
			p, _ := testPackager(t, ffmpeg.path, 0)
			ring := newBoundedRing(1 << 20)
			src := newTSSource()
			transcode := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
			r := startRendition(t, p, ring, transcode, time.Hour)
			waitFor(t, "segments", func() bool {
				_ = ring.WriteBlocks(src.block(false))
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.cur != nil && r.cur.last >= 3
			})
			time.Sleep(idleInput + idleInput/2) //nolint:forbidigo // the upstream's silence is what is tested
			_ = ring.WriteBlocks(tc.between(src))
			waitFor(t, "the block between", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.cur.last >= 4
			})
			r.mu.Lock()
			before := r.cur.last
			r.mu.Unlock()
			_ = ring.WriteBlocks(src.block(true))
			feedRing(t.Context(), ring, src, 40*time.Millisecond)
			if tc.newRun {
				waitFor(t, "a new run", func() bool { return servedRun(r) == 2 })
				return
			}
			waitFor(t, "segments after the jump", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.cur.number != 1 || r.cur.last >= before+3
			})
			if epoch := r.Epoch(); epoch != 1 || ffmpeg.starts() != 1 {
				t.Fatalf("epoch %d, %d FFmpeg starts", epoch, ffmpeg.starts())
			}
		})
	}
}

// A rendition planned again on the same ingest numbers its epochs on from
// the last the one before served: a player holding that address is told
// the epoch is retired, before the new rendition has a segment and after,
// and never served another timeline under the same number.
func TestARenditionPlannedAgainNumbersItsEpochsOn(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	first := startRendition(t, p, ring, copyPlan(), time.Hour)
	waitFor(t, "the first rendition's epoch", func() bool {
		_ = ring.WriteBlocks(src.block(false))
		return first.Epoch() == 1
	})
	if err := first.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	transcode := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
	next := startRendition(t, p, ring, transcode, time.Hour)
	if _, err := next.Playlist(t.Context(), 1, 0); !errors.Is(err, livetv.ErrEpochRetired) {
		t.Fatalf("the old epoch before the new rendition's first segment: %v", err)
	}
	waitFor(t, "the new rendition's epoch", func() bool {
		_ = ring.WriteBlocks(src.block(false))
		return next.Epoch() > 0
	})
	if epoch := next.Epoch(); epoch != 2 {
		t.Fatalf("the new rendition's first epoch is %d", epoch)
	}
	if _, err := next.Playlist(t.Context(), 1, 0); !errors.Is(err, livetv.ErrEpochRetired) {
		t.Fatalf("the old epoch after it: %v", err)
	}
}

// A playlist is rendered once while its segments stay as they are, since
// delivery reads it on every segment fetch too, and anew once one comes.
func TestAPlaylistIsRenderedOnceUntilItChanges(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	r := startRendition(t, p, ring, copyPlan(), time.Hour)
	waitFor(t, "a segment", func() bool {
		_ = ring.WriteBlocks(src.block(false))
		return r.Epoch() == 1
	})
	lastOf := func() int64 {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cur.last
	}
	// Two reads with no segment between them (the fake may still be
	// finishing one it was fed): the same rendering.
	var last int64
	for range 20 {
		last = lastOf()
		first, _ := r.Playlist(t.Context(), 1, time.Hour)
		again, _ := r.Playlist(t.Context(), 1, time.Hour)
		if lastOf() != last {
			continue
		}
		if &first.Body[0] != &again.Body[0] {
			t.Fatal("an unchanged playlist was rendered again")
		}
		break
	}
	waitFor(t, "another segment", func() bool {
		_ = ring.WriteBlocks(src.block(false))
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cur.last > last
	})
	next, _ := r.Playlist(t.Context(), 1, time.Hour)
	if !strings.Contains(string(next.Body), fmt.Sprintf("seg_%06d.ts", last+1)) {
		t.Fatalf("the playlist after a new segment does not list it:\n%s", next.Body)
	}
}
