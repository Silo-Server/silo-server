package apiv2

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Silo-Server/silo-server/internal/logredact"
)

// captureLogs routes slog through the production redaction handler into a
// buffer for the duration of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(logredact.New(slog.NewJSONHandler(&buf, nil))))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// counterValue reads one series of a CounterVec by its full label set.
func counterValue(t *testing.T, vec *prometheus.CounterVec, labels prometheus.Labels) float64 {
	t.Helper()
	c, err := vec.GetMetricWith(labels)
	if err != nil {
		t.Fatalf("labels %v: %v", labels, err)
	}
	return testutil.ToFloat64(c)
}

func TestSecretBearingRequestIsNotLogged(t *testing.T) {
	buf := captureLogs(t)
	h := newTestHandler(t, parityDeps(false))
	const secret = "sk-very-secret-0123456789"
	r := httptest.NewRequest(http.MethodGet, "/api/v2/system/info?token="+secret+"&api_key="+secret, nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("Cookie", "session="+secret)
	r.Header.Set("X-Silo-Client", "probe\x00"+secret[:2])
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	requireProblem(t, rec, TypeValidationFailed) // unknown query parameters
	out := buf.String()
	if out == "" {
		t.Fatal("no log line")
	}
	if strings.Contains(out, secret) || strings.Contains(out, "token=") || strings.Contains(out, "api_key") {
		t.Fatalf("log line leaks the request's secrets: %s", out)
	}
	if !strings.Contains(out, `"client_name":"probesk"`) {
		t.Errorf("client name not clamped: %s", out)
	}
	if !strings.Contains(out, `"error_code":"validation_failed"`) {
		t.Errorf("error code missing: %s", out)
	}
}

// zeroCopyWriter stands in for net/http's response writer, whose ReadFrom is
// the sendfile path, and records how many bytes arrived through it. fromFile
// counts the ones whose source sendfile could use: an *os.File, alone or under
// one *io.LimitedReader.
type zeroCopyWriter struct {
	*httptest.ResponseRecorder
	readFrom int64
	fromFile int64
}

func (w *zeroCopyWriter) ReadFrom(src io.Reader) (int64, error) {
	file := src
	if limited, ok := src.(*io.LimitedReader); ok {
		file = limited.R
	}
	_, isFile := file.(*os.File)
	n, err := io.Copy(w.ResponseRecorder, src)
	w.readFrom += n
	if isFile {
		w.fromFile += n
	}
	return n, err
}

// A panic that reaches no Huma operation (a raw registration, or a v2 chi
// middleware) is answered with the internal_error problem and recorded as that
// 500. Once the handler has committed its response, the panic breaks the
// connection instead and the request is recorded as aborted. A status the
// writer refused commits nothing.
func TestObservedRawPanicIsAnsweredAndRecorded(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		write     bool
		wantClass string
		wantCode  string
	}{
		{"nothing written", 0, false, "5xx", TypeInternalError.ID},
		{"status rejected", 1000, false, "5xx", TypeInternalError.ID},
		{"response committed", 0, true, "aborted", labelNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLogs(t)
			labels := prometheus.Labels{labelAPIMajor: "2", labelOperationID: labelNone, labelMethod: http.MethodGet, labelStatusClass: tc.wantClass, labelErrorCode: tc.wantCode, labelAuthClass: authClassAnonymous, labelClient: labelNone}
			before := counterValue(t, requestsTotal, labels)
			h := observe(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "99")
				w.Header().Set("Access-Control-Allow-Origin", "*")
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				if tc.write {
					_, _ = w.Write([]byte("partial"))
				}
				panic("boom token=hunter2")
			}))
			rr := httptest.NewRecorder()
			var rec any
			func() {
				defer func() { rec = recover() }()
				h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v2/events", nil))
			}()
			var wantRec any
			if tc.write {
				wantRec = http.ErrAbortHandler
			}
			if rec != wantRec {
				t.Fatalf("recovered %v, want %v", rec, wantRec)
			}
			if !tc.write && (rr.Code != http.StatusInternalServerError || rr.Header().Get("Content-Type") != problemContentType || rr.Header().Get("Content-Length") != "" || rr.Header().Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(rr.Body.String(), TypeInternalError.ID)) {
				t.Fatalf("response = %d %v %s, want the internal_error problem", rr.Code, rr.Header(), rr.Body.String())
			}
			if got := counterValue(t, requestsTotal, labels) - before; got != 1 {
				t.Fatalf("%s request counted %v times, want 1", tc.wantClass, got)
			}
			if strings.Contains(buf.String(), "hunter2") || !strings.Contains(buf.String(), `"msg":"apiv2 handler panic"`) {
				t.Fatalf("panic log missing or unmasked: %s", buf.String())
			}
		})
	}
}
