package hls

import (
	"bytes"
	"cmp"
	"slices"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// The packager reads the packets it passes to FFmpeg, enough to see what
// FFmpeg would splice without telling anyone: a jump of the program clock
// (an upstream that was redialed, a playout that restarted), a program map
// whose mapped video or audio changed (a codec or a track), and, for a copy,
// video that cannot be passed through as it is.

const (
	tsSync  = 0x47
	pcrHz   = 90_000
	pcrWrap = int64(1) << 33
	// A program clock that moves more than this between two of its samples,
	// or back by more than pcrBackTolerance, is a discontinuity. The standard
	// has a sample at least every 100 ms; streams seen in the wild sent them
	// every 33 to 67 ms, and the sparsest every 0.45 to 0.73 s. A second is
	// past all of them, and short enough that a jump ahead FFmpeg leaves
	// unfilled is seen (ridesThrough).
	pcrJumpMax       = pcrHz
	pcrBackTolerance = pcrHz / 2
	// noProgramBytes is how much of a stream may pass without a program map
	// before it is judged not to be a transport stream FFmpeg can read.
	noProgramBytes = 16 << 20
	// badSyncRun is how many packets in a row without a sync byte make the
	// input not a transport stream.
	badSyncRun = 64
)

// tsEvent is what the watcher found in a block.
type tsEvent uint8

const (
	tsNothing tsEvent = iota
	// tsDiscontinuity: the program clock jumped or was flagged
	// discontinuous.
	tsDiscontinuity
	// tsProgramChanged: the program map lists another mapped video or
	// audio stream.
	tsProgramChanged
	// tsNotTransportStream: no sync, or no program map, for too long.
	tsNotTransportStream
	// tsCopyUnsafe: video a copy was planned for cannot be passed through
	// (copyUnsafe says why).
	tsCopyUnsafe
	// tsAudioChanged: audio a copy was planned for is not, or is no longer,
	// what a copy may pass (audioSeen says what it is).
	tsAudioChanged
	// tsPictureChanged: the video's sequence parameters name another picture
	// size in a copy, or another dynamic range.
	tsPictureChanged
	// tsSetsChanged: a copy that keeps its parameter sets apart from its
	// pictures met one it does not have.
	tsSetsChanged
	// tsSoundGone: the source sends no sound, or none yet, and silence should take
	// its place before this packet (silence).
	tsSoundGone
	// tsSoundLeftOut: a packet of sound is not to be sent. Silence took its place, or
	// it is from before the run's first picture (skipSound).
	tsSoundLeftOut
	// tsSoundReturned: a run can't go on with this sound. It was gone for so long that
	// FFmpeg would take its return for a jump of the clock, and put it where it
	// stopped, and silence can't take its place. Or silence did, by another clock
	// than the sound is back with (late), or of a kind we guessed (beginsLate).
	tsSoundReturned
	// tsPicturesLost: packets of the video are missing. A source that was dialed
	// again within a second shows in nothing else.
	tsPicturesLost
)

// soundGoneMax is how long a sound may be gone, by the program clock, for FFmpeg
// to see a hole in it: a second less than dtsDeltaThreshold, since sound is sent
// up to that much behind its time or ahead.
const soundGoneMax = (dtsDeltaThreshold - 1) * pcrHz

// adtsFacts are what an ADTS header says of the audio.
type adtsFacts struct {
	profile        string
	rate, channels int
}

// tsWatcher follows one input's program tables and clock, and, when
// checkCopy is set, its H.264 or H.265 video.
type tsWatcher struct {
	tables   mpegts.Tables
	captions mpegts.CaptionReader
	current  mpegts.Program
	baseline bool // a program map has been read
	lastPCR  int64
	// carried is the clock sample before a seam the epoch before flagged
	// with no sample of its own, -1 when none: the first sample here is
	// measured against it and told to onSeam, so the seam's jump is known.
	carried int64
	onSeam  func(clockJump)
	flagged bool      // a discontinuity flag waits for its clock sample
	jump    clockJump // the last tsDiscontinuity's
	// steadySamples counts clock samples that were no discontinuity.
	steadySamples int
	stopped       stoppedPacket
	seen          int64 // bytes inspected
	badRun        int

	pictures   int // pictures begun, of any codec
	checkCopy  bool
	video      videoWatch
	copyUnsafe string

	// checkAudio watches the first audio stream's ADTS headers, for a plan
	// that copies the audio.
	checkAudio bool
	audioSeen  adtsFacts
	audioFirst adtsFacts // the first header of the epoch
	audioKnown bool

	// fillSound looks for tsSoundGone, and leaveOut is set while the packets of a
	// sound are left out (tsSoundLeftOut).
	fillSound bool
	sound     soundGap
	leaveOut  bool

	// skipSound leaves out the sound from before the run's first picture. FFmpeg
	// begins an H.264 copy at the first keyframe, but passes on the sound before
	// it. hls.js takes the first sample of a segment, sound or picture, for its
	// beginning. The picture was then off by as much, and stayed so.
	// firstPicture is the time of that keyframe, -1 until it comes.
	skipSound    bool
	firstPicture int64
	// skipUntil is the clock up to which sound is left out where nothing says yet
	// that it is early, -1 before the first.
	skipUntil int64

	// soundBegins is set for a packet of sound with a hole before it that FFmpeg
	// fills only behind a frame of silence, which goes ahead: the first of another
	// kind, and with fillStart the first of a run that is later than the picture.
	// hls.js loads nothing after a segment without sound, and AVPlayer has the
	// picture stand for as long as there is none.
	fillStart   bool
	soundBegins bool

	// checkSound looks for tsSoundReturned. lastSound is the clock when a packet
	// of sound last began, -1 before the first.
	checkSound bool
	lastSound  int64

	// checkPictures looks for tsPicturesLost. counter is the video's last
	// continuity counter, -1 before the first.
	checkPictures bool
	counter       int
}

// adtsProfiles and adtsRates read an ADTS header's profile and sampling
// frequency index, as ingest reads them.
var (
	adtsProfiles = [4]string{"main", livetv.AudioProfileLC, "ssr", "ltp"}
	adtsRates    = [13]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}
)

// copyable reports audio a copy may pass: AAC-LC, mono or stereo, at a rate
// HE-AAC's core does not use (the planner's rule).
func (f adtsFacts) copyable() bool {
	return f.profile == livetv.AudioProfileLC && f.rate >= minCoreCopyRate && f.channels >= 1 && f.channels <= 2
}

// audioUnit reads the ADTS header at the start of an audio PES packet: the
// first of an epoch is the baseline, and audio a copy may not pass, or a
// header that differs from the first (a rate or a layout that changed
// mid-stream), ends the copy.
func (w *tsWatcher) audioUnit(data []byte) tsEvent {
	facts, ok := readADTS(data)
	if !ok {
		return tsNothing
	}
	if !w.audioKnown {
		w.audioFirst, w.audioKnown = facts, true
	}
	if !facts.copyable() || facts != w.audioFirst {
		w.audioSeen = facts
		return tsAudioChanged
	}
	return tsNothing
}

// readADTS reads the ADTS header at the start of an audio PES packet.
func readADTS(pes []byte) (facts adtsFacts, ok bool) {
	if len(pes) < 9 || pes[0] != 0 || pes[1] != 0 || pes[2] != 1 {
		return facts, false
	}
	es := pes[min(9+int(pes[8]), len(pes)):]
	if len(es) < 4 || es[0] != 0xFF || es[1]&0xF6 != 0xF0 {
		return facts, false
	}
	index := int(es[2]>>2) & 0xF
	if index >= len(adtsRates) {
		return facts, false
	}
	return adtsFacts{profile: adtsProfiles[es[2]>>6], rate: adtsRates[index], channels: int(es[2]&1)<<2 | int(es[3]>>6)}, true
}

func newTSWatcher() *tsWatcher {
	return &tsWatcher{lastPCR: -1, carried: -1, lastSound: -1, counter: -1, video: newVideoWatch(""), sound: newSoundGap(0, 0, false, 0), firstPicture: -1, skipUntil: -1}
}

// inspect reads a block of whole packets. It stops at the first packet
// with an event and returns the event and that packet's offset; the
// packets from offset on have not been passed on. For tsProgramChanged the
// packet at offset completed the new map, which tables.Head now holds.
func (w *tsWatcher) inspect(block []byte) (tsEvent, int) {
	for off := 0; off+188 <= len(block); off += 188 {
		pkt := block[off : off+188]
		if ev := w.packet(pkt); ev != tsNothing {
			return ev, off
		}
		w.seen += 188
	}
	if !w.baseline && w.seen > noProgramBytes {
		return tsNotTransportStream, len(block)
	}
	return tsNothing, len(block)
}

func (w *tsWatcher) packet(pkt []byte) tsEvent {
	if pkt[0] != tsSync {
		w.badRun++
		if w.badRun >= badSyncRun {
			return tsNotTransportStream
		}
		return tsNothing
	}
	w.badRun = 0
	pusi := pkt[1]&0x40 != 0
	pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
	lost := w.checkPictures && w.baseline && pid == w.current.Video.PID && w.missing(pkt)
	payload, ev := w.adaptation(pkt, pid)
	if lost && ev == tsNothing && (!pusi || !startsGroup(w.current.Video.Codec, pkt[payload:])) {
		ev = tsPicturesLost
	}
	if ev == tsNothing && w.fillSound && w.baseline && pid == w.current.Audio.PID {
		ev = w.beforeSound(pusi, pkt[payload:])
	}
	if ev == tsNothing && w.fillSound && w.sound.due(w.lastPCR) {
		ev = tsSoundGone
	}
	if ev != tsNothing {
		// Its payload is read if the packet is passed on (pass).
		w.stopped = stoppedPacket{pkt: pkt, pid: pid, pusi: pusi, payload: payload}
		return ev
	}
	return w.payload(pkt, pid, pusi, payload)
}

// beforeSound takes a packet of sound that is not read yet. It may not be sent, or
// only behind silence, or only to another run.
func (w *tsWatcher) beforeSound(pusi bool, payload []byte) tsEvent {
	late, astray, unlike := false, false, false
	if pusi {
		if w.skipSound = w.skipSound && w.soundEarly(payload); !w.skipSound {
			late, astray = w.sound.late(payload, w.lastPCR)
		}
		w.leaveOut, w.soundBegins = w.skipSound || late, false
		if !w.leaveOut {
			w.soundBegins, unlike = w.sound.beginsLate(payload, w.fillStart)
		}
	}
	switch {
	case w.leaveOut:
		return tsSoundLeftOut
	case astray && w.checkCopy, unlike:
		return tsSoundReturned
	case w.soundBegins:
		return tsSoundGone
	}
	return tsNothing
}

// soundEarly takes the first packet of a PES packet of sound, and reports that it is
// from before the run's first picture. A sound that is further behind than FFmpeg
// takes for a gap has a clock of its own. One without a time is left out too, since
// FFmpeg can only guess where it belongs, but for a second at most: one with a time
// comes within that. And if we know no picture for a keyframe, sound is passed on
// after about as long as FFmpeg waits for it.
func (w *tsWatcher) soundEarly(pes []byte) bool {
	pts := mpegts.PESTime(pes)
	if pts >= 0 && w.firstPicture >= 0 {
		early := clockDelta(pts, w.firstPicture)
		return early > 0 && early < dtsDeltaThreshold*pcrHz
	}
	if w.lastPCR < 0 {
		return w.firstPicture < 0
	}
	if w.skipUntil < 0 {
		w.skipUntil = (w.lastPCR + soundWait) % pcrWrap
	}
	return clockDelta(w.lastPCR, w.skipUntil) > 0
}

// missing takes a packet of the video, and reports that some before it are
// missing: each with a payload counts one on, up to 15. One can be sent twice, and
// a flagged discontinuity begins to count anew.
func (w *tsWatcher) missing(pkt []byte) bool {
	const hasPayload, hasAdaptation = 0x10, 0x20
	if pkt[3]&hasPayload == 0 {
		return false
	}
	last, now := w.counter, int(pkt[3]&0xF)
	w.counter = now
	flagged := pkt[3]&hasAdaptation != 0 && pkt[4] > 0 && pkt[5]&0x80 != 0
	return last >= 0 && now != last && now != (last+1)&0xF && !flagged
}

// startsGroup reports a PES packet of a codec that begins with a picture a player
// can begin at. A source put together from segments can count anew at each, and
// nothing is missing.
func startsGroup(codec string, payload []byte) bool {
	for i := 0; i+3 < len(payload); i++ {
		if payload[i] != 0 || payload[i+1] != 0 || payload[i+2] != 1 {
			continue
		}
		if payload[i+3]&0x80 != 0 {
			continue // the PES header's own start code, no unit
		}
		if codec == codecHEVC {
			switch unit := mpegts.HEVCUnitType(payload[i+3]); {
			case mpegts.HEVCIsIRAP(unit) || unit >= mpegts.HEVCVPS && unit <= mpegts.HEVCPPS:
				return true
			case unit < mpegts.HEVCVPS:
				return false // another picture
			}
			continue
		}
		switch payload[i+3] & 0x1F {
		case 5, 7, 8: // an IDR slice, or the parameter sets before one
			return true
		case 1, 2, 3, 4:
			return false // another picture
		}
	}
	return false
}

// stoppedPacket is the packet inspect stopped at for its adaptation field,
// whose payload is not read yet.
type stoppedPacket struct {
	pkt     []byte
	pid     uint16
	pusi    bool
	payload int
}

// payload reads a packet's payload: the program tables, and a copy's video.
func (w *tsWatcher) payload(pkt []byte, pid uint16, pusi bool, payload int) tsEvent {
	if payload >= 188 {
		return tsNothing
	}
	if w.tables.Read(pid, pusi, pkt, pkt[payload:]) {
		prog := w.tables.Current
		if prog.Number == 0 {
			return tsNothing
		}
		changed := w.baseline && !prog.SameStreams(w.current)
		if !w.baseline {
			w.sound.stream(prog.Audio)
		}
		w.current, w.baseline = prog, true
		w.video.hevc = prog.Video.Codec == codecHEVC
		if changed {
			w.lastPCR, w.flagged = -1, false
			w.video = newVideoWatch(prog.Video.Codec)
			w.audioKnown, w.lastSound, w.counter = false, -1, -1
			return tsProgramChanged
		}
		return tsNothing
	}
	if w.current.Video.PID == pid {
		noPicture := w.skipSound && w.firstPicture < 0
		ev, pts := w.videoPayload(pusi, pkt[payload:]), int64(-1)
		switch {
		case noPicture && w.video.sawIDR:
			pts = w.video.pts
			w.firstPicture, w.skipSound = pts, pts >= 0
			if w.lastPCR >= 0 {
				w.skipUntil = (w.lastPCR + pcrHz) % pcrWrap
			}
		case !noPicture && pusi:
			pts = mpegts.PESTime(pkt[payload:])
		}
		w.sound.picture(pts, w.lastPCR)
		return ev
	}
	audio := w.current.Audio
	if audio.PID != pid {
		return tsNothing
	}
	if pusi {
		last := w.lastSound
		w.lastSound = w.lastPCR
		if w.checkSound && !w.sound.silent && last >= 0 && w.lastPCR >= 0 && clockDelta(last, w.lastPCR) > soundGoneMax {
			return tsSoundReturned
		}
	}
	w.sound.counter = pkt[3] & 0xF
	if w.leaveOut {
		return tsNothing
	}
	w.sound.keep(pkt[payload:], pusi)
	if !pusi {
		return tsNothing
	}
	w.sound.sound(pkt[payload:], w.lastPCR)
	if w.checkAudio && audio.Type == mpegts.ADTS {
		return w.audioUnit(pkt[payload:])
	}
	return tsNothing
}

// videoPayload follows captions on every plan, checks the sequence and
// keyframes on a copy, and the dynamic range of all H.265, which a
// conversion is tone mapped for.
func (w *tsWatcher) videoPayload(pusi bool, payload []byte) tsEvent {
	if pusi {
		w.pictures++
	}
	data := payload
	if pusi && len(data) >= 9 {
		data = data[min(9+int(data[8]), len(data)):]
	}
	w.captions.Push(data)
	codec := w.current.Video.Codec
	if codec != codecHEVC && (codec != codecH264 || !w.checkCopy) {
		return tsNothing
	}
	reason := w.video.payload(pusi, payload)
	if !w.checkCopy && reason != reasonRange {
		return tsNothing
	}
	switch reason {
	case "":
		return tsNothing
	case reasonSize, reasonRange:
		return tsPictureChanged
	case reasonSets:
		return tsSetsChanged
	default:
		w.copyUnsafe = reason
		return tsCopyUnsafe
	}
}

// adaptation reads a packet's adaptation field: the clock, on the clock's
// stream. It returns where the payload starts, 188 for none.
func (w *tsWatcher) adaptation(pkt []byte, pid uint16) (int, tsEvent) {
	afc := pkt[3] >> 4 & 0x3
	if afc&0x2 == 0 {
		if afc&0x1 == 0 {
			return 188, tsNothing
		}
		return 4, tsNothing
	}
	afLen := int(pkt[4])
	if afLen > 183 {
		return 188, tsNothing
	}
	payload := 5 + afLen
	if afc&0x1 == 0 {
		payload = 188
	}
	if afLen == 0 || !w.baseline || pid != w.current.PCRPID {
		return payload, tsNothing
	}
	return payload, w.clock(pkt[5 : 5+afLen])
}

// clockJump is a discontinuity the watcher found: how far the program clock
// moved from its sample before, and whether the stream flagged it.
type clockJump struct {
	seconds float64
	flagged bool
	// from and to are the clock samples either side of it, -1 when not
	// read: a flag with no clock sample has neither.
	from, to int64
}

// clock reads an adaptation field's discontinuity flag and program clock.
// A flag is judged with the clock sample it comes with, or the next: what
// the clock did says whether anything was spliced.
func (w *tsWatcher) clock(af []byte) tsEvent {
	flags := af[0]
	hasPCR := flags&0x10 != 0 && len(af) >= 7
	if flags&0x80 != 0 && w.lastPCR >= 0 {
		if w.checkCopy && !hasPCR {
			// A copy starts a new epoch at any discontinuity, and at this
			// packet, which may hold the splice's first picture: its clock
			// sample is not waited for.
			// The sample before the seam is kept (from): the next epoch
			// measures its first sample against it.
			w.jump = clockJump{flagged: true, from: w.lastPCR, to: -1}
			w.lastPCR, w.flagged = -1, false
			w.video.lastKey = -1
			return tsDiscontinuity
		}
		w.flagged = true
	}
	if !hasPCR {
		return tsNothing
	}
	pcr := int64(af[1])<<25 | int64(af[2])<<17 | int64(af[3])<<9 | int64(af[4])<<1 | int64(af[5])>>7
	last, flagged := w.lastPCR, w.flagged
	w.lastPCR, w.flagged = pcr, false
	if last < 0 {
		if w.carried >= 0 && w.onSeam != nil {
			w.onSeam(clockJump{seconds: float64(clockDelta(w.carried, pcr)) / pcrHz, flagged: true, from: w.carried, to: pcr})
		}
		w.carried = -1
		return tsNothing
	}
	delta := clockDelta(last, pcr)
	if !flagged && delta <= pcrJumpMax && delta >= -pcrBackTolerance {
		w.steadySamples++
		return tsNothing
	}
	w.jump = clockJump{seconds: float64(delta) / pcrHz, flagged: flagged, from: last, to: pcr}
	// Keyframe gaps are not measured across it.
	w.video.lastKey = -1
	w.sound.begin(w.sound.gone(last))
	return tsDiscontinuity
}

// clockDelta is how far the clock moved from last to pcr, in ticks: back
// when negative, across the clock's wrap.
func clockDelta(last, pcr int64) int64 {
	delta := (pcr - last + pcrWrap) % pcrWrap
	if delta > pcrWrap/2 {
		delta -= pcrWrap // it went back
	}
	return delta
}

// silence is what takes the sound's place before the packet inspect stopped at for
// tsSoundGone.
func (w *tsWatcher) silence() (packets []byte) {
	if w.soundBegins {
		w.soundBegins = false
		packets = w.sound.like.packets(w.current.Audio.PID, w.sound.counter, (w.sound.pts+w.sound.length)%pcrWrap, 1)
	}
	for w.sound.due(w.lastPCR) {
		packets = append(packets, w.sound.silence(w.current.Audio.PID)...)
	}
	return packets
}

// pass lets the packet inspect stopped at go on, as when the epoch rides through
// a discontinuity: its payload is read now, and what that finds is returned, so a
// change it carries is not missed. The caller inspects what follows it.
func (w *tsWatcher) pass() tsEvent {
	w.seen += 188
	p := w.stopped
	w.stopped = stoppedPacket{}
	if p.pkt == nil {
		return tsNothing
	}
	return w.payload(p.pkt, p.pid, p.pusi, p.payload)
}

// takeKeyframeGaps returns the gaps between keyframes measured since the
// last call.
func (w *tsWatcher) takeKeyframeGaps() []float64 {
	gaps := w.video.gaps
	w.video.gaps = nil
	return gaps
}

// What videoWatch finds a copy cannot pass, in its errors' words.
const (
	reasonOpenGOP = "open groups of pictures"
	reasonFields  = "video that can code fields"
	reasonFormat  = "video of a sample format players do not take"
	reasonSize    = "the picture size changed"
	reasonRange   = "the dynamic range changed"
	reasonSets    = "the parameter sets changed"
)

// videoWatch reads the NAL units of an H.264 or H.265 stream, as far as it
// takes to know whether the stream can be passed through as it is: frames of
// a sample format players take, never fields, and random access where a
// player can begin. In H.264 that is an IDR picture, so its groups of
// pictures must be closed. In H.265 it is any random access picture: the
// standard has a decoder drop the pictures before it that refer back. An
// H.265 copy also carries its parameter sets once, ahead of the pictures, so
// a new one is told. It looks at each unit's header, at parameter sets and at
// SEI recovery points, nothing else.
type videoWatch struct {
	hevc bool
	// gather only keeps the parameter sets and judges nothing (keyGate).
	gather bool
	// sets are the parameter sets of an H.265 copy, and settled whether its
	// first random access picture has come, which brought the last of them.
	sets    [][]byte
	settled bool
	// newSets is set once a set came late, until the next random access
	// picture. coded is the dynamic range the last sequence parameter set
	// names, nil before the first, and preferred what an SEI message since
	// says to take in its place, nil for none.
	newSets          bool
	coded, preferred *string
	inPES            bool
	skip             int    // PES header bytes still to skip
	zeros            int    // zero bytes just seen
	nal              int    // type of the unit being read, -1 for none
	unit             []byte // its bytes, for the types read
	sawIDR           bool   // in the access unit being read
	sawRecv          bool   // an SEI recovery point in it
	// sawPicture is set once a unit of an H.265 picture was seen.
	sawPicture bool
	picture    livetv.StreamInfo // the planned picture, updated on a new SPS
	header     []byte            // PES header prefix; the fixed part can straddle packets
	// pts is the presentation time of the access unit being read, and
	// lastKey the last IDR picture's (-1 for none); gaps are the gaps
	// between IDR pictures, in seconds, not yet taken.
	pts, lastKey int64
	gaps         []float64
}

func newVideoWatch(codec string) videoWatch {
	return videoWatch{hevc: codec == codecHEVC, pts: -1, lastKey: -1}
}

// maxKeyframeGap is the longest gap between keyframes that is measured:
// longer is a stream that stopped, not one that is spaced so.
const maxKeyframeGap = 30 * pcrHz

// maxUnit bounds what is kept of an H.264 sequence parameter set or SEI, and
// maxHEVCUnit of an H.265 one.
const (
	maxUnit     = 512
	maxHEVCUnit = 4096
	// maxHEVCSets bounds the parameter sets of one copy.
	maxHEVCSets = 64
)

// kept is how much of the unit being read is kept: 0 for one that is not
// looked at.
func (h *videoWatch) kept() int {
	switch {
	case h.hevc && (h.nal >= mpegts.HEVCVPS && h.nal <= mpegts.HEVCPPS || h.nal == mpegts.HEVCPrefixSEI):
		return maxHEVCUnit
	case !h.hevc && (h.nal == 7 || h.nal == 6):
		return maxUnit
	}
	return 0
}

// payload takes one packet's payload of the video stream, and returns why
// the stream cannot be copied, or "".
func (h *videoWatch) payload(pusi bool, data []byte) string {
	if pusi {
		// A new PES packet is a new access unit in a broadcast stream.
		if reason := h.endUnit(); reason != "" {
			return reason
		}
		if reason := h.endAccessUnit(); reason != "" {
			return reason
		}
		h.inPES, h.pts, h.header = true, -1, h.header[:0]
		h.zeros, h.nal = 0, -1
	}
	if !h.inPES {
		return ""
	}
	if len(h.header) < 9 {
		n := min(9-len(h.header), len(data))
		h.header, data = append(h.header, data[:n]...), data[n:]
		if len(h.header) < 9 {
			return ""
		}
		if h.header[0] != 0 || h.header[1] != 0 || h.header[2] != 1 {
			h.inPES = false
			return ""
		}
		h.skip = int(h.header[8])
	}
	if h.header[7]&0x80 != 0 && h.header[8] >= 5 && len(h.header) < 14 {
		n := min(14-len(h.header), len(data))
		h.header, data = append(h.header, data[:n]...), data[n:]
		h.skip -= n
		if len(h.header) < 14 {
			return ""
		}
		h.pts = mpegts.PESTime(h.header)
	}
	for _, b := range data {
		if h.skip > 0 {
			h.skip--
			continue
		}
		if len(h.unit) < h.kept() {
			h.unit = append(h.unit, b)
		}
		switch {
		case b == 0:
			h.zeros++
			continue
		case b == 1 && h.zeros >= 2:
			// A start code: what was read is a whole unit, less the zeros
			// of this code.
			if h.kept() > 0 {
				h.unit = h.unit[:max(0, len(h.unit)-min(h.zeros, 3)-1)]
			}
			if reason := h.endUnit(); reason != "" {
				return reason
			}
			h.nal = -2 // the next byte is a unit header
			h.zeros = 0
			continue
		}
		h.zeros = 0
		if h.nal == -2 {
			if b&0x80 != 0 {
				h.nal = -1 // forbidden bit: not a unit header
				continue
			}
			h.nal = int(b & 0x1F)
			if h.hevc {
				h.nal = mpegts.HEVCUnitType(b)
				h.sawPicture = h.sawPicture || h.nal < mpegts.HEVCVPS
			}
			h.unit = h.unit[:0]
			if h.keyframe() && !h.sawIDR {
				h.sawIDR = true
				h.timeKeyframe()
				if reason := h.beginHEVCGroup(); reason != "" {
					return reason
				}
			}
		}
	}
	return ""
}

// keyframe reports that the unit begun is a picture a player can begin at.
func (h *videoWatch) keyframe() bool {
	if h.hevc {
		return mpegts.HEVCIsIRAP(h.nal)
	}
	return h.nal == 5
}

// timeKeyframe takes the gap from the last IDR picture to this one, as
// soon as its first unit starts: FFmpeg can have the whole picture, and cut
// a segment at it, before the next access unit begins.
func (h *videoWatch) timeKeyframe() {
	if h.pts < 0 {
		// No time to measure from: the next keyframe starts afresh.
		h.lastKey = -1
		return
	}
	if h.lastKey >= 0 {
		if gap := (h.pts - h.lastKey + pcrWrap) % pcrWrap; gap > 0 && gap <= maxKeyframeGap {
			h.gaps = append(h.gaps, float64(gap)/pcrHz)
		}
	}
	h.lastKey = h.pts
}

// endUnit checks the unit just read.
func (h *videoWatch) endUnit() string {
	defer func() { h.nal, h.unit = -1, h.unit[:0] }()
	if h.hevc {
		return h.endHEVCUnit()
	}
	switch h.nal {
	case 7:
		var picture livetv.StreamInfo
		if mpegts.ParseSPS(h.unit, &picture) != nil {
			// A copy must never pass an unverified new format.
			return reasonFormat
		}
		previous := h.picture
		h.picture = picture
		switch {
		case picture.BitDepth != 8 || picture.Chroma != livetv.Chroma420:
			return reasonFormat
		case picture.Interlaced:
			return reasonFields
		case picture.Width > maxWidth || picture.Height > maxHeight ||
			(previous.Width > 0 && (picture.Width != previous.Width || picture.Height != previous.Height)):
			return reasonSize
		}
	case 6:
		if mpegts.SEIHasRecoveryPoint(mpegts.Unescape(h.unit)) {
			h.sawRecv = true
		}
	}
	return ""
}

// endHEVCUnit keeps the H.265 parameter set just read, and checks it. What
// messages between the sets and their picture can still change waits for the
// picture (beginHEVCGroup).
func (h *videoWatch) endHEVCUnit() string {
	if h.kept() == 0 || len(h.unit) == 0 {
		return ""
	}
	if h.nal == mpegts.HEVCPrefixSEI {
		if preferred, ok := mpegts.HEVCPreferredRange(h.unit[1:]); ok {
			h.preferred = &preferred
		}
		return ""
	}
	set := append([]byte{byte(h.nal)}, h.unit...) //nolint:gosec // a parameter set's type, 32 to 34
	known := slices.ContainsFunc(h.sets, func(held []byte) bool { return bytes.Equal(held, set) })
	late := !known && (h.settled || len(h.sets) >= maxHEVCSets)
	if !known && !late {
		h.sets = append(h.sets, set)
	}
	if h.gather {
		return ""
	}
	h.newSets = h.newSets || late
	if h.nal == mpegts.HEVCSPS {
		if !known {
			// The message speaks for the set before.
			h.preferred = nil
		}
		return h.newHEVCPicture()
	}
	return ""
}

// beginHEVCGroup checks, at the first unit of a random access picture, what
// its parameter sets and messages say together.
func (h *videoWatch) beginHEVCGroup() string {
	if !h.hevc || h.gather {
		return ""
	}
	if now := cmp.Or(h.preferred, h.coded); now != nil && *now != h.picture.DynamicRange {
		h.picture.DynamicRange = *now
		return reasonRange
	}
	if h.newSets {
		h.newSets = false
		return reasonSets
	}
	return ""
}

// newHEVCPicture checks the picture the sequence parameter set just read
// describes, against what a copy may pass and the one before.
func (h *videoWatch) newHEVCPicture() string {
	var picture livetv.StreamInfo
	if _, err := mpegts.ParseHEVCSPS(h.unit[1:], &picture); err != nil {
		return reasonFormat
	}
	previous := h.picture
	h.coded = new(picture.DynamicRange)
	picture.DynamicRange = previous.DynamicRange
	h.picture = picture
	switch {
	case picture.Interlaced:
		return reasonFields
	case !hevcCopyable(picture):
		return reasonFormat
	case previous.Width > 0 && (picture.Width != previous.Width || picture.Height != previous.Height):
		return reasonSize
	}
	return ""
}

// hasSets reports that each kind of H.265 parameter set was seen.
func (h *videoWatch) hasSets() bool {
	kinds := 0
	for _, set := range h.sets {
		kinds |= 1 << (int(set[0]) - mpegts.HEVCVPS)
	}
	return kinds == 0b111
}

// endAccessUnit checks the access unit just read: a random access point
// that is not an IDR picture opens a group of pictures that refers back.
func (h *videoWatch) endAccessUnit() string {
	h.settled = h.settled || h.sawIDR && len(h.sets) > 0
	open := h.sawRecv && !h.sawIDR
	h.sawIDR, h.sawRecv = false, false
	if open {
		return reasonOpenGOP
	}
	return ""
}
