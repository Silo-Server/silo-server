package hls

import (
	"bytes"
	"math"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// soundOf is a PES packet of sound that begins at a time, with the header of a
// frame of AAC-LC.
func soundOf(pts int64, sfi, channels, counter byte) []byte {
	pkt := adtsPES(1, sfi, channels)
	at := bytes.Index(pkt, []byte{0, 0, 1, 0xC0})
	pes := append(slices.Clone(pkt[at:at+7]), 0x80, 5, 0x21|byte(pts>>29)&0x0E, byte(pts>>22), byte(pts>>14)|1, byte(pts>>7), byte(pts<<1)|1)
	out := tsPacket(testAudioPID, true, nil, append(pes, pkt[at+9:at+20]...))
	out[3] |= counter
	return out
}

func pictureOf(pts int64) []byte {
	pes := []byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0x80, 5, 0x21 | byte(pts>>29)&0x0E, byte(pts >> 22), byte(pts>>14) | 1, byte(pts >> 7), byte(pts<<1) | 1}
	return tsPacket(testVideoPID, true, nil, pes)
}

// silences are the packets of silence a watcher has sent in place of a sound.
type silences struct {
	t        *testing.T
	w        *tsWatcher
	left     []float64 // the times of the sound left out for it, in seconds
	from     []float64 // when each is heard, in seconds
	each     float64   // how long one is
	facts    adtsFacts
	doubled  bool // FFmpeg decodes it to twice the rate in its header
	counters []byte
}

var aacStream = testStream{ptype: mpegts.ADTS, pid: testAudioPID}

func watchSilence(t *testing.T, w *tsWatcher, sound testStream) *silences {
	w.fillSound = true
	w.inspect(append(patPacket(), pmtPacket([]testStream{{ptype: 0x1B, pid: testVideoPID}, sound})...))
	return &silences{t: t, w: w}
}

// send passes packets on as the feed does.
func (s *silences) send(packets ...[]byte) {
	s.t.Helper()
	for _, pkt := range packets {
		ev, _ := s.w.inspect(pkt)
		if ev == tsSoundGone {
			silence := s.w.silence()
			for ; len(silence) > 0; silence = silence[188:] {
				s.took(silence[:188])
			}
			ev = s.w.pass()
		}
		if ev == tsSoundLeftOut {
			s.left = append(s.left, float64(mpegts.PESTime(pkt[4:]))/pcrHz)
			ev = s.w.pass()
		}
		if ev == tsDiscontinuity {
			ev = s.w.pass()
		}
		if ev != tsNothing {
			s.t.Fatalf("event %d", ev)
		}
	}
}

func (s *silences) took(pkt []byte) {
	s.t.Helper()
	if pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2]); pkt[0] != tsSync || pkt[1]&0x40 == 0 || pid != testAudioPID || pkt[5]&0x80 == 0 {
		s.t.Fatalf("no flagged packet of sound: % x", pkt[:8])
	}
	pes := pkt[5+int(pkt[4]):]
	facts, ok := readADTS(pes)
	if !ok {
		s.t.Fatalf("no AAC: % x", pes[:20])
	}
	s.facts, s.counters = facts, append(s.counters, pkt[3]&0xF)
	frames := 0
	for es := pes[9+int(pes[8]):]; len(es) > 0; frames++ {
		size := int(es[3]&3)<<11 | int(es[4])<<3 | int(es[5]>>5)
		if es[0] != 0xFF || size < 8 || size > len(es) {
			s.t.Fatalf("frame %d of %d bytes in %d", frames, size, len(es))
		}
		s.doubled = bytes.Equal(es[7:size], silentCore[facts.channels])
		es = es[size:]
	}
	s.each = float64(frames) * aacFrame / float64(facts.rate)
	s.from = append(s.from, float64(mpegts.PESTime(pes))/pcrHz)
}

const tick = pcrHz / 10

// FFmpeg is sent silence only while a source sends no sound: not between two
// packets of a sound, however they are spread, and up to where the sound can come
// back.
func TestSilenceTakesTheSoundsPlaceWhileItIsGone(t *testing.T) {
	const clock, lead = 900_000, pcrHz / 2 // the sound is sent half a second ahead
	for _, tc := range []struct {
		name          string
		start         int64
		sfi, channels byte
		rate          int
	}{
		{"stereo at 48 kHz", clock, 3, 2, 48000},
		{"mono at 44.1 kHz", clock, 4, 1, 44100},
		{"5.1 at 48 kHz", clock, 3, 6, 48000},
		{"the clock begins anew in the hole", pcrWrap - 5*pcrHz, 3, 2, 48000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := watchSilence(t, newTSWatcher(), aacStream)
			now := tc.start
			at := func() int64 { return now % pcrWrap }
			// The sound begins 0.3 seconds after the picture, and then there is a second
			// between packets, as at a low bit rate.
			for i := range 31 {
				s.send(pcrPacket(at(), false), pictureOf((now+lead+pcrWrap-3*tick)%pcrWrap))
				if i%10 == 0 {
					s.send(soundOf((now+lead)%pcrWrap, tc.sfi, tc.channels, 7))
				}
				now += tick
			}
			if len(s.from) > 0 {
				t.Fatalf("silence at %.2f s while the sound goes on", s.from)
			}
			// Nor for five seconds without sound, which can still come.
			for range 50 {
				s.send(pcrPacket(at(), false))
				now += tick
			}
			s.send(soundOf((now+lead)%pcrWrap, tc.sfi, tc.channels, 7))
			ends := now + lead + pcrHz // as long as the ones before
			for range 90 {
				s.send(pcrPacket(at(), false))
				now += tick
			}
			if len(s.from) > 0 {
				t.Fatalf("silence at %.2f s after less than nine seconds", s.from)
			}
			for range 30 {
				s.send(pcrPacket(at(), false))
				now += tick
			}
			if len(s.from) == 0 {
				t.Fatal("no silence in twelve seconds without sound")
			}
			if s.facts.rate != tc.rate || s.facts.channels != int(tc.channels) || s.facts.profile != "lc" {
				t.Errorf("silence of %+v", s.facts)
			}
			if slices.ContainsFunc(s.counters, func(c byte) bool { return c != 7 }) {
				t.Errorf("counters %v after 7: the next packet of the sound seems to be a loss", s.counters)
			}
			want := float64(ends%pcrWrap) / pcrHz
			for _, from := range s.from {
				if math.Abs(from-want) > 0.001 {
					t.Fatalf("silence from %.3f s, and not from %.3f", from, want)
				}
				if want += s.each; want >= float64(pcrWrap)/pcrHz {
					want -= float64(pcrWrap) / pcrHz
				}
			}
			// The sound can come back now, at its time.
			back := float64((now+lead)%pcrWrap) / pcrHz
			if hole := back - want; hole < 7.9 || hole > 8.3 {
				t.Errorf("the silence ends %.2f s before the sound that comes now", hole)
			}
			got := len(s.from)
			s.send(soundOf((now+lead)%pcrWrap, tc.sfi, tc.channels, 8), pcrPacket(at(), false))
			if len(s.from) != got {
				t.Error("silence after the sound is back")
			}
			// It is gone again after that one packet.
			for range 100 {
				now += tick
				s.send(pcrPacket(at(), false))
			}
			if len(s.from) == got {
				t.Error("no silence in the next hole")
			}
		})
	}
}

// A run can begin while the sound is gone, or never have any. A copy is sent
// silence within the second FFmpeg looks for its sound. It is of a time where no
// sound that still comes can be, so that one is never put off its place.
func TestARunThatBeginsWithoutSoundIsSentSilence(t *testing.T) {
	for _, tc := range []struct {
		name           string
		copied         bool
		gone           int64   // before the run
		first          float64 // when silence is sent, by the clock
		from           float64 // and when it is heard, both after the first picture
		rate, channels int
		want           adtsFacts
	}{
		{"a copy", true, 0, 0.5, -1.5, 44100, 1, adtsFacts{profile: "lc", rate: 44100, channels: 1}},
		{"made anew", false, 0, 8.1, 0, 32000, 6, adtsFacts{profile: "lc", rate: 32000, channels: 6}},
		{"nothing is known of the sound", false, 0, 8.2, 0, 0, 0, adtsFacts{profile: "lc", rate: 48000, channels: 2}},
		{"gone for five seconds before", false, 5 * pcrHz, 3.2, 0, 48000, 2, adtsFacts{profile: "lc", rate: 48000, channels: 2}},
		{"gone for long before", false, 60 * pcrHz, 2.2, 0, 48000, 2, adtsFacts{profile: "lc", rate: 48000, channels: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTSWatcher()
			w.sound = newSoundGap(tc.rate, tc.channels, tc.copied, tc.gone)
			s := watchSilence(t, w, aacStream)
			const clock, picture = 900_000, 990_000
			first := -1.0
			for i := range int64(300) {
				s.send(pcrPacket(clock+i*tick, false), pictureOf(picture+i*tick))
				if len(s.from) > 0 && first < 0 {
					first = float64(i) / 10
				}
			}
			if len(s.from) == 0 || math.Abs(first-tc.first) > 0.05 || math.Abs(s.from[0]-float64(picture)/pcrHz-tc.from) > 0.001 {
				t.Fatalf("silence sent at %.1f s for %.2f s, want %.1f and %.1f", first, s.from[0]-float64(picture)/pcrHz, tc.first, tc.from)
			}
			if s.facts != tc.want {
				t.Errorf("silence of %+v, want %+v", s.facts, tc.want)
			}
			if behind := 29.9 - (s.from[len(s.from)-1] + s.each - float64(picture)/pcrHz); math.Abs(behind-max(8-float64(tc.gone)/pcrHz, 2)) > 0.2 {
				t.Errorf("after half a minute the silence is %.2f s behind the picture", behind)
			}
		})
	}
}

// Silence is decoded to twice the rate in its header where HE-AAC may follow. Once
// there was sound FFmpeg knows its rate, and another in the middle would leave a hole.
func TestOnlySilenceAheadOfASoundIsDecodedAsHEAAC(t *testing.T) {
	const clock = 900_000
	for _, tc := range []struct {
		name    string
		rate    int
		first   []byte
		doubled bool
	}{
		{"ahead of a sound at 24 kHz", 24000, nil, true},
		{"after it", 24000, soundOf(clock, 6, 2, 0), false},
		{"ahead of a sound at 48 kHz", 48000, nil, false},
	} {
		w := newTSWatcher()
		w.sound = newSoundGap(tc.rate, 2, false, 0)
		s := watchSilence(t, w, aacStream)
		s.send(pcrPacket(clock, false), pictureOf(clock))
		if tc.first != nil {
			s.send(tc.first)
		}
		for i := range int64(120) {
			s.send(pcrPacket(clock+i*tick, false))
		}
		if len(s.from) == 0 || s.facts.rate != tc.rate || s.doubled != tc.doubled {
			t.Errorf("%s: %d packets of silence at %d Hz, decoded to twice of it: %v", tc.name, len(s.from), s.facts.rate, s.doubled)
		}
	}
}

// FFmpeg closes no hole before a sound of another kind. So a frame of silence of that
// kind goes ahead, where the sound or its silence ended.
func TestASoundThatIsBackAsAnotherKindHasSilenceAhead(t *testing.T) {
	const clock, frame = 900_000, aacFrame * pcrHz / 48000
	for _, tc := range []struct {
		name          string
		gone          int64
		sfi, channels byte
		rate          int
		copied        bool
		silent        bool
	}{
		{"mono after a short hole", 5 * pcrHz, 3, 1, 48000, false, true},
		{"mono after silence", 20 * pcrHz, 3, 1, 48000, false, true},
		{"24 kHz, which may be HE-AAC", 5 * pcrHz, 6, 2, 24000, false, true},
		{"mono without a hole", frame, 3, 1, 48000, false, false},
		{"stereo as before", 5 * pcrHz, 3, 2, 48000, false, false},
		{"mono in a run that copies the sound", 5 * pcrHz, 3, 1, 48000, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTSWatcher()
			w.sound = newSoundGap(48000, 2, tc.copied, 0)
			s := watchSilence(t, w, aacStream)
			s.send(pcrPacket(clock, false), pictureOf(clock), soundOf(clock, 3, 2, 0), soundOf(clock+frame, 3, 2, 1))
			end := float64(clock+2*frame) / pcrHz
			for at := int64(tick); at < tc.gone; at += tick {
				s.send(pcrPacket(clock+at, false))
			}
			if n := len(s.from); n > 0 {
				end = s.from[n-1] + s.each
			}
			s.from = nil
			s.send(soundOf(clock+frame+tc.gone, tc.sfi, tc.channels, 2))
			if len(s.from) != b2i(tc.silent) {
				t.Fatalf("%d packets of silence", len(s.from))
			}
			if tc.silent && (math.Abs(s.from[0]-end) > 0.001 || s.facts.rate != tc.rate || s.facts.channels != int(tc.channels) || s.doubled != (tc.rate < minCoreCopyRate) || s.each > 0.05) {
				t.Errorf("%.3f s of %+v at %.3f s, and what was before ends at %.3f", s.each, s.facts, s.from[0], end)
			}
		})
	}
}

// The silence of an H.264 copy begins with the picture, as its sound does, also when
// there was sound before the picture.
func TestTheSilenceOfAnH264CopyBeginsWithItsPicture(t *testing.T) {
	w := newTSWatcher()
	w.checkCopy, w.skipSound = true, true
	s := watchSilence(t, w, aacStream)
	const clock, keyframe = 900_000, 40
	s.send(pcrPacket(clock, false), soundOf(clock, 3, 2, 0))
	for i := range int64(140) {
		s.send(pcrPacket(clock+i*tick, false), videoPES(clock+i*tick, h264AccessUnit(spsFrames, i == keyframe, false)))
	}
	if len(s.from) == 0 || math.Abs(s.from[0]-float64(clock+keyframe*tick)/pcrHz) > 0.001 {
		t.Errorf("silence at %.2f s, and the first picture is at %.2f", s.from, float64(clock+keyframe*tick)/pcrHz)
	}
}

// A conversion goes on over a clock that jumps, and so does its silence: the sound
// was gone before.
func TestSilenceFollowsAClockThatJumps(t *testing.T) {
	s := watchSilence(t, newTSWatcher(), aacStream)
	now := int64(900_000)
	s.send(pcrPacket(now, false), pictureOf(now), soundOf(now, 3, 2, 0))
	for range 100 {
		now += tick
		s.send(pcrPacket(now, false), pictureOf(now))
	}
	before := len(s.from)
	now += 60 * pcrHz
	jumped := now
	for range 30 {
		s.send(pcrPacket(now, false), pictureOf(now))
		now += tick
	}
	after := s.from[before:]
	if before == 0 || len(after) == 0 || math.Abs(after[0]-float64(jumped)/pcrHz) > 0.001 || after[len(after)-1] > float64(now)/pcrHz {
		t.Errorf("silence at %.2f s, and the clock jumped to %.2f", s.from, float64(jumped)/pcrHz)
	}
}

// Sound can come late: once, always, or in blocks behind their pictures. FFmpeg
// waits for it. It would take sound from before the end of the silence for a clock
// that went back, and move the picture too, so that is left out.
func TestLateSoundIsNeverSentAfterItsSilence(t *testing.T) {
	const began = 900_000 // the clock, in ticks of tenths from here on
	for _, tc := range []struct {
		name string
		// comes is when the sound of each tenth is sent.
		comes func(at int) int
		// left is how much is left out, in seconds, and silent how much is sent in
		// its place.
		left, silent float64
	}{
		{"by seven seconds, twice", func(at int) int {
			if at >= 50 && at < 120 || at >= 200 && at < 270 {
				return at + 70 - (at-50)%150
			}
			return at
		}, 0, 0},
		{"in blocks of three seconds", func(at int) int { return at/30*30 + 29 }, 0, 0},
		{"always by five seconds", func(at int) int {
			if at >= 50 {
				return at + 50
			}
			return at
		}, 0, 0},
		{"always by nine seconds", func(at int) int {
			if at >= 50 {
				return at + 90
			}
			return at
		}, 1, 1},
		{"by twelve seconds", func(at int) int {
			if at >= 50 && at < 170 {
				return 170
			}
			return at
		}, 4, 4},
		{"by twelve seconds, right behind a short hole", func(at int) int {
			switch {
			case at >= 30 && at < 50:
				return 400 // never
			case at > 50 && at < 170:
				return 170
			}
			return at
		}, 4, 2}, // the short one counts for the length of a packet, which FFmpeg fills
		{"by twenty seconds", func(at int) int {
			if at >= 50 && at < 250 {
				return 250
			}
			return at
		}, 12, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := watchSilence(t, newTSWatcher(), aacStream)
			sent, ends := 0, 0.0
			for now := range 400 {
				s.send(pcrPacket(began+int64(now)*tick, false))
				for ; sent < 400 && (tc.comes(sent) <= now || tc.comes(sent) == 400); sent++ {
					if tc.comes(sent) == 400 {
						continue
					}
					left, at := len(s.left), int64(began+sent*tick)
					s.send(soundOf(at, 3, 2, byte(sent&0xF)))
					if len(s.from) > 0 {
						ends = s.from[len(s.from)-1] + s.each
					}
					// FFmpeg would not see a smaller hole after the silence.
					if after := float64(at)/pcrHz - ends; len(s.left) == left && after < 0.099 {
						t.Fatalf("sound from %.2f s after the silence is passed on", after)
					}
				}
			}
			if left, silent := float64(len(s.left))/10, float64(len(s.from))*s.each; math.Abs(left-tc.left) > 0.25 || math.Abs(silent-tc.silent) > 0.25 {
				t.Errorf("%.1f s of sound left out for %.1f s of silence, want %.1f and %.1f", left, silent, tc.left, tc.silent)
			}
		})
	}
}

// Sound can trail a jump of the clock, or have times that are damaged. Either way the
// next silence is where the sound is, and none is left out when that is back.
func TestTheSoundIsFollowedToAnotherClock(t *testing.T) {
	const jumpsAt, holeAt, backAt, ends = 60, 200, 300, 340 // in tenths
	for _, tc := range []struct {
		name    string
		start   int64
		jump    int64 // of the clock, in seconds
		trail   int   // how many packets of sound from before the jump come after it
		damaged int   // how many before the hole have another time
		apart   int64 // and how far those are from each other, in seconds
	}{
		{"back, and one packet trails", 9_000_000, -35, 1, 0, 0},
		{"back, and a second of sound trails", 9_000_000, -12, 10, 0, 0},
		{"ahead, and some trail", 900_000, 35, 4, 0, 0},
		{"back over the end of the clock", 5 * pcrHz, -20, 4, 0, 0},
		{"the clock ends in the hole", pcrWrap - 25*pcrHz, 0, 0, 0, 0},
		{"one damaged time", 900_000, 0, 0, 1, 0},
		{"two damaged times that fit", 900_000, 0, 0, 2, 0},
		{"five damaged times that don't", 900_000, 0, 0, 5, 7},
	} {
		for _, newRun := range []bool{false, true} { // at the jump
			w := newTSWatcher()
			s := watchSilence(t, w, aacStream)
			clock := func(i int) int64 {
				at := tc.start + int64(i)*tick
				if i >= jumpsAt {
					at += tc.jump * pcrHz
				}
				return (at + pcrWrap) % pcrWrap
			}
			var back float64
			for i := range ends {
				if i == jumpsAt && newRun {
					s.w = newTSWatcher()
					s.w.fillSound = true
					s.w.inspect(append(patPacket(), pmtPacket([]testStream{{ptype: 0x1B, pid: testVideoPID}, aacStream})...))
				}
				s.send(pcrPacket(clock(i), false))
				at := clock(i)
				switch {
				case i >= holeAt && i < backAt:
					continue
				case i >= jumpsAt && i < jumpsAt+tc.trail:
					at = (tc.start + int64(i)*tick) % pcrWrap
				case i >= holeAt-tc.damaged && i < holeAt:
					at = (at + (40+int64(holeAt-i)*tc.apart)*pcrHz) % pcrWrap
				case i == backAt:
					back = float64(at) / pcrHz
				}
				s.send(soundOf(at, 3, 2, 0))
			}
			if len(s.from) == 0 || len(s.left) > 0 {
				t.Fatalf("%s, new run %v: %d packets of silence, and sound of %.1f s left out", tc.name, newRun, len(s.from), s.left)
			}
			if want := float64(clock(holeAt)) / pcrHz; math.Abs(s.from[0]-want) > 0.11 {
				t.Errorf("%s, new run %v: silence from %.2f s, and the sound stopped at %.2f", tc.name, newRun, s.from[0], want)
			}
			const round = float64(pcrWrap) / pcrHz
			if last := s.from[len(s.from)-1] + s.each; math.Abs(math.Mod(back-last+round, round)-8) > 0.5 {
				t.Errorf("%s, new run %v: silence to %.2f s, and the sound is back at %.2f", tc.name, newRun, last, back)
			}
		}
	}
}

// Sound that is back with times from before the silence has a clock of its own. It is
// not waited for: a copy begins a new run, and a conversion takes it as it comes.
func TestSoundThatIsBackOnAnotherClockIsNotLeftOut(t *testing.T) {
	const began = 9_000_000
	for _, behind := range []int64{14, 25, 60} { // seconds
		for _, copied := range []bool{false, true} {
			s := watchSilence(t, newTSWatcher(), aacStream)
			s.w.checkCopy = copied
			s.send(pcrPacket(began, false), soundOf(began, 3, 2, 0))
			for i := range int64(120) {
				s.send(pcrPacket(began+(i+1)*tick, false))
			}
			left := 0
			var ev tsEvent
			for i := range int64(30) {
				at := began + (121+i)*tick
				s.w.inspect(pcrPacket(at, false))
				if ev, _ = s.w.inspect(soundOf(at-behind*pcrHz, 3, 2, 0)); ev != tsSoundLeftOut {
					break
				}
				s.w.pass()
				left++
			}
			if want := map[bool]tsEvent{false: tsNothing, true: tsSoundReturned}[copied]; ev != want || left != strayTimes-1 {
				t.Errorf("%d s behind, copied %v: event %d after %d packets left out", behind, copied, ev, left)
			}
		}
	}
}

// A copy's first silence is for a time before its picture. A run can begin in the
// middle of a block, with sound from before even that.
func TestSoundFromBeforeTheFirstSilenceIsLeftOut(t *testing.T) {
	const clock, picture = 900_000, 990_000
	w := newTSWatcher()
	w.sound = newSoundGap(48000, 2, true, 0)
	s := watchSilence(t, w, aacStream)
	for i := range int64(8) {
		s.send(pcrPacket(clock+i*tick, false), pictureOf(picture+i*tick))
	}
	if len(s.from) != 1 {
		t.Fatalf("silence at %.1f s", s.from)
	}
	for i := range int64(30) { // from three seconds before the picture on
		s.send(soundOf(picture-3*pcrHz+i*tick, 3, 2, 0))
	}
	if first := picture/pcrHz - 3 + float64(len(s.left))/10; math.Abs(first-(s.from[0]+s.each+0.1)) > 0.11 {
		t.Errorf("sound goes on from %.2f s, and the silence ended at %.2f", first, s.from[0]+s.each)
	}
}

// All of a packet of sound is left out, over as many transport packets as it has.
func TestLateSoundIsLeftOutWhole(t *testing.T) {
	const began = 900_000
	s := watchSilence(t, newTSWatcher(), aacStream)
	s.send(pcrPacket(began, false), soundOf(began, 3, 2, 0))
	for i := range int64(120) {
		s.send(pcrPacket(began+(i+1)*tick, false))
	}
	rest := tsPacket(testAudioPID, false, nil, []byte{1, 2, 3})
	for _, tc := range []struct {
		at   int64
		want tsEvent
	}{{began + 10*tick, tsSoundLeftOut}, {began + 120*tick, tsNothing}} {
		for _, pkt := range [][]byte{soundOf(tc.at, 3, 2, 0), rest, rest} {
			if ev, _ := s.w.inspect(pkt); ev != tc.want {
				t.Errorf("sound of %.1f s: event %d, want %d", float64(tc.at-began)/pcrHz, ev, tc.want)
			}
			s.w.pass()
		}
	}
}

// A run that begins in a hole waits less, but not for the next one: once there was
// sound, it can be late again.
func TestTheShortWaitIsForOneHole(t *testing.T) {
	const began = 900_000
	w := newTSWatcher()
	w.sound = newSoundGap(48000, 2, false, 60*pcrHz)
	s := watchSilence(t, w, aacStream)
	for i := range int64(100) {
		s.send(pcrPacket(began+i*tick, false), pictureOf(began+i*tick))
		if i == 10 {
			s.send(soundOf(began+i*tick, 3, 2, 0))
		}
		if i < 88 && len(s.from) > 0 {
			t.Fatalf("silence %.1f s after the sound", float64(i-10)/10)
		}
	}
	if len(s.from) == 0 {
		t.Error("no silence nine seconds after the sound")
	}
}

// The silence goes on from the last sound also when that one is damaged, came in
// several packets, or was hours ago.
func TestSilenceGoesOnFromTheLastSound(t *testing.T) {
	const began, away = 900_000, 1 << 32
	for _, tc := range []struct {
		name    string
		last    []byte // sent in place of the second packet
		counter byte
	}{
		{"a whole one", soundOf(began+tick, 3, 2, 8), 8},
		{"a damaged time", soundOf((began+tick+away)%pcrWrap, 3, 2, 8), 8},
		{"no time", append(adtsPES(1, 3, 2)[:3:3], append([]byte{0x18}, adtsPES(1, 3, 2)[4:]...)...), 8},
		{"over three packets", slices.Concat(soundOf(began+tick, 3, 2, 8), tsPacket(testAudioPID, false, nil, nil), tsPacket(testAudioPID, false, nil, nil)), 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 1; i < len(tc.last)/188; i++ {
				tc.last[i*188+3] |= 8 + byte(i)
			}
			s := watchSilence(t, newTSWatcher(), aacStream)
			s.send(pcrPacket(began-tick, false), soundOf(began-tick, 3, 2, 6), pcrPacket(began, false), soundOf(began, 3, 2, 7), pcrPacket(began+tick, false))
			for pkt := range slices.Chunk(tc.last, 188) {
				s.send(pkt)
			}
			for i := range int64(100) {
				s.send(pcrPacket(began+(i+2)*tick, false))
			}
			if len(s.from) == 0 || math.Abs(s.from[0]-float64(began+2*tick)/pcrHz) > 0.01 || s.counters[0] != tc.counter {
				t.Errorf("silence at %.2f s with counters %v, want it at %.2f with %d", s.from, s.counters, float64(began+2*tick)/pcrHz, tc.counter)
			}
		})
	}
	t.Run("hours", func(t *testing.T) {
		g := newSoundGap(48000, 2, false, 0)
		g.stream(mpegts.Track{Type: mpegts.ADTS, Codec: codecAAC})
		clock, sent := int64(began), int64(0)
		g.sound(soundOf(clock, 3, 2, 0)[4:], clock)
		for range 15 * 60 {
			clock = (clock + 60*pcrHz) % pcrWrap
			for g.due(clock) {
				g.silence(testAudioPID)
				sent += g.packetLength()
			}
		}
		if behind := 15*3600 - float64(sent)/pcrHz; behind < 8 || behind > 8.2 {
			t.Errorf("after 15 hours the silence is %.1f s behind", behind)
		}
	})
}

// Silence has no place where nothing says when a sound was, and is no substitute
// for a sound of another kind. The HEVC output copies its times, so there such a
// sound begins a new run when it is back after long, as FFmpeg would put it where
// it stopped.
func TestOtherSoundIsLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  byte
		desc  []byte
		sound func(pts int64) []byte
	}{
		{"AAC without a time", mpegts.ADTS, nil, func(int64) []byte { return adtsPES(1, 3, 2) }},
		{"AAC in LATM", 0x11, nil, func(pts int64) []byte { return soundOf(pts, 3, 2, 0) }},
		{"AAC of DVB, in frames the map doesn't tell", 0x06, []byte{0x7C, 1, 0x50}, func(pts int64) []byte { return soundOf(pts, 3, 2, 0) }},
	} {
		for hole, returned := range map[int64]tsEvent{80: tsNothing, 120: tsSoundReturned} {
			for _, hevc := range []bool{false, true} {
				s := watchSilence(t, newTSWatcher(), testStream{ptype: tc.kind, pid: testAudioPID, desc: tc.desc})
				s.w.checkSound, s.w.fillStart = hevc, !hevc
				s.send(pcrPacket(900_000, false), pictureOf(900_000), tc.sound(900_000+pcrHz/2))
				for i := range hole {
					s.send(pcrPacket(900_000+i*tick, false), pictureOf(900_000+i*tick))
				}
				if len(s.from) > 0 {
					t.Errorf("%s: silence at %.2f s", tc.name, s.from)
				}
				if ev, _ := s.w.inspect(tc.sound(900_000 + hole*tick)); hevc && ev != returned || !hevc && ev != tsNothing {
					t.Errorf("%s back after %d tenths, HEVC %v: event %d", tc.name, hole, hevc, ev)
				}
			}
		}
	}
}
