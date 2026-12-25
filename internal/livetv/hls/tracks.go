package hls

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"slices"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Players are given the picture and the sound of an H.265 copy as two tracks,
// each with its own playlist (livetv.SoundPlaylist), though FFmpeg writes both
// into one file. Chrome keeps what comes in one file in one buffer. A segment
// it is given out of turn, as after a rewind or behind a drop, then takes the
// end off the picture of the segment before it, because its sound begins a
// little before its picture. The next open group of pictures refers to what
// was taken, and playback ends for good.

// FFmpeg numbers the tracks in the order they are mapped.
const (
	pictureTrack = 1
	soundTrack   = 2
)

// openTrack opens what a player is given of file, one of a run's MP4 files. as
// says how a segment's two tracks are served.
func openTrack(root *os.Root, file string, track uint32, as servedTracks) (io.ReadSeekCloser, int64, error) {
	if file == ffmpegInit {
		whole, err := readBounded(root, file)
		if err != nil {
			return nil, 0, err
		}
		return inMemory(trackInit(whole, track))
	}
	f, err := root.Open(file)
	if err != nil {
		return nil, 0, err
	}
	if track == soundTrack && as.sound.needed {
		defer func() { _ = f.Close() }()
		sound, err := as.sound.sound(f, as.soundLater)
		if err != nil {
			return nil, 0, err
		}
		return inMemory(sound)
	}
	part, err := fragmentOf(f, track)
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if track == pictureTrack {
		part.head = as.picture(part.trackPart)
	} else {
		part.head = as.wholeSound(part.trackPart)
	}
	size := int64(len(part.head)) + part.size
	return openPart{io.NewSectionReader(part, 0, size), f}, size, nil
}

// fragmentOf finds a track in a segment: its samples, and the box with their
// media.
func fragmentOf(segment io.ReaderAt, track uint32) (part servedPart, err error) {
	from, whole, err := trackFragment(segment, track)
	if err != nil {
		return part, err
	}
	_, moof, err := boxAt(segment, from)
	if err != nil {
		return part, err
	}
	part = servedPart{file: segment, from: from + moof, size: whole - moof}
	if part.trackPart, err = readTrack(segment, track); err != nil {
		return part, err
	}
	if part.media != part.from+boxHeaderBytes {
		return part, errors.New("its media is not where it should be")
	}
	return part, nil
}

func inMemory(b []byte) (io.ReadSeekCloser, int64, error) {
	return heldPart{bytes.NewReader(b)}, int64(len(b)), nil
}

type heldPart struct{ *bytes.Reader }

func (heldPart) Close() error { return nil }

type openPart struct {
	*io.SectionReader
	io.Closer
}

// servedPart is a segment's part of a track as it is served: a header of the
// server's own, and the box with the media from the file.
type servedPart struct {
	trackPart
	head       []byte
	file       io.ReaderAt
	from, size int64
}

func (p servedPart) ReadAt(b []byte, at int64) (n int, err error) {
	head := int64(len(p.head))
	if at < head {
		if n = copy(b, p.head[at:]); n == len(b) {
			return n, nil
		}
	}
	more, err := p.file.ReadAt(b[n:], p.from+at+int64(n)-head)
	return n + more, err
}

// runBegins is when a run begins in what is served, in seconds, and at zero in
// FFmpeg's files. Its sound can begin that much before its picture. FFmpeg could
// begin there itself, but then takes the sound's clock for the picture's and cuts
// the first segments short.
const runBegins = 10

// servedTracks is how a segment's tracks are served.
type servedTracks struct {
	// pictureBegins is when its picture begins, by the picture's clock.
	pictureBegins int64
	// pictureLater and soundLater are runBegins by their clocks.
	pictureLater, soundLater int64
	// sound is how its sound is mended.
	sound mend
}

// runTracks follows the tracks of one run from segment to segment.
type runTracks struct {
	// pictureRate and soundRate are their clocks, ticks a second. soundRate is 0
	// without sound.
	pictureRate, soundRate int64
	mono                   bool
	// pictureEnd and soundEnd are where they end so far, each by its clock, -1
	// before the first segment.
	pictureEnd, soundEnd int64
	// ahead is how many seconds before its first picture the run's sound begins.
	ahead float64
}

// newRunTracks reads the init file of a run that comes after another, or nil.
//
// The run's sound begins where the other's ended: some tens of milliseconds
// before the last picture did, or more when the source sent none. Chrome plays
// sound on over a gap without waiting. So each drop would put the sound further
// ahead of the picture, until the viewer jumps.
func newRunTracks(init []byte, channels int, after *runTracks) (*runTracks, error) {
	t := &runTracks{pictureEnd: -1, mono: channels == 1}
	if after != nil && after.soundRate > 0 {
		missing := float64(after.pictureEnd)/float64(after.pictureRate) - float64(after.soundEnd)/float64(after.soundRate)
		t.ahead = min(max(missing, 0), runBegins)
	}
	for _, trak := range mp4Tracks(init) {
		rate := int64(mp4Timescale(mp4Child(trak, "mdia", "mdhd")))
		switch mp4TrackID(mp4Child(trak, "tkhd")) {
		case pictureTrack:
			t.pictureRate = rate
		case soundTrack:
			t.soundRate = rate
		}
	}
	if t.pictureRate == 0 {
		return nil, errors.New("the init file has no picture")
	}
	return t, nil
}

// next takes the run's next segment. It says how its tracks are served, and how
// many seconds after the one before its picture ends.
func (t *runTracks) next(root *os.Root, file string) (as servedTracks, length float64, err error) {
	f, err := root.Open(file)
	if err != nil {
		return as, 0, err
	}
	defer func() { _ = f.Close() }()
	picture, err := readTrack(f, pictureTrack)
	if err != nil {
		return as, 0, err
	}
	begins, end := picture.shown()
	first := t.pictureEnd < 0
	if first {
		t.pictureEnd = begins
	}
	if end <= t.pictureEnd {
		return as, 0, errors.New("it shows nothing after the segment before it")
	}
	as.pictureLater, as.soundLater = runBegins*t.pictureRate, runBegins*t.soundRate
	as.pictureBegins, length = t.pictureEnd, float64(end-t.pictureEnd)/float64(t.pictureRate)
	t.pictureEnd = end
	if t.soundRate == 0 {
		return as, length, nil
	}
	sound, err := readTrack(f, soundTrack)
	if err != nil && !errors.Is(err, errNoTrack) {
		return as, 0, err
	}
	inSound := func(at int64) int64 { return at * t.soundRate / t.pictureRate }
	if first {
		// What the source sends before that is left out. It would be heard in
		// place of the end of the run before.
		t.soundEnd = inSound(begins) - int64(t.ahead*float64(t.soundRate))
	}
	as.sound, t.soundEnd = mendSound(sound, t.soundEnd, inSound(end), t.mono)
	return as, length, nil
}

// picture is the header a segment's picture is served with.
//
// hls.js puts a segment where its decoding begins and the lengths before it add
// up to. FFmpeg's decoding times fit neither: a group that is open begins with
// pictures shown before the one it is decoded from, and where such pictures were
// dropped there is a hole. After a few jumps hls.js was off by all that, laid one
// part of a run over another, and Chrome stopped for good. So the pictures are
// decoded at the times the pictures are shown at, in order, from where the
// segment before ended. When each is shown stays as it is.
func (as servedTracks) picture(part trackPart) []byte {
	const each = 0x0F_00 // the run gives length, size, flags and time of each
	var fields []byte
	at := as.pictureBegins
	_, end := part.shown()
	times := part.times()
	order := append(slices.Sorted(slices.Values(times)), end)
	for i, s := range part.samples {
		next := max(order[i+1], at)
		for _, field := range []uint32{uint32(next - at), s.size, s.flags, uint32(int32(times[i] - at))} { //nolint:gosec // G115: within one segment, and signed in the file
			fields = binary.BigEndian.AppendUint32(fields, field)
		}
		at = next
	}
	return fragmentHeader(pictureTrack, as.pictureBegins+as.pictureLater, 0, nil, each, len(part.samples), fields)
}

// wholeSound is the header a segment's sound is served with when nothing is
// mended.
func (as servedTracks) wholeSound(part trackPart) []byte {
	const each = 0x03_00 // the run gives length and size of each
	var fields []byte
	for _, s := range part.samples {
		fields = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(fields, s.length), s.size)
	}
	return fragmentHeader(soundTrack, part.from+as.soundLater, allFlagged, binary.BigEndian.AppendUint32(nil, independent), each, len(part.samples), fields)
}

// What a fragment's header can say of all its samples.
const (
	allLong     = 0x08          // their length
	allFlagged  = 0x20          // their flags
	independent = 0x02_00_00_00 // no sample refers to another
)

// fragmentHeader is a fragment of a track up to its media, which follows it in a
// box: when it begins, what its header says of all samples, and what its run
// says of each.
func fragmentHeader(track uint32, begins int64, allFlags uint32, all []byte, eachFlags uint32, count int, each []byte) []byte {
	const (
		fromHeader = 0x02_00_00 // offsets are from this box
		hasOffset  = 0x01
		signed     = 1 << 24 // the version in which times are signed and long
	)
	word := binary.BigEndian.AppendUint32
	header := append(word(word(nil, fromHeader|allFlags), track), all...)
	from := binary.BigEndian.AppendUint64(word(nil, signed), uint64(begins)) //nolint:gosec // G115: a clock that began at zero
	moof := func(offset int) []byte {
		run := append(word(word(word(nil, signed|hasOffset|eachFlags), uint32(count)), uint32(offset)), each...) //nolint:gosec // G115: one segment's
		traf := appendBox(appendBox(appendBox(nil, "tfhd", header), "tfdt", from), "trun", run)
		return appendBox(nil, "moof", appendBox(appendBox(nil, "mfhd", make([]byte, 8)), "traf", traf))
	}
	return moof(len(moof(0)) + boxHeaderBytes)
}

// trackInit is an init file with one of its tracks.
func trackInit(init []byte, track uint32) []byte {
	var out []byte
	for _, box := range mp4Boxes(init) {
		if box.kind != "moov" {
			out = appendBox(out, box.kind, box.body)
			continue
		}
		var moov []byte
		for _, part := range mp4Boxes(box.body) {
			switch part.kind {
			case "trak":
				if mp4TrackID(mp4Child(part.body, "tkhd")) != track {
					continue
				}
			case "mvex":
				part.body = trackDefaults(part.body, track)
			}
			moov = appendBox(moov, part.kind, part.body)
		}
		out = appendBox(out, box.kind, moov)
	}
	return out
}

// trackDefaults is a movie extends box with one track's defaults.
func trackDefaults(mvex []byte, track uint32) []byte {
	var out []byte
	for _, box := range mp4Boxes(mvex) {
		if box.kind == "trex" && (len(box.body) < 8 || binary.BigEndian.Uint32(box.body[4:]) != track) {
			continue
		}
		out = appendBox(out, box.kind, box.body)
	}
	return out
}

func appendBox(out []byte, kind string, body []byte) []byte {
	out = binary.BigEndian.AppendUint32(out, uint32(boxHeaderBytes+len(body))) //nolint:gosec // G115: part of a file of maxBoxBytes at most
	return append(append(out, kind...), body...)
}

// errNoTrack is a segment without the track, as one of a stretch in which the
// source sent no sound.
var errNoTrack = errors.New("it has no such track")

// trackFragment is where a segment holds a track: its moof and the mdat behind
// it, of which FFmpeg writes one of each a track (mp4Options).
func trackFragment(segment io.ReaderAt, track uint32) (from, size int64, err error) {
	for at := int64(0); ; {
		kind, length, err := boxAt(segment, at)
		if errors.Is(err, io.EOF) {
			return 0, 0, errNoTrack
		}
		if err != nil {
			return 0, 0, err
		}
		if kind != "moof" || length > maxBoxBytes {
			at += length
			continue
		}
		moof, err := readMoof(segment, at)
		if err != nil {
			return 0, 0, err
		}
		_, media, err := boxAt(segment, at+length)
		if err != nil {
			return 0, 0, err
		}
		if tfhd := mp4Child(moof, "moof", "traf", "tfhd"); len(tfhd) >= 8 && binary.BigEndian.Uint32(tfhd[4:]) == track {
			return at, length + media, nil
		}
		at += length + media
	}
}

// readMoof is the whole moof that begins at an offset.
func readMoof(segment io.ReaderAt, at int64) ([]byte, error) {
	_, length, err := boxAt(segment, at)
	if err != nil {
		return nil, err
	}
	moof := make([]byte, length)
	_, err = segment.ReadAt(moof, at)
	return moof, err
}

// boxAt is the kind and the whole length of the box that begins at an offset.
func boxAt(file io.ReaderAt, at int64) (kind string, length int64, err error) {
	var header [boxHeaderBytes]byte
	if _, err := file.ReadAt(header[:], at); err != nil {
		return "", 0, err
	}
	if length = int64(binary.BigEndian.Uint32(header[:])); length < boxHeaderBytes {
		return "", 0, errors.New("a box of an impossible length")
	}
	return string(header[4:]), length, nil
}

// trackOf is the name a playlist of the picture has for what a player asked
// for, and the track of it that is meant.
func trackOf(name string) (picture string, track uint32) {
	if picture, ok := livetv.SoundOf(name); ok {
		return picture, soundTrack
	}
	return name, pictureTrack
}

// trackPart is a segment's part of one track.
type trackPart struct {
	from    int64 // when it begins, by the track's clock
	samples []mp4Sample
	media   int64 // where in the file the first sample is
}

type mp4Sample struct {
	length, size, flags uint32
	// shown is how long after it is decoded it is shown.
	shown int32
}

func (p trackPart) end() int64 {
	end := p.from
	for _, s := range p.samples {
		end += int64(s.length)
	}
	return end
}

// times are when the samples are shown, in the order they are decoded.
func (p trackPart) times() []int64 {
	times := make([]int64, len(p.samples))
	at := p.from
	for i, s := range p.samples {
		times[i] = at + int64(s.shown)
		at += int64(s.length)
	}
	return times
}

// shown is when the first sample is shown, and until when the last is.
func (p trackPart) shown() (begins, end int64) {
	begins = math.MaxInt64
	for i, at := range p.times() {
		begins, end = min(begins, at), max(end, at+int64(p.samples[i].length))
	}
	return begins, end
}

func (p trackPart) bytes() int {
	total := 0
	for _, s := range p.samples {
		total += int(s.size)
	}
	return total
}

// readTrack reads a segment's part of a track, or errNoTrack.
func readTrack(segment io.ReaderAt, track uint32) (trackPart, error) {
	at, _, err := trackFragment(segment, track)
	if err != nil {
		return trackPart{}, err
	}
	moof, err := readMoof(segment, at)
	if err != nil {
		return trackPart{}, err
	}
	traf := mp4Child(moof, "moof", "traf")
	part := trackPart{media: at}
	if tfdt := mp4Child(traf, "tfdt"); len(tfdt) >= 12 && tfdt[0] == 1 {
		part.from = int64(binary.BigEndian.Uint64(tfdt[4:])) //nolint:gosec // G115: a clock that began at zero
	} else if len(tfdt) >= 8 {
		part.from = int64(binary.BigEndian.Uint32(tfdt[4:]))
	}
	offset, samples := readRun(mp4Child(traf, "trun"), sampleDefaults(mp4Child(traf, "tfhd")))
	part.media += offset
	part.samples = samples
	return part, nil
}

// readRun reads a track run: where its media is from the fragment's start, and
// its samples. What it doesn't say of each is as in the fragment's header.
func readRun(trun []byte, each mp4Sample) (offset int64, samples []mp4Sample) {
	const hasOffset, hasFirstFlags, hasLength, hasSize, hasFlags, hasShown = 1, 4, 0x1_00, 0x2_00, 0x4_00, 0x8_00
	fields := newFields(trun)
	flags := fields.next()
	count := fields.next()
	if flags&hasOffset != 0 {
		offset = int64(int32(fields.next())) //nolint:gosec // G115: signed in the file
	}
	first := each.flags
	if flags&hasFirstFlags != 0 {
		first = fields.next()
	}
	for ; count > 0 && !fields.over; count-- {
		s := each
		if len(samples) == 0 {
			s.flags = first
		}
		if flags&hasLength != 0 {
			s.length = fields.next()
		}
		if flags&hasSize != 0 {
			s.size = fields.next()
		}
		if flags&hasFlags != 0 {
			s.flags = fields.next()
		}
		if flags&hasShown != 0 {
			s.shown = int32(fields.next()) //nolint:gosec // G115: signed in the file
		}
		if !fields.over {
			samples = append(samples, s)
		}
	}
	return offset, samples
}

// sampleDefaults is what a track fragment header says of its samples.
func sampleDefaults(tfhd []byte) (s mp4Sample) {
	const hasBase, hasDescription, hasLength, hasSize, hasFlags = 1, 2, 8, 16, 32
	fields := newFields(tfhd)
	flags := fields.next()
	fields.next() // the track
	if flags&hasBase != 0 {
		fields.next()
		fields.next()
	}
	if flags&hasDescription != 0 {
		fields.next()
	}
	if flags&hasLength != 0 {
		s.length = fields.next()
	}
	if flags&hasSize != 0 {
		s.size = fields.next()
	}
	if flags&hasFlags != 0 {
		s.flags = fields.next()
	}
	return s
}

// fields reads a box of 32-bit fields. Behind its end they are 0.
type fields struct {
	b    []byte
	over bool
}

func newFields(b []byte) *fields { return &fields{b: b} }

func (f *fields) next() uint32 {
	if len(f.b) < 4 {
		f.over = true
		return 0
	}
	v := binary.BigEndian.Uint32(f.b)
	f.b = f.b[4:]
	return v
}
