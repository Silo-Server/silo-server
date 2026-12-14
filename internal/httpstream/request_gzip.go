package httpstream

import (
	"bytes"
	"io"
	"sync"

	"github.com/klauspost/compress/gzip"
)

// minGzipRequestBytes is the smallest request body worth gzip framing.
const minGzipRequestBytes = 256

var requestGzipWriters sync.Pool

// GzipRequestBody returns raw gzipped at gzip.BestSpeed, for a request sent
// with Content-Encoding: gzip. It reports false, and the caller sends raw as
// it is, when raw is too small to be worth it or gzip would not shrink it.
// BestSpeed because every call compresses afresh: on search documents it keeps
// nearly all of the default level's savings at a fraction of the CPU.
func GzipRequestBody(raw []byte) ([]byte, bool) {
	if len(raw) < minGzipRequestBytes {
		return nil, false
	}
	w, ok := requestGzipWriters.Get().(*gzip.Writer)
	if !ok {
		var err error
		if w, err = gzip.NewWriterLevel(nil, gzip.BestSpeed); err != nil {
			return nil, false
		}
	}
	defer requestGzipWriters.Put(w)
	var buf bytes.Buffer
	w.Reset(&buf)
	_, writeErr := w.Write(raw)
	closeErr := w.Close()
	w.Reset(io.Discard) // the pooled writer must not keep buf alive
	if writeErr != nil || closeErr != nil || buf.Len() >= len(raw) {
		return nil, false
	}
	return buf.Bytes(), true
}
