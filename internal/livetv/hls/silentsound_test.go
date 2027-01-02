package hls

import (
	"bytes"
	"context"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// Silence is made after a sound and put between two of it. FFmpeg decodes each of its
// frames without an error, and sees nothing change: it would begin its filters anew,
// and leave the hole before the sound open.
func TestRealFFmpegTakesSilenceForMoreOfTheSameSound(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	mixed := []string{"-dmix_mode", "1", "-ltrt_cmixlev", "0.5", "-ltrt_surmixlev", "0.5", "-loro_cmixlev", "1", "-loro_surmixlev", "0.707"}
	type sound struct {
		codec, layout, rate string
		args                []string
	}
	all := []sound{{"ac3", "5.1(side)", "48000", mixed}, {"eac3", "5.1(side)", "48000", mixed}, {"ac3", "5.1(side)", "44100", nil}, {"ac3", "5.1(side)", "32000", nil}}
	for _, layout := range []string{"mono", "stereo", "3.0", "3.0(back)", "4.0", "quad(side)", "5.0(side)", "2.1", "3.1", "4.1", "5.1(side)"} {
		all = append(all, sound{"ac3", layout, "48000", nil}, sound{"eac3", layout, "48000", nil})
	}
	for _, rate := range []string{"48000", "44100", "32000"} {
		all = append(all, sound{"mp2", "stereo", rate, nil}, sound{"mp2", "mono", rate, nil}, sound{"libmp3lame", "stereo", rate, []string{"-id3v2_version", "0", "-write_xing", "0"}}, sound{"aac", "stereo", rate, nil})
	}
	for _, rate := range []string{"24000", "22050", "16000"} { // MPEG-2
		all = append(all, sound{"mp2", "stereo", rate, nil}, sound{"mp2", "mono", rate, nil}, sound{"libmp3lame", "stereo", rate, []string{"-id3v2_version", "0", "-write_xing", "0"}})
	}
	all = append(all, sound{"aac", "mono", "48000", nil}, sound{"aac", "5.1", "48000", nil})
	for _, s := range all {
		t.Run(strings.Join(append([]string{s.codec, s.layout, s.rate}, s.args...), " "), func(t *testing.T) {
			t.Parallel()
			codec, reads, writes := s.codec, s.codec, s.codec
			switch s.codec {
			case codecAAC:
				writes = "adts"
			case codecMP2:
				reads = "mp3"
			case "libmp3lame": // a program map says the same for all layers
				codec, reads, writes = codecMP2, "mp3", "mp3"
			}
			source, err := exec.CommandContext(t.Context(), ffmpeg, slices.Concat([]string{"-v", "error", "-f", "lavfi", "-i", "sine=duration=0.5:sample_rate=" + s.rate,
				"-af", "aformat=channel_layouts=" + s.layout, "-c:a", s.codec}, s.args, []string{"-f", writes, "-"})...).Output()
			if err != nil {
				t.Skipf("this FFmpeg makes no such sound: %v", err)
			}
			kind, ok := soundOfStream(mpegts.Track{Type: mpegts.ADTS, Codec: codec}, 0, 0)
			if codec == codecAAC {
				ok = ok && kind.read(inPES(source))
			} else {
				var says said
				kind, says = kind.last(source)
				ok = says == saidKind
			}
			if !ok {
				t.Fatalf("not read: % x", source[:8])
			}
			if last, says := kind.last(source[1:]); codec != codecAAC && (says != saidKind || last != kind) {
				t.Errorf("begun in the middle of a frame it is %+v (%v), and it is %+v", last, says, kind)
			}
			path := filepath.Join(t.TempDir(), "sound")
			silence := kind.silence(false)
			if err := os.WriteFile(path, slices.Concat(source, bytes.Repeat(silence.frame, 60), source), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-nostats", "-v", "verbose", "-err_detect", "crccheck+explode", "-xerror", "-f", reads, "-i", path,
				"-af", "aresample=async=1,silencedetect=noise=-90dB:duration=1", "-f", "null", "-").CombinedOutput()
			if changed := bytes.Contains(out, []byte("Reconfiguring")); err != nil || changed {
				t.Fatalf("changed %v, %v:\n%s", changed, err, out)
			}
			_, after, _ := bytes.Cut(out, []byte("silence_duration: "))
			long, err := strconv.ParseFloat(string(bytes.Fields(append(after, " -"...))[0]), 64)
			// Where one layer of MPEG audio follows another, FFmpeg can lose two frames.
			if want, frame := float64(silence.length(60))/pcrHz, float64(silence.length(1))/pcrHz; err != nil || math.Abs(long-want) > 0.05+2*frame {
				t.Errorf("silent for %.2f s, want %.2f (%v)", long, want, err)
			}
		})
	}
}

// inPES is a PES packet of sound without a time.
func inPES(sound []byte) []byte {
	size := len(sound) + 3
	return append([]byte{0, 0, 1, 0xBD, byte(size >> 8), byte(size), 0x80, 0, 0}, sound...)
}

// Silence of AC-3 says all of its layout and of its mix that the sound said, also what
// this FFmpeg doesn't write itself.
func TestSilenceOfAC3IsOfItsOwnKind(t *testing.T) {
	for mode := range uint(8) {
		for low := range uint(2) {
			for _, version := range []uint{4, 6, 8, 16} {
				for _, says := range []uint{0, 1} {
					a := ac3Kind{version: version, mode: mode, low: low}
					codec := codecAC3
					switch {
					case version == 16:
						codec = codecEAC3
						if a.mix = (ac3Bits{0, 1}); says == 1 {
							// A level for the low frequencies, which FFmpeg's encoder never gives,
							// behind those for the others.
							size := 1 + int(low)*6
							if mode > 2 {
								size += 2 + 6*(b2i(mode&1 != 0)+b2i(mode&4 != 0))
							}
							a.mix = ac3Bits{1<<(size-1) | low<<5 | low*21, size}
						}
					case version == 6 && says == 1:
						a.mix = ac3Bits{0b1_10_101_110_011_100, 15}
					case version == 6:
						a.mix = ac3Bits{0, 1}
					}
					if version != 16 {
						a.levels.size = a.levelBits()
						a.levels.value = 0b1001 >> (4 - a.levels.size)
					}
					want := soundKind{codec: codec, rate: 48000, ac3: a}
					got := soundKind{codec: codec}
					if !got.read(inPES(want.silence(false).frame)) || got != want {
						t.Errorf("read as %+v, and it is %+v", got, want)
					}
				}
			}
		}
	}
}

// A packet that doesn't begin with a frame of the whole sound changes nothing.
func TestOnlyAFrameOfTheWholeSoundSaysItsKind(t *testing.T) {
	stereo := soundKind{codec: codecEAC3, rate: 48000, ac3: ac3Kind{version: 16, mode: 2, mix: ac3Bits{0, 1}}}
	mono := stereo
	mono.ac3.mode = 1
	for name, tc := range map[string]struct {
		change func(frame []byte)
		want   soundKind
	}{
		"mono":                                {func([]byte) {}, mono},
		"two more channels for another frame": {func(frame []byte) { frame[2] |= 1 << 6 }, stereo},
		"another program":                     {func(frame []byte) { frame[2] |= 1 << 3 }, stereo},
		"a rate there isn't":                  {func(frame []byte) { frame[4] |= 3 << 6 }, stereo},
		"another word ahead":                  {func(frame []byte) { frame[0]++ }, stereo},
		"made from AC-3":                      {func(frame []byte) { frame[2] |= 2 << 6 }, mono},
		"a kind of stream there isn't":        {func(frame []byte) { frame[2] |= 3 << 6 }, stereo},
		"AC-3 at half the rate":               {func(frame []byte) { frame[5] = 9 << 3 }, stereo},
		"AC-3 at a quarter of the rate":       {func(frame []byte) { frame[5] = 10 << 3 }, stereo},
	} {
		frame := mono.silence(false).frame
		tc.change(frame)
		got := stereo
		if ok := got.read(inPES(frame)); ok != (tc.want == mono) || got != tc.want {
			t.Errorf("%s: read %v, as %+v", name, ok, got)
		}
	}
}

// AC-3 says what it says of its mix behind words FFmpeg's encoder never writes, and
// broadcasters do: compression above all, a language and the room of the mix.
func TestTheMixOfAC3IsReadBehindWhatElseItSays(t *testing.T) {
	for _, version := range []uint{6, 16} {
		for _, mode := range []uint{0, 2, 7} { // 0 is two programs, which say it twice
			for says := range uint(8) {
				want := soundKind{codec: codecAC3, rate: 48000, ac3: ac3Kind{version: version, mode: mode, low: 1}}
				a := &want.ac3
				b := bitField{}
				b.put(16, 0x0B77)
				if version == 16 {
					want.codec = codecEAC3
					a.mix = ac3Bits{0b1_1_00000, 7}
					if mode == 7 {
						a.mix = ac3Bits{0b1_01_100_011_101_010_0, 16}
					}
					b.put(16, 767)
					b.put(4, 3)
				} else {
					a.levels.size = a.levelBits()
					a.levels.value = 0b1001 >> (4 - a.levels.size)
					a.mix = ac3Bits{0b1_01_100_011_101_010, 15}
					b.put(16, 0)
					b.put(8, 28)
					b.put(8, version<<3)
				}
				b.put(3, mode)
				b.put(a.levels.size, a.levels.value)
				b.put(1, a.low)
				if version == 16 {
					b.put(5, version)
				}
				for range 1 + b2i(mode == 0) {
					b.put(5, 27)
					b.put(1, says&1)
					b.put(8*int(says&1), 0xA5)
					if version == 6 {
						b.put(1, says>>1&1)
						b.put(8*int(says>>1&1), 0x7F)
						b.put(1, says>>2)
						b.put(7*int(says>>2), 0x55)
					}
				}
				if version == 6 {
					b.put(2, 3)
				}
				b.put(a.mix.size, a.mix.value)
				for n := range len(b.bytes) + 1 {
					got := soundKind{codec: want.codec}
					if size, _ := got.frame(b.bytes[:n]); size > 0 != (n == len(b.bytes)) || size > 0 && got != want {
						t.Errorf("%d of %d bytes: %d, read as %+v, and it is %+v", n, len(b.bytes), size, got, want)
					}
				}
			}
		}
	}
}

// Sound can be cut into packets anywhere. Its kind is that of the last whole frame, and
// a header counts only where another frame, or nothing, comes right behind its frame.
func TestTheLastWholeFrameSaysTheKindOfASound(t *testing.T) {
	five := ac3Kind{version: 8, mode: 7, low: 1, levels: ac3Bits{0b0110, 4}}
	stereo := soundKind{codec: codecAC3, rate: 48000, ac3: ac3Kind{version: 8, mode: 2, levels: ac3Bits{0, 2}}}
	enhanced := soundKind{codec: codecEAC3, rate: 48000, ac3: ac3Kind{version: 16, mode: 7, low: 1, mix: ac3Bits{0, 1}}}
	for _, tc := range []struct{ kind, other soundKind }{
		{soundKind{codec: codecAC3, rate: 48000, ac3: five}, stereo},
		{soundKind{codec: codecAC3, rate: 44100, ac3: five}, stereo},
		{stereo, soundKind{codec: codecAC3, rate: 32000, ac3: five}},
		{enhanced, soundKind{codec: codecEAC3, rate: 48000, ac3: ac3Kind{version: 16, mode: 1, mix: ac3Bits{0, 1}}}},
		{soundKind{codec: codecMP2, rate: 48000, channels: 2}, soundKind{codec: codecMP2, rate: 44100, channels: 1}},
		{soundKind{codec: codecMP2, rate: 24000, channels: 1}, soundKind{codec: codecMP2, rate: 48000, channels: 2}},
	} {
		frame, other := tc.kind.silence(false).frame, tc.other.silence(false).frame
		odd := slices.Clone(frame) // with what looks like a header in its middle
		copy(odd[40:], other[:12])
		sound := slices.Concat(other, other, odd, odd, odd, odd)
		for from := range 2 * len(other) {
			for _, cut := range []int{0, 1, len(odd) - 60, len(odd) - 30, len(odd) - 1} {
				got, says := (&soundKind{codec: tc.kind.codec}).last(sound[from : len(sound)-cut])
				if says != saidKind || got != tc.kind {
					t.Fatalf("%+v from %d on, without the last %d: %+v, %v", tc.kind, from, cut, got, says)
				}
			}
		}
		if got, says := tc.other.last(frame); says != saidKind || got != tc.kind {
			t.Errorf("one frame of %+v is %+v, %v", tc.kind, got, says)
		}
		if got, says := tc.kind.last(odd[1:]); says != saidNothing {
			t.Errorf("half a frame of %+v is %+v", tc.kind, got)
		}
		if got, says := tc.kind.last(slices.Concat(frame, other[1:])); says != saidNothing {
			t.Errorf("a frame of %+v without another behind it is %+v", tc.kind, got)
		}
	}

	frame := enhanced.silence(false).frame
	mono := soundKind{codec: codecEAC3, rate: 48000, ac3: ac3Kind{version: 16, mode: 1, mix: ac3Bits{0, 1}}}
	more, another := slices.Clone(frame), mono.silence(false).frame
	more[2] |= 1 << 6
	another[2] |= 1 << 3
	if got, says := enhanced.last(slices.Concat(frame, more, frame, more, frame)); says != saidOther {
		t.Errorf("sound with more channels than a frame has is %+v", got)
	}
	if got, says := enhanced.last(slices.Concat(frame, more[:40])); says != saidOther {
		t.Errorf("sound that ends in what brings more channels is %+v", got)
	}
	if got, says := enhanced.last(slices.Concat(frame, another, frame, another)); says != saidKind || got != enhanced {
		t.Errorf("sound beside another program's is %+v, %v", got, says)
	}
}

// Where the next frame begins is found by the length of this one, as the standards give
// it: ATSC A/52 for AC-3, and ISO 11172-3 and 13818-3 for MPEG audio.
func TestAFrameTellsItsLength(t *testing.T) {
	ac3 := func(rate, code byte) []byte { return []byte{0x0B, 0x77, 0, 0, rate<<6 | code, 8 << 3, 0x40, 0} }
	for _, tc := range []struct {
		codec string
		frame []byte
		size  int
	}{
		{codecAC3, ac3(0, 0), 128}, {codecAC3, ac3(0, 28), 1536}, {codecAC3, ac3(0, 37), 2560}, {codecAC3, ac3(0, 38), 0},
		{codecAC3, ac3(1, 0), 138}, {codecAC3, ac3(1, 1), 140}, {codecAC3, ac3(1, 28), 1670}, {codecAC3, ac3(1, 37), 2788},
		{codecAC3, ac3(2, 0), 192}, {codecAC3, ac3(2, 36), 3840},
		{codecEAC3, []byte{0x0B, 0x77, 7, 0xFF, 0x34, 0x87, 0xC0, 0}, 4096},
		{codecMP2, []byte{0xFF, 0xFD, 0xE4, 0}, 1152}, {codecMP2, []byte{0xFF, 0xFC, 0x82, 0}, 418}, // layer II
		{codecMP2, []byte{0xFF, 0xF5, 0x84, 0}, 384}, {codecMP2, []byte{0xFF, 0xFF, 0xC4, 0}, 384}, // of MPEG-2, and layer I
		{codecMP2, []byte{0xFF, 0xFB, 0x94, 0}, 384}, {codecMP2, []byte{0xFF, 0xF3, 0x84, 0}, 192}, // layer III, and of MPEG-2
		{codecMP2, []byte{0xFF, 0xFD, 0x04, 0}, 0}, {codecMP2, []byte{0xFF, 0xFD, 0xF4, 0}, 0}, {codecMP2, []byte{0xFF, 0xFD, 0xEC, 0}, 0}, {codecMP2, []byte{0xFF, 0xF9, 0xE4, 0}, 0},
	} {
		if size, _ := (&soundKind{codec: tc.codec}).frame(tc.frame); size != tc.size {
			t.Errorf("%s % x: %d bytes, want %d", tc.codec, tc.frame, size, tc.size)
		}
	}
}

// Silence is like the sound FFmpeg had last, wherever its frames begin, and in the next
// run too. For sound that doesn't say what it is there is none: FFmpeg would leave the
// hole before it open, and it fills a short one by itself.
func TestSilenceIsNotSentOnAGuessOnceThereWasSound(t *testing.T) {
	const clock = 900_000
	five := soundKind{codec: codecAC3, rate: 48000, channels: 6, ac3: ac3Kind{version: 8, mode: 7, low: 1, levels: ac3Bits{0b0110, 4}}}
	eac3 := soundKind{codec: codecEAC3, rate: 48000, ac3: ac3Kind{version: 16, mode: 7, low: 1, mix: ac3Bits{0, 1}}}
	frame := eac3.silence(false).frame
	more := slices.Clone(frame)
	more[2] |= 1 << 6
	half := five.silence(false).frame
	half[5] = 9<<3 | half[5]&7
	for name, tc := range map[string]struct {
		kind  byte
		sound []byte
		want  soundKind // none is sent if it is empty
	}{
		"AC-3 that begins in the middle of a frame": {0x81, bytes.Repeat(five.silence(false).frame, 400)[77:], five},
		"E-AC-3 with more channels":                 {0x87, bytes.Repeat(slices.Concat(frame, more), 20), soundKind{}},
		"AC-3 at half the rate":                     {0x81, bytes.Repeat(half, 40), soundKind{}},
		"no sound at all yet":                       {0x81, nil, soundKind{codec: codecAC3, rate: 48000, channels: 6, ac3: ac3Kind{version: 8, mode: 7, low: 1, levels: ac3Bits{0, 4}}}},
	} {
		t.Run(name, func(t *testing.T) {
			before := soundGap{}
			for run := range 2 {
				w := newTSWatcher()
				w.fillSound = true
				w.sound = newSoundGap(48000, 6, false, 0)
				w.sound.follow(&before)
				w.inspect(slices.Concat(patPacket(), pmtPacket([]testStream{{ptype: 0x1B, pid: testVideoPID}, {ptype: tc.kind, pid: testAudioPID}}), pcrPacket(clock, false), pictureOf(clock)))
				if run == 0 && tc.sound != nil {
					for part := range slices.Chunk(tc.sound, 100) { // less than a frame
						if ev, _ := w.inspect(soundPackets(testAudioPID, clock, part)); ev != tsNothing {
							t.Fatalf("event %d", ev)
						}
					}
				}
				ev := tsNothing
				for at := int64(clock); at < clock+9*pcrHz && ev == tsNothing; at += tick {
					ev, _ = w.inspect(pcrPacket(at, false))
				}
				if len(w.sound.tail) > 2*soundTail {
					t.Errorf("%d bytes of sound are kept", len(w.sound.tail))
				}
				if sent := ev == tsSoundGone; sent != (tc.want != soundKind{}) || sent && w.sound.kind != tc.want || w.sound.says == saidOther == sent {
					t.Errorf("run %d: silence sent: %v, of %+v, and the sound didn't say: %v", run, sent, w.sound.kind, w.sound.says == saidOther)
				}
				before = w.sound
			}
		})
	}
}

// What sound said of its kind counts until it says something else, also in the next run.
// Damage says nothing, and a fading signal is just what comes before a hole.
func TestWhatASoundSaidCountsUntilItSaysMore(t *testing.T) {
	five := soundKind{codec: codecAC3, rate: 48000, channels: 6, ac3: ac3Kind{version: 8, mode: 7, low: 1, levels: ac3Bits{0b0110, 4}}}
	stereo := soundKind{codec: codecAC3, rate: 44100, channels: 6, ac3: ac3Kind{version: 8, mode: 2, levels: ac3Bits{0b01, 2}}}
	eac3 := soundKind{codec: codecEAC3, rate: 48000, channels: 6, ac3: ac3Kind{version: 16, mode: 7, low: 1, mix: ac3Bits{0, 1}}}
	mp2 := soundKind{codec: codecMP2, rate: 32000, channels: 1}
	frames := func(k soundKind, n int) []byte { return bytes.Repeat(k.silence(false).frame, n) }
	more, half := frames(eac3, 1), frames(five, 1)
	more[2] |= 1 << 6
	half[5] = 9<<3 | half[5]&7
	damage := bytes.Repeat([]byte{0xA5}, 3*soundTail) // more than is kept
	none := soundKind{}
	type part struct {
		sound []byte
		want  soundKind // behind it, none if there can be no silence like it
	}
	for name, tc := range map[string]struct {
		codec string
		parts []part
	}{
		"damage behind it":                     {codecAC3, []part{{slices.Concat(frames(five, 9), damage), five}}},
		"damage behind MP2":                    {codecMP2, []part{{slices.Concat(frames(mp2, 9), damage), mp2}}},
		"damage behind more channels":          {codecEAC3, []part{{slices.Concat(bytes.Repeat(slices.Concat(frames(eac3, 1), more), 9), damage), none}}},
		"damage alone, and then it says it":    {codecAC3, []part{{damage, none}, {frames(five, 9), five}, {damage, five}}},
		"damage between two kinds":             {codecAC3, []part{{slices.Concat(frames(five, 9), damage[:500], frames(stereo, 9)), stereo}}},
		"another kind after a hole":            {codecAC3, []part{{frames(five, 9), five}, {frames(stereo, 9), stereo}}},
		"half the rate after a hole":           {codecAC3, []part{{frames(five, 9), five}, {bytes.Repeat(half, 9), none}, {damage, none}, {frames(five, 9), five}}},
		"more channels after a hole":           {codecEAC3, []part{{frames(eac3, 9), eac3}, {slices.Concat(frames(eac3, 1), more), none}}},
		"a frame of which a part goes at once": {codecAC3, []part{{slices.Concat(frames(five, 2*soundTail/128-1), frames(stereo, 1)), stereo}}},
	} {
		t.Run(name, func(t *testing.T) {
			g := newSoundGap(48000, 6, false, 0)
			g.stream(mpegts.Track{Codec: tc.codec})
			for i, part := range tc.parts {
				for chunk := range slices.Chunk(part.sound, 10) {
					g.keep(chunk, false)
				}
				ok := g.known()
				next := newSoundGap(48000, 6, false, 0)
				next.follow(&g)
				next.stream(mpegts.Track{Codec: tc.codec})
				for run, g := range []*soundGap{&g, &next} {
					if known := g.known(); known != ok || ok != (part.want != none) || ok && (g.kind != part.want || !bytes.Equal(g.like.frame, part.want.silence(false).frame)) {
						t.Errorf("part %d, run %d: known: %v, %+v, want %+v", i, run, known, g.kind, part.want)
					}
				}
			}
		})
	}
}

// Sound that comes too late is not sent, so it says nothing of what FFmpeg had last.
func TestSoundThatIsLeftOutSaysNothing(t *testing.T) {
	const clock = 900_000
	five := soundKind{codec: codecAC3, rate: 48000, channels: 6, ac3: ac3Kind{version: 8, mode: 7, low: 1, levels: ac3Bits{0b0110, 4}}}
	stereo := soundKind{codec: codecAC3, rate: 48000, ac3: ac3Kind{version: 8, mode: 2, levels: ac3Bits{0b01, 2}}}
	w := newTSWatcher()
	w.fillSound = true
	w.sound = newSoundGap(48000, 6, false, 0)
	w.inspect(slices.Concat(patPacket(), pmtPacket([]testStream{{ptype: 0x1B, pid: testVideoPID}, {ptype: 0x81, pid: testAudioPID}}), pcrPacket(clock, false), pictureOf(clock),
		soundPackets(testAudioPID, clock, bytes.Repeat(five.silence(false).frame, 9))))
	for at := int64(tick); at < 12*pcrHz; at += tick {
		if ev, _ := w.inspect(pcrPacket(clock+at, false)); ev == tsSoundGone {
			w.silence()
			w.pass()
		}
	}
	for pkt := range slices.Chunk(soundPackets(testAudioPID, clock+2*pcrHz, bytes.Repeat(stereo.silence(false).frame, 9)), 188) {
		if ev, _ := w.inspect(pkt); ev != tsSoundLeftOut {
			t.Fatalf("event %d, and silence was sent for its time", ev)
		}
		w.pass()
	}
	if !w.sound.known() || w.sound.kind != five {
		t.Errorf("the sound is taken for %+v, and FFmpeg had %+v", w.sound.kind, five)
	}
}

// The first packet of a sound with a hole before it decides what goes ahead. It says
// the kind if whole frames fill it, and none of them can have more channels in another.
// Sound that doesn't say it can't follow silence of a kind we guessed.
func TestTheFirstPacketDecidesWhatGoesAhead(t *testing.T) {
	const clock = 900_000
	five := soundKind{codec: codecAC3, rate: 48000, ac3: ac3Kind{version: 8, mode: 7, low: 1, levels: ac3Bits{0b0110, 4}}}
	stereo := soundKind{codec: codecAC3, rate: 48000, ac3: ac3Kind{version: 8, mode: 2, levels: ac3Bits{0b01, 2}}}
	eac3 := soundKind{codec: codecEAC3, rate: 48000, ac3: ac3Kind{version: 16, mode: 7, low: 1, mix: ac3Bits{0, 1}}}
	slow := soundKind{codec: codecAC3, rate: 44100, ac3: five.ac3}
	longer := append(slow.silence(false).frame, 0, 0)
	longer[4] |= 1
	frames := func(k soundKind, n int) []byte { return bytes.Repeat(k.silence(false).frame, n) }
	for name, tc := range map[string]struct {
		codec         byte
		channels      int  // by the probe, -1 for a run that copies its sound
		earlier       bool // the sound before was in the run before
		before, sound []byte
		gone          int64
		want          tsEvent
	}{
		"the first of a run":                               {0x81, 0, false, nil, frames(five, 3), pcrHz, tsSoundGone},
		"begun in the middle of a frame":                   {0x81, 0, false, nil, frames(five, 3)[1:], pcrHz, tsNothing},
		"with a part of a frame at its end":                {0x81, 0, false, nil, frames(five, 3)[:300], pcrHz, tsNothing},
		"frames of 44.1 kHz":                               {0x81, 0, false, nil, slices.Concat(frames(slow, 1), longer, frames(slow, 1)), pcrHz, tsSoundGone},
		"E-AC-3, one frame":                                {0x87, 0, false, nil, frames(eac3, 1), pcrHz, tsSoundGone},
		"E-AC-3 that may have more channels":               {0x87, 0, false, nil, frames(eac3, 2), pcrHz, tsNothing},
		"E-AC-3 that has none by the probe":                {0x87, 6, false, nil, frames(eac3, 2), pcrHz, tsSoundGone},
		"back in stereo":                                   {0x81, 6, false, frames(five, 9), frames(stereo, 3), 5 * pcrHz, tsSoundGone},
		"back in stereo, begun in the middle of a frame":   {0x81, 6, false, frames(five, 9), frames(stereo, 3)[1:], 5 * pcrHz, tsNothing},
		"back as it was":                                   {0x81, 6, false, frames(five, 9), frames(five, 3), 5 * pcrHz, tsNothing},
		"after silence of a guessed kind":                  {0x81, 0, false, nil, frames(five, 3), 12 * pcrHz, tsSoundGone},
		"after a guess, begun in the middle of a frame":    {0x81, 0, false, nil, frames(five, 3)[1:], 12 * pcrHz, tsSoundReturned},
		"after a guess, E-AC-3 that may have more":         {0x87, 0, false, nil, frames(eac3, 2), 12 * pcrHz, tsSoundReturned},
		"after a guess, in a run that copies the sound":    {0x81, -1, false, nil, frames(five, 3)[1:], 12 * pcrHz, tsNothing},
		"after a guess, AAC that doesn't say":              {0x0F, 0, false, nil, make([]byte, 300), 12 * pcrHz, tsNothing},
		"after silence like it, begun in a frame's middle": {0x81, 6, false, frames(five, 9), frames(five, 3)[1:], 12 * pcrHz, tsNothing},
		"after silence like that of the run before":        {0x81, 6, true, frames(five, 9), frames(five, 3)[1:], 12 * pcrHz, tsNothing},
	} {
		t.Run(name, func(t *testing.T) {
			w := newTSWatcher()
			w.fillSound, w.fillStart = true, true
			w.sound = newSoundGap(0, max(tc.channels, 0), tc.channels < 0, 0)
			if tc.earlier {
				before := newSoundGap(0, tc.channels, false, 0)
				before.stream(mpegts.Track{Codec: codecAC3})
				before.keep(tc.before, false)
				w.sound.follow(&before)
			}
			w.inspect(slices.Concat(patPacket(), pmtPacket([]testStream{{ptype: 0x1B, pid: testVideoPID}, {ptype: tc.codec, pid: testAudioPID}}), pcrPacket(clock, false), pictureOf(clock)))
			if tc.before != nil && !tc.earlier {
				w.inspect(soundPackets(testAudioPID, clock, tc.before))
			}
			for at := int64(tick); at < tc.gone; at += tick {
				if ev, _ := w.inspect(pcrPacket(clock+at, false)); ev == tsSoundGone {
					w.silence()
					w.pass()
				} else if ev != tsNothing {
					t.Fatalf("event %d in the hole", ev)
				}
			}
			if ev, _ := w.inspect(soundPackets(testAudioPID, clock+tc.gone, tc.sound)); ev != tc.want {
				t.Errorf("event %d, want %d", ev, tc.want)
			}
		})
	}
}

type noInput struct{}

func (noInput) Write(p []byte) (int, error) { return len(p), nil }
func (noInput) Close() error                { return nil }

type endedReader struct{}

func (endedReader) Close()                               {}
func (endedReader) Next(context.Context) ([]byte, error) { return nil, io.EOF }

// A run can end while its sound is gone. The next one sends silence like the sound of
// the last.
func TestTheNextRunKnowsTheSoundOfTheLast(t *testing.T) {
	want := soundKind{codec: codecAC3, rate: 48000, channels: 6, ac3: ac3Kind{version: 8, mode: 7, low: 1, levels: ac3Bits{0b0110, 4}}}
	r := &rendition{ctx: t.Context(), pace: &paceMeter{}, req: livetv.PackageRequest{
		Info: livetv.StreamInfo{AudioCodec: codecAC3, AudioSampleRate: 48000, AudioChannels: 6},
		Plan: livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: "aac"},
	}}
	tables := slices.Concat(patPacket(), pmtPacket([]testStream{{ptype: 0x1B, pid: testVideoPID}, {ptype: 0x81, pid: testAudioPID}}))
	sound := soundPackets(testAudioPID, 900_000, bytes.Repeat(want.silence(false).frame, 4)[5:])
	var input, writing atomic.Int64
	if res := r.feed(t.Context(), noInput{}, endedReader{}, slices.Concat(tables, sound), &input, &writing); res.out != outEOF {
		t.Fatalf("the run ended with %v, %v", res.out, res.err)
	}
	next := r.watcher()
	next.inspect(tables)
	if !next.sound.known() || next.sound.kind != want {
		t.Errorf("the next run takes the sound for %+v, and it was %+v", next.sound.kind, want)
	}
}

// A run that begins with the sound gone is sent silence of a kind we guess. If the sound
// comes and doesn't say its own, a new run begins, once: also where it is sent long
// behind its picture, so that the new run is without it for some time again. That run
// is sent silence only after it had sound.
func TestARunGuessesNoMoreAfterAWrongGuess(t *testing.T) {
	five := soundKind{codec: codecAC3, rate: 48000, channels: 6, ac3: ac3Kind{version: 8, mode: 7, low: 1, levels: ac3Bits{0b0110, 4}}}
	frames := bytes.Repeat(five.silence(false).frame, 3)[1:]
	tables := slices.Concat(patPacket(), pmtPacket([]testStream{{ptype: 0x1B, pid: testVideoPID}, {ptype: 0x81, pid: testAudioPID}}))
	const clock, comes, goes = 900_000, 12 * pcrHz, 28 * pcrHz
	for _, behind := range []int64{0, 3 * pcrHz, 6 * pcrHz} {
		r := &rendition{req: livetv.PackageRequest{
			Info: livetv.StreamInfo{AudioCodec: codecAC3, AudioSampleRate: 48000, AudioChannels: 6},
			Plan: livetv.RenditionPlan{VideoCodec: codecH264, VideoCopy: true, AudioCodec: "aac"},
		}}
		begin := func() *tsWatcher {
			w := r.watcher()
			w.checkPictures = false
			w.inspect(tables)
			return w
		}
		ends := func(w *tsWatcher) { r.soundGone, r.sound = w.sound.gone(w.lastPCR), w.sound } // as feed does
		w, returned, silence := begin(), 0, []soundKind(nil)
		for at := int64(0); at < 45*pcrHz; at += tick {
			packets := pcrPacket(clock+at, false)
			if at%(2*pcrHz) == 0 {
				packets = append(packets, videoPES(clock+at, h264AccessUnit(spsFrames, true, false))...)
			}
			if at >= comes && at < goes {
				packets = append(packets, soundPackets(testAudioPID, clock+at-behind, frames)...)
			}
			for len(packets) > 0 {
				ev, off := w.inspect(packets)
				packets = packets[off:]
				switch ev {
				case tsNothing:
					continue
				case tsSoundReturned:
					returned++
					ends(w)
					ends(begin()) // one that has no sound at all
					w = begin()
					continue
				case tsSoundGone:
					w.silence()
					if at > comes {
						silence = append(silence, w.sound.kind)
					}
				}
				w.pass()
				packets = packets[188:]
			}
		}
		if returned != 1 || len(silence) == 0 || slices.ContainsFunc(silence, func(k soundKind) bool { return k != five }) {
			t.Errorf("sound %d s behind its picture: %d new runs, and %d packets of silence after the sound came: %+v", behind/pcrHz, returned, len(silence), slices.Compact(silence))
		}
	}
}

// A run whose sound is of another codec than that of the run before has had none yet.
func TestTheSoundOfAnotherCodecSaysNothingOfThisOne(t *testing.T) {
	before := newSoundGap(48000, 6, false, 0)
	before.stream(mpegts.Track{Codec: codecAC3})
	before.keep(bytes.Repeat(before.like.frame, 3), false)
	next := newSoundGap(48000, 2, false, 0)
	next.follow(&before)
	next.stream(mpegts.Track{Codec: codecMP2})
	if want := (soundKind{codec: codecMP2, rate: 48000, channels: 2}); !next.known() || next.kind != want {
		t.Errorf("known: %v, %+v, want %+v", next.known(), next.kind, want)
	}
}

// The probe can tell that a frame of E-AC-3 doesn't have all channels.
func TestSoundOfMoreThanSixChannelsGetsNoSilence(t *testing.T) {
	for channels, want := range map[int]bool{6: true, 7: false, 8: false} {
		if _, ok := soundOfStream(mpegts.Track{Codec: codecEAC3}, 48000, channels); ok != want {
			t.Errorf("%d channels: silence is at hand: %v", channels, ok)
		}
	}
}

// A hole in a sound that isn't AAC is filled as well, in a copy and in a conversion,
// and the sound is back in step. So is one that ends with another kind of sound.
func TestRealFFmpegFillsAHoleInOtherSound(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	const seconds = 16 // each of two parts, of whole groups of pictures
	for _, tc := range []struct {
		name, video, sound, before, after string
		packets                           int
	}{
		{"AC-3 in a conversion", "mpeg2video", "ac3", "6", "6", 0},
		{"AC-3 in packets that begin anywhere", "mpeg2video", "ac3", "6", "6", 2930},
		{"MP2 in a conversion", "mpeg2video", "mp2", "2", "2", 0},
		{"E-AC-3 in a copy", "libx264", "eac3", "2", "2", 0},
		{"AC-3 that is back in stereo", "mpeg2video", "ac3", "6", "2", 0},
		{"AAC that is back in 5.1, in a copy", "libx264", "aac", "2", "6", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			part := func(channels string, from int) []byte {
				stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", strconv.Itoa(seconds),
					"-c:v", tc.video, "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "0", "-pix_fmt", "yuv420p", "-b:v", "1M", "-c:a", tc.sound, "-b:a", "384k", "-ac", channels, "-output_ts_offset", strconv.Itoa(from))
				if tc.packets > 0 {
					stream = inPacketsOf(stream, tc.packets)
				}
				return stream
			}
			one, two := part(tc.before, 1), part(tc.after, 1+seconds)
			packets := len(one) / 188
			stream := inOne(without(one, 0x101, packets*5/seconds, packets), without(two, 0x101, 0, len(two)/188*4/seconds))
			p, _ := testPackager(t, ffmpeg, 0)
			info := inputInfo(t, one)
			plan, err := p.cfg.Planner.Plan(info)
			if err != nil {
				t.Fatal(err)
			}
			ring := hub.NewRing()
			got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Info: info, Input: ring.Reader, Window: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			r := got.(*rendition)
			writePaced(t, ring, stream, 2*seconds, 8)
			waitSegments(t, r, 1, 15)
			names := segmentsOfRun(r, 1)
			requireAudioThroughout(t, ffprobe, r, 1, names)
			if silent := silentFor(t, ffmpeg, r, names); len(silent) != 1 || math.Abs(silent[0]-15) > 0.5 {
				t.Errorf("silence of %.2f s, and the source has no sound for 15 s", silent)
			}
		})
	}
}

// inPacketsOf is a stream whose AC-3, at 48 kHz and 384 kbit/s, is in PES packets of so
// many bytes, wherever its frames begin. An odd number of bytes is missing ahead, so no
// packet begins with a frame.
func inPacketsOf(stream []byte, size int) (out []byte) {
	const frame, length = 1536, 2880
	var sound []byte
	first, sent := int64(-1), 701
	for pkt := range slices.Chunk(stream, 188) {
		if int(pkt[1]&0x1F)<<8|int(pkt[2]) != 0x101 {
			out = append(out, pkt...)
			continue
		}
		payload := pkt[4:]
		if pkt[3]&0x20 != 0 {
			payload = payload[1+payload[0]:]
		}
		if pkt[1]&0x40 != 0 {
			if first < 0 {
				first = mpegts.PESTime(payload)
			}
			payload = payload[9+payload[8]:]
		}
		sound = append(sound, payload...)
		for ; len(sound) >= sent+size; sent += size {
			pts := first + int64((sent+frame-1)/frame)*length
			out = append(out, soundPackets(0x101, pts, sound[sent:sent+size])...)
		}
	}
	return out
}

// soundPackets are the transport packets of one PES packet of sound.
func soundPackets(pid uint16, pts int64, sound []byte) (out []byte) {
	size := len(sound) + 8
	pes := slices.Concat([]byte{0, 0, 1, 0xBD, byte(size >> 8), byte(size)}, soundOf(pts, 3, 2, 0)[4+6:4+14], sound)
	for first := true; len(pes) > 0; first = false {
		part := pes[:min(len(pes), 184)]
		var fill []byte
		if n := 184 - len(part); n > 0 {
			fill = append([]byte{0}, bytes.Repeat([]byte{0xFF}, n)...)[:n-1]
		}
		out = append(out, tsPacket(pid, first, fill, part)...)
		pes = pes[len(part):]
	}
	return out
}

// Silence can take several transport packets. The last has the counter of the packet
// before it, so the next one of the sound seems to follow.
func TestSilenceIsSplitOverPackets(t *testing.T) {
	const pts, counter = pcrWrap - 1, 1
	for size := 1; size < 800; size++ {
		s := silentSound{frame: bytes.Repeat([]byte{0xA5}, size), samples: 1536, rate: 48000, stream: 0xBD}
		packets := s.packets(testAudioPID, counter, pts, 1)
		var pes []byte
		n := len(packets) / 188
		for i, pkt := range slices.Collect(slices.Chunk(packets, 188)) {
			if len(pkt) != 188 || pkt[0] != tsSync || (pkt[1]&0x40 != 0) != (i == 0) || int(pkt[1]&0x1F)<<8|int(pkt[2]) != testAudioPID || pkt[3]&0xF != byte(counter-(n-1-i))&0xF {
				t.Fatalf("%d bytes, packet %d of %d: % x", size, i, n, pkt[:6])
			}
			at := 4
			if pkt[3]&0x20 != 0 {
				at += 1 + int(pkt[4])
			}
			if flagged := at > 5 && pkt[5]&0x80 != 0; flagged != (i == 0) {
				t.Fatalf("%d bytes, packet %d of %d is flagged: %v", size, i, n, flagged)
			}
			pes = append(pes, pkt[at:]...)
		}
		if mpegts.PESTime(pes) != pts || int(pes[4])<<8|int(pes[5]) != len(pes)-6 || !bytes.Equal(pes[9+int(pes[8]):], s.frame) {
			t.Fatalf("%d bytes: a PES packet of %d, % x", size, len(pes), pes[:14])
		}
	}
}
