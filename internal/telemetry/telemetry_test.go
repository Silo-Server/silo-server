package telemetry

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	logapi "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestOTLPHTTPExportersDefaultToGzipAndHonorNoneOverride(t *testing.T) {
	tests := []struct {
		name              string
		genericEnv        string
		tracesEnv         string
		logsEnv           string
		wantTraceEncoding string
		wantLogEncoding   string
	}{
		{name: "defaults both to gzip when unset", wantTraceEncoding: "gzip", wantLogEncoding: "gzip"},
		{name: "generic none disables both", genericEnv: "none"},
		{name: "traces none keeps logs gzip", tracesEnv: "none", wantLogEncoding: "gzip"},
		{name: "generic none overridden by traces gzip", genericEnv: "none", tracesEnv: "gzip", wantTraceEncoding: "gzip"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu        sync.Mutex
				encodings = map[string]string{}
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				_ = r.Body.Close()
				mu.Lock()
				encodings[r.URL.Path] = r.Header.Get("Content-Encoding")
				mu.Unlock()
				w.Header().Set("Content-Type", "application/x-protobuf")
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")
			t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", tc.genericEnv)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", tc.tracesEnv)
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_COMPRESSION", tc.logsEnv)

			cfg := Config{
				Enabled:        true,
				TracesProtocol: ProtocolHTTP,
				LogsProtocol:   ProtocolHTTP,
			}
			traceExp, err := newTraceExporter(t.Context(), cfg)
			if err != nil {
				t.Fatalf("newTraceExporter: %v", err)
			}
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(traceExp))
			_, span := tp.Tracer("test").Start(t.Context(), "op")
			span.SetAttributes(attribute.String("payload", "repeated-telemetry-attribute-value"))
			span.End()
			if err := tp.Shutdown(t.Context()); err != nil {
				t.Fatalf("trace shutdown: %v", err)
			}

			logExp, err := newLogExporter(t.Context(), cfg)
			if err != nil {
				t.Fatalf("newLogExporter: %v", err)
			}
			lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(logExp)))
			var rec logapi.Record
			rec.SetTimestamp(time.Now())
			rec.SetBody(attribute.StringValue("repeated-telemetry-log-body"))
			lp.Logger("test").Emit(t.Context(), rec)
			if err := lp.Shutdown(t.Context()); err != nil {
				t.Fatalf("log shutdown: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			for _, path := range []string{"/v1/traces", "/v1/logs"} {
				if _, ok := encodings[path]; !ok {
					t.Fatalf("no export reached %s", path)
				}
			}
			if got := encodings["/v1/traces"]; got != tc.wantTraceEncoding {
				t.Fatalf("traces Content-Encoding = %q, want %q", got, tc.wantTraceEncoding)
			}
			if got := encodings["/v1/logs"]; got != tc.wantLogEncoding {
				t.Fatalf("logs Content-Encoding = %q, want %q", got, tc.wantLogEncoding)
			}
		})
	}
}
