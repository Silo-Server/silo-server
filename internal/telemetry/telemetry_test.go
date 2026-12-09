package telemetry

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	logapi "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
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
		{
			name:              "defaults both to gzip when unset",
			wantTraceEncoding: "gzip",
			wantLogEncoding:   "gzip",
		},
		{
			name:              "generic none disables both",
			genericEnv:        "none",
			wantTraceEncoding: "",
			wantLogEncoding:   "",
		},
		{
			name:              "traces none keeps logs gzip",
			tracesEnv:         "none",
			wantTraceEncoding: "",
			wantLogEncoding:   "gzip",
		},
		{
			name:              "generic none overridden by traces gzip",
			genericEnv:        "none",
			tracesEnv:         "gzip",
			wantTraceEncoding: "gzip",
			wantLogEncoding:   "",
		},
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
			if got := encodings["/v1/traces"]; got != tc.wantTraceEncoding {
				t.Fatalf("traces Content-Encoding = %q, want %q", got, tc.wantTraceEncoding)
			}
			if got := encodings["/v1/logs"]; got != tc.wantLogEncoding {
				t.Fatalf("logs Content-Encoding = %q, want %q", got, tc.wantLogEncoding)
			}
		})
	}
}

type grpcEncodingStatsHandler struct {
	mu        sync.Mutex
	encodings map[string]string
}

func (h *grpcEncodingStatsHandler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}
func (h *grpcEncodingStatsHandler) HandleRPC(_ context.Context, s stats.RPCStats) {
	if hdr, ok := s.(*stats.InHeader); ok {
		h.mu.Lock()
		h.encodings[hdr.FullMethod] = hdr.Compression
		h.mu.Unlock()
	}
}
func (h *grpcEncodingStatsHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}
func (h *grpcEncodingStatsHandler) HandleConn(context.Context, stats.ConnStats) {}

func TestOTLPGRPCExportersDefaultToGzipAndHonorNoneOverride(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      string
		wantGzip bool
	}{
		{name: "defaults to gzip", env: "", wantGzip: true},
		{name: "honors explicit none", env: "none", wantGzip: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &grpcEncodingStatsHandler{encodings: map[string]string{}}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := grpc.NewServer(
				grpc.StatsHandler(recorder),
				grpc.UnknownServiceHandler(func(_ any, _ grpc.ServerStream) error {
					return status.Error(codes.Unimplemented, "captured")
				}),
			)
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(srv.Stop)

			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+ln.Addr().String())
			t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
			t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", tc.env)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_COMPRESSION", "")
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_COMPRESSION", "")

			cfg := Config{Enabled: true, TracesProtocol: ProtocolGRPC, LogsProtocol: ProtocolGRPC}
			traceExp, err := newTraceExporter(t.Context(), cfg)
			if err != nil {
				t.Fatalf("newTraceExporter: %v", err)
			}
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(traceExp))
			_, span := tp.Tracer("test").Start(t.Context(), "grpc-op")
			span.End()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			_ = tp.Shutdown(ctx)
			cancel()

			logExp, err := newLogExporter(t.Context(), cfg)
			if err != nil {
				t.Fatalf("newLogExporter: %v", err)
			}
			lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(logExp)))
			var rec logapi.Record
			rec.SetBody(attribute.StringValue("grpc-log"))
			lp.Logger("test").Emit(t.Context(), rec)
			ctx2, cancel2 := context.WithTimeout(t.Context(), 2*time.Second)
			_ = lp.Shutdown(ctx2)
			cancel2()

			wantEnc := ""
			if tc.wantGzip {
				wantEnc = "gzip"
			}
			recorder.mu.Lock()
			defer recorder.mu.Unlock()
			if len(recorder.encodings) < 2 {
				t.Fatalf("captured gRPC methods = %v, want both traces and logs", recorder.encodings)
			}
			for method, got := range recorder.encodings {
				if got != wantEnc {
					t.Fatalf("method %s grpc-encoding = %q, want %q", method, got, wantEnc)
				}
			}
		})
	}
}
