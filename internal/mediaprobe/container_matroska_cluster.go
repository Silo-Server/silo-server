package mediaprobe

import (
	"context"
	"io"
	"math"

	"github.com/Silo-Server/silo-server/internal/matroska"
)

// A nil tailBuf limits the opening pass to finding the first samples.
// The indexed pass checks block framing and reads each payload it encounters.
func (f *mkvProbeFile) readCluster(ctx context.Context, body byteSpan, cues []mkvCue, needFirst bool, tailBuf []byte) bool {
	var clock int64 = -1
	for at, count := body.start, 0; at < body.end; count++ {
		if count == 8192 || ctx.Err() != nil {
			return false
		}
		id, element, ok := f.readSpan(at, body.end)
		if !ok {
			return false
		}
		switch id {
		case matroska.IDClusterTimestamp:
			value, ok := f.readUint(element)
			if !ok || clock >= 0 || value > math.MaxInt64 || float64(value)*f.tickSeconds > 1_000_000 {
				return false
			}
			clock = int64(value)
		case matroska.IDSimpleBlock, matroska.IDBlockGroup:
			if clock < 0 {
				return false
			}
			group := mkvBlockGroup{block: element, key: true}
			if id == matroska.IDBlockGroup {
				group, ok = f.readBlockGroup(element)
				if !ok {
					return false
				}
			}
			track, pts, key, ok := f.readBlock(ctx, group, clock, id == matroska.IDSimpleBlock, needFirst, tailBuf)
			if !ok {
				return false
			}
			if len(cues) > 0 && at-body.start == cues[0].pos.RelativePosition {
				cue := cues[0]
				if !key || track != cue.pos.Track || pts < 0 || uint64(pts) != cue.time {
					return false
				}
				cues = cues[1:]
			}
			if tailBuf == nil && f.allMediaTracksHaveFirst() {
				return true
			}
		case matroska.IDCRC32:
			if element.size() != 4 || at != body.start {
				return false
			}
		case matroska.IDVoid, 0xA7, 0xAB: // position, previous size
		default:
			return false
		}
		at = element.end
	}
	return len(cues) == 0 && clock >= 0
}

func (f *mkvProbeFile) allMediaTracksHaveFirst() bool {
	for _, t := range f.tracks {
		if t.entry.Type != matroska.TrackTypeSubtitle && t.first.end == 0 ||
			t.entry.CodecID == "A_AC3" && t.ac3Blocks < ac3OpeningBlocks {
			return false
		}
	}
	return true
}

type mkvBlockGroup struct {
	block    byteSpan
	duration uint64
	key      bool
}

func (f *mkvProbeFile) readBlockGroup(parent byteSpan) (mkvBlockGroup, bool) {
	group := mkvBlockGroup{key: true}
	for at, count := parent.start, 0; at < parent.end; count++ {
		if count == 16 {
			return group, false
		}
		id, body, ok := f.readSpan(at, parent.end)
		if !ok {
			return group, false
		}
		switch id {
		case matroska.IDBlock:
			if group.block.end != 0 {
				return group, false
			}
			group.block = body
		case matroska.IDBlockDuration:
			if group.duration != 0 {
				return group, false
			}
			group.duration, ok = f.readUint(body)
			if !ok || group.duration == 0 {
				return group, false
			}
		case matroska.IDReferenceBlock:
			group.key = false
		case 0x75A2: // DiscardPadding never adds to the last packet's presentation time.
			var raw [8]byte
			if body.size() < 1 || body.size() > 8 || !readAt(f.r, raw[:body.size()], body.start) ||
				matroska.Int(raw[:body.size()]) < 0 {
				return group, false
			}
		default:
			return group, false
		}
		at = body.end
	}
	return group, group.block.end != 0
}

func (f *mkvProbeFile) readUint(body byteSpan) (uint64, bool) {
	if body.size() <= 0 || body.size() > 8 || !readAt(f.r, f.scratch[:body.size()], body.start) {
		return 0, false
	}
	return matroska.Uint(f.scratch[:body.size()]), true
}

func (f *mkvProbeFile) readBlock(ctx context.Context, group mkvBlockGroup, clock int64, simple, needFirst bool, tailBuf []byte) (uint64, int64, bool, bool) {
	body := group.block
	buf := f.scratch[:7]
	if body.size() < 5 || !readAt(f.r, buf[:min(int64(len(buf)), body.size())], body.start) {
		return 0, 0, false, false
	}
	number, n, ok := matroska.ReadVint(buf[:4], false)
	if !ok || int64(n+3) >= body.size() {
		return 0, 0, false, false
	}
	flags := buf[n+2]
	if flags&0x70 != 0 { // Reserved bits require the demuxer.
		return 0, 0, false, false
	}
	lace := (flags >> 1) & 0x03
	pts := clock + matroska.Int(buf[n:n+2])
	if pts < 0 || float64(pts)*f.tickSeconds > 1_000_000 {
		return 0, 0, false, false
	}
	payload := byteSpan{body.start + int64(n+3), body.end}
	if tailBuf != nil && payload.size() > maxTailVerifyBytes {
		return 0, 0, false, false
	}
	for i := range f.tracks {
		t := &f.tracks[i]
		if t.entry.Number != number {
			continue
		}
		firstSpan := payload
		if lace != 0 {
			if t.entry.Type == matroska.TrackTypeVideo {
				return 0, 0, false, false
			}
			firstSpan, ok = firstLacedFrame(f.r, payload, lace)
			if !ok {
				return 0, 0, false, false
			}
		}
		// FFmpeg subtracts CodecDelay rounded to the stream's time base.
		delay := int64(math.Round(float64(t.entry.CodecDelay) / (f.tickSeconds * 1e9)))
		ts := float64(pts-delay) * f.tickSeconds
		if needFirst && t.first.end == 0 {
			t.first = firstSpan
			t.start = ts
			if t.entry.Type == matroska.TrackTypeAudio {
				t.start = float64(pts) * f.tickSeconds // FFmpeg 8.1 adds the priming back.
			}
		}
		if t.entry.CodecID == "A_AC3" && t.first.end != 0 &&
			(needFirst && t.ac3Blocks < ac3OpeningBlocks || tailBuf != nil && !t.hasTail) {
			t.ac3Blocks++
			t.ac3Changes = t.ac3Changes || !sameAC3(f.r, t.first, firstSpan)
		}
		if tailBuf != nil {
			if !payload.readInto(ctx, f.r, tailBuf) {
				return 0, 0, false, false
			}
			// Estimated frame durations cannot extend the verified timeline.
			if !t.hasTail || ts > t.end {
				t.hasTail, t.end = true, ts
			}
		}
		return number, pts, group.key && (!simple || flags&0x80 != 0), true
	}
	return 0, 0, false, false
}

// firstLacedFrame extracts the byte span of the first audio frame inside a
// Matroska laced block (RFC 9559 section 10.3: 1=Xiph, 2=Fixed-size, 3=EBML).
func firstLacedFrame(r io.ReaderAt, payload byteSpan, lace byte) (byteSpan, bool) {
	var buf [1024]byte
	avail := min(payload.size(), int64(len(buf)))
	if avail < 2 || !readAt(r, buf[:avail], payload.start) {
		return byteSpan{}, false
	}
	nMinus1 := int(buf[0])
	switch lace {
	case 2: // Fixed-size lacing
		nFrames := int64(nMinus1 + 1)
		rem := payload.size() - 1
		if rem <= 0 || rem%nFrames != 0 {
			return byteSpan{}, false
		}
		frameSize := rem / nFrames
		return byteSpan{payload.start + 1, payload.start + 1 + frameSize}, true
	case 1: // Xiph lacing
		if nMinus1 == 0 {
			return byteSpan{payload.start + 1, payload.end}, true
		}
		pos := int64(1)
		var firstSize, sumSizes int64
		for i := range nMinus1 {
			var sz int64
			for {
				if pos >= avail {
					return byteSpan{}, false
				}
				b := buf[pos]
				pos++
				sz += int64(b)
				if sz > payload.size()-pos {
					return byteSpan{}, false
				}
				if b < 255 {
					break
				}
			}
			if sz <= 0 {
				return byteSpan{}, false
			}
			if i == 0 {
				firstSize = sz
			}
			sumSizes += sz
			if sumSizes >= payload.size()-pos {
				return byteSpan{}, false
			}
		}
		dataStart := payload.start + pos
		return byteSpan{dataStart, dataStart + firstSize}, true
	case 3: // EBML lacing
		if nMinus1 == 0 { // FFmpeg expects a size here and drops the block.
			return byteSpan{}, false
		}
		pos := int64(1)
		u0, w, ok := matroska.ReadVint(buf[pos:avail], false)
		if !ok || u0 == 0 || u0 > uint64(payload.size()-pos) { //nolint:gosec // payload.size()-pos is positive.
			return byteSpan{}, false
		}
		pos += int64(w)
		firstSize := int64(u0) //nolint:gosec // Bounded by payload size.
		cur := firstSize
		sumSizes := firstSize
		for i := 1; i < nMinus1; i++ {
			u, w, ok := matroska.ReadVint(buf[pos:avail], false)
			if !ok || w < 1 || w > 8 {
				return byteSpan{}, false
			}
			pos += int64(w)
			bias := (int64(1) << (7*w - 1)) - 1
			delta := int64(u) - bias //nolint:gosec // w<=8 holds at most 56 data bits.
			cur += delta
			if cur <= 0 || cur > payload.size()-pos {
				return byteSpan{}, false
			}
			sumSizes += cur
			if sumSizes >= payload.size()-pos {
				return byteSpan{}, false
			}
		}
		if sumSizes >= payload.size()-pos {
			return byteSpan{}, false
		}
		dataStart := payload.start + pos
		return byteSpan{dataStart, dataStart + firstSize}, true
	default:
		return byteSpan{}, false
	}
}
