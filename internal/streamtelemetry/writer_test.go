package streamtelemetry

import (
	"io"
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
