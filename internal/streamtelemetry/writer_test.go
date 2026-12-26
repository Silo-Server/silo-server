package streamtelemetry

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type readerFromRecorder struct {
	*httptest.ResponseRecorder
	readFrom bool
}

func (w *readerFromRecorder) ReadFrom(r io.Reader) (int64, error) {
	w.readFrom = true
	return io.Copy(w.ResponseRecorder, r)
}

func TestObservedWriterPreservesReadFromAndCountsAfterWrite(t *testing.T) {
	registry := NewRegistry(testConfig(), NewLocalStore(), nil)
	obs := registry.begin(testRoute(ClassPlayback), CaptureSet{})
	underlying := &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
	w := &observedWriter{w: underlying, observation: obs, bodyEligible: true}
	n, err := w.ReadFrom(strings.NewReader("abcdef"))
	if err != nil || n != 6 || !underlying.readFrom || obs.BytesAccepted() != 6 {
		t.Fatalf("ReadFrom = %d, %v, fast=%t, bytes=%d", n, err, underlying.readFrom, obs.BytesAccepted())
	}
	registry.release(obs, OutcomeUnknown)
}

func TestObservedWriterLeavesErrorBodiesOutOfTransfers(t *testing.T) {
	registry := NewRegistry(testConfig(), NewLocalStore(), nil)
	for _, status := range []int{http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable} {
		registry.Observe(testRoute(ClassTransfer))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Attach(r.Context(), Attachment{Subject: UserSubject(7), MediaFileID: 42})
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "body")
		})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/file", nil))
	}
	transfers := registry.Sweep().Transfers
	if len(transfers) != 1 || transfers[0].BytesAccepted != 4 || transfers[0].RequestCount != 2 {
		t.Fatalf("transfers = %+v, want one with the 206's 4 bytes", transfers)
	}
}
