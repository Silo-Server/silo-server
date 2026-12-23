package telemetry

import (
	"io"

	"github.com/klauspost/compress/gzip"
	"google.golang.org/grpc/encoding"
	grpcgzip "google.golang.org/grpc/encoding/gzip"
)

// keptGzipWriters is how many idle gzip writers the process keeps: the log
// and trace exporters each send one batch at a time.
const keptGzipWriters = 2

// gRPC's gzip compressor pools its writers in a sync.Pool, which the garbage
// collector empties. An exporter sends a batch about once a second, and a busy
// server collects more often than that, so nearly every batch allocated a new
// writer of about 1 MiB. The compressor registered here in its place keeps
// its writers. The wire format and everything the exporters do around it,
// batching, queueing and retrying, are the same.
//
// Registration has to happen in an init function, and importing gRPC's own
// package makes its registration come first.
func init() {
	encoding.RegisterCompressor(&keptGzip{
		Compressor: encoding.GetCompressor(grpcgzip.Name),
		idle:       make(chan *gzip.Writer, keptGzipWriters),
	})
}

// keptGzip is gRPC's gzip compressor, embedded for its name and for
// decompression, compressing with writers it keeps.
type keptGzip struct {
	encoding.Compressor
	idle chan *gzip.Writer
}

func (c *keptGzip) Compress(w io.Writer) (io.WriteCloser, error) {
	select {
	case z := <-c.idle:
		z.Reset(w)
		return &keptGzipWriter{Writer: z, idle: c.idle}, nil
	default:
	}
	// On batches of 20 to 512 log records the fastest level is within 3% of
	// the size of the standard library's default at a quarter of the time.
	z, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	return &keptGzipWriter{Writer: z, idle: c.idle}, nil
}

type keptGzipWriter struct {
	*gzip.Writer
	idle chan *gzip.Writer
}

// Close ends the message and keeps the writer for the next one, pointed away
// from this message's buffer.
func (z *keptGzipWriter) Close() error {
	err := z.Writer.Close()
	z.Reset(io.Discard)
	select {
	case z.idle <- z.Writer:
	default:
	}
	return err
}
