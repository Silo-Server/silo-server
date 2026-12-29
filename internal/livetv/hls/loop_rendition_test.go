package hls

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/tunerfixture"
)

// A stretch of a test stream: blocks of half a second each, then the clock
// moves by jump seconds (back when negative).
type stretch struct {
	blocks int
	jump   float64
	mark   seamMark
}

// seamMark is how the block after a stretch's jump marks it.
type seamMark int

const (
	unmarked     seamMark = iota
	flagNoClock           // a packet flags a discontinuity and carries no clock sample
	flagOnSteady          // the clock sample is flagged though the clock went on
)

func times(n int, s stretch) []stretch {
	out := make([]stretch, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// drive writes a video-only stream to ring every 15 ms until r ends: once
// in turn, then forever round and round (or a steady clock when it is
// empty). played is closed once the stretches of once are written.
func drive(r livetv.Rendition, ring *boundedRing, once, forever []stretch) (played <-chan struct{}) {
	src := newTSSource()
	src.streams = src.streams[:1]
	src.pcr, src.step = 3600*pcrHz, pcrHz/2
	done := make(chan struct{})
	go func() {
		mark := unmarked
		write := func() bool {
			select {
			case <-r.Done():
				return false
			case <-time.After(15 * time.Millisecond):
			}
			b := src.block(false)
			switch mark {
			case flagNoClock:
				b = append(tsPacket(testVideoPID, false, []byte{0x80}, nil), b...)
			case flagOnSteady:
				b[2*188+5] |= 0x80 // the clock packet's discontinuity flag
			}
			mark = unmarked
			_ = ring.WriteBlocks(b)
			return true
		}
		run := func(s stretch) bool {
			for range s.blocks {
				if !write() {
					return false
				}
			}
			src.pcr = (src.pcr + int64(s.jump*pcrHz) + pcrWrap) % pcrWrap
			mark = s.mark
			return true
		}
		for _, s := range once {
			if !run(s) {
				return
			}
		}
		close(done)
		for {
			if len(forever) == 0 && !run(stretch{blocks: 1}) {
				return
			}
			for _, s := range forever {
				if !run(s) {
					return
				}
			}
		}
	}()
	return done
}

func videoOnly(transcode bool) livetv.RenditionPlan {
	plan := copyPlan()
	plan.AudioCodec, plan.AudioChannels, plan.AudioBitrate = "", 0, 0
	plan.VideoCopy = !transcode
	return plan
}

// The loop watch ends nothing. A stream whose clock goes back by one size
// again and again, a clip a few times, the ads of a break, a slate, a
// clock reset at a steady pace, plays on as long as the packager's own
// rules let it, copied or transcoded: within the restart budget and the
// ride-throughs a transcode is given, it is not ended. The watch saw the
// clip all the same, and would say so had the stream failed.
func TestTheLoopWatchEndsNothing(t *testing.T) {
	for _, c := range []struct {
		name  string
		once  []stretch
		looks bool
	}{
		{"a 3 s clip shown five times", times(5, stretch{blocks: 6, jump: -3}), true},
		{"six 15 s ads, tuned into the first", times(5, stretch{blocks: 30, jump: -15}), true},
		{"an 8 s slate shown five times", times(5, stretch{blocks: 16, jump: -8}), true},
		{"a clock reset every 25 s", times(5, stretch{blocks: 50, jump: -25}), true},
		{"two origins hours apart", []stretch{{2, -36000, unmarked}, {2, 35999, unmarked}, {2, -36000, unmarked}, {2, 35999, unmarked}, {2, -36000, unmarked}}, false},
	} {
		for _, transcode := range []bool{false, true} {
			name := c.name + ", copied"
			if transcode {
				name = c.name + ", transcoded"
			}
			t.Run(name, func(t *testing.T) {
				ffmpeg := useFakeFFmpeg(t, "")
				p, _ := testPackager(t, ffmpeg.path, 0)
				ring := newBoundedRing(1 << 20)
				r := startRendition(t, p, ring, videoOnly(transcode), time.Minute)
				played := drive(r, ring, c.once, nil)
				select {
				case <-played:
				case <-r.Done():
					t.Fatalf("ended with %v", r.Err())
				case <-time.After(20 * time.Second):
					t.Fatal("the stream was not played")
				}
				select {
				case <-r.Done():
					t.Fatalf("ended with %v", r.Err())
				case <-time.After(500 * time.Millisecond):
				}
				if r.RepeatingClip() != c.looks {
					t.Fatalf("looks like a clip %v, want %v", r.RepeatingClip(), c.looks)
				}
			})
		}
	}
}

// A stream the packager's own rules end, its restart budget spent because
// the clock kept jumping, ends as it always has (ErrPackagerFailed), and
// says too that its source sends a repeating clip when that is what the
// jumps look like: copied or transcoded (after the ride-throughs a
// transcode is given), a clip whose seams are flagged with no clock sample,
// a clip that follows a stretch of the channel or a flag on a clock that
// went on, and a clip of a second and a half. A clock that only jumps ahead
// fails and says nothing of a clip.
func TestAFailureSaysItsSourceSendsARepeatingClip(t *testing.T) {
	clip := stretch{blocks: 6, jump: -3}
	for _, c := range []struct {
		name      string
		transcode bool
		once      []stretch
		forever   []stretch
		looks     bool
	}{
		{"a clip, copied", false, nil, []stretch{clip}, true},
		{"a clip, transcoded", true, nil, []stretch{clip}, true},
		{"a clip flagging its seams with no clock", false, nil, []stretch{{6, -3, flagNoClock}}, true},
		{"a channel that turns into a clip", false, []stretch{{40, 0, unmarked}}, []stretch{clip}, true},
		{"a clip after a flag on a steady clock", false, []stretch{{4, 0, flagOnSteady}}, []stretch{clip}, true},
		{"a clip of a second and a half", false, nil, []stretch{{3, -1.5, unmarked}}, true},
		{"a clock that jumps ahead, copied", false, nil, []stretch{{6, 60, unmarked}}, false},
		{"a clock that jumps ahead, transcoded", true, nil, []stretch{{6, 60, unmarked}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, "")
			p, _ := testPackager(t, ffmpeg.path, 0)
			ring := newBoundedRing(1 << 20)
			r := startRendition(t, p, ring, videoOnly(c.transcode), time.Minute)
			drive(r, ring, c.once, c.forever)
			waitDone(t, r)
			if !errors.Is(r.Err(), livetv.ErrPackagerFailed) {
				t.Fatalf("ended with %v, want the packager's failure", r.Err())
			}
			if got := errors.Is(r.Err(), livetv.ErrRepeatingClip); got != c.looks {
				t.Fatalf("ended with %v: says a repeating clip %v, want %v", r.Err(), got, c.looks)
			}
		})
	}
}

// The tuner fixture's repeating clips, made by FFmpeg and played through
// the real packager, fail by the packager's own rules, and the failure says
// the source sends a repeating clip.
func TestTheFixturesRepeatingClipFailsSayingSo(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	for _, profile := range []tunerfixture.Profile{tunerfixture.ProfileLoopClip, tunerfixture.ProfileLoopClipFlagged} {
		t.Run(string(profile), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			stream, err := tunerfixture.FFmpeg{Path: ffmpeg}.Source()(ctx, tunerfixture.Channel{Index: 1, Profile: profile})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); _ = stream.Close() }()
			info := livetv.StreamInfo{VideoCodec: "h264", Width: 1920, Height: 1080, FrameRate: 10, BitDepth: 8, Chroma: livetv.Chroma420}
			plan, err := NewPlanner().Plan(info)
			if err != nil {
				t.Fatal(err)
			}
			p, _ := testPackager(t, ffmpeg, 0)
			ring := newBoundedRing(64 << 20)
			got, err := p.Start(ctx, livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Info: info, Input: ring.Reader, Window: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			r := got.(*rendition)
			go func() {
				buf := make([]byte, 100*188)
				for {
					n, err := io.ReadFull(stream, buf)
					if n > 0 {
						_ = ring.WriteBlocks(buf[:n/188*188])
					}
					if err != nil {
						return
					}
				}
			}()
			select {
			case <-r.Done():
			case <-ctx.Done():
				t.Fatal("the rendition did not end")
			}
			if !errors.Is(r.Err(), livetv.ErrPackagerFailed) || !errors.Is(r.Err(), livetv.ErrRepeatingClip) {
				t.Fatalf("ended with %v, want the packager's failure saying a repeating clip", r.Err())
			}
		})
	}
}
