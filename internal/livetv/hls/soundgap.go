package hls

import (
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// A source can stop sending its sound while the picture goes on. FFmpeg can't do
// without: it holds the picture back for up to ten seconds, and what it holds is
// lost if the run ends. It takes a sound that is back after longer for one whose
// clock jumped, and puts it where it stopped. And a run that begins without sound
// fails, or stands until the sound comes. So the packager sends FFmpeg silence in
// its place, of the same kind (silentsound.go). FFmpeg sees a sound that goes on a
// little behind the picture.

const (
	// soundWait is how long FFmpeg is left to wait for a sound. One that is only
	// late, or sent in blocks, comes within it. FFmpeg waits ten seconds at most,
	// counted from the picture, which is sent up to two seconds ahead of its time.
	soundWait = 8 * pcrHz
	// soundWaitMin is what a run waits for that begins when the sound was gone
	// already. A picture can be sent up to so much ahead of its sound.
	soundWaitMin = 2 * pcrHz
	// strayTimes is how many packets of sound in a row have to agree on times that
	// can't be, for the sound to have another clock. Fewer are damaged.
	strayTimes = 3
	// soundSpacing is the most that lies between two packets of a sound. The
	// standard has 0.7 seconds.
	soundSpacing = 3 * pcrHz
	// copyNeedsSound is how long a run that copies its sound can wait for the
	// first. FFmpeg looks for one second, and fails if it found none. The sound may
	// only be a little late, so what it is sent then is for a time firstSilence
	// before the picture, where no sound can be.
	copyNeedsSound = pcrHz / 2
	firstSilence   = 3 * pcrHz / 2
	// silenceApart is what lies between silence and the sound that goes on after it.
	// FFmpeg fills that much. It leaves out a smaller hole, and all later sound is
	// early by it.
	silenceApart = pcrHz / 10
	// soundTail is how much of a sound's end is kept, for four frames of any kind.
	soundTail = 4 * 4096
)

// soundGap follows where a program's sound should be by its clock.
type soundGap struct {
	// kind is that of the sound sent last, or planned for, and like its silence. There
	// is none for some, and nothing is sent in their place.
	kind soundKind
	like silentSound
	none bool
	// says is what the sound that isn't AAC said of its kind so far. When there was none
	// yet, the kind is a guess. tail is its end, and looked is set once it was read (look).
	says   said
	tail   []byte
	looked bool
	// at is the clock when a packet of sound last began, -1 when that is not
	// known, pts its time and length how long it is. Before the first sound of a
	// run they are the first picture's, and silence moves them on.
	at, pts, length int64
	heard           bool
	begun           bool  // the run had sound of this kind, also before a jump of its clock
	copied          bool  // the run copies its sound
	needed          bool  // it does, and has none yet
	silent          bool  // silence was sent since the last sound
	from            int64 // the time of the last sound before that silence
	strays          int   // how many times in a row could not be, and the last of them (astray)
	stray           int64
	wait            int64 // how far silence stays behind the clock
	counter         byte  // the sound's last continuity counter
}

// newSoundGap begins before the first packet of a run, when the sound was gone for
// some time.
func newSoundGap(rate, channels int, copied bool, gone int64) soundGap {
	g := soundGap{copied: copied, needed: copied, kind: soundKind{rate: rate, channels: channels}, none: true}
	g.begin(gone)
	return g
}

// follow takes what the sound of the run before said, which counts until this one has
// some.
func (g *soundGap) follow(before *soundGap) {
	if g.kind.codec = before.kind.codec; before.says == saidKind {
		g.kind = before.kind
	}
	g.says, g.tail, g.looked = before.says, before.tail, before.looked
}

// stream takes what the program's sound is.
func (g *soundGap) stream(audio mpegts.Track) {
	kind, ok := soundOfStream(audio, g.kind.rate, g.kind.channels)
	if kind.codec != g.kind.codec {
		g.says, g.tail = saidNothing, nil
	} else if g.says == saidKind {
		kind = g.kind
	}
	if g.kind, g.none = kind, !ok; ok {
		g.like = kind.silence(!g.begun)
	}
}

// keep takes the payload of a packet of sound that is passed on.
func (g *soundGap) keep(payload []byte, begins bool) {
	if g.none || g.kind.codec == codecAAC {
		return
	}
	if begins && len(payload) >= 9 {
		payload = payload[min(9+int(payload[8]), len(payload)):]
	}
	if len(g.tail)+len(payload) > 2*soundTail {
		g.look() // what goes can be the last that says the kind
		g.tail = append(g.tail[:0], g.tail[len(g.tail)-soundTail:]...)
	}
	g.tail, g.looked = append(g.tail, payload...), false
}

// look reads what the end of the sound says. When that is damaged, what was before it
// counts: a fading signal is just what comes before a hole. Sound that never said its
// kind is taken for one there is no silence for.
func (g *soundGap) look() {
	if g.looked || len(g.tail) == 0 {
		return
	}
	g.looked = true
	switch kind, says := g.kind.last(g.tail); {
	case says == saidKind && kind != g.kind:
		g.kind, g.like, g.says = kind, kind.silence(false), says
	case says != saidNothing:
		g.says = says
	case g.says == saidNothing:
		g.says = saidOther
	}
}

// known finds out what the last sound was, and reports false if there can be no
// silence like it. Silence of a kind we only guess would keep FFmpeg from filling the
// hole before it, which it does by itself if the hole is short. A run that had no sound
// yet has nothing to lose, and a guess will do.
func (g *soundGap) known() bool {
	g.look()
	return !g.none && g.says != saidOther
}

// read takes the kind of a packet of sound, and reports false for one that doesn't
// say.
func (g *soundGap) read(pes []byte) bool {
	kind := g.kind
	ok := kind.read(pes)
	if ok && kind != g.kind {
		g.kind, g.like, g.begun = kind, kind.silence(true), false
	}
	return ok
}

func (g *soundGap) begin(gone int64) {
	g.at, g.length, g.heard, g.silent, g.strays = -1, 0, false, false, 0
	g.wait = min(max(soundWait-gone, soundWaitMin), soundWait)
}

// gone is how long there was no sound, as far as it counts.
func (g *soundGap) gone(clock int64) (gone int64) {
	if !g.heard {
		gone = soundWait - g.wait
	}
	if g.at >= 0 && clock >= 0 {
		gone += max(clockDelta(g.at, clock)-g.length, 0)
	}
	return gone
}

// picture takes the time of a picture, -1 for none. Until a run has sound, it is
// expected from its first picture on.
func (g *soundGap) picture(pts, clock int64) {
	if g.at < 0 && !g.heard && clock >= 0 && pts >= 0 {
		g.at, g.pts = clock, pts
	}
}

// astray takes the time of a packet of sound that can't be, and reports that enough
// of them agree: the sound has another clock now. What is sent after a jump can
// begin before it, for one.
func (g *soundGap) astray(pts int64) bool {
	if after := clockDelta(g.stray, pts); g.strays == 0 || after <= 0 || after > soundSpacing {
		g.strays = 0
	}
	g.strays, g.stray = g.strays+1, pts
	return g.strays >= strayTimes
}

// time is that of a packet of sound, -1 when nothing says it. One without a time, or
// with one that can't be, follows those before it.
func (g *soundGap) time(pes []byte, clock int64) int64 {
	pts := pesTime(pes)
	if !g.heard || g.at < 0 || clock < 0 {
		return pts
	}
	expected := (g.pts + clockDelta(g.at, clock)) % pcrWrap
	off := clockDelta(expected, pts)
	if pts < 0 || max(off, -off) >= dtsDeltaThreshold*pcrHz && !g.astray(pts) {
		return expected
	}
	g.strays = 0
	return pts
}

// late takes the first packet of a PES packet of sound, and reports that it came
// too late: silence was sent for its time. FFmpeg would take it for a clock that
// went back, and move the picture too. No such sound is from before the last one that
// came. If it is, the silence is not where the sound is, and a run can't go on with
// both.
func (g *soundGap) late(pes []byte, clock int64) (late, astray bool) {
	pts := pesTime(pes)
	if !g.silent || pts < 0 || clockDelta(pts, (g.pts+g.length+silenceApart)%pcrWrap) <= 0 {
		return false, false
	}
	if g.heard && clockDelta(pts, g.from) > pcrHz && g.astray(pts) {
		return false, true
	}
	if clock >= 0 {
		g.at = clock // it does come, and needs no more silence
	}
	return true, false
}

// sound takes the first packet of a PES packet of sound.
func (g *soundGap) sound(pes []byte, clock int64) {
	if g.kind.codec == codecAAC {
		g.read(pes)
		if !g.begun && !g.none {
			g.like = g.kind.silence(false) // no longer ahead of the first
		}
	}
	pts := g.time(pes, clock)
	if pts < 0 {
		clock = -1
	} else if length := clockDelta(g.pts, pts); g.heard && !g.silent && length > 0 && length <= soundSpacing {
		g.length = length // as long as the one before it
	}
	g.at, g.pts, g.heard, g.begun, g.needed, g.silent, g.wait = clock, pts, true, true, false, false, soundWait
}

// packetLength is how long the silence in one packet is, by the program's clock.
func (g *soundGap) packetLength() int64 { return g.like.length(g.like.frames()) }

// due reports that the sound is gone, and a packet of silence should take its
// place.
func (g *soundGap) due(clock int64) bool {
	if g.none || g.at < 0 || clock < 0 {
		return false
	}
	gone := clockDelta(g.at, clock)
	return (g.needed && gone >= copyNeedsSound || gone >= g.length+g.wait+g.packetLength()) && g.known()
}

// beginsLate takes the first packet of a PES packet of sound, and reports that there
// is a hole before it, which FFmpeg fills only if some of its kind goes ahead: it
// follows sound of another kind, or, if the start of a run is filled, it is the first.
// Sound that comes after silence of a kind we guessed, and doesn't say its own, is
// unlike it as far as we know, and the hole would stay. A new run begins with it then,
// which guesses no more: it could meet the same sound in the same way, again and again.
func (g *soundGap) beginsLate(pes []byte, fillStart bool) (late, unlike bool) {
	pts := pesTime(pes)
	after := clockDelta((g.pts+g.length)%pcrWrap, pts)
	if pts < 0 || g.at < 0 || after < silenceApart || after >= dtsDeltaThreshold*pcrHz || !g.known() {
		return false, false
	}
	before := g.kind
	if !g.read(pes) {
		if unlike = g.silent && !g.copied && g.says == saidNothing && g.kind.codec != codecAAC; unlike {
			g.says = saidOther
		}
		return false, unlike
	}
	alone := fillStart
	if g.heard || g.silent {
		alone = g.kind != before && !g.copied
	}
	return alone && after >= g.like.length(1)+silenceApart, false
}

// silence is a packet with the silence that is due.
func (g *soundGap) silence(pid uint16) []byte {
	if g.needed {
		g.needed = false
		g.at, g.pts = (g.at+pcrWrap-firstSilence)%pcrWrap, (g.pts+pcrWrap-firstSilence)%pcrWrap
	}
	if !g.silent {
		g.silent, g.from = true, g.pts
	}
	pts := g.pts + g.length
	g.at, g.pts = (g.at+g.packetLength())%pcrWrap, (g.pts+g.packetLength())%pcrWrap
	return g.like.packets(pid, g.counter, pts, g.like.frames())
}

// pesTime is the presentation time in the header of a PES packet, in ticks of the
// program's clock, -1 for none.
func pesTime(pes []byte) int64 {
	if len(pes) < 14 || pes[0] != 0 || pes[1] != 0 || pes[2] != 1 || pes[7]&0x80 == 0 {
		return -1
	}
	ts := pes[9:]
	return int64(ts[0]>>1&0x07)<<30 | int64(ts[1])<<22 | int64(ts[2]>>1)<<15 | int64(ts[3])<<7 | int64(ts[4]>>1)
}
