package hls

import (
	"bytes"
	"math"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

func TestWatcherFindsWhatFFmpegWouldSplice(t *testing.T) {
	tables := func(streams []testStream) []byte { return append(patPacket(), pmtPacket(streams)...) }
	future := pmtPacket([]testStream{{ptype: 0x24, pid: testVideoPID}})
	future[10] &^= 1                                                    // current_next_indicator
	other := append(h264Program(), testStream{ptype: 0x06, pid: 0x102}) // a subtitle stream joins
	for _, tc := range []struct {
		name  string
		input [][]byte
		want  tsEvent
		at    int // packet index of the event in the last block
	}{
		{name: "a steady clock", input: [][]byte{tables(h264Program()), pcrPacket(1000, false), pcrPacket(1000+pcrHz, false)}},
		{name: "a flagged discontinuity", input: [][]byte{tables(h264Program()), pcrPacket(1000, false), pcrPacket(1100, true)}, want: tsDiscontinuity},
		{name: "a jump ahead", input: [][]byte{tables(h264Program()), pcrPacket(1000, false), pcrPacket(1000+10*pcrHz, false)}, want: tsDiscontinuity},
		{name: "a jump back", input: [][]byte{tables(h264Program()), pcrPacket(10*pcrHz, false), pcrPacket(pcrHz, false)}, want: tsDiscontinuity},
		{name: "the clock wraps", input: [][]byte{tables(h264Program()), pcrPacket(pcrWrap-pcrHz/10, false), pcrPacket(pcrHz/10, false)}},
		{name: "the video codec changes", input: [][]byte{tables(h264Program()), append(patPacket(), pmtPacket([]testStream{{ptype: 0x02, pid: testVideoPID}, {ptype: 0x0F, pid: testAudioPID}})...)}, want: tsProgramChanged, at: 1},
		{name: "HEVC announced for later", input: [][]byte{tables(h264Program()), future}},
		{name: "a subtitle stream joins", input: [][]byte{tables(h264Program()), tables(other)}},
		{name: "not a transport stream", input: [][]byte{bytes.Repeat([]byte{'x'}, 188*badSyncRun)}, want: tsNotTransportStream, at: badSyncRun - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTSWatcher()
			var ev tsEvent
			var off int
			for _, block := range tc.input {
				ev, off = w.inspect(block)
			}
			if ev != tc.want {
				t.Fatalf("event %d, want %d", ev, tc.want)
			}
			if ev != tsNothing && off != tc.at*188 {
				t.Fatalf("at byte %d, want packet %d", off, tc.at)
			}
		})
	}
}

// A change FFmpeg would splice in: the codec of the mapped audio on a DVB
// private stream. A second audio track, which FFmpeg does not map, changing
// is none.
func TestWatcherComparesTheMappedStreamsByCodec(t *testing.T) {
	ac3 := testStream{ptype: 0x06, pid: testAudioPID, desc: []byte{0x6A, 1, 0}}
	ac4 := testStream{ptype: 0x06, pid: testAudioPID, desc: []byte{0x7F, 1, 0x15}}
	video := testStream{ptype: 0x1B, pid: testVideoPID}
	second := testStream{ptype: 0x0F, pid: 0x105}
	w := newTSWatcher()
	w.inspect(append(patPacket(), pmtPacket([]testStream{video, ac3})...))
	if ev, _ := w.inspect(append(patPacket(), pmtPacket([]testStream{video, ac4})...)); ev != tsProgramChanged {
		t.Fatalf("AC-3 to AC-4 on one stream: event %d", ev)
	}
	w = newTSWatcher()
	w.inspect(append(patPacket(), pmtPacket([]testStream{video, ac3})...))
	if ev, _ := w.inspect(append(patPacket(), pmtPacket([]testStream{video, ac3, second})...)); ev != tsNothing {
		t.Fatalf("a second audio track: event %d", ev)
	}
}

// A program map over several packets is kept whole, so an epoch that
// starts mid-stream is given one FFmpeg can read.
func TestAProgramMapOverSeveralPacketsIsKeptWhole(t *testing.T) {
	streams := []testStream{{ptype: 0x1B, pid: testVideoPID}}
	for i := range 12 {
		streams = append(streams, testStream{ptype: 0x06, pid: uint16(0x200 + i), desc: bytes.Repeat([]byte{0x0A, 4, 'e', 'n', 'g', 0}, 2)})
	}
	pmt := pmtPacket(streams)
	if len(pmt) < 2*188 {
		t.Fatalf("the map fits one packet (%d bytes)", len(pmt))
	}
	w := newTSWatcher()
	w.inspect(append(patPacket(), pmt...))
	if !w.baseline || !bytes.Equal(w.tables.Head(), append(patPacket(), pmt...)) {
		t.Fatal("the next epoch did not get the complete program map")
	}
	fresh := newTSWatcher()
	fresh.inspect(w.tables.Head())
	if !fresh.baseline || fresh.current.Video.PID != testVideoPID {
		t.Fatalf("the tables given to a new epoch cannot be read: %+v", fresh.current)
	}
}

func TestCopiedVideoIsReadForWhatStreamInfoCannotSay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		au     []byte
		unsafe string
	}{
		{"frames, IDR", h264AccessUnit(spsFrames, true, false), ""},
		{"frames, IDR with a recovery point", h264AccessUnit(spsFrames, true, true), ""},
		{"fields", h264AccessUnit(spsFields, true, false), "video that can code fields"},
		{"a recovery point that is not IDR", h264AccessUnit(spsFrames, false, true), "open groups of pictures"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTSWatcher()
			w.checkCopy = true
			src := newTSSource()
			src.video = tc.au
			var ev tsEvent
			for range 3 {
				if ev, _ = w.inspect(src.block(false)); ev != tsNothing {
					break
				}
			}
			if (tc.unsafe == "") != (ev == tsNothing) || w.copyUnsafe != tc.unsafe {
				t.Fatalf("event %d, %q", ev, w.copyUnsafe)
			}
		})
	}
}

// H.265 may go to another dynamic range, or to other parameter sets, in the
// middle of a program. Players were told both, and a conversion is tone mapped
// for the range alone.
func TestTheWatcherFollowsHEVC(t *testing.T) {
	const (
		vps, pps, sdr = hevcTestVPS, hevcTestPPS, hevcTestSPS
		// They differ from sdr in the transfer characteristics, or in the
		// smallest block.
		pq     = "42010102200000030090000003000003003fa005020171f2b6595952930bc05a848804820000030002000003003210"
		blocks = "42010102200000030090000003000003003fa005020171f2b6595956f0bc05a84870482000000300200000030321"
		hlg    = "4e0193011280" // a message that asks for HLG
	)
	accessUnit := func(units ...string) []byte { return hevcAccessUnit(t, units...) }
	before := livetv.StreamInfo{VideoCodec: codecHEVC, Width: 640, Height: 360}
	for _, tc := range []struct {
		name            string
		then            []byte
		copied, encoded tsEvent
	}{
		{"the same", accessUnit(vps, sdr, pps), tsNothing, tsNothing},
		{"HDR10", accessUnit(vps, pq, pps), tsPictureChanged, tsPictureChanged},
		{"HLG, asked for by a message", accessUnit(vps, sdr, pps, hlg), tsPictureChanged, tsPictureChanged},
		{"other blocks", accessUnit(vps, blocks, pps), tsSetsChanged, tsNothing},
	} {
		for _, copied := range []bool{true, false} {
			w := newTSWatcher()
			w.checkCopy, w.video.picture = copied, before
			src := newTSSource()
			src.streams = hevcProgram()
			want := tc.encoded
			if copied {
				want = tc.copied
			}
			src.video = accessUnit(vps, sdr, pps)
			for range 2 {
				if ev, _ := w.inspect(src.block(false)); ev != tsNothing {
					t.Fatalf("before the change: %v, %q", ev, w.copyUnsafe)
				}
			}
			src.video = tc.then
			if ev, _ := w.inspect(src.block(false)); ev != want {
				t.Errorf("%s, copied %v: %v (%q), want %v", tc.name, copied, ev, w.copyUnsafe, want)
			}
		}
	}
}

// A video packet counts one on from the one before it. What the standard allows
// besides is no loss: a run begun for it would only take pictures from the viewer.
func TestTheWatcherMissesNoPacketThatWasNotLost(t *testing.T) {
	type packet struct {
		counter byte
		flagged bool
	}
	at := func(counters ...byte) (sent []packet) {
		for _, c := range counters {
			sent = append(sent, packet{counter: c})
		}
		return sent
	}
	for _, tc := range []struct {
		name string
		sent []packet
		lost bool
	}{
		{"one after another", at(13, 14, 15, 0, 1), false},
		{"two are missing", at(13, 14, 1), true},
		{"one is sent twice", at(13, 14, 14, 15), false},
		{"a break the source flags", append(at(13, 14), packet{5, true}, packet{6, false}), false},
	} {
		w := newTSWatcher()
		w.checkPictures = true
		w.inspect(append(patPacket(), pmtPacket([]testStream{{ptype: 0x24, pid: testVideoPID}})...))
		lost := false
		for _, p := range tc.sent {
			var adaptation []byte
			if p.flagged {
				adaptation = []byte{0x80}
			}
			pkt := tsPacket(testVideoPID, false, adaptation, []byte("a slice"))
			pkt[3] |= p.counter
			ev, _ := w.inspect(pkt)
			lost = lost || ev == tsPicturesLost
		}
		if lost != tc.lost {
			t.Errorf("%s: pictures are lost: %v", tc.name, lost)
		}
	}
}

// A source put together from segments counts anew at each of them, where a group
// of pictures begins, and lacks nothing. Anywhere else a break is a loss.
func TestABreakWhereAGroupBeginsIsNoLoss(t *testing.T) {
	const h264, h265 = 0x1B, 0x24
	unit := func(headers ...byte) (out []byte) {
		for _, b := range headers {
			out = append(out, 0, 0, 1, b, 1, 0xAF)
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		ptype byte
		units []byte
		lost  bool
	}{
		{"H.264, an IDR picture", h264, unit(0x65), false},
		{"H.264, a delimiter and parameter sets", h264, unit(0x09, 0x67, 0x68, 0x65), false},
		{"H.264, another picture", h264, unit(0x09, 0x41), true},
		{"H.264, one no other refers to", h264, unit(0x09, 0x06, 0x01), true},
		{"H.265, a clean random access picture", h265, unit(35<<1, 21<<1), false},
		{"H.265, another picture", h265, unit(35<<1, 1<<1), true},
	} {
		w := newTSWatcher()
		w.checkPictures = true
		w.inspect(append(patPacket(), pmtPacket([]testStream{{ptype: tc.ptype, pid: testVideoPID}})...))
		sent := func(counter byte, units []byte) tsEvent {
			// 0xE5 is a stream id, and no IDR picture.
			pkt := tsPacket(testVideoPID, true, nil, append([]byte{0, 0, 1, 0xE5, 0, 0, 0x80, 0, 0}, units...))
			pkt[3] |= counter
			ev, _ := w.inspect(pkt)
			return ev
		}
		if ev := sent(3, tc.units); ev != tsNothing {
			t.Fatalf("%s, the first packet: event %d", tc.name, ev)
		}
		if lost := sent(9, tc.units) == tsPicturesLost; lost != tc.lost {
			t.Errorf("%s, after a break: pictures are lost: %v", tc.name, lost)
		}
	}
}

// The first audio the watcher compares is the first FFmpeg maps, also when
// it is a private stream named only by its registration.
func TestTheWatchersFirstAudioIsFFmpegs(t *testing.T) {
	video := testStream{ptype: 0x1B, pid: testVideoPID}
	opus := testStream{ptype: 0x06, pid: testAudioPID, desc: []byte{0x05, 4, 'O', 'p', 'u', 's'}}
	ac4 := testStream{ptype: 0x06, pid: testAudioPID, desc: []byte{0x05, 4, 'A', 'C', '-', '4'}}
	second := testStream{ptype: 0x0F, pid: 0x105}
	w := newTSWatcher()
	w.inspect(append(patPacket(), pmtPacket([]testStream{video, opus, second})...))
	if a := w.current.Audio; a.PID != testAudioPID || a.Codec != "opus" {
		t.Fatalf("first audio %+v, want Opus on %#x", a, testAudioPID)
	}
	if ev, _ := w.inspect(append(patPacket(), pmtPacket([]testStream{video, ac4, second})...)); ev != tsProgramChanged {
		t.Fatalf("the mapped audio became AC-4: event %d", ev)
	}
}

// adtsPES is an audio PES packet holding one ADTS frame header of a profile
// (0 Main, 1 LC), a sampling frequency index and a channel configuration.
func adtsPES(profile, sfi, channels byte) []byte {
	frame := []byte{0xFF, 0xF1, profile<<6 | sfi<<2 | channels>>2, (channels & 3) << 6, 0, 0x1F, 0xFC, 0, 0, 0, 0}
	return tsPacket(testAudioPID, true, nil, append([]byte{0, 0, 1, 0xC0, 0, 0, 0x80, 0, 0}, frame...))
}

// TestWatcherEndsAnAudioCopyTheStreamNoLongerFits: copied AAC is watched as
// copied video is: audio that a copy may not pass (not LC, below 32 kHz, more
// than two channels) or that changes its rate or layout mid-stream ends the
// copy, with what the audio now is.
func TestWatcherEndsAnAudioCopyTheStreamNoLongerFits(t *testing.T) {
	tables := append(patPacket(), pmtPacket(h264Program())...)
	stereo48 := adtsPES(1, 3, 2)
	for _, tc := range []struct {
		name     string
		audio    [][]byte
		want     tsEvent
		channels int
		rate     int
		profile  string
	}{
		{name: "steady stereo AAC-LC at 48 kHz", audio: [][]byte{stereo48, stereo48}},
		{name: "turns 5.1", audio: [][]byte{stereo48, adtsPES(1, 3, 6)}, want: tsAudioChanged, channels: 6, rate: 48000, profile: "lc"},
		{name: "drops to 24 kHz", audio: [][]byte{stereo48, adtsPES(1, 6, 2)}, want: tsAudioChanged, channels: 2, rate: 24000, profile: "lc"},
		{name: "turns AAC Main", audio: [][]byte{stereo48, adtsPES(0, 3, 2)}, want: tsAudioChanged, channels: 2, rate: 48000, profile: "main"},
		{name: "changes its rate", audio: [][]byte{stereo48, adtsPES(1, 4, 2)}, want: tsAudioChanged, channels: 2, rate: 44100, profile: "lc"},
		{name: "5.1 from the start", audio: [][]byte{adtsPES(1, 3, 6)}, want: tsAudioChanged, channels: 6, rate: 48000, profile: "lc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTSWatcher()
			w.checkAudio = true
			ev, _ := w.inspect(append(append([]byte{}, tables...), bytes.Join(tc.audio, nil)...))
			if ev != tc.want {
				t.Fatalf("event %d, want %d", ev, tc.want)
			}
			if got := w.audioSeen; ev != tsNothing && (got.channels != tc.channels || got.rate != tc.rate || got.profile != tc.profile) {
				t.Fatalf("audio seen %+v", got)
			}
		})
	}
	// Audio that is not copied is not watched.
	w := newTSWatcher()
	if ev, _ := w.inspect(append(append([]byte{}, tables...), adtsPES(1, 3, 6)...)); ev != tsNothing {
		t.Fatalf("event %d for audio that is not copied", ev)
	}
}

// The DVB AAC descriptor on a private stream is AAC whose framing the probe
// does not read, so it is never taken for the ADTS AAC a copy was planned for.
func TestWatcherKeepsDVBAACApartFromADTS(t *testing.T) {
	w := newTSWatcher()
	w.inspect(append(patPacket(), pmtPacket(h264Program())...))
	dvb := h264Program()
	dvb[1] = testStream{ptype: 0x06, pid: testAudioPID, desc: []byte{0x7c, 2, 0, 0}}
	if ev, _ := w.inspect(pmtPacket(dvb)); ev != tsProgramChanged {
		t.Fatalf("ADTS changed to private AAC: event %d", ev)
	}
}

// A discontinuity says how far the clock moved, so the epoch can tell a
// flag over a steady clock, which spliced nothing, from a jump.
func TestADiscontinuitySaysHowFarTheClockMoved(t *testing.T) {
	tables := append(patPacket(), pmtPacket(h264Program())...)
	for _, tc := range []struct {
		name    string
		last    []byte
		seconds float64
		flagged bool
	}{
		{name: "a flag over a steady clock", last: pcrPacket(pcrHz+pcrHz/10, true), seconds: 0.1, flagged: true},
		{name: "a flag with the clock three seconds ahead", last: pcrPacket(4*pcrHz, true), seconds: 3, flagged: true},
		{name: "two seconds ahead", last: pcrPacket(3*pcrHz, false), seconds: 2},
		{name: "four and a half seconds ahead", last: pcrPacket(pcrHz+pcrHz*9/2, false), seconds: 4.5},
		{name: "4.9 seconds ahead", last: pcrPacket(pcrHz+pcrHz*49/10, false), seconds: 4.9},
		{name: "a flag with the clock gone back", last: pcrPacket(pcrHz/10, true), seconds: -0.9, flagged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTSWatcher()
			w.inspect(slices.Concat(tables, pcrPacket(pcrHz, false)))
			if ev, _ := w.inspect(tc.last); ev != tsDiscontinuity {
				t.Fatalf("event %d", ev)
			}
			if math.Abs(w.jump.seconds-tc.seconds) > 1e-9 || w.jump.flagged != tc.flagged {
				t.Fatalf("jump %+v, want %v s, flagged %t", w.jump, tc.seconds, tc.flagged)
			}
			// What follows on the same clock is no discontinuity.
			if ev, _ := w.inspect(pcrPacket(w.lastPCR+pcrHz/10, false)); ev != tsNothing {
				t.Fatalf("after it: event %d", ev)
			}
		})
	}
	// A sample 0.6 s after the last, with no flag, is a sparse clock, not a
	// jump: some streams send one only every half second or more.
	w := newTSWatcher()
	w.inspect(slices.Concat(tables, pcrPacket(pcrHz, false)))
	if ev, _ := w.inspect(pcrPacket(pcrHz+pcrHz*6/10, false)); ev != tsNothing {
		t.Fatalf("a sample 0.6 s on: event %d", ev)
	}
	// A flag in a packet with no clock is judged by the next sample.
	w = newTSWatcher()
	w.inspect(slices.Concat(tables, pcrPacket(pcrHz, false)))
	flagOnly := tsPacket(testVideoPID, false, []byte{0x80}, nil)
	if ev, _ := w.inspect(flagOnly); ev != tsNothing {
		t.Fatalf("a flag with no clock: event %d", ev)
	}
	if ev, _ := w.inspect(pcrPacket(pcrHz+pcrHz/10, false)); ev != tsDiscontinuity || !w.jump.flagged || math.Abs(w.jump.seconds-0.1) > 1e-9 {
		t.Fatalf("the sample after the flag: event %d, %+v", ev, w.jump)
	}
}

// videoPES is one access unit of the test program's video with a
// presentation time.
func videoPES(pts int64, au []byte) []byte {
	pes := []byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0x80, 5,
		byte(0x21 | pts>>29&0x0E), byte(pts >> 22), byte(pts>>14 | 1), byte(pts >> 7), byte(pts<<1 | 1)}
	return tsPacket(testVideoPID, true, nil, append(pes, au...))
}

// A copy's keyframes are timed as they pass, by their presentation times,
// for the target duration; not across a jump of the clock.
func TestTheWatcherTimesTheGapsBetweenKeyframes(t *testing.T) {
	w := newTSWatcher()
	w.checkCopy = true
	w.inspect(slices.Concat(patPacket(), pmtPacket(h264Program()), pcrPacket(pcrHz, false)))
	idr, other := h264AccessUnit(spsFrames, true, false), h264AccessUnit(spsFrames, false, false)
	var in []byte
	for _, at := range []struct {
		seconds float64
		idr     bool
	}{{1, true}, {2, false}, {3, true}, {6.5, true}, {7, false}, {8.5, true}} {
		au := other
		if at.idr {
			au = idr
		}
		in = append(in, videoPES(int64(at.seconds*pcrHz), au)...)
	}
	// The last unit ends when the next begins.
	in = append(in, videoPES(9*pcrHz, other)...)
	if ev, _ := w.inspect(in); ev != tsNothing {
		t.Fatalf("event %d", ev)
	}
	if got := w.takeKeyframeGaps(); !slices.Equal(got, []float64{2, 3.5, 2}) {
		t.Fatalf("gaps %v", got)
	}
	if got := w.takeKeyframeGaps(); len(got) != 0 {
		t.Fatalf("gaps taken twice: %v", got)
	}
	w.inspect(pcrPacket(pcrHz+30*pcrHz, false)) // a jump
	w.inspect(slices.Concat(videoPES(40*pcrHz, idr), videoPES(41*pcrHz, other)))
	if got := w.takeKeyframeGaps(); len(got) != 0 {
		t.Fatalf("a gap across the jump: %v", got)
	}
}

// A copy begins at its first keyframe. The sound from before that is left out,
// also what is sent after the keyframe, and then all of it is passed on. Where it
// begins later than the picture, silence begins with that.
func TestAnH264CopyBeginsWithItsPicture(t *testing.T) {
	idr, other := h264AccessUnit(spsFrames, true, false), h264AccessUnit(spsFrames, false, false)
	const first = 5 * pcrHz
	for _, tc := range []struct {
		name  string
		first int64
		sound []byte // of the first packet after the keyframe
		early bool
		// next is how long after the picture the packet after that one is heard, and
		// silent that silence is sent ahead of it.
		next   int64
		silent bool
	}{
		{"sound of an earlier picture", first, soundOf(first-pcrHz/10, 3, 2, 0), true, pcrHz / 5, true},
		{"over the end of the clock", pcrHz / 20, soundOf(pcrWrap-pcrHz/20, 3, 2, 0), true, pcrHz / 5, true},
		{"sound without a time", first, adtsPES(1, 3, 2), true, pcrHz / 5, true},
		{"sound that begins right after the picture", first, soundOf(first-pcrHz/10, 3, 2, 0), true, pcrHz / 8, true},
		{"sound FFmpeg takes for another clock's", first, soundOf(first-pcrHz/10, 3, 2, 0), true, 11 * pcrHz, false},
		{"sound of the first picture", first, soundOf(first, 3, 2, 0), false, pcrHz / 5, false},
		{"sound with a clock of its own", first, soundOf(pcrWrap-6*pcrHz, 3, 2, 0), false, pcrHz / 5, false},
		{"a keyframe without a time", -1, soundOf(first-pcrHz, 3, 2, 0), false, pcrHz / 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTSWatcher()
			w.checkCopy, w.fillSound, w.skipSound, w.fillStart = true, true, true, true
			w.inspect(slices.Concat(patPacket(), pmtPacket(h264Program()), pcrPacket((tc.first+pcrWrap-pcrHz)%pcrWrap, false)))
			var silence []byte
			left := func(pkt []byte) bool {
				ev, _ := w.inspect(pkt)
				if ev == tsSoundLeftOut {
					return w.pass() == tsNothing
				}
				if ev == tsSoundGone {
					silence = append(silence, w.silence()...)
					ev = w.pass()
				}
				if ev != tsNothing {
					t.Fatalf("event %d", ev)
				}
				return false
			}
			rest := tsPacket(testAudioPID, false, nil, []byte{1, 2, 3})
			if left(videoPES(first-pcrHz, other)) || !left(soundOf(first-pcrHz, 3, 2, 0)) || !left(rest) {
				t.Fatal("what comes before the keyframe is not the sound alone")
			}
			keyframe := videoPES(tc.first, idr)
			if tc.first < 0 {
				keyframe = tsPacket(testVideoPID, true, nil, append([]byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0, 0}, idr...))
			}
			if left(keyframe) || left(tc.sound) != tc.early || left(rest) != tc.early {
				t.Fatalf("early is not %v", tc.early)
			}
			if left(soundOf((tc.first+tc.next)%pcrWrap, 3, 2, 0)) || left(rest) {
				t.Error("sound that belongs to the picture is left out")
			}
			if tc.silent != (len(silence) == 188) {
				t.Fatalf("%d bytes of silence", len(silence))
			}
			if tc.silent {
				sent := silences{t: t}
				sent.took(silence)
				if sent.from[0] != float64(tc.first)/pcrHz {
					t.Errorf("silence at %.2f s, and the picture is at %.2f", sent.from[0], float64(tc.first)/pcrHz)
				}
				// FFmpeg closes no hole of less than a tenth of a second.
				if hole := float64(tc.next)/pcrHz - sent.each; hole < 0.1 {
					t.Errorf("a hole of %.3f s is left behind the silence", hole)
				}
			}
			// The clock comes round to it after a day.
			if tc.first >= 0 && left(soundOf(tc.first+pcrWrap-pcrHz, 3, 2, 0)) {
				t.Error("sound that is earlier by the clock is left out in the run")
			}
		})
	}
}

// Where nothing says that the sound is early, it is not left out for good: not when
// no picture is a keyframe to the watcher, nor when no sound has a time.
func TestSoundIsNotLeftOutForGood(t *testing.T) {
	for _, tc := range []struct {
		name     string
		keyframe bool
		sound    func(at int64) []byte
		until    float64 // when sound is passed on, in seconds
	}{
		{"no keyframe is seen", false, func(at int64) []byte { return soundOf(at, 3, 2, 0) }, 8},
		{"no sound has a time", true, func(int64) []byte { return adtsPES(1, 3, 2) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTSWatcher()
			w.checkCopy, w.fillSound, w.skipSound = true, true, true
			w.inspect(append(patPacket(), pmtPacket(h264Program())...))
			for i := range int64(300) {
				at := 900_000 + i*tick
				w.inspect(slices.Concat(pcrPacket(at, false), videoPES(at, h264AccessUnit(spsFrames, tc.keyframe && i == 0, false))))
				ev, _ := w.inspect(tc.sound(at))
				switch passed := float64(i) / 10; {
				case ev == tsSoundLeftOut:
					w.pass()
				case ev != tsNothing:
					t.Fatalf("event %d", ev)
				case math.Abs(passed-tc.until) > 0.11:
					t.Fatalf("sound is passed on after %.1f s, want %.1f", passed, tc.until)
				default:
					return
				}
			}
			t.Error("no sound is passed on in half a minute")
		})
	}
}

// Only a copy of H.264 whose sound is made anew leaves out what is before its picture.
// Where the sound begins later, silence goes ahead of it in all but the H.265 output.
func TestEachOutputBeginsItsSoundInItsOwnWay(t *testing.T) {
	const clock = 900_000
	for _, tc := range []struct {
		name         string
		plan         livetv.RenditionPlan
		left, filled bool
	}{
		{"H.264 copied", livetv.RenditionPlan{VideoCodec: codecH264, VideoCopy: true, AudioCodec: "aac"}, true, true},
		{"with its sound", livetv.RenditionPlan{VideoCodec: codecH264, VideoCopy: true, AudioCodec: "aac", AudioCopy: true}, false, true},
		{"H.265 copied", livetv.RenditionPlan{VideoCodec: codecHEVC, VideoCopy: true, AudioCodec: "aac"}, false, false},
		{"converted", livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: "aac"}, false, true},
	} {
		first := func(sound int64, before ...[]byte) tsEvent {
			w := (&rendition{req: livetv.PackageRequest{Plan: tc.plan}}).watcher()
			w.inspect(slices.Concat(patPacket(), pmtPacket(h264Program()), pcrPacket(clock, false), slices.Concat(before...)))
			ev, _ := w.inspect(soundOf(sound, 3, 2, 0))
			return ev
		}
		if ev := first(clock); (ev == tsSoundLeftOut) != tc.left || !tc.left && ev != tsNothing {
			t.Errorf("%s, sound before the picture: event %d", tc.name, ev)
		}
		keyframe := videoPES(clock, h264AccessUnit(spsFrames, true, false))
		if ev := first(clock+pcrHz/3, keyframe); (ev == tsSoundGone) != tc.filled || !tc.filled && ev != tsNothing {
			t.Errorf("%s, sound after the picture: event %d", tc.name, ev)
		}
	}
}

// The packet a discontinuity stops at is read whole when the epoch goes on
// through it: a change it carries is not missed.
func TestAPacketPassedOnAtADiscontinuityIsStillRead(t *testing.T) {
	w := newTSWatcher()
	w.checkCopy = true
	w.inspect(slices.Concat(patPacket(), pmtPacket(h264Program()), pcrPacket(pcrHz, false),
		videoPES(pcrHz, h264AccessUnit(spsFrames, true, false))))
	// The flag and the clock in the adaptation field, and a picture whose
	// sequence parameters can code fields in the payload, as a splice's
	// first packet carries them.
	af := pcrPacket(pcrHz+pcrHz/10, true)[5 : 5+7]
	pes := []byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0, 0}
	spliced := tsPacket(testVideoPID, true, af, append(pes, h264AccessUnit(spsFields, true, false)...))
	if ev, _ := w.inspect(spliced); ev != tsDiscontinuity {
		t.Fatalf("event %d", ev)
	}
	w.pass()
	w.inspect(videoPES(2*pcrHz, h264AccessUnit(spsFrames, false, false)))
	if w.copyUnsafe != "video that can code fields" {
		t.Fatalf("copy unsafe %q", w.copyUnsafe)
	}
}

// A keyframe with no presentation time breaks the chain of gaps: the next
// is not measured from the one before it.
func TestAKeyframeWithNoTimeIsNotBridged(t *testing.T) {
	w := newTSWatcher()
	w.checkCopy = true
	idr, other := h264AccessUnit(spsFrames, true, false), h264AccessUnit(spsFrames, false, false)
	untimed := tsPacket(testVideoPID, true, nil, append([]byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0, 0}, idr...))
	w.inspect(slices.Concat(patPacket(), pmtPacket(h264Program()), pcrPacket(pcrHz, false),
		videoPES(pcrHz, idr), videoPES(2*pcrHz, other), untimed, videoPES(4*pcrHz, other), videoPES(5*pcrHz, idr), videoPES(6*pcrHz, other)))
	if got := w.takeKeyframeGaps(); len(got) != 0 {
		t.Fatalf("gaps %v", got)
	}
}

// A copy starts its new epoch at a flagged packet even when the clock
// sample comes later: that packet may hold the splice's first picture.
func TestACopyStopsAtAFlagWithNoClock(t *testing.T) {
	w := newTSWatcher()
	w.checkCopy = true
	w.inspect(slices.Concat(patPacket(), pmtPacket(h264Program()), pcrPacket(pcrHz, false)))
	flagOnly := tsPacket(testVideoPID, false, []byte{0x80}, nil)
	ev, off := w.inspect(slices.Concat(tsPacket(testVideoPID, false, nil, nil), flagOnly, pcrPacket(pcrHz+pcrHz/10, false)))
	if ev != tsDiscontinuity || off != 188 {
		t.Fatalf("event %d at byte %d, want a discontinuity at the flagged packet", ev, off)
	}
}
