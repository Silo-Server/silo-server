package httpstream

import (
	"io"
	"net/http"
	"sync"
)

// ReadFromChunkDefault bounds one zero-copy slice so a wrapper's byte counters
// and write deadlines stay current during a multi-gigabyte transfer.
const ReadFromChunkDefault int64 = 4 << 20

const fallbackCopyBufSize = 32 * 1024

type writerOnly struct{ io.Writer }
type readerOnly struct{ io.Reader }

// fallbackCopyBuf pools the 32 KiB scratch buffer used by ForwardReadFrom when
// the wrapped ResponseWriter does not implement io.ReaderFrom. Storing the
// interface-masking wrappers in the pooled struct (cleared before Put) avoids
// per-call heap allocations when passing them to io.CopyBuffer while keeping
// GC pointer scanning limited to the leading wrapper fields.
type fallbackCopyBuf struct {
	w   writerOnly
	r   readerOnly
	buf [fallbackCopyBufSize]byte
}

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
		cb, ok := fallbackCopyBufPool.Get().(*fallbackCopyBuf)
		if !ok {
			cb = new(fallbackCopyBuf)
		}
		cb.w.Writer = self
		cb.r.Reader = src
		defer func() {
			cb.w.Writer = nil
			cb.r.Reader = nil
			fallbackCopyBufPool.Put(cb)
		}()
		// Mask both io.ReaderFrom on self and io.WriterTo on src so
		// io.CopyBuffer neither recurses into self nor lets a WriterTo
		// (such as *os.File) bypass the pooled buffer or alter chunked
		// Write semantics.
		return io.CopyBuffer(&cb.w, &cb.r, cb.buf[:])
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
func WriterOnly(w io.Writer) io.Writer { return writerOnly{w} }
