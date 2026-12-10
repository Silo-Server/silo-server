package matroska

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

func TestReadElementHeaderErrors(t *testing.T) {
	r := bytes.NewReader([]byte{0x1F, 0x43})
	if _, _, _, err := ReadElementHeader(r, 0); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("cut-off header: err = %v, want ErrUnexpectedEOF", err)
	}
	if _, _, _, err := ReadElementHeader(r, 2); !errors.Is(err, io.EOF) {
		t.Fatalf("at the end: err = %v, want EOF", err)
	}
	failing := errors.New("disk gone")
	if _, _, _, err := ReadElementHeader(errReader{failing}, 0); !errors.Is(err, failing) {
		t.Fatalf("failed read: err = %v, want %v", err, failing)
	}
}

// Only a Segment or a Cluster may have an unknown size, and neither is
// walked from memory, so an unknown-size child is malformed: the walk stops
// rather than read the next 127 bytes as its payload.
func TestWalkChildrenStopsAtAnUnknownSizeChild(t *testing.T) {
	data := append([]byte{byte(IDVoid), 0xFF}, bytes.Repeat([]byte{0}, 200)...)
	calls := 0
	if WalkChildren(data, func(uint64, []byte) bool { calls++; return true }) || calls != 0 {
		t.Fatalf("walk reported complete after %d children, want it stopped before any", calls)
	}
}

func TestWalkSeekEntriesContextBoundsAndCancel(t *testing.T) {
	voids := bytes.Repeat([]byte{byte(IDVoid), 0x80}, maxSeekHeadSkipped+10)
	if err := WalkSeekEntriesContext(t.Context(), voids, func(SeekEntry) bool { return true }); !errors.Is(err, ErrTooManyElements) {
		t.Fatalf("padded SeekHead: err = %v, want ErrTooManyElements", err)
	}

	var many []byte
	for i := range ctxCheckInterval * 3 {
		seek := AppendUint(nil, IDSeekID, IDCues)
		seek = AppendUint(seek, IDSeekPosition, uint64(i))
		many = AppendElement(many, IDSeek, seek)
	}
	ctx, cancel := context.WithCancel(t.Context())
	seen := 0
	err := WalkSeekEntriesContext(ctx, many, func(SeekEntry) bool {
		seen++
		if seen == 1 {
			cancel()
		}
		return true
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SeekHead walk: err = %v (seen=%d), want context.Canceled", err, seen)
	}
	if seen >= ctxCheckInterval*2 {
		t.Fatalf("canceled SeekHead walk saw %d entries, want prompt stop", seen)
	}
}

func TestWalkCuePointsContextBoundsAndCancel(t *testing.T) {
	voids := bytes.Repeat([]byte{byte(IDVoid), 0x80}, maxCuesSkipped+10)
	if _, err := WalkCuePointsContext(t.Context(), voids, func(uint64, bool, CueTrackPosition) bool { return true }); !errors.Is(err, ErrTooManyElements) {
		t.Fatalf("padded Cues: err = %v, want ErrTooManyElements", err)
	}

	paddedPoint := AppendElement(nil, IDCuePoint, bytes.Repeat([]byte{byte(IDVoid), 0x80}, maxCuePointChildren+5))
	if _, err := WalkCuePointsContext(t.Context(), paddedPoint, func(uint64, bool, CueTrackPosition) bool { return true }); !errors.Is(err, ErrTooManyElements) {
		t.Fatalf("padded CuePoint: err = %v, want ErrTooManyElements", err)
	}

	var many []byte
	for i := range ctxCheckInterval * 3 {
		tp := AppendUint(nil, IDCueTrack, 1)
		tp = AppendUint(tp, IDCueClusterPosition, uint64(i))
		pt := AppendUint(nil, IDCueTime, uint64(i))
		pt = AppendElement(pt, IDCueTrackPositions, tp)
		many = AppendElement(many, IDCuePoint, pt)
	}
	ctx, cancel := context.WithCancel(t.Context())
	seen := 0
	_, err := WalkCuePointsContext(ctx, many, func(uint64, bool, CueTrackPosition) bool {
		seen++
		if seen == 1 {
			cancel()
		}
		return true
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Cues walk: err = %v (seen=%d), want context.Canceled", err, seen)
	}
	if seen >= ctxCheckInterval*2 {
		t.Fatalf("canceled Cues walk saw %d points, want prompt stop", seen)
	}
}

func TestParseTrackEntryTruncatedFailsClosed(t *testing.T) {
	voids := func(n int) []byte { return bytes.Repeat([]byte{byte(IDVoid), 0x80}, n) }
	zlibEnc := AppendElement(nil, IDContentEncoding,
		AppendUint(nil, IDContentEncodingType, ContentEncodingCompression))
	encTypeEncrypted := AppendUint(nil, IDContentEncodingType, ContentEncodingEncryption)

	cases := map[string][]byte{
		"padded track entry before encodings": append(
			append(AppendUint(nil, IDTrackNumber, 1), voids(maxTrackEntryChildren+5)...),
			AppendElement(nil, IDContentEncodings, zlibEnc)...,
		),
		"padded content encodings before encoding": append(
			AppendUint(nil, IDTrackNumber, 1),
			AppendElement(nil, IDContentEncodings, append(voids(maxContentEncodingChildren+5), zlibEnc...))...,
		),
		"padded content encodings after first encoding": append(
			AppendUint(nil, IDTrackNumber, 1),
			AppendElement(nil, IDContentEncodings, append(append(zlibEnc, voids(maxContentEncodingChildren+5)...), zlibEnc...))...,
		),
		"padded content encoding before type": append(
			AppendUint(nil, IDTrackNumber, 1),
			AppendElement(nil, IDContentEncodings,
				AppendElement(nil, IDContentEncoding, append(voids(maxContentEncodingChildren+5), encTypeEncrypted...)))...,
		),
		"padded content compression before algo": append(
			AppendUint(nil, IDTrackNumber, 1),
			AppendElement(nil, IDContentEncodings,
				AppendElement(nil, IDContentEncoding,
					AppendElement(nil, IDContentCompression,
						append(voids(maxContentEncodingChildren+5), AppendUint(nil, IDContentCompAlgo, CompressionHeaderStripping)...))))...,
		),
	}
	for name, entry := range cases {
		t.Run(name, func(t *testing.T) {
			got := ParseTrackEntry(entry)
			if !got.Truncated {
				t.Fatalf("Truncated = false, want true")
			}
			if len(got.Encodings) == 0 {
				t.Fatalf("Encodings is empty on truncated TrackEntry, want fail-closed placeholder")
			}
			if len(got.Encodings) == 1 && got.Encodings[0].CompAlgo != truncatedEncoding.CompAlgo {
				t.Fatalf("single encoding CompAlgo = %d, want unsupported placeholder", got.Encodings[0].CompAlgo)
			}
		})
	}
}

type errReader struct{ err error }

func (r errReader) ReadAt([]byte, int64) (int, error) { return 0, r.err }
