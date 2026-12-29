package hls

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A conversion goes when it cannot keep up with its channel, within half a
// minute, and only then: hard scenes, other work on the server, and sources
// that pause or send much at once are nothing it could help.
func TestThePaceOfAConversion(t *testing.T) {
	steady := func(speed float64) func(float64) float64 { return func(float64) float64 { return speed } }
	slowFrom8 := func(until, slow, otherwise float64) func(float64) float64 {
		return func(at float64) float64 {
			if at > 8 && at < until {
				return slow
			}
			return otherwise
		}
	}
	// live is a source that begins with so many seconds at once. After each
	// drop, of two seconds, it sends half a minute at once.
	live := func(opening float64, drops ...float64) func(float64) float64 {
		return func(at float64) float64 {
			sent := opening + at
			for _, drop := range drops {
				if at >= drop+2 {
					sent += 30
				} else if at >= drop {
					sent -= at - drop
				}
			}
			return sent
		}
	}
	bursts := func(of float64) func(float64) float64 {
		return func(at float64) float64 { return of * float64(1+int(at/of)) }
	}
	// gone is a source that sends nothing for so many seconds, and then goes on.
	gone := func(from, long float64) func(float64) float64 {
		return func(at float64) float64 { return 2 + at - max(0, min(at-from, long)) }
	}
	const never = 0
	for _, tc := range []struct {
		name   string
		source func(at float64) float64 // seconds of the channel sent by then
		speed  func(at float64) float64
		ends   float64 // the latest it may end, in seconds
	}{
		{"half as fast", live(2), steady(0.5), 32},
		{"0.7 times", live(2), steady(0.7), 32},
		{"0.8 times", live(2), steady(0.8), 32},
		{"0.85 times", live(2), steady(0.85), 32},
		{"0.8 times, and the source sends in bursts", bursts(6), steady(0.8), 32},
		// Its players stop for a second every twenty: it goes once it is ten
		// seconds behind.
		{"0.95 times", live(2), steady(0.95), 240},
		{"hardly faster than the channel", live(2), steady(1.04), never},
		{"hardly faster, and the source sends in bursts", bursts(6), steady(1.04), never},
		// The packager that opens a channel begins with all the source sent at once.
		{"hardly faster, after nearly a ring at once", live(12), steady(1.04), never},
		{"too slow, after nearly a ring at once", live(12), steady(0.8), 32},
		{"the source sends slowly", func(at float64) float64 { return 2 + 0.8*at }, steady(1.5), never},
		{"a hard scene", live(2), slowFrom8(27, 0.6, 1.4), never},
		{"other work for a moment", live(2), slowFrom8(19, 0.8, 2.4), never},
		{"other work after minutes, and the source sends in bursts", bursts(6), func(at float64) float64 {
			if at > 120 && at < 170 {
				return 0.7
			}
			return 1.5
		}, never},
		{"the source is gone for a while", gone(12, 25), steady(1.5), never},
		{"too slow, and the source is gone for a while", gone(12, 8), steady(0.8), 50},
		{"much at once after a drop", live(2, 12), steady(3), never},
		{"much at once after two drops", live(2, 30, 42), steady(3), never},
		{"much at once, hours later", live(2, 300, 312), steady(3), never},
		{"too slow, and much at once after a drop", live(2, 12), steady(0.7), 50},
		{"much at once after one drop upon another", live(2, 20, 34, 48, 62, 76, 90, 104), steady(1.3), never},
		// It falls out of the ring at each burst, and its next run has nothing to
		// do until the one after.
		{"too slow, and the source sends in bursts as large as the ring", bursts(12), steady(0.65), 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ended, ok := paceOf(tc.source, tc.speed, 600)
				if ok != (tc.ends != never) || ended > max(tc.ends, 0) {
					t.Errorf("ended: %v, after %.0f s; want by %.0f s", ok, ended, tc.ends)
				}
			})
		})
	}
}

// Falls out of the ring while a later conversion is on its way out are that one's
// doing. Once there is room again, they say nothing of the one that stays.
func TestFallsBesideALaterConversionAreForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPaceMeter(false)
		p.newRun()
		made := 0.0
		// judged runs the conversion for so many seconds, and says when it is found too slow.
		judged := func(seconds, speed float64, crowded bool) bool {
			for range int(seconds * 5) {
				time.Sleep(200 * time.Millisecond) //nolint:forbidigo // in a made-up clock
				made += speed / 5
				if _, slow := p.tooSlow(time.Now(), float64(int(made/transcodeTarget))*transcodeTarget, crowded); slow {
					return true
				}
			}
			return false
		}
		for range paceFalls {
			judged(30, 0.7, true)
			p.fellOut()
			p.newRun()
			made = 0
		}
		judged(15, 1.3, true)
		if judged(5, 1.3, false) {
			t.Fatal("it ended although it is faster than its channel")
		}
	})
}

// paceOf runs a conversion of so many seconds in a made-up clock: a feed that
// reads a ring of 13 seconds, and a packager that converts at a speed.
func paceOf(source, speed func(float64) float64, seconds float64) (after float64, ended bool) {
	const ring, block = 13.0, 0.1
	began := time.Now()
	now := func() float64 { return time.Since(began).Seconds() }
	p := newPaceMeter(false)
	var made atomic.Int64 // blocks
	var fell, over atomic.Bool
	var feed sync.WaitGroup
	defer feed.Wait()
	defer over.Store(true)
	feed.Go(func() {
		for read := 0.0; !over.Load(); read += block {
			p.waits()
			for source(now()) < read+block && !over.Load() {
				time.Sleep(20 * time.Millisecond) //nolint:forbidigo // in a made-up clock
			}
			p.got()
			if source(now())-read > ring {
				read = source(now()) - 2
				fell.Store(true)
			}
			time.Sleep(time.Duration(block / speed(now()) * float64(time.Second))) //nolint:forbidigo // in a made-up clock
			made.Add(1)
		}
	})
	p.newRun()
	for now() < seconds {
		time.Sleep(200 * time.Millisecond) //nolint:forbidigo // in a made-up clock
		if fell.CompareAndSwap(true, false) {
			made.Store(0)
			p.fellOut()
			p.newRun()
		}
		segments := made.Load() / int64(transcodeTarget/block)
		if _, slow := p.tooSlow(time.Now(), float64(segments*transcodeTarget), false); slow {
			return now(), true
		}
	}
	return 0, false
}

func shortPace(t *testing.T, settle, span time.Duration) {
	t.Helper()
	oldSettle, oldSpan, oldPart := paceSettle, paceSpan, pacePart
	paceSettle, paceSpan, pacePart = settle, span, span/2
	t.Cleanup(func() { paceSettle, paceSpan, pacePart = oldSettle, oldSpan, oldPart })
}

func convertedPlan() livetv.RenditionPlan {
	plan := copyPlan()
	plan.VideoCopy = false
	return plan
}

// A conversion slower than its channel would leave its players stalling for as
// long as they stay. It ends, and says why.
func TestAConversionTooSlowForItsChannelSaysSo(t *testing.T) {
	for name, ring := range map[string]int{
		"it runs behind": 1 << 24,
		// At a high bitrate the ring has moved on before it is judged, and the
		// next run fares no better.
		"it keeps falling out of the ring": 20 * 100 * 188,
	} {
		t.Run(name, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, "late")
			// The pipe to the packager holds a second of this stream, and until
			// it is full the feed still waits.
			shortPace(t, 2*time.Second, time.Second)
			p, _ := testPackager(t, ffmpeg.path, 0)
			ring := newBoundedRing(ring)
			feedRing(t.Context(), ring, newTSSource(), 100*time.Millisecond)
			r := startRendition(t, p, ring, convertedPlan(), time.Minute)
			waitDone(t, r)
			if !errors.Is(r.Err(), livetv.ErrConversionTooSlow) {
				t.Fatalf("ended with %v", r.Err())
			}
		})
	}
}

// What is slow without being the conversion's fault, or for a while only, is
// left to play.
func TestWhatIsNoSlowConversionGoesOn(t *testing.T) {
	for name, tc := range map[string]struct {
		mode   string
		plan   livetv.RenditionPlan
		every  time.Duration // a tenth of a second of the channel comes
		settle time.Duration
	}{
		"the source sends slowly":               {"tenths", convertedPlan(), 300 * time.Millisecond, 200 * time.Millisecond},
		"a copy":                                {"late", copyPlan(), 100 * time.Millisecond, 2 * time.Second},
		"it kept up until something else began": {"tires", convertedPlan(), 100 * time.Millisecond, 200 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, tc.mode)
			shortPace(t, tc.settle, time.Second)
			p, _ := testPackager(t, ffmpeg.path, 0)
			ring := newBoundedRing(1 << 20)
			feedRing(t.Context(), ring, newTSSource(), tc.every)
			r := startRendition(t, p, ring, tc.plan, time.Minute)
			goesOnFor(t, r, 6*time.Second)
		})
	}
}

func goesOnFor(t *testing.T, r livetv.Rendition, long time.Duration) {
	t.Helper()
	select {
	case <-r.Done():
		t.Fatalf("ended with %v", r.Err())
	case <-time.After(long):
	}
}

// Two channels are opened within moments on a server with room for one. Both
// are too slow then. The later one goes, and the other keeps up from there.
func TestOfTwoConversionsTheLaterOneGoes(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "room")
	shortPace(t, 2*time.Second, time.Second)
	p, _ := testPackager(t, ffmpeg.path, 0)
	start := func() *rendition {
		ring := newBoundedRing(1 << 24)
		feedRing(t.Context(), ring, newTSSource(), 100*time.Millisecond)
		return startRendition(t, p, ring, convertedPlan(), time.Minute)
	}
	first, second := start(), start()
	waitDone(t, second)
	if !errors.Is(second.Err(), livetv.ErrConversionTooSlow) {
		t.Fatalf("the later one ended with %v", second.Err())
	}
	goesOnFor(t, first, 5*time.Second)
}

// playing is a channel that starts on p. A heavy one is in HDR, and its ring
// holds two seconds.
func playing(t *testing.T, p *Packager, plan livetv.RenditionPlan, heavy bool) *rendition {
	t.Helper()
	size := 1 << 24
	if heavy {
		plan.ToneMap, size = livetv.DynamicRangeHDR10, 20*100*188
	}
	ring := newBoundedRing(size)
	feedRing(t.Context(), ring, newTSSource(), 100*time.Millisecond)
	return startRendition(t, p, ring, plan, time.Minute)
}

// A channel that plays well is not given up for one that is opened later, even
// if that one needs little and keeps up.
func TestAConversionThatKeptUpStaysAndALaterOneGoes(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "heavy")
	shortPace(t, time.Second, time.Second)
	p, _ := testPackager(t, ffmpeg.path, 0)
	first := playing(t, p, convertedPlan(), true)
	waitFor(t, "the first to keep up", first.pace.kept.Load)
	second := playing(t, p, convertedPlan(), false)
	waitDone(t, second)
	if !errors.Is(second.Err(), livetv.ErrConversionMadeRoom) {
		t.Fatalf("the later one ended with %v", second.Err())
	}
	waitFor(t, "the first to keep up again", first.pace.kept.Load)
}

// One that is too slow all the same costs one other channel, not all of them,
// and never one that is only copied.
func TestAConversionHasRoomMadeForItOnce(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "heavy")
	shortPace(t, time.Second, time.Second)
	p, _ := testPackager(t, ffmpeg.path, 0)
	first := playing(t, p, convertedPlan(), true)
	waitFor(t, "the first to keep up", first.pace.kept.Load)
	second, third, copied := playing(t, p, convertedPlan(), false), playing(t, p, convertedPlan(), false), playing(t, p, copyPlan(), false)
	for _, r := range []*rendition{third, first} {
		waitDone(t, r)
		if !errors.Is(r.Err(), livetv.ErrConversionTooSlow) {
			t.Fatalf("ended with %v", r.Err())
		}
		if r == third {
			goesOnFor(t, first, 2*time.Second) // it is measured as at first
		}
	}
	goesOnFor(t, second, time.Second)
	goesOnFor(t, copied, 0)
}

// Later channels that play well say nothing for one that never kept up.
func TestAConversionTooSlowEndsBesideLaterOnesThatPlay(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "heavy")
	shortPace(t, time.Second, time.Second)
	p, _ := testPackager(t, ffmpeg.path, 0)
	first, light, copied := playing(t, p, convertedPlan(), true), playing(t, p, convertedPlan(), false), playing(t, p, copyPlan(), false)
	waitDone(t, first)
	if !errors.Is(first.Err(), livetv.ErrConversionTooSlow) {
		t.Fatalf("ended with %v", first.Err())
	}
	goesOnFor(t, light, time.Second)
	goesOnFor(t, copied, 0)
}

// A hardware encoder that hangs is not a slow server: the CPU takes over.
func TestAHardwareEncoderThatHangsIsNotTooSlow(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "deadhw")
	shortPace(t, time.Second, 300*time.Millisecond)
	// Later than a conversion that makes nothing is found too slow.
	oldFirst := firstSegmentTimeout
	firstSegmentTimeout = 7 * time.Second
	t.Cleanup(func() { firstSegmentTimeout = oldFirst })
	r := startOnHardware(t, ffmpeg)
	waitFor(t, "a segment from the CPU", func() bool { return r.Epoch() > 0 || r.Err() != nil })
	if r.Err() != nil {
		t.Fatalf("ended with %v", r.Err())
	}
}

// What a hardware encoder kept up with says nothing of the CPU that takes over
// when it fails.
func TestTheCPUIsMeasuredWhenTheHardwareFailsLater(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "wornhw")
	shortPace(t, 2*time.Second, time.Second)
	r := startOnHardware(t, ffmpeg)
	waitFor(t, "the hardware to keep up", r.pace.kept.Load)
	// The process dies, and the next one finds the device broken.
	if process, err := os.FindProcess(ffmpeg.lastPID(t)); err != nil || process.Kill() != nil {
		t.Fatalf("the packager could not be killed: %v", err)
	}
	waitDone(t, r)
	if !errors.Is(r.Err(), livetv.ErrConversionTooSlow) {
		t.Fatalf("ended with %v", r.Err())
	}
}

// startOnHardware starts a conversion on a hardware encoder.
func startOnHardware(t *testing.T, ffmpeg fakeFFmpeg) *rendition {
	t.Helper()
	p, _ := testPackager(t, ffmpeg.path, 0)
	p.cfg.Encoder = func(context.Context) (Encoder, func()) { return Encoder{Backend: BackendNVENC, Device: "0"}, func() {} }
	ring := newBoundedRing(1 << 20)
	feedRing(t.Context(), ring, newTSSource(), 100*time.Millisecond)
	return startRendition(t, p, ring, convertedPlan(), time.Minute)
}
