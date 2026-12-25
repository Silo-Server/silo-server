package dialogue

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"slices"
	"testing"
	"time"
)

func ms(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

func TestEncodeDecodeKeepsEveryCueAtMillisecondPrecision(t *testing.T) {
	in := Transcript{Cues: []Cue{
		{Start: ms(1000) + 400*time.Microsecond, End: ms(2000) + 999*time.Microsecond, Text: "Hello, there"},
		{Start: ms(3500), End: ms(4000), Text: "..."},
		{Start: ms(3500), End: ms(3000), Text: "a negative duration"}, // equal start, End before Start
		{Start: ms(2000), End: ms(2500), Text: "an earlier start after a later one"},
		{Start: ms(9_000_000), End: ms(9_001_000), Text: "caf\u00e9 \u4f60\u597d"},
	}}
	want := make([]Cue, len(in.Cues))
	for i, c := range in.Cues {
		want[i] = Cue{Start: ms(c.Start.Milliseconds()), End: ms(c.End.Milliseconds()), Text: c.Text}
	}
	payload, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Cues, want) {
		t.Fatalf("Decode(Encode(cues)) = %+v, want %+v", got.Cues, want)
	}

	empty, err := Encode(Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Decode(empty); err != nil || len(got.Cues) != 0 {
		t.Fatalf("Decode of an empty transcript = %+v, %v; want no cues", got, err)
	}
}

// setEncodeLimit lowers the most bytes Encode writes until the test ends.
func setEncodeLimit(t *testing.T, n int) {
	t.Helper()
	old := encodeLimit
	encodeLimit = n
	t.Cleanup(func() { encodeLimit = old })
}

// TestEncodeRefusesAPayloadOverTheLimit pins that a transcript whose stored
// bytes the decoder would refuse is refused on write.
func TestEncodeRefusesAPayloadOverTheLimit(t *testing.T) {
	setEncodeLimit(t, 1024)

	small := Transcript{Cues: []Cue{{Start: ms(0), End: ms(1000), Text: "short"}}}
	if _, err := Encode(small); err != nil {
		t.Fatalf("Encode of a small transcript: %v", err)
	}
	big := Transcript{Cues: []Cue{{Start: ms(0), End: ms(1000), Text: string(bytes.Repeat([]byte("a"), 2048))}}}
	if _, err := Encode(big); err == nil {
		t.Fatal("Encode of a transcript over the limit succeeded")
	}
}

// frameParts is a frame as its three sections, built by hand so a test can
// make it wrong in one place.
type frameParts struct {
	version uint64
	runText string
	cueMap  []byte
	display []byte
}

func uvarints(vs ...uint64) []byte {
	var b []byte
	for _, v := range vs {
		b = binary.AppendUvarint(b, v)
	}
	return b
}

// compressRaw puts raw bytes in a zstd frame with a checksum, as Encode does,
// so a damaged payload still passes the frame's own check.
func compressRaw(t *testing.T, raw []byte) []byte {
	t.Helper()
	enc, err := transcriptEncoder()
	if err != nil {
		t.Fatal(err)
	}
	return enc.EncodeAll(raw, nil)
}

func (p frameParts) raw() []byte {
	b := uvarints(p.version, uint64(len(p.runText)), uint64(len(p.cueMap)))
	b = append(b, p.runText...)
	b = append(b, p.cueMap...)
	return append(b, p.display...)
}

// oneCueDisplay is the display section of one cue, "hello there", at 1-2 s.
func oneCueDisplay() []byte {
	b := uvarints(1)
	b = binary.AppendVarint(b, 1000)
	b = binary.AppendVarint(b, 1000)
	b = binary.AppendUvarint(b, uint64(len("hello there")))
	return append(b, "hello there"...)
}

func validParts() frameParts {
	return frameParts{
		version: PayloadVersion,
		runText: "hello there",
		cueMap:  uvarints(1, 0, 0), // one mapped cue: index 0 at offset 0
		display: oneCueDisplay(),
	}
}

// TestDamagedFramesAreRefused pins that a frame that passes the zstd checksum
// but breaks the layout is an error for Decode.
func TestDamagedFramesAreRefused(t *testing.T) {
	ok := validParts()
	payload := compressRaw(t, ok.raw())
	if got, err := Decode(payload); err != nil || len(got.Cues) != 1 {
		t.Fatalf("the undamaged frame: Decode = %+v, %v", got, err)
	}

	withCueMap := func(b []byte) frameParts { p := validParts(); p.cueMap = b; return p }
	withDisplay := func(b []byte) frameParts { p := validParts(); p.display = b; return p }
	displayCue := func(start, dur int64, text string) []byte {
		b := binary.AppendVarint(nil, start)
		b = binary.AppendVarint(b, dur)
		b = binary.AppendUvarint(b, uint64(len(text)))
		return append(b, text...)
	}
	overflow := bytes.Repeat([]byte{0xff}, 11) // a varint that never ends within 64 bits

	for _, tc := range []struct {
		name string
		raw  []byte
		want error // nil: any error
	}{
		{"a truncated header", uvarints(PayloadVersion), nil},
		{"another version", func() []byte { p := validParts(); p.version = PayloadVersion + 1; return p.raw() }(), errPayloadVersion},
		{"run text with an empty cue map", withCueMap(uvarints(0)).raw(), errCorruptFrame},
		{"a first offset above 0", withCueMap(uvarints(1, 0, 3)).raw(), errCorruptFrame},
		{"trailing bytes inside the cue map length", withCueMap(append(uvarints(1, 0, 0), 0)).raw(), errCorruptFrame},
		{"a cue map entry that does not rise", withCueMap(uvarints(2, 0, 0, 0, 1)).raw(), errCorruptFrame},
		{"an offset past the run text", withCueMap(uvarints(2, 0, 0, 1, 99)).raw(), errCorruptFrame},
		{"a cue index past the cues", withCueMap(uvarints(1, 5, 0)).raw(), errCorruptFrame},
		{"a cue count larger than the bytes left", withDisplay(uvarints(1000, 1, 2, 3)).raw(), errCorruptFrame},
		{"a varint overflow in the display", withDisplay(append(uvarints(1), overflow...)).raw(), errCorruptFrame},
		{"a start past what a Duration holds", withDisplay(append(uvarints(1), displayCue(math.MaxInt64/int64(time.Millisecond)+1, 1000, "hello there")...)).raw(), errCorruptFrame},
		{"an end past what a Duration holds", withDisplay(append(uvarints(1), displayCue(0, math.MaxInt64/int64(time.Millisecond)+1, "hello there")...)).raw(), errCorruptFrame},
		{"a display tail that is cut", withDisplay(append(uvarints(2), displayCue(1000, 1000, "hello there")...)).raw(), errCorruptFrame},
		{"bytes after the last cue", withDisplay(append(oneCueDisplay(), 0)).raw(), errCorruptFrame},
		{"a text longer than the bytes left", withDisplay(append(uvarints(1), displayCue(0, 1000, "hello there")[:5]...)).raw(), errCorruptFrame},
		{"over the decoded limit", make([]byte, maxDecodedBytes+1), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := compressRaw(t, tc.raw)
			if got, err := Decode(payload); err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Errorf("Decode = %+v, %v; want an error matching %v", got, err, tc.want)
			}
		})
	}
}

// pinnedPayloads holds, per PayloadVersion, the SHA-256 of Encode's
// uncompressed bytes over pinCues.
var pinnedPayloads = map[int]string{
	1: "7639ba1214996a57d47b70bc5ba74cc6b4ec72598b73086cd2bb39d2e132ca09",
}

// pinCues mixes the scripts whose normalization has changed before, with a run
// break and a cue that normalizes to nothing.
func pinCues() []Cue {
	return []Cue{
		{Start: ms(1000), End: ms(2000), Text: "Hello, World!"},
		{Start: ms(2500), End: ms(3000), Text: "\u1100\u200d\u1161 and \u1100'\u1161"},
		{Start: ms(3500), End: ms(4000), Text: "..."},
		{Start: ms(4500), End: ms(5000), Text: "\u13eb \uabbb \u13f2 \u13fa"},
		{Start: ms(20_000), End: ms(21_000), Text: "\uff76\uff9e \u304b\u3099 \u30ab\u3099"},
		{Start: ms(21_500), End: ms(22_000), Text: "\u0bc6\u0bbe \u0b47\u0b3e Caf\u00e9"},
	}
}

// TestPayloadBytesArePinned fails when the bytes Encode stores change without
// a new PayloadVersion: a changed Normalize or run rule would leave old rows
// reading as ready while they hold differently normalized text.
func TestPayloadBytesArePinned(t *testing.T) {
	raw, err := encodeRaw(Transcript{Cues: pinCues()})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	got := hex.EncodeToString(sum[:])
	want, ok := pinnedPayloads[PayloadVersion]
	if !ok || got != want {
		t.Fatalf("stored payload bytes changed: bump PayloadVersion and pin its bytes (version %d, sha256 %s, pinned %q)", PayloadVersion, got, want)
	}
}
