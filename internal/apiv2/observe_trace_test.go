package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestAPITracePrivacyAndSingleObservation(t *testing.T) {
	captureLogs(t)
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })
	h := newTestHandler(t, parityDeps(false))
	remote := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled, Remote: true})
	r := httptest.NewRequest(http.MethodGet, "/api/v2/system/info?private=credential", nil)
	r = r.WithContext(trace.ContextWithRemoteSpanContext(r.Context(), remote))
	r.Header.Set("Traceparent", "00-01000000000000000000000000000000-0200000000000000-01")
	r.Header.Set("Baggage", "private=credential")
	r.Header.Set("Authorization", "Bearer credential")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("one request produced %d spans", len(spans))
	}
	if spans[0].Name != "api.v2.getSystemInfo" || spans[0].Parent.IsValid() || spans[0].SpanContext.TraceID() == remote.TraceID() {
		t.Fatalf("public trace used caller identity: %v", spans)
	}
	encoded, err := json.Marshal(spans)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"credential", "private=", "/api/v2/system/info?"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("trace contains %q", secret)
		}
	}
	if testutil.ToFloat64(requestInFlight.WithLabelValues("getSystemInfo")) != 0 {
		t.Fatal("in-flight operation leaked after response")
	}

	// A caller-supplied sampled parent must not override the server sampler.
	dropping := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter), sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.NeverSample())))
	otel.SetTracerProvider(dropping)
	t.Cleanup(func() { _ = dropping.Shutdown(context.Background()) })
	h.ServeHTTP(httptest.NewRecorder(), r)
	if len(exporter.GetSpans()) != 1 {
		t.Fatal("untrusted incoming flag forced sampling")
	}
}
