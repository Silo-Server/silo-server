package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	logapi "go.opentelemetry.io/otel/log"
)

// NewOTelHandler builds an slog.Handler that bridges records into the OTel logs
// pipeline via otelslog, wrapped so that Handle/WithAttrs/WithGroup never
// propagate an export error. This mirrors the best-effort contract of the
// existing internal/logsink/opslog handlers: a failure to export must not break
// the handler chain (e.g. the console or opslog DB branch must still run).
func NewOTelHandler(lp logapi.LoggerProvider) slog.Handler {
	return &bestEffortHandler{
		inner: otelslog.NewHandler("silo-server", otelslog.WithLoggerProvider(lp)),
	}
}

// bestEffortHandler wraps a handler so its Handle never returns an error. It
// also rewrites named scalar values (see normalizeValue) before they reach
// otelslog, which exports any type it does not know as "unhandled: (type) value".
type bestEffortHandler struct {
	inner slog.Handler
}

func (h *bestEffortHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *bestEffortHandler) Handle(ctx context.Context, r slog.Record) error {
	if nr, changed := normalizeRecord(r); changed {
		r = nr
	}
	// Swallow export errors: telemetry is best-effort and must never break the
	// fan-out chain.
	_ = h.inner.Handle(ctx, r)
	return nil
}

func (h *bestEffortHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	attrs, _ = normalizeAttrs(attrs)
	return &bestEffortHandler{inner: h.inner.WithAttrs(attrs)}
}

func (h *bestEffortHandler) WithGroup(name string) slog.Handler {
	return &bestEffortHandler{inner: h.inner.WithGroup(name)}
}

// normalizeRecord returns r with every named scalar attribute value rewritten
// (see normalizeValue) and true, or r and false when nothing needed rewriting,
// in which case no new record or attribute slice is built.
func normalizeRecord(r slog.Record) (slog.Record, bool) {
	var out []slog.Attr
	i := 0
	r.Attrs(func(a slog.Attr) bool {
		na, changed := normalizeAttr(a)
		if changed && out == nil {
			// First rewrite: copy the i attributes already seen unchanged.
			out = make([]slog.Attr, 0, r.NumAttrs())
			j := 0
			r.Attrs(func(prev slog.Attr) bool {
				if j == i {
					return false
				}
				out = append(out, prev)
				j++
				return true
			})
		}
		if out != nil {
			out = append(out, na)
		}
		i++
		return true
	})
	if out == nil {
		return r, false
	}
	nr := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	nr.AddAttrs(out...)
	return nr, true
}

// normalizeAttrs returns attrs with every named scalar value rewritten and
// true, or attrs itself and false when nothing needed rewriting. It never
// modifies the caller's slice.
func normalizeAttrs(attrs []slog.Attr) ([]slog.Attr, bool) {
	var out []slog.Attr
	for i, a := range attrs {
		na, changed := normalizeAttr(a)
		if changed && out == nil {
			out = make([]slog.Attr, i, len(attrs))
			copy(out, attrs[:i])
		}
		if out != nil {
			out = append(out, na)
		}
	}
	if out == nil {
		return attrs, false
	}
	return out, true
}

func normalizeAttr(a slog.Attr) (slog.Attr, bool) {
	v, changed := normalizeValue(a.Value)
	if !changed {
		return a, false
	}
	return slog.Attr{Key: a.Key, Value: v}, true
}

// normalizeValue rewrites a slog.KindAny value whose dynamic type is a named
// scalar (underlying kind string, bool, int*, uint* or float*) to the matching
// slog kind, because otelslog exports every type it does not know as
// "unhandled: (pkg.Type) value". A type with a String method logs that text,
// as the console's text handler prints it. Groups are walked. LogValuers,
// errors, slices, maps and everything else pass through untouched.
func normalizeValue(v slog.Value) (slog.Value, bool) {
	switch v.Kind() {
	case slog.KindAny:
		return namedScalar(v.Any())
	case slog.KindGroup:
		g, changed := normalizeAttrs(v.Group())
		if !changed {
			return v, false
		}
		return slog.GroupValue(g...), true
	default:
		return v, false
	}
}

func namedScalar(v any) (slog.Value, bool) {
	if v == nil {
		return slog.Value{}, false
	}
	if _, isErr := v.(error); isErr {
		return slog.Value{}, false // otelslog exports the Error text
	}
	rv := reflect.ValueOf(v)
	var out slog.Value
	switch rv.Kind() {
	case reflect.String:
		out = slog.StringValue(rv.String())
	case reflect.Bool:
		out = slog.BoolValue(rv.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		out = slog.Int64Value(rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		out = slog.Uint64Value(rv.Uint())
	case reflect.Float32, reflect.Float64:
		out = slog.Float64Value(rv.Float())
	default:
		return slog.Value{}, false
	}
	if _, ok := v.(fmt.Stringer); ok {
		// fmt recovers a panic inside String, as the console handler does.
		out = slog.StringValue(fmt.Sprint(v))
	}
	return out, true
}

// LevelGated wraps a handler so both Enabled and Handle are gated by the shared
// level. This is REQUIRED for the OTel branch: slog.MultiHandler.Enabled ORs its
// children, so without gating, the otel branch (whose Enabled follows the
// unfiltered LoggerProvider) would make the logger emit and export Debug records
// even when the shared level is Info — a per-call allocation cost and a silent
// stderr/OTLP divergence.
func LevelGated(h slog.Handler, level slog.Leveler) slog.Handler {
	return &LevelGatedHandler{inner: h, level: level}
}

type LevelGatedHandler struct {
	inner slog.Handler
	level slog.Leveler
}

func (h *LevelGatedHandler) Enabled(ctx context.Context, level slog.Level) bool {
	if level < h.level.Level() {
		return false
	}
	return h.inner.Enabled(ctx, level)
}

func (h *LevelGatedHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level < h.level.Level() {
		return nil
	}
	return h.inner.Handle(ctx, r)
}

func (h *LevelGatedHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &LevelGatedHandler{inner: h.inner.WithAttrs(attrs), level: h.level}
}

func (h *LevelGatedHandler) WithGroup(name string) slog.Handler {
	return &LevelGatedHandler{inner: h.inner.WithGroup(name), level: h.level}
}

// FanOut returns a handler that dispatches each record to both the console and
// otel handlers using the stdlib slog.MultiHandler (Go 1.26).
func FanOut(console, otel slog.Handler) slog.Handler {
	return slog.NewMultiHandler(console, otel)
}
