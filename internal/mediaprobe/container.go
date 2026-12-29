package mediaprobe

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"sync"
	"time"
)

const (
	streamAudio    = "audio"
	streamVideo    = "video"
	streamSubtitle = "subtitle"
	mp4AVC         = "avc1"
	mp4AC3         = "ac-3"

	MatroskaFormat = "matroska,webm"
	MP4Format      = "mov,mp4,m4a,3gp,3g2,mj2"

	// These bounds apply to the optional reader. Larger indexes stay on FFprobe.
	maxProbeIndex  = 8 << 20
	maxProbeTracks = 128
)

// ContainerProbeResult captures both parsed container metadata (when supported)
// and whether the container's tail was verified for seeks from VerifiedFrom
// through VerifiedEnd.
type ContainerProbeResult struct {
	Probe        *ContainerProbe
	Whole        bool
	VerifiedFrom float64
	VerifiedEnd  float64
	// PacketSeek is an indexed seek for FFprobe when the tail exceeds
	// the native read budget. It does not establish reachability.
	PacketSeek float64
}

// ProbeContainer parses container headers and verifies tail reachability for
// supported Matroska and MP4 files. When tailSeek is non-nil, only tail
// reachability at that timestamp is verified.
func ProbeContainer(ctx context.Context, source io.ReaderAt, size int64, format string, tailSeconds float64, tailSeek *float64) ContainerProbeResult {
	switch format {
	case MatroskaFormat:
		return probeMatroskaResult(ctx, source, size, tailSeconds, tailSeek)
	case MP4Format:
		return probeMP4Result(ctx, source, size, tailSeconds, tailSeek)
	default:
		return ContainerProbeResult{}
	}
}

type Chapter struct {
	Start, End float64
	Title      string
}

// ContainerProbe holds container facts in the same units as FFprobe. A nil
// probe leaves all metadata to FFprobe. A tail verdict can still be available
// for a structurally supported file whose codec metadata needs FFprobe.
type ContainerProbe struct {
	Duration, Start float64
	Tags            map[string]string
	Streams         []Stream
	MatroskaTracks  []MatroskaTrack
	Chapters        []Chapter
}

type byteSpan struct {
	start, end int64
}

func (s byteSpan) size() int64 { return s.end - s.start }

const (
	maxTailVerifyBytes = 2 << 20 // per packet
	maxTailReadBytes   = 16 << 20
)

func (s byteSpan) readable(r io.ReaderAt) bool {
	if s.size() <= 0 || s.size() > maxTailVerifyBytes {
		return false
	}
	return s.readAll(context.Background(), r)
}

// Read through the span so a mid-packet I/O error fails verification.
func (s byteSpan) readAll(ctx context.Context, r io.ReaderAt) bool {
	var buf [32 << 10]byte
	return s.readInto(ctx, r, buf[:])
}

func (s byteSpan) readInto(ctx context.Context, r io.ReaderAt, buf []byte) bool {
	for off := s.start; off < s.end; {
		n := min(s.end-off, int64(len(buf)))
		if ctx.Err() != nil || !readAt(r, buf[:n], off) {
			return false
		}
		off += n
	}
	return true
}

func readAt(r io.ReaderAt, dst []byte, at int64) bool {
	n, err := r.ReadAt(dst, at)
	return n == len(dst) && err == nil
}

// timedReader starts no read once its time is up. The zero time never is.
type timedReader struct {
	io.ReaderAt
	until   time.Time
	expired bool
}

func (r *timedReader) ReadAt(dst []byte, offset int64) (int, error) {
	if !r.until.IsZero() && !time.Now().Before(r.until) {
		r.expired = true
		return 0, os.ErrDeadlineExceeded
	}
	return r.ReaderAt.ReadAt(dst, offset)
}

const probeReadWindow = 64 << 10

var probeReadBuffers sync.Pool

// probeReader serves nearby header reads from one window. Each probe owns
// its window until it returns. Large indexes read straight into their destination.
type probeReader struct {
	source io.ReaderAt
	size   int64
	buffer *[probeReadWindow]byte
	offset int64
	cached []byte
}

func newProbeReader(source io.ReaderAt, size int64) *probeReader {
	buffer, ok := probeReadBuffers.Get().(*[probeReadWindow]byte)
	if !ok {
		buffer = new([probeReadWindow]byte)
	}
	return &probeReader{source: source, size: size, buffer: buffer}
}

func (r *probeReader) release() { probeReadBuffers.Put(r.buffer) }

func (r *probeReader) ReadAt(dst []byte, offset int64) (int, error) {
	length := int64(len(dst))
	if length == 0 {
		return 0, nil
	}
	if offset < 0 || offset >= r.size || length > r.size-offset || length > probeReadWindow {
		return r.source.ReadAt(dst, offset)
	}
	// A packet can straddle two windows. Keep the bytes we already read
	// instead of fetching the end of the first window a second time.
	copied := 0
	if start := offset - r.offset; start >= 0 && start < int64(len(r.cached)) {
		copied = copy(dst, r.cached[start:])
		if copied == len(dst) {
			return copied, nil
		}
		dst = dst[copied:]
		offset += int64(copied)
	}
	// A seek to a header often only needs a few bytes, especially when
	// the index sends a large tail to FFprobe. Use the full window once
	// we read sequentially or request a larger payload.
	const headerWindow = 4 << 10
	windowSize := min(int64(probeReadWindow), r.size-offset)
	if length <= headerWindow && (len(r.cached) == 0 || offset != r.offset+int64(len(r.cached))) {
		windowSize = min(windowSize, headerWindow)
	}
	r.cached = nil
	window := r.buffer[:windowSize]
	if n, err := r.source.ReadAt(window, offset); err != nil || n != len(window) {
		// A read-ahead failure can lie beyond the requested bytes.
		n, err := r.source.ReadAt(dst, offset)
		return copied + n, err
	}
	r.offset, r.cached = offset, window
	return copied + copy(dst, window), nil
}

func seconds(v float64) string { return strconv.FormatFloat(v, 'f', 6, 64) }

func rate(n, d uint64) string {
	g := gcd(n, d)
	return fmt.Sprintf("%d/%d", n/g, d/g)
}

func displayRatio(w, h uint64) string {
	g := gcd(w, h)
	return fmt.Sprintf("%d:%d", w/g, h/g)
}

func gcd(a, b uint64) uint64 {
	for b != 0 {
		a, b = b, a%b
	}
	return max(a, 1)
}

func validTimeline(v float64) bool { return v > 0 && v <= 1_000_000 && !math.IsNaN(v) }

func flag(enabled bool) int {
	if enabled {
		return 1
	}
	return 0
}
