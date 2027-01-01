// Package dialogue owns the dialogue transcripts: one per media file and
// language, derived from the file's subtitles, stored in dialogue_transcripts,
// and rebuilt on demand.
package dialogue

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// PayloadVersion names the layout of a stored transcript and the matching
// rules it was built with (Normalize and the run rule). A change to either
// bumps it, and a server rebuilds rows of an older version and never claims a
// row of a newer one. TestPayloadBytesArePinned fails until a bump has its
// pinned bytes.
const PayloadVersion = 1

const (
	// maxDecodedBytes bounds what Decode inflates, so a damaged or hostile row
	// cannot exhaust memory. Encode refuses a payload over the same bound.
	maxDecodedBytes = 64 << 20
	// zstdLevel is the compression level of a stored transcript. It does not
	// change the decoded bytes, so it is not part of PayloadVersion.
	zstdLevel = zstd.SpeedBestCompression
	// maxMS bounds a cue time in milliseconds to what a time.Duration holds.
	maxMS = math.MaxInt64 / int64(time.Millisecond)
)

// maxCueGap is the longest silence inside a run: the next cue joins a run when
// it starts at most this long after the previous cue ends.
const maxCueGap = 2 * time.Second

// encodeLimit is the most uncompressed bytes Encode writes; tests lower it.
var encodeLimit = maxDecodedBytes

var (
	errPayloadVersion = errors.New("unsupported payload version")
	errCorruptFrame   = errors.New("corrupt transcript frame")
)

// Cue is one line of dialogue on the playback timeline.
type Cue struct {
	Start, End time.Duration
	Text       string
}

// Transcript is a file's cues in the order the player shows them.
type Transcript struct {
	Cues []Cue
}

// The zstd codecs are safe for concurrent EncodeAll and DecodeAll calls, so
// one of each serves the process.
var (
	transcriptEncoder = sync.OnceValues(func() (*zstd.Encoder, error) {
		// Each best-compression worker retains about 34 MiB of tables.
		// Share one across transcript builds instead of one per CPU.
		return zstd.NewWriter(nil, zstd.WithEncoderLevel(zstdLevel), zstd.WithEncoderConcurrency(1))
	})
	transcriptDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
		return zstd.NewReader(nil, zstd.WithDecoderMaxMemory(maxDecodedBytes))
	})
)

// Encode returns t as one zstd frame. Its bytes, uncompressed, are:
//
//	uvarint  PayloadVersion
//	uvarint  runTextLen
//	uvarint  cueMapLen
//	bytes    run text: each cue's normalized text, one space between the
//	         non-empty cues of a run, one '\n' before each later run that has
//	         text
//	bytes    cue map: uvarint mappedCount, then for each cue with text
//	         uvarint cueIndexDelta, uvarint offsetDelta (the first entry's
//	         deltas count from 0)
//	bytes    display: uvarint cueCount, then for each cue varint
//	         startDeltaMS (from the previous cue's start), varint durationMS,
//	         uvarint textLen and the cue's text
//
// A run is a stretch of cues that each start at most maxCueGap after the
// previous one ends, measured on the stored milliseconds over every cue,
// including those that normalize to nothing. Normalize never emits '\n', so
// no query matches across a run break.
func Encode(t Transcript) ([]byte, error) {
	raw, err := encodeRaw(t)
	if err != nil {
		return nil, err
	}
	enc, err := transcriptEncoder()
	if err != nil {
		return nil, fmt.Errorf("encode transcript: %w", err)
	}
	return enc.EncodeAll(raw, nil), nil
}

// encodeRaw returns the uncompressed bytes of Encode.
func encodeRaw(t Transcript) ([]byte, error) {
	const maxCueGapMS = int64(maxCueGap / time.Millisecond)
	var (
		runText     []byte
		entries     []byte
		mapped      uint64
		display     = binary.AppendUvarint(nil, uint64(len(t.Cues)))
		prevIdx     int
		prevOff     int
		prevStart   int64
		prevEnd     int64
		run         int
		lastTextRun = -1
	)
	for i, c := range t.Cues {
		start, end := c.Start.Milliseconds(), c.End.Milliseconds()
		if i > 0 && start-prevEnd > maxCueGapMS {
			run++
		}
		prevEnd = end
		if n := Normalize(c.Text); n != "" {
			if len(runText) > 0 {
				sep := byte(' ')
				if run != lastTextRun {
					sep = '\n'
				}
				runText = append(runText, sep)
			}
			lastTextRun = run
			off := len(runText)
			runText = append(runText, n...)
			entries = binary.AppendUvarint(entries, uint64(i-prevIdx)) //nolint:gosec // G115: cue indexes rise.
			entries = binary.AppendUvarint(entries, uint64(off-prevOff))
			prevIdx, prevOff = i, off
			mapped++
		}
		display = binary.AppendVarint(display, start-prevStart)
		display = binary.AppendVarint(display, end-start)
		display = binary.AppendUvarint(display, uint64(len(c.Text)))
		display = append(display, c.Text...)
		prevStart = start
	}
	cueMap := binary.AppendUvarint(nil, mapped)
	cueMap = append(cueMap, entries...)

	raw := make([]byte, 0, 3*binary.MaxVarintLen64+len(runText)+len(cueMap)+len(display))
	raw = binary.AppendUvarint(raw, PayloadVersion)
	raw = binary.AppendUvarint(raw, uint64(len(runText)))
	raw = binary.AppendUvarint(raw, uint64(len(cueMap)))
	raw = append(raw, runText...)
	raw = append(raw, cueMap...)
	raw = append(raw, display...)
	if len(raw) > encodeLimit {
		return nil, fmt.Errorf("encode transcript: %d bytes, over the %d byte limit", len(raw), encodeLimit)
	}
	return raw, nil
}

// Decode reverses Encode: the cues, with times in whole milliseconds. It
// refuses a payload of another version, one that inflates past 64 MiB and any
// frame that fails the checks of parseFrame.
func Decode(payload []byte) (Transcript, error) {
	dec, err := transcriptDecoder()
	if err != nil {
		return Transcript{}, fmt.Errorf("decode transcript: %w", err)
	}
	raw, err := dec.DecodeAll(payload, nil)
	if err != nil {
		return Transcript{}, fmt.Errorf("decode transcript: %w", err)
	}
	f, err := parseFrame(raw)
	if err != nil {
		return Transcript{}, fmt.Errorf("decode transcript: %w", err)
	}
	return Transcript{Cues: f.cues}, nil
}

// frameSections is the three sections of an inflated frame, slices of it.
type frameSections struct {
	runText, cueMap, display []byte
}

// readSections splits an inflated frame after its three header fields. It
// checks the version and that both lengths fit in the bytes left.
func readSections(raw []byte) (frameSections, error) {
	var fields [3]uint64
	for i := range fields {
		v, n := binary.Uvarint(raw)
		if n <= 0 {
			return frameSections{}, fmt.Errorf("%w: header field %d", errCorruptFrame, i)
		}
		fields[i], raw = v, raw[n:]
	}
	if fields[0] != PayloadVersion {
		return frameSections{}, fmt.Errorf("%w: version %d, want %d", errPayloadVersion, fields[0], PayloadVersion)
	}
	runLen, mapLen := fields[1], fields[2]
	if runLen > uint64(len(raw)) || mapLen > uint64(len(raw))-runLen {
		return frameSections{}, fmt.Errorf("%w: sections of %d and %d bytes in %d", errCorruptFrame, runLen, mapLen, len(raw))
	}
	return frameSections{
		runText: raw[:runLen],
		cueMap:  raw[runLen : runLen+mapLen],
		display: raw[runLen+mapLen:],
	}, nil
}

// frame is a parsed, fully checked frame.
type frame struct {
	runText []byte // aliases the inflated bytes
	// cueIdx and offsets are the cue map: the index of each cue that has text
	// and where its text starts in runText, both rising.
	cueIdx, offsets []int
	cues            []Cue // text copied out of the inflated bytes
}

// parseFrame reads a whole inflated frame. It fails on a frame whose cue map
// holds an entry when the run text is empty or none when it is not, whose
// first offset is not 0, whose indexes or offsets do not rise strictly or
// leave their bounds, whose cue map or display does not end where it says, or
// whose cue times do not fit a time.Duration. Every length is checked against
// the bytes left before anything is allocated.
func parseFrame(raw []byte) (frame, error) {
	s, err := readSections(raw)
	if err != nil {
		return frame{}, err
	}
	f := frame{runText: s.runText}
	if f.cueIdx, f.offsets, err = readCueMap(s.cueMap, len(s.runText)); err != nil {
		return frame{}, err
	}
	if f.cues, err = readDisplay(s.display); err != nil {
		return frame{}, err
	}
	if n := len(f.cueIdx); n > 0 && f.cueIdx[n-1] >= len(f.cues) {
		return frame{}, fmt.Errorf("%w: cue map names cue %d of %d", errCorruptFrame, f.cueIdx[n-1], len(f.cues))
	}
	return f, nil
}

func readCueMap(b []byte, textLen int) (idx, offsets []int, err error) {
	count, n := binary.Uvarint(b)
	if n <= 0 {
		return nil, nil, fmt.Errorf("%w: cue map count", errCorruptFrame)
	}
	b = b[n:]
	if (textLen == 0) != (count == 0) {
		return nil, nil, fmt.Errorf("%w: cue map holds %d entries for %d bytes of text", errCorruptFrame, count, textLen)
	}
	// Every entry takes at least two bytes.
	if count > uint64(len(b))/2 {
		return nil, nil, fmt.Errorf("%w: cue map count %d in %d bytes", errCorruptFrame, count, len(b))
	}
	idx, offsets = make([]int, 0, count), make([]int, 0, count)
	var cue, off int
	for k := range count {
		dIdx, n := binary.Uvarint(b)
		if n <= 0 {
			return nil, nil, fmt.Errorf("%w: cue map entry %d", errCorruptFrame, k)
		}
		b = b[n:]
		dOff, n := binary.Uvarint(b)
		if n <= 0 {
			return nil, nil, fmt.Errorf("%w: cue map entry %d", errCorruptFrame, k)
		}
		b = b[n:]
		if k == 0 && dOff != 0 || k > 0 && (dIdx == 0 || dOff == 0) {
			return nil, nil, fmt.Errorf("%w: cue map entry %d does not rise", errCorruptFrame, k)
		}
		// Neither delta can honestly exceed the frame, so the sums stay far
		// from overflow.
		if dIdx > maxDecodedBytes || dOff >= uint64(textLen) { //nolint:gosec // G115: textLen is a length.
			return nil, nil, fmt.Errorf("%w: cue map entry %d out of bounds", errCorruptFrame, k)
		}
		cue += int(dIdx)
		off += int(dOff) //nolint:gosec // G115: dOff is below textLen, checked above.
		if off >= textLen {
			return nil, nil, fmt.Errorf("%w: cue map entry %d starts at %d of %d", errCorruptFrame, k, off, textLen)
		}
		idx, offsets = append(idx, cue), append(offsets, off)
	}
	if len(b) != 0 {
		return nil, nil, fmt.Errorf("%w: %d bytes after the cue map entries", errCorruptFrame, len(b))
	}
	return idx, offsets, nil
}

func readDisplay(b []byte) ([]Cue, error) {
	count, n := binary.Uvarint(b)
	if n <= 0 {
		return nil, fmt.Errorf("%w: cue count", errCorruptFrame)
	}
	b = b[n:]
	// Every cue takes at least three bytes.
	if count > uint64(len(b))/3 {
		return nil, fmt.Errorf("%w: %d cues in %d bytes", errCorruptFrame, count, len(b))
	}
	cues := make([]Cue, 0, count)
	var start int64
	for k := range count {
		dStart, n := binary.Varint(b)
		if n <= 0 {
			return nil, fmt.Errorf("%w: cue %d start", errCorruptFrame, k)
		}
		b = b[n:]
		dur, n := binary.Varint(b)
		if n <= 0 {
			return nil, fmt.Errorf("%w: cue %d duration", errCorruptFrame, k)
		}
		b = b[n:]
		textLen, n := binary.Uvarint(b)
		if n <= 0 || textLen > uint64(len(b)-n) { //nolint:gosec // G115: n is at most len(b).
			return nil, fmt.Errorf("%w: cue %d text", errCorruptFrame, k)
		}
		b = b[n:]
		// start stays within one maxMS, so a delta within two cannot overflow.
		if dStart < -2*maxMS || dStart > 2*maxMS || dur < -2*maxMS || dur > 2*maxMS {
			return nil, fmt.Errorf("%w: cue %d time out of range", errCorruptFrame, k)
		}
		start += dStart
		end := start + dur
		if start < -maxMS || start > maxMS || end < -maxMS || end > maxMS {
			return nil, fmt.Errorf("%w: cue %d time out of range", errCorruptFrame, k)
		}
		cues = append(cues, Cue{
			Start: time.Duration(start) * time.Millisecond,
			End:   time.Duration(end) * time.Millisecond,
			Text:  string(b[:textLen]),
		})
		b = b[textLen:]
	}
	if len(b) != 0 {
		return nil, fmt.Errorf("%w: %d bytes after the last cue", errCorruptFrame, len(b))
	}
	return cues, nil
}
