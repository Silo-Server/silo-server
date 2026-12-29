package mediaprobe

import (
	"context"
	"io"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/matroska"
)

const (
	codecAC3  = "A_AC3"
	codecEAC3 = "A_EAC3"
)

// hasAC3 reports audio FFmpeg describes from more than its first packet. It
// takes AC-3 from the last one it read, and the sample rate and service of
// E-AC-3 too.
func (f *mkvProbeFile) hasAC3() bool {
	return slices.ContainsFunc(f.tracks, func(t mkvProbeTrack) bool {
		return t.entry.CodecID == codecAC3 || t.entry.CodecID == codecEAC3
	})
}

// expectOpening works out how much of each video track the opening pass has
// to cover. Beside video FFprobe reads until it knows how many pictures are
// held back for reordering, which matters when a track has more packets to
// describe it.
func (f *mkvProbeFile) expectOpening() {
	if !f.hasAC3() {
		return
	}
	for i := range f.tracks {
		t := &f.tracks[i]
		if t.entry.Type != matroska.TrackTypeVideo {
			continue
		}
		v, _ := mkvVideo(*t)
		// The first packet has a decoding time once the held back pictures
		// and up to two more are read.
		t.needPackets = v.reorder + 2
		if v.h264 && v.reorder == 0 {
			// The stream doesn't say. FFmpeg decodes up to 20 pictures to
			// find out, with up to 16 held back.
			t.needPackets = 40
		}
	}
}

// readOpeningClusters reads the packets FFprobe describes the tracks from. The
// first cluster can end before that: FFmpeg starts a new one at a keyframe.
// When it can't, openingRead stays false and FFprobe describes the tracks.
func (f *mkvProbeFile) readOpeningClusters(ctx context.Context) {
	if f.hasAC3() {
		defer func(r io.ReaderAt) { f.r = r }(f.r)
		f.r = &openingReader{ReaderAt: f.r, end: f.clusterEnd, buffer: make([]byte, 128<<10)}
	}
	at := f.clusterStart
	for range 4 {
		if f.openingRead() || at >= f.clusterEnd {
			return
		}
		id, body, ok := f.readSpan(at, f.clusterEnd)
		if !ok || id == matroska.IDCluster && !f.readCluster(ctx, body, nil, true, nil) {
			return
		}
		at = body.end
	}
}

// openingReader serves the opening pass from a few large reads. Beside AC-3 the
// pass takes some bytes of many packets, and a read for each is a round trip on
// network storage.
type openingReader struct {
	io.ReaderAt
	end            int64 // of what may be read ahead, 0 to stop
	offset         int64 // of window
	window, buffer []byte
}

func (r *openingReader) ReadAt(dst []byte, offset int64) (int, error) {
	length := int64(len(dst))
	if offset < r.offset || offset+length > r.offset+int64(len(r.window)) {
		size := min(int64(len(r.buffer)), r.end-offset)
		start := time.Now()
		if size < length || !readAt(r.ReaderAt, r.buffer[:size], offset) {
			// What can't be read may lie beyond the requested bytes. Don't
			// run into it again.
			r.window, r.end = nil, 0
			return r.ReaderAt.ReadAt(dst, offset)
		}
		r.window, r.offset = r.buffer[:size], offset
		if time.Since(start) > 100*time.Millisecond {
			// Slow storage gets through more packets with small reads in
			// the time the scanner gives a file.
			r.end = 0
		}
	}
	return copy(dst, r.window[offset-r.offset:]), nil
}

// readOpening notes one block of the opening pass. The first frame of a laced
// block is only a part of its payload. duration is the block's own, or 0.
func (f *mkvProbeFile) readOpening(t *mkvProbeTrack, first, payload byteSpan, ts, duration float64) {
	if f.openingRead() {
		return
	}
	isFirst := t.first.end == 0
	if isFirst {
		t.first, t.start = first, ts
		for _, other := range f.tracks {
			if other.entry.Type != matroska.TrackTypeSubtitle {
				t.countedBefore = max(t.countedBefore, other.counted)
			}
		}
	}
	t.packets++
	frames := 1
	var laced [1]byte
	if first != payload && readAt(f.r, laced[:], payload.start) {
		frames += int(laced[0])
	}
	t.counted += max(duration, float64(frames)*float64(t.entry.DefaultDuration)/1e9)
	switch t.entry.CodecID {
	case codecAC3, codecEAC3:
		if isFirst || t.ac3.CodecName != "" {
			t.ac3 = f.readAC3Block(t, first, payload)
		}
	}
}

// openingRead reports whether the opening pass covered every packet FFprobe
// reads: the first one of each track and the video it may wait for.
func (f *mkvProbeFile) openingRead() bool {
	for _, t := range f.tracks {
		if t.entry.Type != matroska.TrackTypeSubtitle && (t.first.end == 0 || t.packets < t.needPackets) {
			return false
		}
	}
	return true
}

// readAC3Block returns the track's description so far when every frame of the
// block agrees with it, or an empty one. E-AC-3 keeps the layout and bitrate
// of its first frame.
func (f *mkvProbeFile) readAC3Block(t *mkvProbeTrack, first, payload byteSpan) Stream {
	parse := ac3Sample
	if t.entry.CodecID == codecEAC3 {
		parse = eac3Sample
	}
	size := first.size()
	if size <= 0 || (payload.end-first.start)%size != 0 {
		return Stream{}
	}
	want := t.ac3
	for at := first.start; at < payload.end; at += size {
		s, ok := parse(f.r, byteSpan{at, at + size})
		if !ok {
			return Stream{}
		}
		if want.CodecName == "" {
			want = s
		}
		if s.SampleRate != want.SampleRate ||
			t.entry.CodecID == codecAC3 && (s.ChannelLayout != want.ChannelLayout || s.BitRate != want.BitRate) {
			return Stream{}
		}
	}
	return want
}

// startsLate reports a track FFprobe may not reach. It stops after five
// seconds of a track, also when only the packet durations say so, or 5 MB of
// packets, and then leaves out an AAC profile or an AC-3 layout and bitrate.
// The limits here leave a margin. Opus and FLAC headers describe the track.
func (f *mkvProbeFile) startsLate(t mkvProbeTrack, start float64) bool {
	if t.entry.CodecID == "A_OPUS" || t.entry.CodecID == "A_FLAC" {
		return false
	}
	return max(t.start-start, t.countedBefore) > 4.5 || t.first.end-f.clusterStart > 4_500_000
}
