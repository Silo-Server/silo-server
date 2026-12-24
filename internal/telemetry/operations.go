package telemetry

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

var dependencyOperations = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "silo_dependency_operations_total", Help: "Dependency operations completed, including cancellation and timeout, by bounded category.",
}, []string{"dependency", "role", "operation", "outcome"})
var dependencyDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Name: "silo_dependency_duration_seconds", Help: "Dependency operation duration including client waits and retries; streamed bodies have separate byte accounting.",
	Buckets: []float64{.001, .005, .01, .05, .1, .5, 1, 5, 15, 60},
}, []string{"dependency", "role", "operation"})

// Role bounds configured pool identities. Never pass endpoints or user identities.
func Role(role string) string {
	switch role {
	case "application", "bootstrap", "api", "events", "activity", "tasks", "worker", "checks", "metadata", "operational", "userstore":
		return role
	default:
		return "other"
	}
}

// Outcome deliberately never includes the error text: dependency errors routinely
// contain SQL, Redis keys, storage paths, credentials or signed URLs.
func Outcome(err error) string {
	switch {
	case err == nil:
		return "success"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "error"
	}
}

// dependencyKey names one dependency operation. Its parts come from fixed
// vocabularies, so the set of keys is small and bounded.
type dependencyKey struct{ dependency, role, operation string }

// dependencySeries is one operation's span name and metric series. Resolving
// series by label hashes every label and locks the vector, and every database
// query completes two operations, so each is resolved once. An outcome's
// series is created when it first happens.
type dependencySeries struct {
	dependencyKey
	span     string
	duration prometheus.Observer
	outcomes sync.Map // outcome -> prometheus.Counter
}

var resolvedSeries sync.Map // dependencyKey -> *dependencySeries

func seriesFor(key dependencyKey) *dependencySeries {
	cached, ok := resolvedSeries.Load(key)
	if !ok {
		// The operation can be a slice of a long SQL text the key would retain.
		key.operation = strings.Clone(key.operation)
		cached, _ = resolvedSeries.LoadOrStore(key, &dependencySeries{
			dependencyKey: key,
			span:          key.dependency + "." + key.operation,
			duration:      dependencyDuration.WithLabelValues(key.dependency, key.role, key.operation),
		})
	}
	series, _ := cached.(*dependencySeries)
	return series
}

func (s *dependencySeries) observe(outcome string, elapsed time.Duration) {
	cached, ok := s.outcomes.Load(outcome)
	if !ok {
		cached, _ = s.outcomes.LoadOrStore(outcome, dependencyOperations.WithLabelValues(s.dependency, s.role, s.operation, outcome))
	}
	if counter, ok := cached.(prometheus.Counter); ok {
		counter.Inc()
	}
	s.duration.Observe(elapsed.Seconds())
}

var clientSpan = trace.WithSpanKind(trace.SpanKindClient)

type dependencyTracer struct {
	provider trace.TracerProvider
	tracer   trace.Tracer
}

var currentDependencyTracer atomic.Pointer[dependencyTracer]

// tracerForDependencies returns the installed provider's tracer. A provider
// takes a lock to look a tracer up by name, which every query would share.
func tracerForDependencies() trace.Tracer {
	provider := otel.GetTracerProvider()
	if current := currentDependencyTracer.Load(); current != nil && current.provider == provider {
		return current.tracer
	}
	current := &dependencyTracer{provider: provider, tracer: provider.Tracer("silo/dependencies")}
	currentDependencyTracer.Store(current)
	return current.tracer
}

// StartDependency requires an operation selected from a fixed vocabulary by the
// owning client. It never inspects request values or serializes errors. Under
// a dependency span budget (WithDependencySpanBudget), calls past the budget
// still count in metrics but record no span.
func StartDependency(ctx context.Context, dependency, role, operation string) (context.Context, func(error)) {
	series := seriesFor(dependencyKey{dependency, Role(role), operation})
	start := time.Now()
	var span trace.Span
	if budget, ok := ctx.Value(dependencySpanBudgetKey{}).(*dependencySpanBudget); ok && !budget.take() {
		// Hide the parent's span so callers cannot annotate it in place of
		// the dependency span. Keep the trace ID for log correlation, but clear
		// the sampled flag: a worker node that receives this context through
		// InjectTrusted would otherwise keep adding spans to the trace. Only a
		// parent-based sampler on the node honors this.
		parent := trace.SpanContextFromContext(ctx)
		ctx = trace.ContextWithSpanContext(ctx, parent.WithTraceFlags(parent.TraceFlags().WithSampled(false)))
	} else {
		ctx, span = tracerForDependencies().Start(ctx, series.span, clientSpan)
		if span.IsRecording() {
			span.SetAttributes(attribute.String("dependency", series.dependency), attribute.String("role", series.role), attribute.String("operation", series.operation))
		}
	}
	return ctx, func(err error) {
		outcome := Outcome(err)
		series.observe(outcome, time.Since(start))
		if span == nil {
			return
		}
		if err != nil {
			span.SetStatus(codes.Error, outcome)
		}
		span.End()
	}
}

type dependencySpanBudgetKey struct{}

type dependencySpanBudget struct {
	left       atomic.Int64
	unrecorded atomic.Int64
}

func (b *dependencySpanBudget) take() bool {
	if b.left.Add(-1) >= 0 {
		return true
	}
	b.unrecorded.Add(1)
	return false
}

// WithDependencySpanBudget caps the dependency spans StartDependency records
// under ctx at limit. A long job that makes a call per item would otherwise
// grow one trace without bound, past what a tracing backend accepts for one
// trace; the backend then drops the rest of the trace, including the job's own
// span, which ends last. The returned function reports how many calls were
// left unrecorded.
func WithDependencySpanBudget(ctx context.Context, limit int64) (context.Context, func() int64) {
	budget := &dependencySpanBudget{}
	budget.left.Store(limit)
	return context.WithValue(ctx, dependencySpanBudgetKey{}, budget), budget.unrecorded.Load
}

// PublicContext removes caller-controlled trace and baggage state. Public API
// operations start new traces, so chosen trace IDs and sampling flags cannot
// force sampling. Cancellation, auth and request-local values are preserved.
func PublicContext(ctx context.Context) context.Context {
	ctx = baggage.ContextWithBaggage(ctx, baggage.Baggage{})
	return trace.ContextWithSpanContext(ctx, trace.SpanContext{})
}

// ExtractTrusted accepts trace context only after the caller has authenticated
// an internal peer. Baggage is never extracted. Do not use for public ingress.
func ExtractTrusted(ctx context.Context, header http.Header) context.Context {
	return propagation.TraceContext{}.Extract(baggage.ContextWithBaggage(ctx, baggage.Baggage{}), propagation.HeaderCarrier(header))
}

// InjectTrusted copies only trace context into an authenticated internal request.
// The caller must restrict the destination and avoid forwarding these headers
// through redirects to third parties.
func InjectTrusted(ctx context.Context, header http.Header) {
	header.Del("baggage")
	header.Del("traceparent")
	header.Del("tracestate")
	propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(header))
}
