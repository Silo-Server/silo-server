package hls

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// Fragmented MP4, as far as the packager reads what FFmpeg wrote: what the
// master playlist says of an H.265 copy is taken from its init file, which
// holds the parameter sets players are given, and the frame rate from the
// samples of its first segment.

const (
	boxHeaderBytes = 8
	// maxBoxBytes bounds a box that is read whole: an init file is a
	// kilobyte or two, and a segment's index a few dozen.
	maxBoxBytes = 1 << 20
	// visualEntryBytes is a video sample entry's fields before its boxes.
	visualEntryBytes = 78
)

// mp4Box is one box of a file held in memory.
type mp4Box struct {
	kind string
	body []byte
}

// mp4Boxes are the boxes of b, up to one that does not fit.
func mp4Boxes(b []byte) []mp4Box {
	var out []mp4Box
	for len(b) >= boxHeaderBytes {
		size := int64(binary.BigEndian.Uint32(b))
		if size < boxHeaderBytes || size > int64(len(b)) {
			return out
		}
		out = append(out, mp4Box{kind: string(b[4:8]), body: b[boxHeaderBytes:size]})
		b = b[size:]
	}
	return out
}

// mp4Child is the first box at path under b, nil for none.
func mp4Child(b []byte, path ...string) []byte {
	for _, kind := range path {
		var found []byte
		for _, box := range mp4Boxes(b) {
			if box.kind == kind {
				found = box.body
				break
			}
		}
		if found == nil {
			return nil
		}
		b = found
	}
	return b
}

// mp4Tracks are the tracks an init file describes.
func mp4Tracks(init []byte) (tracks [][]byte) {
	for _, box := range mp4Boxes(mp4Child(init, "moov")) {
		if box.kind == "trak" {
			tracks = append(tracks, box.body)
		}
	}
	return tracks
}

// mp4FormatOf reads an init file, and the first segment that goes with it,
// of so many seconds.
func mp4FormatOf(init []byte, first io.ReadSeeker, duration float64) segmentFormat {
	out := segmentFormat{codecs: defaultHEVCCodecs, videoRange: rangeSDR}
	audio := false
	for _, trak := range mp4Tracks(init) {
		stsd := mp4Child(trak, "mdia", "minf", "stbl", "stsd")
		if len(stsd) < boxHeaderBytes {
			continue
		}
		for _, entry := range mp4Boxes(stsd[boxHeaderBytes:]) {
			switch {
			case entry.kind == "mp4a":
				audio = true
			case entry.kind == "hvc1" && len(entry.body) > visualEntryBytes:
				rate := out.readHEVC(mp4Child(entry.body[visualEntryBytes:], "hvcC"))
				out.readColor(mp4Child(entry.body[visualEntryBytes:], "colr"))
				if track := mp4TrackID(mp4Child(trak, "tkhd")); track > 0 && duration >= 1 {
					// A first segment lacks the pictures ahead of an open
					// group, so the rate a stream states goes before the one
					// counted where the two can be the same.
					counted := float64(mp4Samples(first, track)) / duration
					if rate < counted || rate > counted*1.25 {
						rate = counted
					}
					out.rate = nearestRate(rate)
				}
			}
		}
	}
	if audio {
		out.codecs += audioCodecs
	}
	return out
}

// readHEVC reads an HEVCDecoderConfigurationRecord (ISO/IEC 14496-15
// 8.3.3.1): the codec string made from it, as its annex E.3 writes one, and
// the picture its sequence parameter set describes. It answers the frame rate
// that set states, 0 for none.
func (f *segmentFormat) readHEVC(c []byte) (rate float64) {
	const fixed = 23
	if len(c) < fixed {
		return 0
	}
	space := [4]string{"", "A", "B", "C"}[c[1]>>6]
	tier := "L"
	if c[1]&0x20 != 0 {
		tier = "H"
	}
	var codec strings.Builder
	fmt.Fprintf(&codec, "hvc1.%s%d.%X.%s%d", space, c[1]&0x1F, bits.Reverse32(binary.BigEndian.Uint32(c[2:])), tier, c[12])
	for _, constraint := range bytes.TrimRight(c[6:12], "\x00") {
		codec.WriteString("." + strings.ToUpper(strconv.FormatUint(uint64(constraint), 16)))
	}
	f.codecs = codec.String()

	arrays, b := int(c[22]), c[fixed:]
	for range arrays {
		if len(b) < 3 {
			return rate
		}
		unitType, units := int(b[0]&0x3F), int(binary.BigEndian.Uint16(b[1:]))
		b = b[3:]
		for range units {
			if len(b) < 2 || len(b)-2 < int(binary.BigEndian.Uint16(b)) {
				return rate
			}
			unit := b[2 : 2+int(binary.BigEndian.Uint16(b))]
			b = b[2+len(unit):]
			var info livetv.StreamInfo
			if unitType != mpegts.HEVCSPS || len(unit) < 2 {
				continue
			}
			if _, err := mpegts.ParseHEVCSPS(unit[2:], &info); err != nil {
				continue
			}
			f.width, f.height, f.videoRange = info.Width, info.Height, videoRangeOf(info.DynamicRange)
			rate = info.FrameRate
		}
	}
	return rate
}

// readColor takes the range from a file's color box: FFmpeg writes there what
// the stream's messages ask for in place of its parameter set.
func (f *segmentFormat) readColor(colr []byte) {
	if len(colr) >= 10 && string(colr[:4]) == "nclx" {
		f.videoRange = videoRangeOf(mpegts.DynamicRange(uint32(binary.BigEndian.Uint16(colr[6:]))))
	}
}

// mp4TrackID is a track header's track number.
func mp4TrackID(tkhd []byte) uint32 { return afterTimes(tkhd) }

// mp4Timescale is a media header's clock, ticks a second.
func mp4Timescale(mdhd []byte) uint32 { return afterTimes(mdhd) }

// afterTimes is what a header has behind its two times, 0 for none.
func afterTimes(header []byte) uint32 {
	at := 12
	if len(header) > 0 && header[0] == 1 {
		at = 20 // its times are 64-bit
	}
	if len(header) < at+4 {
		return 0
	}
	return binary.BigEndian.Uint32(header[at:])
}

// mp4Samples counts a track's samples in a segment. The media itself is
// skipped, not read.
func mp4Samples(segment io.ReadSeeker, track uint32) int {
	samples := 0
	for {
		var header [boxHeaderBytes]byte
		if _, err := io.ReadFull(segment, header[:]); err != nil {
			return samples
		}
		size := int64(binary.BigEndian.Uint32(header[:])) - boxHeaderBytes
		if size < 0 {
			return samples
		}
		if string(header[4:]) != "moof" || size > maxBoxBytes {
			if _, err := segment.Seek(size, io.SeekCurrent); err != nil {
				return samples
			}
			continue
		}
		moof := make([]byte, size)
		if _, err := io.ReadFull(segment, moof); err != nil {
			return samples
		}
		for _, traf := range mp4Boxes(moof) {
			if traf.kind != "traf" {
				continue
			}
			if tfhd := mp4Child(traf.body, "tfhd"); len(tfhd) < 8 || binary.BigEndian.Uint32(tfhd[4:]) != track {
				continue
			}
			for _, trun := range mp4Boxes(traf.body) {
				if trun.kind == "trun" && len(trun.body) >= 8 {
					samples += int(binary.BigEndian.Uint32(trun.body[4:]))
				}
			}
		}
	}
}
