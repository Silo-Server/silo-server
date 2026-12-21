// Package keyframes reads a media file's video keyframe times from its
// container index, without reading the media itself, and plans HLS segment
// boundaries on them.
package keyframes

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"slices"

	"github.com/Silo-Server/silo-server/internal/matroska"
)

// ErrNoIndex means the file has no usable keyframe index: no Cues, none for
// its video track, video cues that aren't independent, or unusable timing
// metadata.
var ErrNoIndex = errors.New("keyframes: no keyframe index")

// notMatroskaError reports a file that isn't Matroska or WebM: a stable fact
// about the file, unlike a read failure.
type notMatroskaError struct{}

func (notMatroskaError) Error() string { return "keyframes: not a Matroska file" }

// isShortRead reports a read past the end of the file. A failed read can carry
// the same end-of-file error, as a relayed source cut mid-transfer does; that
// is transient and says nothing about the file's length.
func isShortRead(err error) bool {
	return (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) && !transient(err)
}

// Index is a file's video keyframe times, in seconds on the container's
// timeline, ascending and without duplicates.
type Index struct {
	Keyframes []float64
	// Duration is the container's duration in seconds, or 0 when unknown.
	Duration float64
	// VideoEnd is when the video track's last frame ends, in seconds on the
	// same timeline as Keyframes, or 0 when unknown; only Load sets it.
	// Other tracks can run longer, so it can be earlier than Duration.
	VideoEnd float64
	// File is the version of the file Load read the index from, or zero.
	File Version
	// Sample hashes only what the plan reader saw on its local file.
	// This catches edits to those bytes, not writes outside the samples.
	Sample []byte
	// hevc locates the keyframe blocks of an HEVC video track, or is nil
	// (see HEVCKeyframeIsIDR).
	hevc *hevcLayout
}

// Matroska element IDs, from the Matroska specification.
const (
	idEBML                = matroska.IDEBML
	idSegment             = matroska.IDSegment
	idSeekHead            = matroska.IDSeekHead
	idSeek                = matroska.IDSeek
	idSeekID              = matroska.IDSeekID
	idSeekPosition        = matroska.IDSeekPosition
	idInfo                = matroska.IDInfo
	idTimestampScale      = matroska.IDTimestampScale
	idDuration            = matroska.IDDuration
	idTracks              = matroska.IDTracks
	idTrackEntry          = matroska.IDTrackEntry
	idTrackNumber         = matroska.IDTrackNumber
	idTrackType           = matroska.IDTrackType
	idDefaultDuration     = matroska.IDDefaultDuration
	idTrackTimestampScale = matroska.IDTrackTimestampScale
	idCues                = matroska.IDCues
	idCuePoint            = matroska.IDCuePoint
	idCueTime             = matroska.IDCueTime
	idCueTrackPos         = matroska.IDCueTrackPositions
	idCueTrack            = matroska.IDCueTrack
	idCueCodecState       = matroska.IDCueCodecState
	idCueReference        = matroska.IDCueReference
	idCluster             = matroska.IDCluster
	trackTypeVideo        = matroska.TrackTypeVideo
	defaultTimescale      = matroska.DefaultTimestampScale
	unknownSize           = matroska.UnknownSize
)

// Upper bounds on what the reader loads into memory; anything larger is
// treated as a damaged file. The metadata elements are small. FFmpeg writes
// a video cue point in 17 to 24 bytes, so a film with a keyframe every few
// seconds has Cues well under a megabyte, and 16 MiB holds about 700,000
// points: every frame of 8 hours at 24 fps, or of 3 hours at 60 fps.
// Reading Cues costs at most about three times their size (cuePoints), so
// the limit also bounds what a crafted file can cost; walking 16 MiB of
// in-memory padding takes tens of milliseconds, so those walks need no
// element bounds of their own.
const (
	maxCuesSize     = 16 << 20
	maxTracksSize   = 16 << 20
	maxSeekHeadSize = 1 << 20
	maxInfoSize     = 1 << 20
	// maxTopLevelVisited and maxSeekHeads match mediaprobe and embeddedsub:
	// real muxers place SeekHead, Info, Tracks, and any front Cues in the
	// first handful of elements ahead of the first Cluster.
	maxTopLevelVisited = 64
	maxSeekHeads       = 8
)

type ctxReaderAtFunc func(p []byte, off int64) (int, error)

func (f ctxReaderAtFunc) ReadAt(p []byte, off int64) (int, error) { return f(p, off) }

func wrapContextReader(ctx context.Context, r io.ReaderAt) io.ReaderAt {
	if ctx.Done() == nil {
		return r
	}
	return ctxReaderAtFunc(func(p []byte, off int64) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return r.ReadAt(p, off)
	})
}

// ReadMatroska returns the keyframe index of a Matroska or WebM file from its
// Cues element, without VideoEnd. It reads the header, the seek head, segment
// info, tracks and cues, following the seek head to Cues stored after the
// clusters, and checks the Cues against the block headers of a few clusters
// spread through the file (checkCueCoverage). It never reads the frames, nor
// most of the clusters, so it costs a few reads however large the file is.
// It stops at the next read once ctx ends.
func ReadMatroska(ctx context.Context, r io.ReaderAt, size int64) (Index, error) {
	m, err := readMatroska(ctx, wrapContextReader(ctx, r), size)
	return m.Index, err
}

// readPlanIndex is ReadMatroska that also reads the clusters after the last
// cue (tailVideoEnd), which give VideoEnd and check the end of the Cues. A
// copy plan needs both; other callers, such as trickplay's keyframe lookup,
// don't, and a file whose tail fails that walk still has usable keyframes for
// them.
func readPlanIndex(ctx context.Context, r io.ReaderAt, size int64) (Index, error) {
	f, local := r.(*os.File)
	var sample hash.Hash
	if local {
		// Use the existing header, cue and cluster reads. Extra random
		// reads can delay the first segment on a network mount.
		sample = sha256.New()
		r = ctxReaderAtFunc(func(p []byte, off int64) (int, error) {
			n, err := f.ReadAt(p, off)
			_, _ = sample.Write(p[:n])
			return n, err
		})
	}
	r = wrapContextReader(ctx, r)
	m, err := readMatroska(ctx, r, size)
	if err != nil {
		return Index{}, err
	}
	// A short clip can finish while the first segment is being served.
	// Check all cues within the relay cache budget or on a local file
	// with few cues over a short span. Long titles keep sampled reads.
	spanTicks := m.ticks[len(m.ticks)-1] - m.ticks[0]
	spanSeconds := float64(spanTicks) * float64(m.timescale) / 1e9
	shortLocal := local && len(m.ticks) <= maxShortPlanCues && spanSeconds <= maxShortPlanSpanSeconds
	checkAll := m.segEnd-m.segStart <= compactCueBytes || shortLocal
	end, err := m.tailVideoEnd(ctx, r, checkAll)
	if err != nil {
		return Index{}, err
	}
	m.VideoEnd = end.seconds(m.timescale, m.frameSeconds)
	if local {
		m.Sample = sample.Sum(nil)
	}
	return m.Index, nil
}

// matroskaIndex is an Index with what reading the clusters after the last
// cue needs (readPlanIndex).
type matroskaIndex struct {
	Index
	segStart, segEnd int64
	video            uint64
	// ticks holds the video cue times, sorted and without duplicates, and
	// clusters the positions of their clusters.
	ticks     []uint64
	clusters  []int64
	timescale int64
	// frameSeconds is the video track's default frame duration, or 0.
	frameSeconds float64
}

type segmentHeader struct {
	timescale int64
	duration  float64
	video     uint64
	frameNS   uint64
	cuesAt    int64
	infoAt    int64
	tracksAt  int64
	cues      []byte
	haveInfo  bool
	haveTrack bool
	videoData []byte
}

func readMatroska(ctx context.Context, r io.ReaderAt, size int64) (matroskaIndex, error) {
	segStart, segEnd, err := readSegmentBounds(ctx, r, size)
	if err != nil {
		return matroskaIndex{}, err
	}
	h, err := scanSegmentHeader(ctx, r, segStart, segEnd)
	if err != nil {
		return matroskaIndex{}, err
	}
	if err := resolveDeferredMetadata(ctx, r, &h); err != nil {
		return matroskaIndex{}, err
	}
	if h.cues == nil || !h.haveTrack || !h.haveInfo {
		return matroskaIndex{}, ErrNoIndex
	}

	ticks, clusters, ok := cuePoints(h.cues, h.video)
	if !ok || len(ticks) == 0 {
		// A malformed cue point ends the list early, so the points read so
		// far would leave out later keyframes; a dependent video cue isn't
		// a boundary a segment can start at.
		return matroskaIndex{}, ErrNoIndex
	}
	if err := checkCueCoverage(ctx, r, segStart, segEnd, h.video, ticks, clusters); err != nil {
		return matroskaIndex{}, err
	}
	idx := Index{Keyframes: make([]float64, len(ticks))}
	for i, t := range ticks {
		idx.Keyframes[i] = float64(t) * float64(h.timescale) / 1e9
	}
	if h.duration > 0 {
		idx.Duration = h.duration * float64(h.timescale) / 1e9
	}
	idx.hevc = newHEVCLayout(h.videoData, h.cues, h.video, ticks, segStart)
	return matroskaIndex{
		Index: idx, segStart: segStart, segEnd: segEnd, video: h.video, ticks: ticks, clusters: clusters,
		timescale: h.timescale, frameSeconds: float64(h.frameNS) / 1e9,
	}, nil
}

func readSegmentBounds(ctx context.Context, r io.ReaderAt, size int64) (segStart, segEnd int64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	id, dataSize, headerLen, err := matroska.ReadElementHeader(r, 0)
	if err != nil {
		if isShortRead(err) {
			// Empty, or not starting with an EBML element at all.
			return 0, 0, notMatroskaError{}
		}
		return 0, 0, fmt.Errorf("keyframes: read EBML header: %w", err)
	}
	if id != idEBML || dataSize < 0 || headerLen > size || dataSize > size-headerLen {
		return 0, 0, notMatroskaError{}
	}
	pos := headerLen + dataSize

	id, segSize, headerLen, err := matroska.ReadElementHeader(r, pos)
	if err != nil {
		if isShortRead(err) {
			return 0, 0, notMatroskaError{}
		}
		return 0, 0, fmt.Errorf("keyframes: read segment: %w", err)
	}
	if id != idSegment {
		return 0, 0, notMatroskaError{}
	}
	segStart = pos + headerLen
	segEnd = size
	if segSize != unknownSize && segSize <= segEnd-segStart {
		segEnd = segStart + segSize
	}
	return segStart, segEnd, nil
}

func scanSegmentHeader(ctx context.Context, r io.ReaderAt, segStart, segEnd int64) (segmentHeader, error) {
	h := segmentHeader{timescale: defaultTimescale, cuesAt: -1, infoAt: -1, tracksAt: -1}
	for at, visited, seekHeads := segStart, 0, 0; at < segEnd && visited < maxTopLevelVisited; visited++ {
		if err := ctx.Err(); err != nil {
			return segmentHeader{}, err
		}
		id, dataSize, headerLen, err := matroska.ReadElementHeader(r, at)
		if err != nil {
			if isShortRead(err) {
				break
			}
			return segmentHeader{}, fmt.Errorf("keyframes: read element at %d: %w", at, err)
		}
		dataAt := at + headerLen
		if err := readSegmentHeaderElement(ctx, r, id, dataAt, dataSize, segStart, segEnd, &seekHeads, &h); err != nil {
			return segmentHeader{}, err
		}
		if h.cues != nil && h.haveInfo && h.haveTrack {
			break
		}
		// Clusters hold the media. Stop the linear scan at the first one and
		// jump to the Cues the seek head points at, if they come later.
		if id == idCluster || dataSize == unknownSize || dataSize > segEnd-dataAt {
			break
		}
		at = dataAt + dataSize
	}
	return h, nil
}

func readSegmentHeaderElement(ctx context.Context, r io.ReaderAt, id uint64, dataAt, dataSize, segStart, segEnd int64, seekHeads *int, h *segmentHeader) error {
	switch id {
	case idSeekHead:
		if *seekHeads >= maxSeekHeads || (h.cues != nil || h.cuesAt >= 0) && (h.haveInfo || h.infoAt >= 0) && (h.haveTrack || h.tracksAt >= 0) {
			return nil
		}
		*seekHeads++
		data, err := matroska.ReadElementData(r, dataAt, dataSize, maxSeekHeadSize)
		if err != nil {
			return err
		}
		parseSeekHead(data, segStart, segEnd, h)
	case idInfo:
		if h.haveInfo {
			return nil
		}
		data, err := matroska.ReadElementData(r, dataAt, dataSize, maxInfoSize)
		if err != nil {
			return err
		}
		timescale, duration, ok := parseInfo(data)
		if !ok {
			return ErrNoIndex
		}
		h.timescale, h.duration, h.haveInfo = timescale, duration, true
	case idTracks:
		if h.haveTrack {
			return nil
		}
		data, err := matroska.ReadElementData(r, dataAt, dataSize, maxTracksSize)
		if err != nil {
			return err
		}
		return applyTracks(data, h)
	case idCues:
		if h.cues != nil {
			return nil
		}
		cues, err := matroska.ReadElementData(r, dataAt, dataSize, maxCuesSize)
		if err != nil {
			return err
		}
		h.cues = cues
	}
	return nil
}

func resolveDeferredMetadata(ctx context.Context, r io.ReaderAt, h *segmentHeader) error {
	if h.cues == nil && h.cuesAt >= 0 {
		cues, err := readSeekTarget(ctx, r, h.cuesAt, idCues, maxCuesSize)
		if err != nil {
			return err
		}
		h.cues = cues
	}
	// Info and Tracks may also come after the clusters, found through the
	// seek head. Info's timestamp scale converts every cue time, so an index
	// without it isn't trusted.
	if !h.haveInfo && h.infoAt >= 0 {
		data, err := readSeekTarget(ctx, r, h.infoAt, idInfo, maxInfoSize)
		if err != nil {
			return err
		}
		timescale, duration, ok := parseInfo(data)
		if !ok {
			return ErrNoIndex
		}
		h.timescale, h.duration, h.haveInfo = timescale, duration, true
	}
	if !h.haveTrack && h.tracksAt >= 0 {
		data, err := readSeekTarget(ctx, r, h.tracksAt, idTracks, maxTracksSize)
		if err != nil {
			return err
		}
		if err := applyTracks(data, h); err != nil {
			return err
		}
	}
	return nil
}

func parseSeekHead(data []byte, segStart, segEnd int64, h *segmentHeader) {
	matroska.WalkSeekEntries(data, func(e matroska.SeekEntry) {
		if e.Position >= segEnd-segStart {
			return
		}
		target := segStart + e.Position
		switch e.ID {
		case idCues:
			if h.cuesAt < 0 {
				h.cuesAt = target
			}
		case idInfo:
			if h.infoAt < 0 {
				h.infoAt = target
			}
		case idTracks:
			if h.tracksAt < 0 {
				h.tracksAt = target
			}
		}
	})
}

func applyTracks(data []byte, h *segmentHeader) error {
	video, frameNS, scaled, found, videoData := firstVideoTrack(data)
	if scaled {
		// The track's timestamps are scaled again, a deprecated
		// feature the times here don't apply; don't plan from them.
		return ErrNoIndex
	}
	h.video, h.frameNS, h.haveTrack, h.videoData = video, frameNS, found, videoData
	return nil
}

// readSeekTarget reads the element a seek head points at, which must be want.
func readSeekTarget(ctx context.Context, r io.ReaderAt, at int64, want uint64, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, dataSize, headerLen, err := matroska.ReadElementHeader(r, at)
	if err != nil {
		return nil, fmt.Errorf("keyframes: read element at %d: %w", at, err)
	}
	if id != want {
		return nil, fmt.Errorf("keyframes: seek head points at element %#x, not %#x", id, want)
	}
	return matroska.ReadElementData(r, at+headerLen, dataSize, limit)
}

// parseInfo reads Info's timestamp scale, defaulting when it is absent, and
// duration. ok is false for an explicit scale Matroska doesn't allow (zero)
// or that doesn't fit, or incomplete metadata: guessed scaling is unsafe.
func parseInfo(info []byte) (timescale int64, duration float64, ok bool) {
	timescale, ok = defaultTimescale, true
	complete := matroska.ChildrenComplete(info, func(id uint64, v []byte) {
		switch id {
		case idTimestampScale:
			if s := matroska.Uint(v); s > 0 && s <= math.MaxInt64 {
				timescale = int64(s)
			} else {
				ok = false
			}
		case idDuration:
			duration = matroska.Float(v)
		}
	})
	return timescale, duration, complete && ok
}

// firstVideoTrack returns the first video track's number, default frame
// duration, whether it scales its timestamps again, and its TrackEntry data.
func firstVideoTrack(tracks []byte) (number, frameNS uint64, scaled, found bool, entryData []byte) {
	matroska.Children(tracks, func(id uint64, entry []byte) {
		if id != idTrackEntry || found {
			return
		}
		var n, kind, frame uint64
		trackScale := 1.0
		matroska.Children(entry, func(id uint64, v []byte) {
			switch id {
			case idTrackNumber:
				n = matroska.Uint(v)
			case idTrackType:
				kind = matroska.Uint(v)
			case idDefaultDuration:
				frame = matroska.Uint(v)
			case idTrackTimestampScale:
				trackScale = matroska.Float(v)
			}
		})
		if kind == trackTypeVideo && n > 0 {
			number, frameNS, scaled, found, entryData = n, frame, trackScale != 1, true, entry
		}
	})
	return number, frameNS, scaled, found, entryData
}

// cuePoints returns the times, in ticks, of the cue points that index the
// video track, and the positions of the clusters holding them, relative to
// the segment's data; both are sorted and without duplicates. Matroska
// muxers index video keyframes, so the times are keyframe times; whether
// every keyframe has one is checked separately (checkCueCoverage).
// It reports false when a malformed cue point stopped the walk early, or
// when a video cue declares frame dependencies or needs decoder state
// outside the initial TrackEntry: that frame can't start a segment.
//
// A crafted Cues element can hold over a million points, so it counts them
// first and allocates each list once, at its final length.
func cuePoints(cues []byte, video uint64) (ticks []uint64, clusters []int64, ok bool) {
	var nTicks, nClusters int
	if !walkCuePoints(cues, video, func(_ uint64, cluster int64) {
		nTicks++
		if cluster >= 0 {
			nClusters++
		}
	}) {
		return nil, nil, false
	}
	ticks = make([]uint64, 0, nTicks)
	clusters = make([]int64, 0, nClusters)
	walkCuePoints(cues, video, func(t uint64, cluster int64) {
		ticks = append(ticks, t)
		if cluster >= 0 {
			clusters = append(clusters, cluster)
		}
	})
	slices.Sort(ticks)
	slices.Sort(clusters)
	return slices.Compact(ticks), slices.Compact(clusters), true
}

// walkCuePoints calls fn for each cue point that indexes the video track,
// with the position of the cluster holding it (negative when the cue doesn't
// say). It reports false when a malformed cue point stopped the walk early,
// or when a video cue isn't independent (see cuePoints).
func walkCuePoints(cues []byte, video uint64, fn func(ticks uint64, cluster int64)) bool {
	independent := true
	complete := matroska.WalkCuePoints(cues, func(t uint64, hasTime bool, pos matroska.CueTrackPosition) {
		if pos.Track != video {
			return
		}
		if pos.HasReference || pos.CodecState != 0 {
			independent = false
		}
		if hasTime {
			fn(t, pos.ClusterPosition)
		}
	})
	return complete && independent
}
