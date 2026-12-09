package httpstream

import (
	"io"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/andybalholm/brotli/matchfinder"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

// Levels were chosen by encoding compacted v2 JSON fixtures and catalog bodies
// from 280 B to 1.5 MB. For non-flushed bodies up to brotliBlock (64 KiB),
// brotli quality 5 (LGWin 18, RFC 7932 static dictionary) is 8-21% smaller
// than brotli V2(3) and zstd in 13-250 µs with ~1.1 MiB state per encoder.
// Above 64 KiB (and for streaming responses), zstd SpeedBetterCompression
// (bounded to a 512 KiB window) beats zstd SpeedDefault by ~10-13% and beats
// brotli V2(3) on repetitive Jellyfin/subtitle payloads at lower CPU, while
// brotli V2(3) keeps large brotli-only responses fast and bounded in memory.
// Klauspost gzip at level 6 stays within 1.4% of stdlib level 5 at 30-65% less
// CPU. Every encoder below keeps at most ~5 MiB of state whatever the body
// size, bounding memory per response being encoded at once.
const (
	gzipLevel = 6
	// brotliLevel selects NewWriterV2's block encoder (ZM matchfinder, 1 MiB
	// window) for bodies exceeding brotliBlock; levels 4 and 5 cost 1.3-3x the
	// CPU for under 4% smaller output.
	brotliLevel = 3
	// brotliBlock is the input the block encoder takes at a time, and the
	// threshold up to which brotliWriter holds input before choosing between
	// the small-body dictionary encoder and the block encoder.
	brotliBlock = 1 << 16
	// brotliSmallQuality and brotliSmallLGWin configure the pooled encoder used
	// for non-flushed bodies at or below brotliBlock (<=64 KiB). Quality 5 uses
	// RFC 7932's static dictionary for substantially smaller JSON/HTML replies.
	brotliSmallQuality = 5
	brotliSmallLGWin   = 18
	// The streaming encoder serves only responses that flush, which are
	// progressive subtitle extracts flushed every 32 KiB.
	brotliStreamQuality = 4
	brotliStreamLGWin   = 18
	// zstdWindow bounds the encoder's history. RFC 9659 caps a zstd content
	// coding's window at 8 MiB; the encoder's 8 MiB default holds about
	// 19 MB per encoder, and 512 KiB holds about 5 MB at SpeedBetterCompression
	// with the same output on these bodies.
	zstdWindow = 1 << 19
)

const (
	codingZstd   = "zstd"
	codingBrotli = "br"
	codingGzip   = "gzip"
)

// codings lists the content codings the compressor offers, in the order it
// prefers them for large (>64 KiB) and streaming responses when a client
// weights several equally: zstd has the best ratio per CPU and streams without
// flushing penalties, brotli is preferred on ties for small/held bodies
// (<=64 KiB, where RFC 7932's static dictionary wins), and gzip is what every
// client decodes.
var codings = [...]*coding{
	{name: codingZstd, newEncoder: func() encoder { return newZstdEncoder() }},
	{name: codingBrotli, newEncoder: func() encoder { return newBrotliEncoder() }},
	{name: codingGzip, alias: "x-gzip", newEncoder: func() encoder { return newGzipEncoder() }},
}

type coding struct {
	name       string
	alias      string
	newEncoder func() encoder
	pool       sync.Pool
}

// encoder is the streaming interface every coding's writer provides. Reset
// readies a pooled encoder for a new body written to dst.
type encoder interface {
	io.WriteCloser
	Flush() error
	Reset(dst io.Writer)
}

func (c *coding) get(dst io.Writer) encoder {
	e, ok := c.pool.Get().(encoder)
	if !ok {
		e = c.newEncoder()
	}
	e.Reset(dst)
	return e
}

func (c *coding) put(e encoder) { c.pool.Put(e) }

func newGzipEncoder() *gzip.Writer {
	w, err := gzip.NewWriterLevel(nil, gzipLevel)
	if err != nil {
		panic(err)
	}
	return w
}

func newZstdEncoder() *zstd.Encoder {
	e, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedBetterCompression),
		// One synchronous encoder per response: no goroutines per stream.
		zstd.WithEncoderConcurrency(1),
		zstd.WithWindowSize(zstdWindow),
		zstd.WithLowerEncoderMem(true),
		// An empty body still needs a complete frame to decode.
		zstd.WithZeroFrames(true))
	if err != nil {
		panic(err)
	}
	return e
}

func newBrotliEncoder() *brotliWriter {
	return &brotliWriter{}
}

var (
	brotliSmall   sync.Pool
	brotliStreams sync.Pool
)

// brotliWriter holds back the first brotliBlock (64 KiB) of input before
// picking an encoder:
//   - A response that ends without flushing and stays at or below 64 KiB uses
//     the pooled static-dictionary encoder (Quality 5, LGWin 18) for smaller
//     JSON/HTML replies.
//   - A response that outgrows 64 KiB switches to brotli's V2(3) block encoder
//     (lazily allocated) for fast, bounded-memory throughput on large bodies.
//   - A response that flushes before 64 KiB, such as a progressive subtitle
//     extract, switches to the pooled streaming encoder, which can end a block
//     early. A flush after the block encoder starts sends nothing early; the
//     rest follows block by block and at Close.
type brotliWriter struct {
	dst       io.Writer
	held      []byte
	block     *matchfinder.Writer
	blockMode bool
	stream    *brotli.Writer
}

func (b *brotliWriter) Reset(dst io.Writer) {
	b.dst, b.held, b.blockMode, b.stream = dst, b.held[:0], false, nil
}

func (b *brotliWriter) Write(p []byte) (int, error) {
	switch {
	case b.stream != nil:
		return b.stream.Write(p)
	case b.blockMode:
		return b.block.Write(p)
	case len(b.held)+len(p) <= brotliBlock:
		b.held = append(b.held, p...)
		return len(p), nil
	}
	if err := b.startBlocks(); err != nil {
		return 0, err
	}
	return b.block.Write(p)
}

func (b *brotliWriter) startBlocks() error {
	if b.block == nil {
		b.block = brotli.NewWriterV2(nil, brotliLevel)
	}
	b.block.Reset(b.dst)
	b.blockMode = true
	held := b.held
	b.held = b.held[:0]
	if len(held) == 0 {
		return nil
	}
	_, err := b.block.Write(held)
	return err
}

func (b *brotliWriter) Flush() error {
	switch {
	case b.stream != nil:
		return b.stream.Flush()
	case b.blockMode || len(b.held) == 0:
		return nil
	}
	stream, ok := brotliStreams.Get().(*brotli.Writer)
	if !ok {
		stream = brotli.NewWriterOptions(nil, brotli.WriterOptions{Quality: brotliStreamQuality, LGWin: brotliStreamLGWin})
	}
	b.stream = stream
	b.stream.Reset(b.dst)
	_, err := b.stream.Write(b.held)
	b.held = b.held[:0]
	if err != nil {
		return err
	}
	return b.stream.Flush()
}

func (b *brotliWriter) Close() error {
	if b.stream != nil {
		err := b.stream.Close()
		brotliStreams.Put(b.stream)
		b.stream, b.dst = nil, nil
		return err
	}
	if !b.blockMode {
		return b.closeSmall()
	}
	b.dst = nil
	return b.block.Close()
}

func (b *brotliWriter) closeSmall() error {
	small, ok := brotliSmall.Get().(*brotli.Writer)
	if !ok {
		small = brotli.NewWriterOptions(nil, brotli.WriterOptions{Quality: brotliSmallQuality, LGWin: brotliSmallLGWin})
	}
	small.Reset(b.dst)
	var writeErr error
	if len(b.held) > 0 {
		_, writeErr = small.Write(b.held)
	}
	closeErr := small.Close()
	brotliSmall.Put(small)
	b.held = b.held[:0]
	b.dst = nil
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}
