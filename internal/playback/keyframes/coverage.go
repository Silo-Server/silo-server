package keyframes

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"slices"

	"github.com/Silo-Server/silo-server/internal/matroska"
)

// ErrIncompleteIndex means the file's Cues leave out some video keyframes.
// Matroska recommends a cue for every video keyframe but doesn't require
// one, and a plan built on a partial list would cut segments where FFmpeg
// doesn't. It is reported as ErrNoIndex.
var ErrIncompleteIndex = fmt.Errorf("%w: cues leave out video keyframes", ErrNoIndex)

const (
	idCueClusterPosition = matroska.IDCueClusterPosition
	idClusterTimestamp   = matroska.IDClusterTimestamp
	idSimpleBlock        = matroska.IDSimpleBlock
	idBlockGroup         = matroska.IDBlockGroup
	idBlock              = matroska.IDBlock
	idBlockAdditions     = matroska.IDBlockAdditions
	idReferenceBlock     = matroska.IDReferenceBlock
	idBlockDuration      = matroska.IDBlockDuration

	// coverageSamples is how many cued clusters, spread through the file, have
	// their keyframes checked against the Cues, each with the cluster after
	// it. Muxers that cue sparsely leave keyframes out of most clusters, or
	// cue only some clusters, so a few samples catch them while reading only
	// block headers.
	coverageSamples = 4
	// maxClusterChildren bounds the elements read from one cluster.
	maxClusterChildren = 20_000
	// maxClusterNonBlockChildren bounds non-block children (Timestamp, CRC-32,
	// Position, PrevSize, Void, unknown) read from one cluster, so a cluster
	// padded with tiny Void elements fails fast instead of reading up to
	// maxClusterChildren headers.
	maxClusterNonBlockChildren = 64
	// maxBlockGroupChildren bounds the children read from one BlockGroup.
	maxBlockGroupChildren = 64
	// maxTailElements bounds the top-level elements, mostly clusters, read
	// after the last cue's cluster (tailVideoEnd).
	maxTailElements = 64
	// maxTailClusterChildren bounds the total cluster children read across
	// every tail cluster in tailVideoEnd.
	maxTailClusterChildren = 2 * maxClusterChildren
)

// checkCueCoverage reads the video keyframes of a few clusters spread
// through the segment, and of the cluster after each, and reports
// ErrIncompleteIndex if any keyframe has no cue. ticks and clusters are the
// sorted, unique cue times and cluster positions (cuePoints).
func checkCueCoverage(ctx context.Context, r io.ReaderAt, segStart, segEnd int64, video uint64, ticks []uint64, clusters []int64) error {
	if len(clusters) == 0 {
		// CueClusterPosition is mandatory; without it the Cues can't be
		// checked, so they aren't trusted.
		return ErrIncompleteIndex
	}

	samples := min(coverageSamples, len(clusters))
	for i := range samples {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel := clusters[i*(len(clusters)-1)/max(samples-1, 1)]
		if rel < 0 || rel >= segEnd-segStart {
			return ErrIncompleteIndex
		}
		at := segStart + rel
		// The sampled cluster, then the one after it, which a muxer that
		// cues only some clusters leaves without any cue.
		for range 2 {
			if err := ctx.Err(); err != nil {
				return err
			}
			keys, next, _, err := clusterKeyframes(ctx, r, at, segEnd, video, nil, maxClusterChildren)
			if err != nil {
				return fmt.Errorf("keyframes: check cluster at %d: %w", at, err)
			}
			for _, k := range keys {
				if _, ok := slices.BinarySearch(ticks, k); !ok {
					return ErrIncompleteIndex
				}
			}
			if next >= segEnd {
				break
			}
			id, _, _, err := matroska.ReadElementHeader(r, next)
			if err != nil && !isShortRead(err) {
				return fmt.Errorf("keyframes: read element at %d: %w", next, err)
			}
			if err != nil || id != idCluster {
				break
			}
			at = next
		}
	}
	return nil
}

// clusterScanState accumulates timestamps and bounds while scanning a cluster.
type clusterScanState struct {
	video        uint64
	clusterTicks int64
	haveTicks    bool
	keys         []int64
	latest       videoEnd // relative to the cluster
	nonBlocks    int
}

func (s *clusterScanState) visitChild(ctx context.Context, r io.ReaderAt, id uint64, data, size int64, remaining int) (int, error) {
	extra := 0
	switch id {
	case idClusterTimestamp:
		s.nonBlocks++
		b, err := matroska.ReadElementData(r, data, size, 8)
		if err != nil {
			return 0, err
		}
		ts := matroska.Uint(b)
		if ts > math.MaxInt64 {
			return 0, fmt.Errorf("cluster timestamp %d out of range", ts)
		}
		s.clusterTicks, s.haveTicks = int64(ts), true
	case idSimpleBlock:
		track, rel, flags, _, err := readBlockHeader(r, data, size)
		if err != nil {
			return 0, err
		}
		if track == s.video {
			s.latest.add(rel, 0)
			if flags&0x80 != 0 {
				s.keys = append(s.keys, rel)
			}
		}
	case idBlockGroup:
		track, rel, key, duration, children, padding, err := readBlockGroupContext(ctx, r, data, size, remaining)
		extra = children
		if err != nil {
			return extra, err
		}
		s.nonBlocks += padding
		if track == s.video {
			s.latest.add(rel, duration)
			if key {
				s.keys = append(s.keys, rel)
			}
		}
	default:
		s.nonBlocks++
	}
	if s.nonBlocks > maxClusterNonBlockChildren {
		return extra, ErrIncompleteIndex
	}
	return extra, nil
}

// clusterKeyframes returns the timestamps, in ticks, of the video track's
// keyframes in the cluster at off, where the next element starts, and how many
// child elements (including BlockGroup children) it inspected. It reads element
// headers and the first bytes of each block, never the frames.
func clusterKeyframes(ctx context.Context, r io.ReaderAt, off, segEnd int64, video uint64, last *videoEnd, maxChildren int) ([]uint64, int64, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	id, size, headerLen, err := matroska.ReadElementHeader(r, off)
	if err != nil {
		return nil, 0, 0, err
	}
	if id != idCluster {
		return nil, 0, 0, fmt.Errorf("cue points at element %#x, not a cluster", id)
	}
	at := off + headerLen
	end := segEnd
	if size != unknownSize && at <= end && size < end-at {
		end = at + size
	}

	state := clusterScanState{video: video}
	n := 0
	for at < end && n < maxChildren {
		if err := ctx.Err(); err != nil {
			return nil, 0, n, err
		}
		id, size, headerLen, err := matroska.ReadElementHeader(r, at)
		if err != nil {
			if isShortRead(err) {
				break
			}
			return nil, 0, n, err
		}
		// An unknown-size cluster ends where the next top-level element
		// starts.
		if id == idCluster || id == idCues || size == unknownSize {
			end = at
			break
		}
		data := at + headerLen
		// A child that runs past the cluster, such as a cut-off file's last
		// block, still has a readable header: count it, then stop.
		overrun := size > end-data
		if overrun {
			if data >= end {
				at = end
				break
			}
			size = end - data
		}
		n++
		extra, err := state.visitChild(ctx, r, id, data, size, maxChildren-n)
		n += extra
		if err != nil {
			return nil, 0, n, err
		}
		at = data + size
		if overrun {
			break
		}
	}
	if n >= maxChildren && at < end {
		// Not every block was read, so the cluster can't vouch for the Cues.
		return nil, 0, n, ErrIncompleteIndex
	}
	if !state.haveTicks {
		return nil, 0, n, fmt.Errorf("cluster at %d has no timestamp", off)
	}
	if last != nil {
		if state.latest.n > 0 {
			last.add(state.clusterTicks+state.latest.last, state.latest.lastDuration)
		}
		if state.latest.n > 1 {
			last.add(state.clusterTicks+state.latest.prev, 0)
		}
	}
	ticks := make([]uint64, 0, len(state.keys))
	for _, rel := range state.keys {
		if t := state.clusterTicks + rel; t >= 0 {
			ticks = append(ticks, uint64(t))
		}
	}
	return ticks, end, n, nil
}

// readBlockHeader reads a (Simple)Block's track number, timestamp relative
// to its cluster, flags, and the header's length, after which the frame
// data starts.
func readBlockHeader(r io.ReaderAt, off, size int64) (track uint64, rel int64, flags byte, headerLen int64, err error) {
	var buf [12]byte
	n := min(int64(len(buf)), size)
	if _, err := r.ReadAt(buf[:n], off); err != nil {
		return 0, 0, 0, 0, err
	}
	track, trackLen, ok := matroska.ReadVint(buf[:n], false)
	if !ok || int64(trackLen+3) > n {
		return 0, 0, 0, 0, fmt.Errorf("short block header at %d", off)
	}
	rel = int64(int16(binary.BigEndian.Uint16(buf[trackLen:])))
	return track, rel, buf[trackLen+2], int64(trackLen + 3), nil
}

// readBlockGroup reads a BlockGroup's block header, whether it is a keyframe
// (a block without a ReferenceBlock references no other frame), and its
// BlockDuration in ticks, or 0 when it has none.
func readBlockGroup(r io.ReaderAt, off, size int64) (track uint64, rel int64, key bool, duration int64, err error) {
	track, rel, key, duration, _, _, err = readBlockGroupContext(context.Background(), r, off, size, maxBlockGroupChildren)
	return track, rel, key, duration, err
}

func readBlockGroupContext(ctx context.Context, r io.ReaderAt, off, size int64, maxChildren int) (track uint64, rel int64, key bool, duration int64, children, padding int, err error) {
	if size < 0 || size > math.MaxInt64-off {
		return 0, 0, false, 0, 0, 0, fmt.Errorf("block group at %d has invalid size %d", off, size)
	}
	end := off + size
	key = true
	haveBlock := false
	limit := min(maxBlockGroupChildren, maxChildren)
	for at := off; at < end; {
		if children >= limit {
			return 0, 0, false, 0, children, padding, ErrIncompleteIndex
		}
		if err := ctx.Err(); err != nil {
			return 0, 0, false, 0, children, padding, err
		}
		id, childSize, headerLen, err := matroska.ReadElementHeader(r, at)
		if err != nil {
			return 0, 0, false, 0, children, padding, err
		}
		children++
		if childSize == unknownSize {
			return 0, 0, false, 0, children, padding, fmt.Errorf("unknown-size element in block group at %d", at)
		}
		data := at + headerLen
		if childSize > end-data {
			return 0, 0, false, 0, children, padding, fmt.Errorf("block group child at %d runs past block group", at)
		}
		switch id {
		case idBlock:
			track, rel, _, _, err = readBlockHeader(r, data, childSize)
			if err != nil {
				return 0, 0, false, 0, children, padding, err
			}
			haveBlock = true
		case idReferenceBlock:
			key = false
		case idBlockDuration:
			b, err := matroska.ReadElementData(r, data, childSize, 8)
			if err != nil {
				return 0, 0, false, 0, children, padding, err
			}
			if d := matroska.Uint(b); d <= math.MaxInt64 {
				duration = int64(d)
			}
		case idBlockAdditions, matroska.IDReferencePriority, matroska.IDCodecState, matroska.IDDiscardPadding,
			matroska.IDBlockVirtual, matroska.IDReferenceVirtual, matroska.IDSlices, matroska.IDReferenceFrame,
			matroska.IDCRC32:
			// The other elements a BlockGroup may hold, and its checksum:
			// a muxer may write any of them in every group, so they aren't
			// padding.
		default:
			padding++
		}
		at = data + childSize
	}
	if !haveBlock {
		return 0, 0, false, 0, children, padding, nil
	}
	return track, rel, key, duration, children, padding, nil
}

// videoEnd keeps the two latest distinct timestamps of a track's frames, and
// the latest frame's own duration when its block gives one.
type videoEnd struct {
	last, prev   int64
	lastDuration int64 // in ticks; 0 when the block doesn't say
	n            int   // how many of last and prev are set
}

// add records a frame at t ticks; duration is its BlockDuration, or 0.
func (v *videoEnd) add(t, duration int64) {
	switch {
	case v.n > 0 && t == v.last:
		// Blocks sharing the last timestamp end with the longest.
		v.lastDuration = max(v.lastDuration, duration)
		return
	case v.n > 1 && t == v.prev:
		return
	case v.n == 0 || t > v.last:
		v.prev, v.last, v.lastDuration = v.last, t, duration
	case v.n == 1 || t > v.prev:
		v.prev = t
	default:
		return
	}
	v.n = min(v.n+1, 2)
}

// seconds returns when the last frame ends: its timestamp plus its block's
// duration, else the track's default frame duration, else the gap to the
// frame before. It returns 0 when that can't be worked out.
func (v videoEnd) seconds(timescale int64, frame float64) float64 {
	if v.n == 0 {
		return 0
	}
	scale := float64(timescale) / 1e9
	if v.lastDuration > 0 {
		frame = float64(v.lastDuration) * scale
	}
	if frame <= 0 {
		if v.n < 2 {
			return 0
		}
		frame = float64(v.last-v.prev) * scale
	}
	return float64(v.last)*scale + frame
}

// tailVideoEnd reads the clusters from the last cue's to the end of the
// segment and returns where the video's last frame ends. FFmpeg's last
// segment ends there, not at the container's duration. The clusters it reads
// must have every video keyframe cued, and the last cue must be one of them:
// a cue on a frame that isn't a keyframe would plan a boundary FFmpeg can't
// cut at. A muxer that cues every keyframe leaves a few seconds after the
// last cue, so more than maxTailElements elements means the Cues leave out
// the end of the file.
func tailVideoEnd(ctx context.Context, r io.ReaderAt, segStart, segEnd int64, video uint64, ticks []uint64, clusters []int64) (videoEnd, error) {
	var end videoEnd
	if len(clusters) == 0 || clusters[len(clusters)-1] < 0 || clusters[len(clusters)-1] >= segEnd-segStart {
		return end, ErrIncompleteIndex
	}
	lastCue := ticks[len(ticks)-1]
	cued := false
	start := segStart + clusters[len(clusters)-1]
	// Count the elements first, one header read each, so Cues that stop
	// early cost a few reads rather than every block of the clusters after
	// them. An unknown-size element can't be skipped; the walk below counts
	// what follows it.
	for n, at := 0, start; at < segEnd; n++ {
		if n == maxTailElements {
			return end, ErrIncompleteIndex
		}
		if err := ctx.Err(); err != nil {
			return end, err
		}
		_, size, headerLen, err := matroska.ReadElementHeader(r, at)
		if err != nil {
			if isShortRead(err) {
				break
			}
			return end, fmt.Errorf("keyframes: read the end of the file at %d: %w", at, err)
		}
		if size == unknownSize || size > segEnd-(at+headerLen) {
			break
		}
		at += headerLen + size
	}
	at := start
	remaining := maxTailClusterChildren
	for n := 0; at < segEnd; n++ {
		if n == maxTailElements {
			return end, ErrIncompleteIndex
		}
		if err := ctx.Err(); err != nil {
			return end, err
		}
		id, size, headerLen, err := matroska.ReadElementHeader(r, at)
		if err != nil {
			if isShortRead(err) {
				break
			}
			return end, fmt.Errorf("keyframes: read the end of the file at %d: %w", at, err)
		}
		if id != idCluster {
			if size == unknownSize {
				// It can't be skipped, so the clusters after it, if any,
				// can't be read.
				return end, ErrIncompleteIndex
			}
			if size > segEnd-(at+headerLen) {
				break
			}
			at += headerLen + size
			continue
		}
		if remaining <= 0 {
			return end, ErrIncompleteIndex
		}
		keys, next, used, err := clusterKeyframes(ctx, r, at, segEnd, video, &end, min(maxClusterChildren, remaining))
		if err != nil {
			return end, fmt.Errorf("keyframes: check cluster at %d: %w", at, err)
		}
		remaining -= used
		for _, k := range keys {
			if _, ok := slices.BinarySearch(ticks, k); !ok {
				return end, ErrIncompleteIndex
			}
			cued = cued || k == lastCue
		}
		if next <= at {
			return end, ErrIncompleteIndex
		}
		at = next
	}
	if !cued {
		return end, ErrIncompleteIndex
	}
	return end, nil
}
