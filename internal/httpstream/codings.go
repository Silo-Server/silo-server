package httpstream

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/andybalholm/brotli/matchfinder"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

// Levels were chosen by encoding shape-faithful v2 JSON bodies of 1.3 MB,
// 130 kB, 36 kB and 1.5 kB. Against the earlier standard-library gzip at
// level 5, on bodies over 30 kB: zstd's default level is 1-25% smaller and
// 2.5-3x faster; brotli level 3 on the block encoder is 3-27% smaller and
// 2-2.7x faster; klauspost gzip at level 6 is within 1.4% of the size at
// 30-65% less CPU. zstd's SpeedBetterCompression was measured too, with 8
// and 16 encoders in parallel on 199 compacted v2 JSON bodies of 1-64 KiB:
// 2.9% fewer bytes for 2.4-2.6x the CPU, so the default level stays.
//
// After a 24 MiB body, a pooled encoder retains about 2 MiB (zstd), 4 MiB
// (brotli block), 3 MiB (brotli streaming) or 1 MiB (gzip), whatever the body
// size, which bounds memory to that per response being encoded at once.
// brotliWriter feeds brotli at most brotliBlock bytes per call to keep it so:
// both brotli encoders otherwise grow a buffer to the largest single Write.
const (
	gzipLevel = 6
	// brotliLevel selects NewWriterV2's block encoder (ZM matchfinder, 1 MiB
	// window); levels 4 and 5 cost 1.3-3x the CPU for under 4% smaller output.
	brotliLevel = 3
	// brotliBlock is the input the block encoder takes at a time, and how
	// much brotliWriter holds back before it commits to that encoder.
	brotliBlock = 1 << 16
	// brotliSmallBody is the largest body encoded with the small encoder
	// (newBrotliSmall). On JSON of 1.5 and 8 KiB its output is 1-3% smaller
	// than the block encoder's in about the same time, from 0.1 MiB of
	// tables where the block encoder clears 1.3 MiB for every body. By
	// 36 KiB it takes twice the CPU.
	brotliSmallBody = 8 << 10
	// The streaming encoder serves only responses that flush, which are
	// progressive subtitle extracts flushed every 32 KiB.
	brotliStreamQuality = 4
	brotliStreamLGWin   = 18
	// zstdWindow bounds the encoder's history. RFC 9659 caps a zstd content
	// coding's window at 8 MiB; with the encoder's 8 MiB default one encoder
	// retains about 10 MiB, and with 512 KiB about 2 MiB, with the same
	// output on these bodies.
	zstdWindow = 1 << 19
)

const (
	codingZstd   = "zstd"
	codingBrotli = "br"
	codingGzip   = "gzip"
)

// codings lists the content codings the compressor offers, in the order it
// prefers them when a client weights several equally: zstd has the best ratio
// per CPU, brotli the smallest output, and gzip is what every client decodes.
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

func (c *coding) put(e encoder) {
	// Detach the previous destination (such as an http.ResponseWriter or held
	// buffer) before pooling so an idle encoder does not keep it reachable.
	e.Reset(io.Discard)
	c.pool.Put(e)
}

// codingIndex returns the index in codings of the coding with this name (or
// alias), or -1.
func codingIndex(name string) int {
	for i, c := range codings {
		if strings.EqualFold(name, c.name) || (c.alias != "" && strings.EqualFold(name, c.alias)) {
			return i
		}
	}
	return -1
}

func isIdentity(name string) bool { return name == "" || strings.EqualFold(name, "identity") }

func unsupportedCoding(name string) error {
	return fmt.Errorf("httpstream: unsupported content coding %q", name)
}

// EncodeBody returns body encoded in a content coding NegotiateCoding can
// name (zstd, br or gzip), with the encoders and levels the compressor uses.
// "" and "identity" return body itself. It is for a handler that holds a
// whole body and encodes it once, such as a cached document or a playlist;
// any other coding is an error.
func EncodeBody(codingName string, body []byte) ([]byte, error) {
	if isIdentity(codingName) {
		return body, nil
	}
	i := codingIndex(codingName)
	if i < 0 {
		return nil, unsupportedCoding(codingName)
	}
	c := codings[i]
	var out bytes.Buffer
	enc := c.get(&out)
	_, err := enc.Write(body)
	if closeErr := enc.Close(); err == nil {
		err = closeErr
	}
	c.put(enc)
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// ErrDecodedBodyTooLarge reports a body that decodes to more than DecodeBody's
// limit.
var ErrDecodedBodyTooLarge = errors.New("httpstream: decoded body too large")

// DecodeBody returns body decoded from a content coding EncodeBody produces
// (zstd, br or gzip). "" and "identity" return body itself. It is for a relay
// that holds a whole upstream body and must encode it again; any other coding
// is an error. Decoding stops with ErrDecodedBodyTooLarge past limit bytes,
// since a small body can decode to a huge one.
func DecodeBody(codingName string, body []byte, limit int64) ([]byte, error) {
	if isIdentity(codingName) {
		return body, nil
	}
	i := codingIndex(codingName)
	if i < 0 {
		return nil, unsupportedCoding(codingName)
	}
	src := bytes.NewReader(body)
	var decoder io.Reader
	switch codings[i].name {
	case codingZstd:
		dec, err := zstd.NewReader(src, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, err
		}
		defer dec.Close()
		decoder = dec
	case codingBrotli:
		decoder = brotli.NewReader(src)
	default:
		dec, err := gzip.NewReader(src)
		if err != nil {
			return nil, err
		}
		decoder = dec
	}
	decoded, err := io.ReadAll(io.LimitReader(decoder, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(decoded)) > limit {
		return nil, ErrDecodedBodyTooLarge
	}
	return decoded, nil
}

// ImmutableBody serves one body that never changes, such as an embedded
// document, in each coding at most once: the first request for a coding
// encodes it with EncodeBody (brotli at immutableBrotliQuality instead), and
// later requests reuse the result.
type ImmutableBody struct {
	raw     []byte
	once    [len(codings)]sync.Once
	encoded [len(codings)][]byte
	err     [len(codings)]error
}

// NewImmutableBody wraps raw, which the caller must not modify afterwards.
func NewImmutableBody(raw []byte) *ImmutableBody { return &ImmutableBody{raw: raw} }

// Encoded returns the body in codingName, by EncodeBody's rules: "" or
// "identity" is the raw body, and an encoding is computed once and shared, so
// the caller must not modify it. The caller decides whether an encoding no
// smaller than the raw body is still worth sending.
func (b *ImmutableBody) Encoded(codingName string) ([]byte, error) {
	if isIdentity(codingName) {
		return b.raw, nil
	}
	i := codingIndex(codingName)
	if i < 0 {
		return nil, unsupportedCoding(codingName)
	}
	b.once[i].Do(func() {
		if codings[i].name == codingBrotli {
			b.encoded[i], b.err[i] = encodeImmutableBrotli(b.raw)
		} else {
			b.encoded[i], b.err[i] = EncodeBody(codings[i].name, b.raw)
		}
	})
	return b.encoded[i], b.err[i]
}

// immutableBrotliQuality is the brotli quality for an ImmutableBody. Its
// encoding is paid once per process and then served to every request, so it
// uses the streaming encoder at quality 6 rather than the per-response block
// encoder at level 3. On the 8.8 MB OpenAPI document that is about 16% less
// output for 25-50 ms more CPU on the first request for br. The window is the
// encoder's default 4 MiB, and the encoder is not pooled.
const immutableBrotliQuality = 6

func encodeImmutableBrotli(raw []byte) ([]byte, error) {
	var out bytes.Buffer
	w := brotli.NewWriterOptions(&out, brotli.WriterOptions{Quality: immutableBrotliQuality})
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func newGzipEncoder() *gzip.Writer {
	w, err := gzip.NewWriterLevel(nil, gzipLevel)
	if err != nil {
		panic(err)
	}
	return w
}

func newZstdEncoder() *zstd.Encoder {
	e, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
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

func newBrotliEncoder() *brotliWriter { return &brotliWriter{} }

func newBrotliSmall() *matchfinder.Writer {
	return &matchfinder.Writer{
		MatchFinder: &matchfinder.M4{MaxDistance: brotliBlock, ChainLength: 4, TableBits: 13, HashLen: 5},
		Encoder:     &brotli.Encoder{},
		BlockSize:   brotliBlock,
	}
}

// The encoders a brotliWriter picks from once it knows its body, each held
// only while a body is encoded.
var (
	brotliSmalls  = sync.Pool{New: func() any { return newBrotliSmall() }}
	brotliBlocks  = sync.Pool{New: func() any { return brotli.NewWriterV2(nil, brotliLevel) }}
	brotliStreams sync.Pool
)

// brotliWriter encodes with brotli's block encoder, which is fast and keeps
// its memory bounded whatever the body size, but cannot end a block early to
// flush. It therefore holds back the first block of input: a body that ends
// without a flush, which is every buffered API response, goes through the
// block encoder, or the small one up to brotliSmallBody; a response that flushes first, such as a progressive
// subtitle extract, switches to the streaming encoder, which can. A flush
// after the first block has gone to the block encoder sends nothing early;
// the rest follows block by block and at Close.
type brotliWriter struct {
	dst    io.Writer
	held   []byte
	block  *matchfinder.Writer // set once the body goes to the block encoder
	stream *brotli.Writer      // set once the body goes to the streaming encoder
}

// Reset readies b for a body written to dst. An encoder left from a body that
// was not closed is dropped.
func (b *brotliWriter) Reset(dst io.Writer) {
	b.dst, b.held, b.block, b.stream = dst, b.held[:0], nil, nil
}

func (b *brotliWriter) Write(p []byte) (int, error) {
	switch {
	case b.stream != nil:
		return writeChunked(b.stream, p)
	case b.block != nil:
		return writeChunked(b.block, p)
	case len(b.held)+len(p) <= brotliBlock:
		b.held = append(b.held, p...)
		return len(p), nil
	}
	if err := b.startBlocks(); err != nil {
		return 0, err
	}
	return writeChunked(b.block, p)
}

// writeChunked writes p to w at most brotliBlock bytes at a time: both brotli
// encoders copy a whole Write into a buffer they keep, so one large write
// would pin a buffer of its size in the pooled encoder.
func writeChunked(w io.Writer, p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		m, err := w.Write(p[:min(len(p), brotliBlock)])
		n += m
		if err != nil {
			return n, err
		}
		p = p[m:]
	}
	return n, nil
}

func (b *brotliWriter) startBlocks() error {
	b.block, _ = brotliBlocks.Get().(*matchfinder.Writer)
	b.block.Reset(b.dst)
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
	case b.block != nil || len(b.held) == 0:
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

// Close ends the body. Whether it succeeds or not, the pooled encoders keep no
// destination reachable afterwards.
func (b *brotliWriter) Close() error {
	defer func() { b.dst = nil }()
	if b.stream != nil {
		err := b.stream.Close()
		brotliStreams.Put(b.stream)
		b.stream = nil
		return err
	}
	if b.block == nil && len(b.held) <= brotliSmallBody {
		small, _ := brotliSmalls.Get().(*matchfinder.Writer)
		defer putBrotli(&brotliSmalls, small)
		small.Reset(b.dst)
		if _, err := small.Write(b.held); err != nil {
			return err
		}
		return small.Close()
	}
	defer func() {
		putBrotli(&brotliBlocks, b.block)
		b.block = nil
	}()
	if b.block == nil {
		if err := b.startBlocks(); err != nil {
			return err
		}
	}
	return b.block.Close()
}

func putBrotli(pool *sync.Pool, w *matchfinder.Writer) {
	w.Dest = nil
	pool.Put(w)
}
