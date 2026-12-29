package mediaprobe

import (
	"bytes"
	"context"
	"math"
)

// Constant-size samples can expand compact tables into millions of entries.
// Limit the total across all tracks, including subtitles and chapters.
const maxMP4ProbeSamples = 2_000_000

type mp4SampleTables struct {
	stsd, stts, ctts, stsz, stsc, offsets, stss, sdtp []byte
	offsetWidth                                       int
}

func readMP4SampleTables(data []byte) (mp4SampleTables, bool) {
	var t mp4SampleTables
	ok := walkMP4Boxes(data, func(kind string, b []byte) bool {
		var target *[]byte
		switch kind {
		case "stsd":
			target = &t.stsd
		case "stts":
			target = &t.stts
		case "ctts":
			target = &t.ctts
		case "stsz":
			target = &t.stsz
		case "stsc":
			target = &t.stsc
		case "stss":
			target = &t.stss
		case "sdtp":
			target = &t.sdtp
		case "stco", "co64":
			target = &t.offsets
			t.offsetWidth = 4
			if kind == "co64" {
				t.offsetWidth = 8
			}
		case "sgpd", "sbgp":
			// The standard AAC roll group has no effect on these facts.
			return len(b) >= 12 && bytes.Equal(b[4:8], []byte("roll"))
		default:
			return false
		}
		if *target != nil || len(b) < 8 || be.Uint32(b) != 0 {
			return false
		}
		*target = b[4:]
		return true
	})
	return t, ok
}

func mp4Table(data []byte, width int) ([]byte, bool) {
	if len(data) < 4 || width == 0 || int64(be.Uint32(data))*int64(width) != int64(len(data)-4) {
		return nil, false
	}
	return data[4:], true
}

type mp4Runs struct {
	data              []byte
	left              uint32
	value             uint64
	shortest, longest uint64
	failed            bool
}

func (r *mp4Runs) next() uint64 {
	if r.left == 0 {
		if len(r.data) < 8 {
			r.failed = true
			return 0
		}
		r.left, r.value = be.Uint32(r.data), uint64(be.Uint32(r.data[4:]))
		r.data = r.data[8:]
		if r.value > 0 {
			r.longest = max(r.longest, r.value)
			if r.shortest == 0 || r.value < r.shortest {
				r.shortest = r.value
			}
		}
		if r.left == 0 {
			r.failed = true
			return 0
		}
	}
	r.left--
	return r.value
}

func (r *mp4Runs) complete() bool { return !r.failed && r.left == 0 && len(r.data) == 0 }

func (m mp4SampleTables) readSamples(ctx context.Context, t *mp4ProbeTrack, storage byteSpan, edits []byte, movieScale uint32, samplesLeft *uint32) bool {
	if ctx.Err() != nil || len(m.stsd) < 20 || be.Uint32(m.stsd) != 1 || int64(be.Uint32(m.stsd[4:])) != int64(len(m.stsd)-4) ||
		be.Uint16(m.stsd[18:20]) != 1 || len(m.stsz) < 8 {
		return false
	}
	t.entry = m.stsd[8:]
	t.sampleCount = be.Uint32(m.stsz[4:])
	walk := mp4Samples{track: t, sampleSize: be.Uint32(m.stsz), sizes: m.stsz[8:]}
	if t.sampleCount == 0 || t.sampleCount > *samplesLeft ||
		walk.sampleSize == 0 && int64(len(walk.sizes)) != int64(t.sampleCount)*4 ||
		walk.sampleSize > 0 && len(walk.sizes) != 0 {
		return false
	}
	stts, timeOK := mp4Table(m.stts, 8)
	chunks, chunksOK := mp4Table(m.offsets, m.offsetWidth)
	stsc, mappingOK := mp4Table(m.stsc, 12)
	if !timeOK || !chunksOK || !mappingOK || len(stsc) == 0 || len(chunks) == 0 {
		return false
	}
	walk.timeRuns.data = stts
	if m.ctts != nil {
		var ok bool
		walk.composition.data, ok = mp4Table(m.ctts, 8)
		if !ok || t.kind != streamVideo {
			return false
		}
		t.hasCompositionTimes = true
	}
	gap := m.syncGap(ctx, t)
	if gap == 0 {
		return false
	}
	edit, ok := readMP4Edit(edits, t.timescale, movieScale)
	if !ok {
		return false
	}
	// Keep at most 32 KiB of offsets per EAC3 track. A six-block
	// syncframe spans 1536 samples. An edit must leave the first one
	// visible so the opening frame matches FFprobe's decoder input.
	if storage.size() <= maxTailReadBytes && t.kind == streamAudio && string(t.entry[:4]) == mp4EAC3 &&
		walk.sampleSize >= 128 && walk.sampleSize <= 4096 && t.sampleCount <= 4096 && edit.skip < 1536 &&
		len(stts) == 8 && be.Uint32(stts[4:]) == 1536 {
		t.eac3Offsets = make([]int64, t.sampleCount)
	}
	walk.edit = edit
	*samplesLeft -= t.sampleCount
	if !walk.readChunks(ctx, chunks, stsc, m.offsetWidth, storage) || !walk.finish() {
		return false
	}
	// Composition offsets are nonnegative. A pair of successive
	// timestamps can advance by at most a sample plus the largest offset.
	t.maxPTSJump = roundMicros(float64(walk.timeRuns.longest+walk.composition.longest) / float64(t.timescale))
	t.longCompositionOffset = walk.composition.longest >= uint64(t.timescale)
	t.syncSeconds = float64(gap) * float64(walk.timeRuns.longest) / float64(t.timescale)
	t.peakRate = float64(t.timescale) / float64(max(walk.timeRuns.shortest, 1))
	return true
}

type mp4Samples struct {
	track                    *mp4ProbeTrack
	sampleSize, seen         uint32
	sizes                    []byte
	timeRuns, composition    mp4Runs
	edit                     mp4Edit
	clock                    uint64
	displayStart, displayEnd uint64
}

func (w *mp4Samples) readChunks(ctx context.Context, chunks, stsc []byte, width int, storage byteSpan) bool {
	if be.Uint32(stsc) != 1 {
		return false
	}
	mapping := mp4ChunkMap{data: stsc, next: 1}
	previousEnd := storage.start
	for chunk := uint32(1); len(chunks) > 0; chunk++ {
		count, ok := mapping.samples(chunk)
		if !ok || count > w.track.sampleCount-w.seen {
			return false
		}
		offset, ok := readMP4ChunkOffset(chunks, width)
		chunks = chunks[width:]
		if !ok || offset < previousEnd || offset > storage.end {
			return false
		}
		for range count {
			if w.seen%1024 == 0 && ctx.Err() != nil {
				return false
			}
			next, ok := w.sample(offset, storage.end)
			if !ok {
				return false
			}
			offset = next
		}
		previousEnd = offset
	}
	return len(mapping.data) == 0 && w.seen == w.track.sampleCount && w.timeRuns.complete() && w.composition.complete()
}

type mp4ChunkMap struct {
	data  []byte
	next  uint32
	count uint32
}

func (m *mp4ChunkMap) samples(chunk uint32) (uint32, bool) {
	if chunk != m.next {
		return m.count, true
	}
	m.count = be.Uint32(m.data[4:])
	if m.count == 0 || be.Uint32(m.data[8:]) != 1 {
		return 0, false
	}
	m.data = m.data[12:]
	m.next = 0
	if len(m.data) > 0 {
		m.next = be.Uint32(m.data)
		if m.next <= chunk {
			return 0, false
		}
	}
	return m.count, true
}

func readMP4ChunkOffset(data []byte, width int) (int64, bool) {
	if width == 4 {
		return int64(be.Uint32(data)), true
	}
	offset := be.Uint64(data)
	if offset > math.MaxInt64 {
		return 0, false
	}
	return int64(offset), true
}

func (w *mp4Samples) sample(offset, storageEnd int64) (int64, bool) {
	t := w.track
	n := int64(w.sampleSize)
	if w.sampleSize == 0 {
		n = int64(be.Uint32(w.sizes))
		w.sizes = w.sizes[4:]
	}
	if n == 0 || n > storageEnd-offset {
		return 0, false
	}
	span := byteSpan{start: offset, end: offset + n}
	if w.seen == 0 {
		t.first = span
	}
	if t.eac3Offsets != nil {
		t.eac3Offsets[w.seen] = offset
	}
	delta, pts := w.timeRuns.next(), w.clock
	if delta == 0 && (t.kind != streamSubtitle || w.seen != t.sampleCount-1) {
		return 0, false
	}
	if t.hasCompositionTimes {
		shift := w.composition.next()
		if shift > uint64(t.timescale)*2 {
			return 0, false
		}
		pts += shift
	}
	presentation := pts >= w.edit.skip || t.kind == streamAudio && pts+delta > w.edit.skip
	if presentation && (w.edit.length == 0 || pts < w.edit.skip+w.edit.length) {
		if !w.recordPresentation(span, pts, delta) {
			return 0, false
		}
	}
	w.clock += delta
	t.sampleBytes += uint64(n) //nolint:gosec // Both sample size fields are uint32 and n is positive.
	w.seen++
	return span.end, true
}

func (w *mp4Samples) recordPresentation(span byteSpan, pts, delta uint64) bool {
	t := w.track
	firstPTS := max(pts, w.edit.skip)
	if t.kind == mp4ChapterTrack {
		if len(t.chapterSamples) == 1024 || w.edit.skip != 0 || w.edit.delay != 0 {
			return false
		}
		t.chapterSamples = append(t.chapterSamples, mp4ChapterSample{span: span, pts: firstPTS})
	}
	if t.latestPresentation.end == 0 {
		w.displayStart = firstPTS
	}
	w.displayStart = min(w.displayStart, firstPTS)
	if pts+delta > w.displayEnd {
		w.displayEnd = pts + delta
		t.latestPresentation = span
	}
	return true
}

func (w *mp4Samples) finish() bool {
	t, clock, edit, displayEnd := w.track, w.clock, w.edit, w.displayEnd
	if clock > t.mediaTicks || t.latestPresentation.end == 0 || w.displayStart != edit.skip ||
		clock != t.mediaTicks && (!t.hasCompositionTimes || displayEnd < t.mediaTicks) {
		return false
	}
	// FFmpeg starts reading an audio track up to a second ahead of its edit.
	t.skipsFirst = edit.skip > uint64(t.timescale)
	t.mediaTicks = clock
	t.start = roundMicros(float64(edit.delay) / float64(t.timescale))
	duration := clock
	if edit.length > 0 {
		if displayEnd < edit.skip || displayEnd-edit.skip+uint64(t.timescale)/100 < edit.length {
			return false
		}
		duration = min(duration, edit.length+edit.delay)
		displayEnd = min(displayEnd-edit.skip, edit.length) + edit.skip
	}
	t.duration = roundMicros(float64(duration) / float64(t.timescale))
	t.end = roundMicros(float64(displayEnd-edit.skip+edit.delay) / float64(t.timescale))
	return t.end > t.start
}

// FFmpeg marks each sync sample independent and some dependent
// pictures disposable. Neither flag changes the presentation timeline.
// Only accept this layout when it agrees with the validated sync table.
func validMP4Dependencies(ctx context.Context, sync, dependencies []byte) bool {
	for i, flags := range dependencies {
		if i%1024 == 0 && ctx.Err() != nil {
			return false
		}
		if len(sync) > 0 && int(be.Uint32(sync)) == i+1 {
			if flags != 0x20 {
				return false
			}
			sync = sync[4:]
		} else if flags != 0x10 && flags != 0x18 {
			return false
		}
	}
	return len(sync) == 0
}

// syncGap validates the sync table and returns the largest gap
// in samples, including the final group. Zero means an invalid table.
func (m mp4SampleTables) syncGap(ctx context.Context, t *mp4ProbeTrack) uint32 {
	if m.stss == nil && m.sdtp == nil {
		return 1 // With no sync table every sample is a sync sample.
	}
	sampleCount := t.sampleCount
	data, ok := mp4Table(m.stss, 4)
	if !ok || len(data) == 0 || int64(len(data)/4) > int64(sampleCount) || be.Uint32(data) != 1 {
		return 0
	}
	if m.sdtp != nil && (t.kind != streamVideo || int(sampleCount) != len(m.sdtp) || !validMP4Dependencies(ctx, data, m.sdtp)) {
		return 0
	}
	var previous, gap uint32
	for len(data) > 0 {
		if len(data)%4096 == 0 && ctx.Err() != nil {
			return 0
		}
		at := be.Uint32(data)
		if at <= previous || at > sampleCount {
			return 0
		}
		gap = max(gap, at-previous)
		previous, data = at, data[4:]
	}
	return max(gap, sampleCount-previous+1)
}

type mp4Edit struct {
	delay  uint64
	skip   uint64
	length uint64
}

func readMP4Edit(data []byte, scale, movieScale uint32) (mp4Edit, bool) {
	var edit mp4Edit
	if data == nil {
		return edit, true
	}
	if len(data) != 20 && len(data) != 32 || be.Uint32(data) != 0 ||
		int(be.Uint32(data[4:]))*12 != len(data)-8 {
		return edit, false
	}
	// An optional empty edit followed by one normal play-rate edit.
	data = data[8:]
	duration := func(v []byte) uint64 {
		return uint64(math.Round(float64(be.Uint32(v)) * float64(scale) / float64(movieScale)))
	}
	if len(data) == 24 {
		if be.Uint32(data[4:]) != math.MaxUint32 || be.Uint32(data[8:]) != 1<<16 {
			return edit, false
		}
		edit.delay = duration(data)
		data = data[12:]
	}
	skip := be.Uint32(data[4:])
	if skip >= 1<<31 || be.Uint32(data[8:]) != 1<<16 {
		return edit, false
	}
	edit.skip, edit.length = uint64(skip), duration(data)
	return edit, edit.length > 0 && edit.delay < 30*uint64(scale) && edit.skip < 10*uint64(scale) &&
		edit.length <= 1_000_000*uint64(scale)
}
