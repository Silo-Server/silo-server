package httpstream

import (
	"io"
	"net/http"
	"sync"
)

// ReadFromChunkDefault bounds one zero-copy slice so a wrapper's byte counters
// and write deadlines stay current during a multi-gigabyte transfer.
const ReadFromChunkDefault int64 = 4 << 20

const fallbackCopyBufSize = 32 << 10

type readerOnly struct{ io.Reader }

// fallbackCopyBufPool pools the 32 KiB scratch buffers used by ForwardReadFrom
// when the wrapped ResponseWriter does not implement io.ReaderFrom.
var fallbackCopyBufPool sync.Pool

// ReaderFromOf reports w's own io.ReaderFrom, by direct assertion only. It
// deliberately does not traverse Unwrap: skipping an intermediate wrapper
// would bypass that wrapper's byte accounting.
func ReaderFromOf(w http.ResponseWriter) (io.ReaderFrom, bool) {
	rf, ok := w.(io.ReaderFrom)
	return rf, ok
}

// ForwardReadFrom forwards a ResponseWriter wrapper's ReadFrom to the writer it
// wraps, preserving both the kernel sendfile path and the wrapper's accounting.
//
// Every wrapper on a media route has to implement this: io.Copy discovers
// io.ReaderFrom by direct type assertion and never through Unwrap, so a single
// wrapper that omits ReadFrom kills zero-copy for the entire chain below it.
// Nine wrappers across five packages hand-rolled the identical tail, which meant
// any fix to the forwarding logic had to be re-applied nine times and a missed
// site silently degraded to the io.Copy fallback.
//
// inner is the wrapped writer; self is the wrapper, used only for the fallback
// so that a writer without a ReaderFrom still routes bytes through the wrapper's
// own Write rather than around it. chunk and record are passed to CopyChunked.
func ForwardReadFrom(inner http.ResponseWriter, self io.Writer, src io.Reader, chunk int64, record func(n int64, err error)) (int64, error) {
	rf, ok := ReaderFromOf(inner)
	if !ok {
		buf, ok := fallbackCopyBufPool.Get().(*[fallbackCopyBufSize]byte)
		if !ok {
			buf = new([fallbackCopyBufSize]byte)
		}
		defer fallbackCopyBufPool.Put(buf)
		// Hide ReadFrom on self, which would recurse, and WriteTo on src,
		// which would bypass the pooled buffer and could pass self one Write
		// of any size. io.Copy and http.ServeContent never hand over a src
		// with WriteTo; only a direct ReadFrom call can.
		return io.CopyBuffer(WriterOnly(self), readerOnly{src}, buf[:])
	}
	return CopyChunked(rf, src, chunk, record)
}

// CopyChunked drives rf.ReadFrom in slices of chunk bytes, calling record after
// each slice. A non-positive chunk performs a single unbounded transfer.
func CopyChunked(rf io.ReaderFrom, src io.Reader, chunk int64, record func(n int64, err error)) (int64, error) {
	if chunk <= 0 {
		n, err := rf.ReadFrom(src)
		if record != nil {
			record(n, err)
		}
		return n, err
	}

	// A nested *io.LimitedReader defeats the kernel sendfile path, which unwraps
	// exactly one limiter before it looks for the *os.File. When src is already
	// limited, slice it by handing down a limiter over the same underlying reader
	// and decrementing the caller's budget, so the innermost ReaderFrom still sees
	// one limiter over the file.
	if lr, ok := src.(*io.LimitedReader); ok {
		var total int64
		for lr.N > 0 {
			sliceSize := min(chunk, lr.N)
			slice := &io.LimitedReader{R: lr.R, N: sliceSize}
			n, err := rf.ReadFrom(slice)
			lr.N -= n
			total += n
			if record != nil {
				record(n, err)
			}
			if err != nil {
				return total, err
			}
			if n < sliceSize {
				return total, nil
			}
		}
		return total, nil
	}

	var total int64
	for {
		n, err := rf.ReadFrom(io.LimitReader(src, chunk))
		total += n
		if record != nil {
			record(n, err)
		}
		if err != nil {
			return total, err
		}
		if n < chunk {
			return total, nil
		}
	}
}

// WriterOnly hides every method except Write, so io.Copy cannot rediscover the
// caller's own ReadFrom and recurse into it.
func WriterOnly(w io.Writer) io.Writer { return struct{ io.Writer }{w} }
