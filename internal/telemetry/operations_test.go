package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestPublicTraceTrustBoundary(t *testing.T) {
	remote := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}, TraceFlags: trace.FlagsSampled, Remote: true})
	b, err := baggage.Parse("secret=private-token")
	if err != nil {
		t.Fatal(err)
	}
	ctx := trace.ContextWithRemoteSpanContext(baggage.ContextWithBaggage(t.Context(), b), remote)
	ctx = PublicContext(ctx)
	if trace.SpanContextFromContext(ctx).IsValid() || baggage.FromContext(ctx).Len() != 0 {
		t.Fatal("public context retained untrusted propagation")
	}

	provider := sdktrace.NewTracerProvider(sdktrace.WithSampler(newSampler(Config{Sampler: SamplerParentBasedTraceIDRatio, SamplerRatio: 0})))
	defer func() { _ = provider.Shutdown(context.Background()) }()
	_, span := provider.Tracer("test").Start(ctx, "public")
	if span.IsRecording() || span.SpanContext().TraceID() == remote.TraceID() {
		t.Fatal("remote caller forced sampling or trace ID")
	}
	span.End()

	headers := make(http.Header)
	headers.Set("baggage", "secret=private-token")
	InjectTrusted(trace.ContextWithSpanContext(t.Context(), remote), headers)
	trusted := ExtractTrusted(t.Context(), headers)
	if trace.SpanContextFromContext(trusted).TraceID() != remote.TraceID() {
		t.Fatal("internal correlation lost")
	}
	if baggage.FromContext(trusted).Len() != 0 || headers.Get("baggage") != "" {
		t.Fatal("baggage propagated")
	}
}

func TestDependencySpanRedactsErrors(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
	ctx, parent := provider.Tracer("test").Start(t.Context(), "request")
	_, finish := StartDependency(ctx, "postgres", "private-db-host", "select")
	finish(errors.New("SELECT secret FROM private WHERE token='credential'"))
	parent.End()
	spans := exporter.GetSpans()
	if len(spans) != 2 || spans[0].Parent.TraceID() != spans[1].SpanContext.TraceID() {
		t.Fatalf("missing dependency correlation: %v", spans)
	}
	encoded, err := json.Marshal(spans)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-db-host", "credential", "SELECT secret"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("span contains %q", secret)
		}
	}
}

// A long job must not grow one trace without bound (#6354): past its budget a
// dependency call adds no span to the trace, here or on a worker node it calls,
// and the caller's span is not exposed as if it were the dependency's.
func TestDependencySpanBudgetCapsRecordedSpans(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
	node := TrustedHTTPHandler("worker", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	ctx, job := provider.Tracer("test").Start(t.Context(), "work.scan")
	ctx, unrecorded := WithDependencySpanBudget(ctx, 2)
	for range 5 {
		depCtx, finish := StartDependency(ctx, "node", "worker", "chapter_extract")
		if span := trace.SpanFromContext(depCtx); span.IsRecording() && span.SpanContext().SpanID() == job.SpanContext().SpanID() {
			t.Fatal("an unrecorded dependency call exposed the job span as its own")
		}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		InjectTrusted(depCtx, req.Header)
		node.ServeHTTP(httptest.NewRecorder(), req)
		finish(nil)
	}
	job.End()

	if got := unrecorded(); got != 3 {
		t.Fatalf("unrecorded = %d, want 3", got)
	}
	if got := len(exporter.GetSpans()); got != 5 {
		t.Fatalf("exported spans = %d, want the job span, 2 dependency spans and their 2 node spans", got)
	}
}
