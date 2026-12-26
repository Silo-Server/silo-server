package hls

import (
	"encoding/binary"
	"errors"
	"io"
	"slices"
)

// The sound of an H.265 copy is a track of its own (openTrack), and players
// need it whole: hls.js gives up on a segment without sound, and plays no
// further than the sound goes. A source leaves holes, at a run's start or when
// its encoder fails for a while. A segment with one is served with silence in
// it, and all others as they are in the file.

// aacFrame is how many samples an AAC-LC frame holds.
const aacFrame = 1024

// silentAAC are AAC-LC frames of silence, by their channels. They are the same at
// every sample rate.
var silentAAC = map[int][]byte{
	1: {0x00, 0xC8, 0x00, 0x80, 0x23, 0x80},
	2: {0x21, 0x00, 0x49, 0x90, 0x02, 0x19, 0x00, 0x23, 0x80},
	6: {
		0x01, 0x18, 0x20, 0x01, 0x08, 0x80, 0x23, 0x04, 0x60, 0x23,
		0x10, 0x04, 0x60, 0x8C, 0x0C, 0x23, 0x00, 0x00, 0xE0,
	},
}

// silentCore are the same frames with an empty part of HE-AAC in them. FFmpeg decodes
// them to twice the rate in their header, and all that follows with that header too,
// be it HE-AAC or not. Its encoder keeps the rate of the first sound for a whole run,
// and no header tells the two apart (minCoreCopyRate).
var silentCore = map[int][]byte{
	1: {0x00, 0xC8, 0x00, 0x80, 0x23, 0x0E, 0x87},
	2: {0x21, 0x00, 0x49, 0x90, 0x02, 0x19, 0x00, 0x23, 0x0E, 0x87},
	6: {
		0x01, 0x18, 0x20, 0x01, 0x08, 0x80, 0x23, 0x04, 0x60, 0x23, 0x10,
		0x04, 0x60, 0x8C, 0x0C, 0x23, 0x00, 0x00, 0xC3, 0xA1, 0xC0,
	},
}

// mend is where a segment's sound has to begin and, where it has none, how far
// it has to go, by the sound's clock. The zero value mends nothing.
type mend struct {
	from, until int64
	needed      bool
	mono        bool
}

// silentFrame stands for a frame of silence in what frames answers.
const silentFrame = -1

// frames are the frames of a sound that begins at m.from and has no hole: the
// numbers of the segment's own, and silence between them. end is where they
// end.
func (m mend) frames(sound trackPart) (frames []int, end int64) {
	end = m.from
	fill := func(to int64) {
		for ; end+aacFrame/2 <= to; end += aacFrame {
			frames = append(frames, silentFrame)
		}
	}
	// The last frame before a hole has the hole's length. FFmpeg keeps it until
	// the sound goes on, which can be segments later. By then there is silence
	// in its place, and it is left out.
	at := sound.from
	for i, s := range sound.samples {
		fill(at)
		if end <= at+aacFrame/2 {
			frames = append(frames, i)
			end += aacFrame
		}
		at += int64(s.length)
	}
	if len(frames) == 0 {
		fill(m.until)
	}
	return frames, end
}

// mendSound says how a segment's sound is to be mended when the sound before it
// ended at from and the segment's picture ends at until, and where it then ends.
func mendSound(sound trackPart, from, until int64, mono bool) (mend, int64) {
	m := mend{from: from, until: until, mono: mono}
	frames, end := m.frames(sound)
	if len(frames) > 0 && len(frames) == len(sound.samples) && !slices.Contains(frames, silentFrame) {
		// Nothing is added or left out: it stays as it is.
		return mend{}, sound.end()
	}
	m.needed = true
	return m, end
}

// sound is the segment's sound mended, as an MP4 fragment that begins so much
// later by the sound's clock.
func (m mend) sound(segment io.ReaderAt, later int64) ([]byte, error) {
	own, err := readTrack(segment, soundTrack)
	if err != nil && !errors.Is(err, errNoTrack) {
		return nil, err
	}
	media := make([]byte, own.bytes())
	if _, err := segment.ReadAt(media, own.media); err != nil && len(media) > 0 {
		return nil, err
	}
	starts := make([]int, len(own.samples)+1)
	for i, s := range own.samples {
		starts[i+1] = starts[i] + int(s.size)
	}
	silent := silentAAC[2]
	if m.mono {
		silent = silentAAC[1]
	}

	frames, _ := m.frames(own)
	word := binary.BigEndian.AppendUint32
	var sizes, mdat []byte
	for _, i := range frames {
		frame := silent
		if i != silentFrame {
			frame = media[starts[i]:starts[i+1]]
		}
		sizes = word(sizes, uint32(len(frame))) //nolint:gosec // G115: an AAC frame
		mdat = append(mdat, frame...)
	}
	const each = 0x02_00 // the run gives the size of each
	header := word(word(nil, aacFrame), independent)
	return appendBox(fragmentHeader(soundTrack, m.from+later, allLong|allFlagged, header, each, len(frames), sizes), "mdat", mdat), nil
}
