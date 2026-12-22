package telemetry

import (
	"bytes"
	stdgzip "compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/grpc"
	"google.golang.org/grpc/encoding"
	grpcgzip "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/stats"
)

const probeMessage = "export probe"

// logCollector is a gRPC server that accepts any call and counts how often
// probeMessage appears in the messages it gets, after gRPC decompressed them.
type logCollector struct {
	records, gzipped atomic.Int64
}

func (c *logCollector) handle(_ any, stream grpc.ServerStream) error {
	var message []byte
	if err := stream.RecvMsg(&message); err != nil {
		return err
	}
	c.records.Add(int64(bytes.Count(message, []byte(probeMessage))))
	return stream.SendMsg(&[]byte{}) // an empty export response
}

func (c *logCollector) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context   { return ctx }
func (c *logCollector) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }
func (c *logCollector) HandleConn(context.Context, stats.ConnStats)                       {}
func (c *logCollector) HandleRPC(_ context.Context, s stats.RPCStats) {
	if h, ok := s.(*stats.InHeader); ok && h.Compression == grpcgzip.Name {
		c.gzipped.Add(1)
	}
}

// rawCodec passes messages through as bytes.
type rawCodec struct{}

func (rawCodec) Name() string { return "proto" }
func (rawCodec) Marshal(v any) ([]byte, error) {
	message, ok := v.(*[]byte)
	if !ok {
		return nil, fmt.Errorf("unexpected message %T", v)
	}
	return *message, nil
}

func (rawCodec) Unmarshal(data []byte, v any) error {
	message, ok := v.(*[]byte)
	if !ok {
		return fmt.Errorf("unexpected message %T", v)
	}
	*message = bytes.Clone(data)
	return nil
}

// TestGRPCLogExportKeepsEveryRecord: every record reaches a collector, in
// gzip, with collections between the batches.
func TestGRPCLogExportKeepsEveryRecord(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	collector := &logCollector{}
	server := grpc.NewServer(grpc.StatsHandler(collector), grpc.ForceServerCodec(rawCodec{}), grpc.UnknownServiceHandler(collector.handle))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+listener.Addr().String())
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_COMPRESSION", "")

	exporter, err := newLogExporter(t.Context(), Config{LogsProtocol: ProtocolGRPC})
	if err != nil {
		t.Fatal(err)
	}
	provider := newLogProvider(resource.Empty(), exporter)
	logger := slog.New(otelslog.NewHandler("test", otelslog.WithLoggerProvider(provider)))
	const batches, perBatch = 5, 300
	for range batches {
		for range perBatch {
			logger.InfoContext(t.Context(), probeMessage, "path", "/api/v2/system/info", "status", 200)
		}
		if err := provider.ForceFlush(t.Context()); err != nil {
			t.Fatal(err)
		}
		runtime.GC()
		runtime.GC()
	}
	if err := provider.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := collector.records.Load(); got != batches*perBatch || collector.gzipped.Load() == 0 {
		t.Fatalf("the collector got %d of %d records in %d gzip requests", got, batches*perBatch, collector.gzipped.Load())
	}
}

// TestGRPCGzipKeepsItsWriter: a message after a collection reuses the last
// one's writer instead of allocating its tables again, and reads back whole.
func TestGRPCGzipKeepsItsWriter(t *testing.T) {
	compressor := encoding.GetCompressor(grpcgzip.Name)
	message := strings.Repeat("a log record, ", 500)
	send := func() {
		var out bytes.Buffer
		w, err := compressor.Compress(&out)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, message); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		r, err := stdgzip.NewReader(&out)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(r); err != nil || string(got) != message {
			t.Fatalf("the message reads back as %d bytes, %v", len(got), err)
		}
	}
	send()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)
	send()
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 256<<10 {
		t.Fatalf("a message after a collection allocated %d bytes", got)
	}
}
