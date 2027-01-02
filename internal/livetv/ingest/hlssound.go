package ingest

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/url"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// Sound that a master playlist lists apart from the picture.
//
// Everything behind this package reads one transport stream, so the sound is put
// into the picture's segments as they are fetched: each is given the sound that
// is heard while it is shown, and a program map that lists it. The fetcher does
// both, one request at a time, so such a channel is still one stream against its
// source's limit.
//
// The two playlists need not have the same segments, nor number them alike. By
// the HLS specification it is the media that says what belongs together: both
// run on one clock. Sound in a transport stream carries it. Sound in a file of
// bare frames should say in front when it begins, and where it does not, the
// playlists have to tell (place).
//
// A stretch of sound that cannot be had is left out, and the packager fills it
// with silence. After maxSkippedSegments in a row the stream ends, and the feeder
// dials the channel anew. Nothing is passed on before there is sound: a channel
// that began without would be packaged as one that has none.
const (
	// soundSlack is how far the sound may be off a segment's ends without
	// more of it being looked for: a few frames, as encoders cut them.
	soundSlack = 250 * time.Millisecond
	// soundFar is how far apart times are that are not of one clock.
	soundFar = time.Minute
	// maxStraySound is how many segments of sound may turn out to be of
	// another time before the search for a picture's is given up.
	maxStraySound = 3
	// maxSoundBytes bounds the sound fetched for one of the picture's segments:
	// a minute of any that is worth hearing.
	maxSoundBytes = 8 << 20
	// soundPID is the sound's PID, or the next that is free.
	soundPID = 0x1d00
)

// hlsSound reads a channel's sound and puts it into the picture's segments. It is
// the fetcher's alone.
type hlsSound struct {
	hlsAddress
	media  *hlsMedia
	loaded time.Time

	// next is the segment to fetch next, once placed is set, and follows the
	// picture's segment that comes next when none is lost.
	next, follows int64
	placed        bool
	// held is sound that was fetched and not passed on. It ends at ends, and
	// was last taken from segment taken, or that one was passed over.
	held   []soundUnit
	stream mpegts.Stream
	ends   int64
	taken  int64
	// passed is set while the last was passed over.
	passed bool
	// sent is when the last unit passed on is heard, once any was (sounded).
	sent    int64
	sounded bool
	// missed counts the picture's segments in a row that had to go without.
	missed int

	// What was written: the tables read of the picture, the map given for
	// them with its version, and the packets counted.
	tables               mpegts.Tables
	given                mpegts.AudioMap
	version              byte
	mapCount, soundCount byte
}

// soundUnit is a PES packet of sound and when it is heard, in ticks.
type soundUnit struct {
	at  int64
	pes []byte
}

// ticks is a time on the clock of a transport stream, which runs at 90 kHz and
// begins again after 33 bits.
func ticks(d time.Duration) int64 { return int64(d) * 9 / 100_000 }

const clockWrap = 1 << 33

// after is by how much b is later than a, on that clock.
func after(a, b int64) int64 {
	d := (b - a) & (clockWrap - 1)
	if d >= clockWrap/2 {
		d -= clockWrap
	}
	return d
}

// lostSoundError ends a stream whose sound could not be had for too long.
type lostSoundError struct{ err error }

func (e *lostSoundError) Error() string { return "ingest: the sound is gone: " + e.err.Error() }
func (e *lostSoundError) Unwrap() error { return e.err }

// lose has the sound looked for anew, from where the playlists say it is.
func (s *hlsSound) lose() { s.placed, s.held = false, nil }

// mix gives a picture's segment its sound.
func (s *hlsSound) mix(ctx context.Context, in *hlsInput, seg hlsSegment, target time.Duration, data segmentData) (segmentData, error) {
	if len(data.parts) > 0 && isDocument(data.parts[0]) {
		return segmentData{}, errDocument
	}
	shown, ok := s.shown(data)
	if ok {
		err := s.gather(ctx, in, seg, target, shown)
		none := !s.sounded && (len(s.held) == 0 || after(shown.ends, s.held[0].at) >= 0)
		if err == nil && none {
			// Its playlist begins with a gap, or later than the picture.
			err = livetv.ErrUpstreamUnavailable
		}
		switch {
		case err == nil:
			s.missed = 0
		case errors.Is(err, errReaderGone), errors.Is(err, errSessionOver), endsReading(err), none:
			return segmentData{}, err
		default:
			if s.missed++; s.missed > maxSkippedSegments {
				return segmentData{}, &lostSoundError{err}
			}
		}
	}
	if s.stream.Type == 0 {
		// Nothing to be shown, and no sound yet. The stream's validation says
		// what it is.
		return data, nil
	}
	return s.join(data, shown, ok), nil
}

// endsReading reports a failure that no other segment cures.
func endsReading(err error) bool {
	return errors.Is(err, livetv.ErrBlockedAddress) || errors.Is(err, livetv.ErrUnsupportedSource) || stopsHLSRequests(err)
}

// span is from when until when a segment is shown, in ticks.
type span struct{ begins, ends int64 }

// shown reads that from its pictures.
func (s *hlsSound) shown(data segmentData) (span, bool) {
	var (
		tables           mpegts.Tables
		first, low, high int64
		pictures         int64
	)
	for pkt := range data.packets {
		pid, begins, body := readPacket(pkt)
		if len(body) == 0 || tables.Read(pid, begins, pkt, body) || !begins {
			continue
		}
		video := tables.Current.Video.PID
		if tables.Current.Number == 0 {
			// A segment without tables goes on from the one before.
			video = s.tables.Current.Video.PID
		}
		at := mpegts.PESTime(body)
		if pid != video || at < 0 {
			continue
		}
		if pictures == 0 {
			first = at
		}
		from := after(first, at)
		if max(from, -from) > ticks(soundFar) {
			continue
		}
		low, high = min(low, from), max(high, from)
		pictures++
	}
	if pictures == 0 {
		return span{}, false
	}
	// The last picture is shown as long as the others.
	high += (high - low) / max(pictures-1, 1)
	return span{(first + low) & (clockWrap - 1), (first + high) & (clockWrap - 1)}, true
}

// covers reports that what is held lasts until the end of what is shown.
func (s *hlsSound) covers(shown span) bool {
	return len(s.held) > 0 && s.reaches(shown)
}

// reaches reports that what was read, or passed over, lasts until then.
func (s *hlsSound) reaches(shown span) bool {
	return after(shown.ends, s.ends) >= -ticks(soundSlack)
}

// pass goes past a segment that cannot be had, by the length it is listed with,
// when it is the one behind the last.
func (s *hlsSound) pass(from hlsSegment) bool {
	if s.stream.Type == 0 || from.seq != s.taken+1 {
		return false
	}
	s.ends = (s.ends + ticks(segmentDuration(from, s.media.target))) & (clockWrap - 1)
	s.taken, s.passed = from.seq, true
	return true
}

// trim lets go of held sound that is not of a segment shown from begins on: what
// is heard before it, or was passed on already and fetched again.
func (s *hlsSound) trim(begins int64) {
	slack, far := ticks(soundSlack), ticks(soundFar)
	for len(s.held) > 0 {
		at := s.held[0].at
		early, since := after(at, begins), after(at, s.sent)
		if repeated := s.sounded && since >= 0 && since <= 2*slack; !repeated && early <= slack && early >= -far {
			return
		}
		s.held = s.held[1:]
	}
}

// gather fetches sound until there is enough for seg, which is shown for shown.
func (s *hlsSound) gather(ctx context.Context, in *hlsInput, seg hlsSegment, target time.Duration, shown span) error {
	if seg.seq != s.follows {
		s.lose()
	}
	s.follows = seg.seq + 1
	slack, far := ticks(soundSlack), ticks(soundFar)
	s.trim(shown.begins)
	if len(s.held) > 0 && after(shown.begins, s.held[0].at) > slack {
		// The clock went back, or sound is missing.
		s.lose()
	}
	var (
		wait   = min(max(target, s.target())+2*minReloadGap, Watchdog)
		search = !s.placed
		back   = 0
		stray  = 0
		found  = len(s.held) > 0
		size   = 0
		lost   error
	)
	if s.missed > 0 {
		// The pictures wait for the sound once, not each time.
		wait = 2 * minReloadGap
	}
	until := in.now().Add(wait)
	for !s.covers(shown) {
		from, err := s.listed(ctx, in, seg, until)
		if err != nil {
			return err
		}
		var (
			data segmentData
			got  soundSegment
		)
		if !from.gap {
			data, err = in.get(ctx, from, s.media.target)
		}
		if errors.Is(err, errSessionOver) || errors.Is(err, errReaderGone) {
			return err
		}
		s.next = from.seq + 1
		if size += data.size; size > maxSoundBytes {
			// It goes on without getting anywhere.
			s.lose()
			return livetv.ErrStreamUnreadable
		}
		if err == nil && !from.gap {
			got, err = readSound(data, segmentDuration(from, s.media.target))
		}
		if from.gap || err != nil {
			if err != nil {
				lost = err
			}
			if from.gap && s.stream.Type == 0 && !in.now().After(until) {
				// The first sound is behind it.
				search = false
				continue
			}
			// What is behind it may be of this segment too.
			if !s.pass(from) || endsReading(err) || len(s.held) == 0 && s.reaches(shown) || in.now().After(until) {
				return lost
			}
			continue
		}
		if !got.timed {
			got.move(s.begins(from, seg, shown, found))
		}
		begins, ends := after(shown.begins, got.units[0].at), after(shown.begins, got.ends)
		switch {
		case search && begins > slack && begins <= far && back < maxStraySound && from.seq > s.media.segments[0].seq:
			// The playlists were off, and what is before it is wanted too.
			s.next = from.seq - 1
			back++
			continue
		case ends <= 0 || begins > far || begins < -far:
			if found {
				// It is on the next clock already, which the picture gets to
				// with its next segment.
				s.next = from.seq
				return nil
			}
			search = false
			if stray++; stray > maxStraySound {
				s.lose()
				return livetv.ErrStreamUnreadable
			}
			continue
		}
		search, found = false, true
		if got.stream.Type != s.stream.Type || !bytes.Equal(got.stream.Descriptors, s.stream.Descriptors) {
			s.stream, s.held = got.stream, nil
		}
		s.held, s.ends, s.taken = append(s.held, got.units...), got.ends, from.seq
		s.passed = false
		s.trim(shown.begins)
	}
	return nil
}

// begins is when a segment of sound that does not say so begins: where the one
// before it ended, unless the picture has moved away from there, or else as far
// from the beginning of the picture's segment as the playlists say. After sound
// that could not be had, the two are apart without the picture having moved.
func (s *hlsSound) begins(from, seg hlsSegment, shown span, found bool) int64 {
	if from.seq == s.taken+1 && s.stream.Type != 0 {
		near := ticks(2 * soundSlack)
		if s.passed || s.missed > 0 {
			near = ticks(soundFar)
		}
		if off := after(shown.begins, s.ends); found || max(off, -off) <= near {
			return s.ends
		}
	}
	if dated(from, seg) {
		return shown.begins + ticks(from.date.Sub(seg.date))
	}
	return shown.begins
}

func (s *hlsSound) target() time.Duration {
	if s.media == nil {
		return 0
	}
	return s.media.target
}

// listed is the next segment of sound, waited for until until when its playlist
// does not list it yet: the sound of a picture may be published after it.
func (s *hlsSound) listed(ctx context.Context, in *hlsInput, seg hlsSegment, until time.Time) (hlsSegment, error) {
	err := error(livetv.ErrUpstreamUnavailable)
	again := minReloadGap
	for {
		if s.media != nil && len(s.media.segments) > 0 {
			first := s.media.segments[0].seq
			if !s.placed || s.next < first {
				s.next, s.placed = s.place(seg), true
			}
			if i := s.next - first; i < int64(len(s.media.segments)) {
				return s.media.segments[i], nil
			}
			if s.media.ended {
				return hlsSegment{}, livetv.ErrUpstreamUnavailable
			}
		}
		due := s.loaded.Add(again)
		if due.After(until) && in.now().Before(until) && until.Sub(s.loaded) >= minReloadGap {
			due = until // once more, before it is given up
		}
		if due.After(until) {
			// Its numbers may have begun again.
			s.lose()
			return hlsSegment{}, err
		}
		if in.sleep(ctx, due.Sub(in.now())) != nil {
			return hlsSegment{}, errReaderGone
		}
		loadErr := s.load(ctx, in)
		switch {
		case ctx.Err() != nil:
			return hlsSegment{}, errReaderGone
		case loadErr == nil:
			again = max(reloadInterval(s.media, false), minReloadGap)
		case errors.Is(loadErr, errSessionOver), endsReading(loadErr):
			return hlsSegment{}, loadErr
		default:
			err = loadErr
			again = max(s.target()/2, minReloadGap)
		}
	}
}

// load fetches the sound's playlist.
func (s *hlsSound) load(ctx context.Context, in *hlsInput) error {
	p, err := in.fetch(ctx, &s.hlsAddress)
	s.loaded = in.now()
	if err != nil {
		return err
	}
	if p.media == nil {
		return livetv.ErrStreamUnreadable
	}
	s.media = p.media
	return nil
}

// dated reports segments of two playlists whose dates can be compared: both have
// one, and they are as far apart as the segments came.
func dated(a, b hlsSegment) bool {
	if a.date.IsZero() || b.date.IsZero() {
		return false
	}
	off := a.date.Sub(b.date) - a.came.Sub(b.came)
	return max(off, -off) <= soundFar/2
}

// place is the segment of sound to begin with for a segment of the picture, by
// what the playlists say: their dates; or else the same number, when it came at
// about the same time; or else the one that came then. Sound that says when it is
// heard is searched from there.
func (s *hlsSound) place(seg hlsSegment) int64 {
	list := s.media.segments
	last := list[len(list)-1]
	at := func(from hlsSegment) time.Duration { return from.came.Sub(seg.came) }
	if dated(last, seg) {
		at = func(from hlsSegment) time.Duration { return from.date.Sub(seg.date) }
	} else if i := seg.seq - list[0].seq; i >= 0 && i < int64(len(list)) {
		if off := at(list[i]); max(off, -off) <= 3*s.media.target/2 {
			return seg.seq
		}
	}
	if at(last)+segmentDuration(last, s.media.target) <= soundSlack {
		return last.seq + 1
	}
	for _, from := range slices.Backward(list) {
		if at(from) <= soundSlack {
			return from.seq
		}
	}
	return list[0].seq
}

// join is a picture's segment with its sound among the pictures: each unit ahead
// of the first picture that is decoded no sooner than it is heard, as a muxer has
// it. What is heard after the segment stays held, as all does that no picture says
// the time of (timed).
func (s *hlsSound) join(data segmentData, shown span, timed bool) segmentData {
	var (
		out segmentBuilder
		buf []byte
	)
	mapped := false
	// give puts the map in, for the sound there is, when it is due or another.
	give := func(due bool) {
		given, ok := s.tables.WithAudio(s.stream, soundPID)
		if !ok {
			return
		}
		if !bytes.Equal(given.Section, s.given.Section) {
			s.given, due = given, true
			s.version++
		}
		if mapped = true; due {
			section := append([]byte{0}, mpegts.Seal(given.Section, s.version)...)
			buf = mpegts.AppendPackets(buf[:0], given.MapPID, &s.mapCount, section)
			out.write(buf)
		}
	}
	// A segment without tables goes on with those of the one before.
	give(false)
	sound := func(until int64, end int64) {
		for mapped && len(s.held) > 0 && after(until, s.held[0].at) < end {
			buf = mpegts.AppendPackets(buf[:0], s.given.PID, &s.soundCount, s.held[0].pes)
			out.write(buf)
			s.sent, s.sounded = s.held[0].at, true
			s.held = s.held[1:]
		}
	}
	for pkt := range data.packets {
		pid, begins, body := readPacket(pkt)
		if s.tables.Read(pid, begins, pkt, body) {
			if pid == 0 {
				out.write(pkt)
				continue
			}
			give(begins)
			continue
		}
		if mapped && (pid == s.given.PID || slices.Contains(s.given.Replaced, pid)) {
			continue
		}
		if begins && pid == s.tables.Current.Video.PID {
			if at := mpegts.PESDecodeTime(body); at >= 0 {
				sound(at, 1)
			}
		}
		out.write(pkt)
	}
	if timed {
		sound(shown.ends, 0)
	}
	return out.done()
}

// readPacket is a packet's PID, whether a unit begins in it, and what it carries.
func readPacket(pkt []byte) (pid uint16, begins bool, body []byte) {
	return uint16(pkt[1]&0x1f)<<8 | uint16(pkt[2]), pkt[1]&0x40 != 0, mpegts.Payload(pkt)
}

// packets are the whole packets of a segment. What is between them where one is
// not where it should be is left out. A packet is good until the next.
func (d segmentData) packets(yield func([]byte) bool) {
	var joined [tsBytes]byte
	byteAt := func(i int) byte { return d.parts[i/segmentPiece][i%segmentPiece] }
	lost := true
	for at := 0; at+tsBytes <= d.size; {
		if byteAt(at) != tsSync || lost && at+tsBytes < d.size && byteAt(at+tsBytes) != tsSync {
			lost = true
			at++
			continue
		}
		lost = false
		part, i := d.parts[at/segmentPiece], at%segmentPiece
		pkt := part[i:min(i+tsBytes, len(part))]
		if len(pkt) < tsBytes {
			n := copy(joined[:], pkt)
			copy(joined[n:], d.parts[at/segmentPiece+1])
			pkt = joined[:]
		}
		if !yield(pkt) {
			return
		}
		at += tsBytes
	}
}

// segmentBuilder makes a segment's data.
type segmentBuilder struct{ data segmentData }

func (b *segmentBuilder) write(p []byte) {
	for len(p) > 0 {
		last := len(b.data.parts) - 1
		if last < 0 || len(b.data.parts[last]) == segmentPiece {
			b.data.parts = append(b.data.parts, make([]byte, 0, segmentPiece))
			last++
		}
		n := min(len(p), segmentPiece-len(b.data.parts[last]))
		b.data.parts[last] = append(b.data.parts[last], p[:n]...)
		b.data.size += n
		p = p[n:]
	}
}

func (b *segmentBuilder) done() segmentData {
	if last := len(b.data.parts) - 1; last >= 0 && len(b.data.parts[last]) < segmentPiece/2 {
		b.data.parts[last] = bytes.Clone(b.data.parts[last])
	}
	return b.data
}

// soundSegment is a segment of sound as it was read. One that is not timed has
// its times from zero on.
type soundSegment struct {
	stream mpegts.Stream
	units  []soundUnit
	ends   int64
	timed  bool
}

// readSound reads a segment of sound, of the given duration: a transport stream
// or bare frames.
func readSound(data segmentData, duration time.Duration) (soundSegment, error) {
	var got soundSegment
	if len(data.parts) > 0 {
		head := data.parts[0]
		switch {
		case len(head) == 0: // encrypted, and nothing but padding
		case isDocument(head):
			return got, errDocument
		case head[0] == tsSync:
			got = streamSound(data)
			if n := len(got.units); n > 0 {
				first, last := got.units[0].at, got.units[n-1].at
				each := ticks(duration)
				if n > 1 {
					each = after(first, last) / int64(n-1)
				}
				got.ends = (last + each) & (clockWrap - 1)
			}
		default:
			got = bareSound(bytes.Join(data.parts, nil))
		}
	}
	if len(got.units) == 0 {
		return got, livetv.ErrStreamUnreadable
	}
	return got, nil
}

// streamSound is the audio of a transport stream, its PES packets as they came.
func streamSound(data segmentData) soundSegment {
	got := soundSegment{timed: true}
	var tables mpegts.Tables
	for pkt := range data.packets {
		pid, begins, body := readPacket(pkt)
		if tables.Read(pid, begins, pkt, body) || len(body) == 0 ||
			tables.Current.Audio.Codec == "" || pid != tables.Current.Audio.PID {
			continue
		}
		last := len(got.units) - 1
		switch at := mpegts.PESTime(body); {
		case begins && at >= 0:
			got.units = append(got.units, soundUnit{at: at, pes: bytes.Clone(body)})
		case begins && last >= 0:
			got.units = append(got.units, soundUnit{at: got.units[last].at, pes: bytes.Clone(body)})
		case last >= 0:
			got.units[last].pes = append(got.units[last].pes, body...)
		}
	}
	got.stream, _ = tables.AudioStream()
	return got
}

// clockOwner names the tag in front of bare frames that says when they begin
// (RFC 8216, 3.4).
var clockOwner = []byte("com.apple.streaming.transportStreamTimestamp\x00")

// bareSound reads a file of AAC, AC-3 or E-AC-3 frames, each into a PES packet of
// its own.
func bareSound(b []byte) (got soundSegment) {
	var from int64
	for len(b) >= 10 && string(b[:3]) == "ID3" {
		size := 10 + int(b[6]&0x7f)<<21 + int(b[7]&0x7f)<<14 + int(b[8]&0x7f)<<7 + int(b[9]&0x7f)
		if b[5]&0x10 != 0 {
			size += 10 // a footer
		}
		tag := b[:min(size, len(b))]
		if _, clock, ok := bytes.Cut(tag, clockOwner); ok && len(clock) >= 8 {
			from, got.timed = int64(binary.BigEndian.Uint64(clock)&(clockWrap-1)), true
		}
		b = b[len(tag):]
	}
	var samples, rate int
	for len(b) > 0 {
		f, ok := readFrame(b)
		if !ok || f.size > len(b) || rate != 0 && f.rate != rate {
			// The end of a frame that was cut, or not sound.
			break
		}
		if last := len(got.units) - 1; f.partOfLast {
			if last >= 0 {
				got.units[last].pes = append(got.units[last].pes, b[:f.size]...)
			}
		} else {
			rate, got.stream = f.rate, f.stream
			got.units = append(got.units, soundUnit{at: int64(samples) * 90_000 / int64(rate), pes: b[:f.size:f.size]})
			samples += f.samples
		}
		b = b[f.size:]
	}
	if rate == 0 {
		return got
	}
	got.ends = int64(samples) * 90_000 / int64(rate)
	id := byte(0xbd) // private, as AC-3 is carried
	if got.stream.Type == mpegts.ADTS {
		id = 0xc0
	}
	for i, u := range got.units {
		got.units[i].pes = append([]byte{0, 0, 1, id, 0, 0, 0x84, 0x80, 5, 0, 0, 0, 0, 0}, u.pes...)
		binary.BigEndian.PutUint16(got.units[i].pes[4:], uint16(len(got.units[i].pes)-6)) //nolint:gosec // G115: a frame has 8 KiB at most
	}
	got.move(from)
	return got
}

// move has bare frames, whose times are from zero on, begin at from.
func (s *soundSegment) move(from int64) {
	for i := range s.units {
		at := (s.units[i].at + from) & (clockWrap - 1)
		s.units[i].at = at
		copy(s.units[i].pes[9:], []byte{0x21 | byte(at>>29)&0x0e, byte(at >> 22), byte(at>>14) | 1, byte(at >> 7), byte(at<<1) | 1}) //nolint:gosec // G115: a byte of it at a time
	}
	s.ends = (s.ends + from) & (clockWrap - 1)
}

// soundFrame is what the header of a bare frame says of it.
type soundFrame struct {
	stream              mpegts.Stream
	size, samples, rate int
	// partOfLast is an E-AC-3 frame with more channels, or another program, for
	// the frame before it.
	partOfLast bool
}

var (
	ac3Stream  = mpegts.Stream{Type: 0x81, Descriptors: []byte("\x05\x04AC-3")}
	eac3Stream = mpegts.Stream{Type: 0x87, Descriptors: []byte("\x05\x04EAC3")}
	// ac3Bitrates are in kbit/s, by half the frame size code.
	ac3Bitrates = [19]int{32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 448, 512, 576, 640}
	ac3Rates    = [3]int{48000, 44100, 32000}
)

func readFrame(b []byte) (f soundFrame, ok bool) {
	switch {
	case len(b) < 7:
	case b[0] == 0xff && b[1]&0xf6 == 0xf0:
		f.stream = mpegts.Stream{Type: mpegts.ADTS}
		f.size = int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5]>>5)
		f.rate, f.samples = aacSampleRates[b[2]>>2&0x0f], 1024*(1+int(b[6]&3))
		return f, f.size >= 7 && f.rate != 0
	case b[0] != 0x0b || b[1] != 0x77:
	case b[5]>>3 <= 10:
		f.stream, f.samples = ac3Stream, 1536
		rate, code := b[4]>>6, int(b[4]&0x3f)
		if rate == 3 || code/2 >= len(ac3Bitrates) {
			return f, false
		}
		f.rate = ac3Rates[rate]
		// 1536 samples of so many bits a second, in words of 16 bits.
		words := ac3Bitrates[code/2] * 1000 * 1536 / f.rate / 16
		if f.rate == 44100 {
			words += code & 1
		}
		f.size = 2 * words
		return f, true
	case b[5]>>3 <= 16:
		f.stream = eac3Stream
		f.size = 2 * (1 + int(b[2]&7)<<8 + int(b[3]))
		f.partOfLast = b[2]>>6 == 1 || b[2]>>3&7 != 0
		if rate := b[4] >> 6; rate < 3 {
			f.rate, f.samples = ac3Rates[rate], 256*[4]int{1, 2, 3, 6}[b[4]>>4&3]
			return f, f.size >= 7
		}
		if half := b[4] >> 4 & 3; half < 3 {
			f.rate, f.samples = ac3Rates[half]/2, 1536
			return f, f.size >= 7
		}
	}
	return f, false
}

// hlsAddress is where a media playlist is: as it was listed, by the channel's
// source or a master, and where the last load of it ended up after redirects,
// which is reloaded, so that a provider that redirects to a session of its own
// keeps it. A reload there that fails is tried at listed next. Segments resolve
// against where each load ended up.
type hlsAddress struct {
	first, playlist *url.URL
}

func addressOf(u *url.URL) hlsAddress { return hlsAddress{first: u, playlist: u} }
