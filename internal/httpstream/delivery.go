package httpstream

import (
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	// deliveryNotifyInterval is how often a response that keeps sending calls
	// its delivery callback again.
	deliveryNotifyInterval = 10 * time.Second

	// deliveryChunk bounds one zero-copy slice. A slice reports only when it
	// completes, so it has to be short for a slow client.
	deliveryChunk int64 = 256 << 10
)

// NotifyDelivery wraps the response to r so that delivered runs when body bytes
// go out under a 2xx status: at the first ones, and at most once every
// deliveryNotifyInterval while more follow. A failed request, an unsatisfiable
// range, an empty body and a client that stopped reading therefore report
// nothing, and a long response reports for as long as it flows. HEAD never
// reports: net/http accepts and discards body writes for it.
//
// delivered runs on the response's goroutine between writes, so it must not
// block.
func NotifyDelivery(w http.ResponseWriter, r *http.Request, delivered func()) http.ResponseWriter {
	if r.Method == http.MethodHead || delivered == nil {
		return w
	}
	return &deliveryWriter{ResponseWriter: w, delivered: delivered}
}

// NotifySegmentDelivery counts the first successful write only. Other
// requests can evict this index from the recent history during a slow send.
func NotifySegmentDelivery(w http.ResponseWriter, r *http.Request, delivered func()) http.ResponseWriter {
	return NotifyDelivery(w, r, sync.OnceFunc(delivered))
}

type deliveryWriter struct {
	http.ResponseWriter
	delivered func()
	status    int
	notified  time.Time
}

func (w *deliveryWriter) WriteHeader(status int) {
	// An informational status precedes the response's own.
	if w.status == 0 && status >= http.StatusOK {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *deliveryWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.wrote(int64(n))
	return n, err
}

// ReadFrom keeps the kernel sendfile path (see ForwardReadFrom).
func (w *deliveryWriter) ReadFrom(src io.Reader) (int64, error) {
	return ForwardReadFrom(w.ResponseWriter, w, src, deliveryChunk, func(n int64, _ error) { w.wrote(n) })
}

func (w *deliveryWriter) wrote(n int64) {
	if n <= 0 {
		return
	}
	if w.status == 0 {
		// A body written without an explicit header is sent as 200.
		w.status = http.StatusOK
	}
	if w.status >= http.StatusMultipleChoices || !w.notified.IsZero() && time.Since(w.notified) < deliveryNotifyInterval {
		return
	}
	w.notified = time.Now()
	w.delivered()
}

func (w *deliveryWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

// Unwrap lets http.ResponseController reach the write deadline of the
// connection, which RollingDeadlineWriter depends on.
func (w *deliveryWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
