package keyframes

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/matroska"
)

// el encodes one EBML element with an 8-byte size, so an element's length
// never depends on its values and cluster positions can be computed up front.
func el(id uint64, parts ...[]byte) []byte {
	data := bytes.Join(parts, nil)
	var out []byte
	switch {
	case id > 0xFFFFFF:
		out = append(out, byte(id>>24), byte(id>>16), byte(id>>8), byte(id))
	case id > 0xFFFF:
		out = append(out, byte(id>>16), byte(id>>8), byte(id))
	case id > 0xFF:
		out = append(out, byte(id>>8), byte(id))
	default:
		out = append(out, byte(id))
	}
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(data)))
	size[0] = 0x01
	return append(append(out, size[:]...), data...)
}

func uintEl(id, v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return el(id, b[:])
}

func floatEl(id uint64, v float64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], math.Float64bits(v))
	return el(id, b[:])
}

const (
	audioTrack = 1
	videoTrack = 2
)

// block encodes a SimpleBlock at a timestamp relative to its cluster.
func block(track uint64, rel int16, key bool) []byte {
	var flags byte
	if key {
		flags = 0x80
	}
	var ts [2]byte
	binary.BigEndian.PutUint16(ts[:], uint16(rel))
	return el(idSimpleBlock, []byte{0x80 | byte(track)}, ts[:], []byte{flags}, bytes.Repeat([]byte{0xAA}, 16))
}

// groupBlock encodes a BlockGroup; a referencing block is not a keyframe.
func groupBlock(track uint64, rel int16, references bool) []byte {
	var ts [2]byte
	binary.BigEndian.PutUint16(ts[:], uint16(rel))
	parts := [][]byte{el(idBlock, []byte{0x80 | byte(track)}, ts[:], []byte{0}, bytes.Repeat([]byte{0xBB}, 16))}
	if references {
		parts = append(parts, uintEl(idReferenceBlock, 40))
	}
	return el(idBlockGroup, parts...)
}

func cluster(ticks uint64, blocks ...[]byte) []byte {
	return el(idCluster, append([][]byte{uintEl(idClusterTimestamp, ticks)}, blocks...)...)
}

var (
	ebmlHeader = el(idEBML, el(0x4282, []byte("matroska")))
	info       = el(idInfo, uintEl(idTimestampScale, 1_000_000), floatEl(idDuration, 12_500))
	tracks     = el(idTracks,
		el(idTrackEntry, uintEl(idTrackNumber, audioTrack), uintEl(idTrackType, 2)),
		el(idTrackEntry, uintEl(idTrackNumber, videoTrack), uintEl(idTrackType, trackTypeVideo)),
	)
	// Video keyframes at 0, 2.216s (a BlockGroup) and 4.218s; non-keyframes
	// and audio between them.
	clusterA = cluster(0,
		block(videoTrack, 0, true),
		block(audioTrack, 10, true),
		block(videoTrack, 40, false),
		groupBlock(videoTrack, 80, true),
		groupBlock(videoTrack, 2216, false),
	)
	clusterB = cluster(4218,
		block(videoTrack, 0, true),
		block(videoTrack, 40, false),
	)
)

type layout struct {
	cuesFirst   bool    // Cues before the clusters, found by the linear scan
	unknownSize bool    // a live-style segment with no size
	dropCue     *uint64 // a video keyframe left out of the Cues
	noPositions bool
}

// file builds a Matroska file whose Cues index the fixture's keyframes, plus
// an audio cue and a duplicate, pointing at the clusters that hold them.
func file(l layout) []byte {
	seekHead := func(pos uint64) []byte {
		return el(idSeekHead, el(idSeek, uintEl(idSeekID, idCues), uintEl(idSeekPosition, pos)))
	}
	head := slices.Concat(seekHead(0), info, tracks)
	cuesLen := len(cuesFor(l, 0, 0))
	posA := uint64(len(head))
	if l.cuesFirst {
		posA += uint64(cuesLen)
	}
	posB := posA + uint64(len(clusterA))
	cues := cuesFor(l, posA, posB)

	var body []byte
	if l.cuesFirst {
		body = slices.Concat(seekHead(uint64(len(head))), info, tracks, cues, clusterA, clusterB)
	} else {
		body = slices.Concat(seekHead(posB+uint64(len(clusterB))), info, tracks, clusterA, clusterB, cues)
	}
	if l.unknownSize {
		return slices.Concat(ebmlHeader, []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, body)
	}
	return slices.Concat(ebmlHeader, el(idSegment, body))
}

func cuesFor(l layout, posA, posB uint64) []byte {
	point := func(ticks, track, pos uint64) []byte {
		if l.dropCue != nil && ticks == *l.dropCue && track == videoTrack {
			return nil
		}
		trackPos := [][]byte{uintEl(idCueTrack, track)}
		if !l.noPositions {
			trackPos = append(trackPos, uintEl(idCueClusterPosition, pos))
		}
		return el(idCuePoint, uintEl(idCueTime, ticks), el(idCueTrackPos, trackPos...))
	}
	points := [][]byte{
		point(4218, videoTrack, posB),
		point(0, videoTrack, posA),
		point(10, audioTrack, posA), // audio: not a video keyframe
		point(2216, videoTrack, posA),
		point(2216, videoTrack, posA), // duplicate
	}
	return el(idCues, points...)
}

func ptr[T any](v T) *T { return &v }

func read(f []byte) (Index, error) {
	return readPlanIndex(context.Background(), bytes.NewReader(f), int64(len(f)))
}

func wantIndex(t *testing.T, got Index, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if want := []float64{0, 2.216, 4.218}; !slices.Equal(got.Keyframes, want) {
		t.Fatalf("keyframes = %v, want %v", got.Keyframes, want)
	}
	if got.Duration != 12.5 {
		t.Fatalf("duration = %v, want 12.5", got.Duration)
	}
}

// Info may come after the clusters too. Its timestamp scale, here 2ms per
// tick, must still convert the cue times.
func TestReadMatroskaInfoAfterClustersThroughSeekHead(t *testing.T) {
	scaledInfo := el(idInfo, uintEl(idTimestampScale, 2_000_000), floatEl(idDuration, 6_250))
	seekHead := func(cuesPos, infoPos uint64) []byte {
		return el(idSeekHead,
			el(idSeek, uintEl(idSeekID, idCues), uintEl(idSeekPosition, cuesPos)),
			el(idSeek, uintEl(idSeekID, idInfo), uintEl(idSeekPosition, infoPos)))
	}
	posA := uint64(len(seekHead(0, 0)) + len(tracks))
	posB := posA + uint64(len(clusterA))
	cues := cuesFor(layout{}, posA, posB)
	cuesPos := posB + uint64(len(clusterB))
	infoPos := cuesPos + uint64(len(cues))
	segment := el(idSegment, seekHead(cuesPos, infoPos), tracks, clusterA, clusterB, cues, scaledInfo)
	got, err := read(slices.Concat(ebmlHeader, segment))
	if err != nil {
		t.Fatal(err)
	}
	if want := []float64{0, 4.432, 8.436}; !slices.Equal(got.Keyframes, want) || got.Duration != 12.5 {
		t.Fatalf("keyframes %v, duration %v; want %v and 12.5", got.Keyframes, got.Duration, want)
	}
}

// Malformed data in a cue point makes the index incomplete, even when the
// points read around it happen to cover every keyframe: here the broken one
// is a duplicate.
func TestReadMatroskaRejectsMalformedCues(t *testing.T) {
	seekHead := func(pos uint64) []byte {
		return el(idSeekHead, el(idSeek, uintEl(idSeekID, idCues), uintEl(idSeekPosition, pos)))
	}
	posA := uint64(len(seekHead(0)) + len(info) + len(tracks))
	posB := posA + uint64(len(clusterA))
	payload := cuesFor(layout{}, posA, posB)[12:] // past the Cues ID and its 8-byte size
	// A duplicate cue point whose track position holds a cut-off CueTrack.
	truncatedTrack := el(idCuePoint, uintEl(idCueTime, 2216),
		el(idCueTrackPos, uintEl(idCueTrack, videoTrack)[:5], uintEl(idCueClusterPosition, posA)))
	for name, malformed := range map[string][]byte{
		"truncated cue point":      el(idCues, payload[:len(payload)-3]),
		"truncated track position": el(idCues, payload, truncatedTrack),
	} {
		t.Run(name, func(t *testing.T) {
			segment := el(idSegment, seekHead(posB+uint64(len(clusterB))), info, tracks, clusterA, clusterB, malformed)
			_, err := read(slices.Concat(ebmlHeader, segment))
			if !errors.Is(err, ErrNoIndex) {
				t.Fatalf("err = %v, want ErrNoIndex", err)
			}
		})
	}
}

// A plan built on Cues that skip keyframes would cut segments where FFmpeg
// doesn't, so such a file has no usable index.
func TestReadMatroskaRejectsCuesMissingKeyframes(t *testing.T) {
	for name, l := range map[string]layout{
		"keyframe without a cue (Block)":       {dropCue: ptr(uint64(2216))},
		"keyframe without a cue (SimpleBlock)": {dropCue: ptr(uint64(4218)), cuesFirst: true},
		"cues without cluster positions":       {noPositions: true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := read(file(l))
			if !errors.Is(err, ErrIncompleteIndex) || !errors.Is(err, ErrNoIndex) {
				t.Fatalf("err = %v, want ErrIncompleteIndex (an ErrNoIndex)", err)
			}
		})
	}
}

func TestReadMatroskaWithoutIndex(t *testing.T) {
	for name, segment := range map[string][]byte{
		"no cues":      el(idSegment, info, tracks, clusterA),
		"no video cue": el(idSegment, info, tracks, el(idCues, el(idCuePoint, uintEl(idCueTime, 0), el(idCueTrackPos, uintEl(idCueTrack, audioTrack))))),
		// Without Info the cue times can't be converted.
		"no info": el(idSegment, tracks, cuesFor(layout{}, 0, 0), clusterA),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := read(slices.Concat(ebmlHeader, segment))
			if !errors.Is(err, ErrNoIndex) {
				t.Fatalf("err = %v, want ErrNoIndex", err)
			}
		})
	}
}

// A Cues element larger than the reader loads is a damaged file, not a
// multi-gigabyte allocation.
func TestReadMatroskaRejectsOversizedCues(t *testing.T) {
	huge := []byte{0x1C, 0x53, 0xBB, 0x6B, 0x01, 0x00, 0x00, 0x00, 0x10, 0x00, 0x00, 0x00}
	// An unknown-size segment, so the reader reaches the Cues header.
	f := slices.Concat(
		ebmlHeader,
		[]byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		info, tracks, huge,
	)
	if _, err := read(f); err == nil || errors.Is(err, ErrNoIndex) {
		t.Fatalf("err = %v, want a size error", err)
	}
}

// manyClusters builds a file with ten clusters, each holding two video
// keyframes, and Cues for all of them except dropTicks, plus extraCue in its
// cluster if set. Sampled reads check clusters 0, 3, 6 and 9 and the ones
// after them. Cluster 2 sits between two samples.
func manyClusters(dropTicks uint64, extraCue uint64, padding int) []byte {
	head := slices.Concat(info, tracks)
	var clusters [][]byte
	for c := range 10 {
		base := uint64(c) * 4000
		clusters = append(clusters, cluster(base, block(videoTrack, 0, true), block(videoTrack, 40, false), block(videoTrack, 2000, true)))
	}
	cuesFor := func(positions []uint64) []byte {
		var points [][]byte
		point := func(ticks, pos uint64) []byte {
			return el(idCuePoint, uintEl(idCueTime, ticks),
				el(idCueTrackPos, uintEl(idCueTrack, videoTrack), uintEl(idCueClusterPosition, pos)))
		}
		for c := range 10 {
			for _, rel := range []uint64{0, 2000} {
				if ticks := uint64(c)*4000 + rel; ticks != dropTicks {
					points = append(points, point(ticks, positions[c]))
				}
			}
		}
		if extraCue != 0 {
			points = append(points, point(extraCue, positions[extraCue/4000]))
		}
		return el(idCues, points...)
	}
	// The Cues come before the clusters; their length doesn't depend on the
	// positions they hold.
	positions := make([]uint64, 10)
	pos := uint64(len(head) + len(cuesFor(positions)))
	for c, cl := range clusters {
		positions[c] = pos
		pos += uint64(len(cl))
	}
	if padding > 0 {
		clusters = append(clusters, el(idVoid, make([]byte, padding)))
	}
	body := slices.Concat(head, cuesFor(positions), slices.Concat(clusters...))
	return slices.Concat(ebmlHeader, el(idSegment, body))
}

// A keyframe left out of the Cues where no check reads is the cost of not
// reading every cluster (#2453): ReadMatroska accepts the file, and a playback
// that finds FFmpeg cutting elsewhere rejects it (keyframes.Reject).
func TestReadMatroskaChecksTheSamplesAndTheTail(t *testing.T) {
	idx, err := read(manyClusters(1<<62, 0, 0))
	if err != nil || len(idx.Keyframes) != 20 {
		t.Fatalf("complete cues: %d keyframes, %v; want 20 and no error", len(idx.Keyframes), err)
	}
	// The last frame is at 38s, 1.96s after the one before it.
	if math.Abs(idx.VideoEnd-39.96) > 1e-9 {
		t.Fatalf("VideoEnd = %v, want 39.96", idx.VideoEnd)
	}

	// A short clip can exceed the relay's byte budget. A local file
	// still needs its missing cue detected before playback starts.
	large := manyClusters(2*4000+2000, 0, compactCueBytes)
	if _, err := read(large); err != nil {
		t.Fatalf("a cue missing from cluster 2: %v, want it unread", err)
	}
	path := filepath.Join(t.TempDir(), "short.mkv")
	if err := os.WriteFile(path, large, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(t.Context(), path); !errors.Is(err, ErrIncompleteIndex) {
		t.Fatalf("missing cue in a short local clip: %v", err)
	}
	// A compact clip can finish while the first segment is published.
	// Verify a bad cue between samples before committing to that timing.
	if _, err := read(manyClusters(2*4000+2000, 2*4000+2400, 0)); !errors.Is(err, ErrIncompleteIndex) {
		t.Fatalf("misplaced cue in a short clip: %v", err)
	}
	if _, err := read(manyClusters(1<<62, 2*4000+2400, 0)); !errors.Is(err, ErrIncompleteIndex) {
		t.Fatalf("extra cue in a short clip: %v", err)
	}
	// After the last cue, every keyframe needs one.
	if _, err := read(manyClusters(9*4000+2000, 0, 0)); !errors.Is(err, ErrIncompleteIndex) {
		t.Fatalf("the last keyframe uncued: err = %v, want ErrIncompleteIndex", err)
	}
	// A last cue on a frame that isn't a keyframe would plan a boundary
	// FFmpeg can't cut at.
	if _, err := read(manyClusters(1<<62, 9*4000+2040, 0)); !errors.Is(err, ErrIncompleteIndex) {
		t.Fatalf("a last cue on no keyframe: err = %v, want ErrIncompleteIndex", err)
	}
}

// readCounter counts ReadAt calls.
type readCounter struct {
	r     *bytes.Reader
	reads int
}

func (c *readCounter) ReadAt(p []byte, off int64) (int, error) {
	c.reads++
	return c.r.ReadAt(p, off)
}

// Cues that stop long before the end leave the tail unindexed; reading on to
// the end would read the file. The limit is found from element headers alone,
// before any block is read.
func TestReadMatroskaRejectsCuesThatStopEarly(t *testing.T) {
	var clusters [][]byte
	for c := range maxTailElements + 1 {
		clusters = append(clusters, cluster(uint64(c)*40, block(videoTrack, 0, c == 0)))
	}
	head := slices.Concat(info, tracks)
	cuesFor := func(pos uint64) []byte {
		return el(idCues, el(idCuePoint, uintEl(idCueTime, 0),
			el(idCueTrackPos, uintEl(idCueTrack, videoTrack), uintEl(idCueClusterPosition, pos))))
	}
	pos := uint64(len(head) + len(cuesFor(0)))
	f := slices.Concat(ebmlHeader, el(idSegment, slices.Concat(head, cuesFor(pos), slices.Concat(clusters...))))
	r := &readCounter{r: bytes.NewReader(f)}
	if _, err := readPlanIndex(t.Context(), r, int64(len(f))); !errors.Is(err, ErrIncompleteIndex) {
		t.Fatalf("err = %v, want ErrIncompleteIndex", err)
	}
	// The header and metadata, the sampled clusters, and one read per tail
	// element: not the timestamp and block of each tail cluster too.
	if r.reads > maxTailElements+25 {
		t.Fatalf("%d reads, want the tail's element headers and few more", r.reads)
	}
	// ReadMatroska, trickplay's keyframe lookup, doesn't need the video's
	// end, so the tail doesn't cost it the keyframes the Cues give.
	if idx, err := ReadMatroska(t.Context(), bytes.NewReader(f), int64(len(f))); err != nil || len(idx.Keyframes) != 1 {
		t.Fatalf("ReadMatroska = %v, %v; want the cued keyframe", idx.Keyframes, err)
	}
}

// cuesLast builds the fixture file with Cues after the clusters, found
// through the seek head, using infoEl for Info and adding extra cue points.
func cuesLast(infoEl []byte, extra ...[]byte) []byte {
	seekHead := func(pos uint64) []byte {
		return el(idSeekHead, el(idSeek, uintEl(idSeekID, idCues), uintEl(idSeekPosition, pos)))
	}
	posA := uint64(len(seekHead(0)) + len(infoEl) + len(tracks))
	posB := posA + uint64(len(clusterA))
	payload := cuesFor(layout{}, posA, posB)[12:] // past the Cues ID and its 8-byte size
	cues := el(idCues, append([][]byte{payload}, extra...)...)
	segment := el(idSegment, seekHead(posB+uint64(len(clusterB))), infoEl, tracks, clusterA, clusterB, cues)
	return slices.Concat(ebmlHeader, segment)
}

// A video cue that depends on other frames, or on decoder state beyond the
// track's own, can't start a segment, so the Cues can't plan one.
func TestReadMatroskaRejectsDependentVideoCues(t *testing.T) {
	for name, dependency := range map[string][]byte{
		"frame reference": el(idCueReference, uintEl(0x96, 0)),
		"codec state":     uintEl(idCueCodecState, 100),
	} {
		t.Run(name, func(t *testing.T) {
			// A duplicate of the 2.216s keyframe's cue, so coverage alone
			// would accept the file.
			point := el(idCuePoint, uintEl(idCueTime, 2216),
				el(idCueTrackPos, dependency, uintEl(idCueTrack, videoTrack)))
			if _, err := read(cuesLast(info, point)); !errors.Is(err, ErrNoIndex) {
				t.Fatalf("err = %v, want ErrNoIndex", err)
			}
		})
	}
}

// voidPaddingReader serves prefix + voidCount 2-byte Void elements + suffix
// without allocating the padding bytes, failing reads once maxReads is
// exceeded so an unbounded walk aborts quickly in tests.
type voidPaddingReader struct {
	prefix    []byte
	voidCount int64
	suffix    []byte
	reads     int
	maxReads  int
}

var errReadLimitExceeded = errors.New("test read limit exceeded")

func (r *voidPaddingReader) size() int64 {
	return int64(len(r.prefix)) + r.voidCount*2 + int64(len(r.suffix))
}

func (r *voidPaddingReader) ReadAt(p []byte, off int64) (int, error) {
	r.reads++
	if r.maxReads > 0 && r.reads > r.maxReads {
		return 0, errReadLimitExceeded
	}
	total := r.size()
	if off < 0 || off >= total {
		return 0, io.EOF
	}
	prefixEnd := int64(len(r.prefix))
	padEnd := prefixEnd + r.voidCount*2
	written := 0
	for written < len(p) && off+int64(written) < total {
		pos := off + int64(written)
		switch {
		case pos < prefixEnd:
			n := copy(p[written:], r.prefix[pos:])
			written += n
		case pos < padEnd:
			if (pos-prefixEnd)%2 == 0 {
				p[written] = byte(idVoid)
			} else {
				p[written] = 0x80
			}
			written++
		default:
			n := copy(p[written:], r.suffix[pos-padEnd:])
			written += n
		}
	}
	if written < len(p) {
		return written, io.EOF
	}
	return written, nil
}

// An MKV padded with tiny Void elements at top-level or inside clusters and
// block groups, which cost a read per element, must fail fast instead of
// stalling.
func TestReadMatroskaRejectsTinyElementPadding(t *testing.T) {
	voids := func(n int) []byte { return bytes.Repeat([]byte{byte(idVoid), 0x80}, n) }

	t.Run("segment top-level", func(t *testing.T) {
		segHeader := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
		prefix := slices.Concat(ebmlHeader, segHeader)
		head := slices.Concat(info, tracks)
		cuesLen := len(cuesFor(layout{cuesFirst: true}, 0, 0))
		posA := uint64(1_000_000*2 + len(head) + cuesLen)
		posB := posA + uint64(len(clusterA))
		suffix := slices.Concat(head, cuesFor(layout{cuesFirst: true}, posA, posB), clusterA, clusterB)

		r := &voidPaddingReader{prefix: prefix, voidCount: 1_000_000, suffix: suffix, maxReads: 500}
		if _, err := ReadMatroska(t.Context(), r, r.size()); !errors.Is(err, ErrNoIndex) {
			t.Fatalf("err = %v (reads=%d), want ErrNoIndex", err, r.reads)
		}
		if r.reads > 100 {
			t.Fatalf("reads = %d, want bounded top-level scan", r.reads)
		}
	})

	singleClusterFile := func(cl []byte) []byte {
		head := slices.Concat(info, tracks)
		sample := el(idCues, el(idCuePoint, uintEl(idCueTime, 0),
			el(idCueTrackPos, uintEl(idCueTrack, videoTrack), uintEl(idCueClusterPosition, 0))))
		pos := uint64(len(head) + len(sample))
		cues := el(idCues, el(idCuePoint, uintEl(idCueTime, 0),
			el(idCueTrackPos, uintEl(idCueTrack, videoTrack), uintEl(idCueClusterPosition, pos))))
		return slices.Concat(ebmlHeader, el(idSegment, head, cues, cl))
	}
	var ts [2]byte
	clusterCases := map[string][]byte{
		"cluster": singleClusterFile(el(idCluster, voids(500), uintEl(idClusterTimestamp, 0), block(videoTrack, 0, true))),
		"block group": singleClusterFile(cluster(0, el(idBlockGroup, voids(500),
			el(idBlock, []byte{0x80 | byte(videoTrack)}, ts[:], []byte{0}, bytes.Repeat([]byte{0xBB}, 16))))),
	}
	for name, f := range clusterCases {
		t.Run(name, func(t *testing.T) {
			r := &voidPaddingReader{prefix: f, maxReads: 250}
			if _, err := ReadMatroska(t.Context(), r, r.size()); !errors.Is(err, ErrIncompleteIndex) {
				t.Fatalf("err = %v (reads=%d), want ErrIncompleteIndex", err, r.reads)
			}
			if r.reads > 150 {
				t.Fatalf("reads = %d, want bounded scan", r.reads)
			}
		})
	}

	t.Run("spec block group children aren't padding", func(t *testing.T) {
		// A muxer may write Slices (or a CRC-32) in every BlockGroup; more
		// such groups than maxClusterNonBlockChildren in one cluster are
		// still a valid cluster.
		blk := el(idBlock, []byte{0x80 | byte(videoTrack)}, ts[:], []byte{0}, []byte{0x01})
		bg := el(idBlockGroup, el(matroska.IDCRC32, []byte{0, 0, 0, 0}), el(matroska.IDSlices), blk)
		f := singleClusterFile(cluster(0, bytes.Repeat(bg, 2*maxClusterNonBlockChildren)))
		if _, err := ReadMatroska(t.Context(), bytes.NewReader(f), int64(len(f))); err != nil {
			t.Fatalf("err = %v, want the cluster indexed", err)
		}
	})
}
