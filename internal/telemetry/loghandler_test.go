package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strconv"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

type (
	namedString  string
	namedBool    bool
	namedInt     int16
	namedUint    uint32
	namedFloat   float32
	labeledName  string
	failureError string
)

func (l labeledName) String() string { return "label:" + string(l) }

func (failureError) Error() string { return "failure kind error" }

// captureProcessor records every log record the SDK emits.
type captureProcessor struct{ records []sdklog.Record }

func (p *captureProcessor) OnEmit(_ context.Context, r *sdklog.Record) error {
	p.records = append(p.records, r.Clone())
	return nil
}

func (*captureProcessor) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }
func (*captureProcessor) Shutdown(context.Context) error                         { return nil }
func (*captureProcessor) ForceFlush(context.Context) error                       { return nil }

// flattenAttrs returns the record's attributes keyed by dotted path, with
// groups (exported as maps) expanded.
func flattenAttrs(rec sdklog.Record) map[string]attribute.Value {
	out := make(map[string]attribute.Value)
	var add func(prefix string, kv attribute.KeyValue)
	add = func(prefix string, kv attribute.KeyValue) {
		key := prefix + string(kv.Key)
		if kv.Value.Type() == attribute.MAP {
			for _, child := range kv.Value.AsMap() {
				add(key+".", child)
			}
			return
		}
		out[key] = kv.Value
	}
	rec.WalkAttributes(func(kv attribute.KeyValue) bool {
		add("", kv)
		return true
	})
	return out
}

// namedValueCase is one record to log and the exact attributes it must export.
type namedValueCase struct {
	name string
	log  func(l *slog.Logger)
	want map[string]attribute.Value
}

func namedValueCases() []namedValueCase {
	return []namedValueCase{
		{
			name: "named string",
			log:  func(l *slog.Logger) { l.Info("m", "mode", namedString("subtree")) },
			want: map[string]attribute.Value{"mode": attribute.StringValue("subtree")},
		},
		{
			name: "named bool",
			log:  func(l *slog.Logger) { l.Info("m", "on", namedBool(true)) },
			want: map[string]attribute.Value{"on": attribute.BoolValue(true)},
		},
		{
			name: "named signed int",
			log:  func(l *slog.Logger) { l.Info("m", "n", namedInt(-7)) },
			want: map[string]attribute.Value{"n": attribute.Int64Value(-7)},
		},
		{
			name: "named unsigned int",
			log:  func(l *slog.Logger) { l.Info("m", "n", namedUint(42)) },
			want: map[string]attribute.Value{"n": attribute.Int64Value(42)},
		},
		{
			name: "named float",
			log:  func(l *slog.Logger) { l.Info("m", "f", namedFloat(1.5)) },
			want: map[string]attribute.Value{"f": attribute.Float64Value(1.5)},
		},
		{
			name: "String method wins over the underlying value",
			log:  func(l *slog.Logger) { l.Info("m", "name", labeledName("x")) },
			want: map[string]attribute.Value{"name": attribute.StringValue("label:x")},
		},
		{
			// otelslog moves a top-level error attribute to the exception.*
			// attributes, so a named string type that is an error must
			// reach it as an error, not as its underlying string.
			name: "error keeps its error text",
			log:  func(l *slog.Logger) { l.Info("m", "err", failureError("boom")) },
			want: map[string]attribute.Value{
				"exception.message": attribute.StringValue("failure kind error"),
				"exception.type":    attribute.StringValue(reflect.TypeFor[failureError]().PkgPath() + ".failureError"),
			},
		},
		{
			name: "builtin values pass through",
			log: func(l *slog.Logger) {
				l.Info("m", "s", "text", "i", 3, "b", true, "e", errors.New("plain"))
			},
			want: map[string]attribute.Value{
				"s": attribute.StringValue("text"),
				"i": attribute.Int64Value(3),
				"b": attribute.BoolValue(true),
				// The error is exported as exception.* by otelslog.
				"exception.message": attribute.StringValue("plain"),
				"exception.type":    attribute.StringValue("*errors.errorString"),
			},
		},
		{
			name: "named value inside a group",
			log: func(l *slog.Logger) {
				l.Info("m", slog.Group("scan", slog.String("path", "/a"), slog.Any("mode", namedString("subtree"))))
			},
			want: map[string]attribute.Value{
				"scan.path": attribute.StringValue("/a"),
				"scan.mode": attribute.StringValue("subtree"),
			},
		},
		{
			name: "named value from WithAttrs",
			log:  func(l *slog.Logger) { l.With("mode", namedString("subtree")).Info("m", "k", 1) },
			want: map[string]attribute.Value{
				"mode": attribute.StringValue("subtree"),
				"k":    attribute.Int64Value(1),
			},
		},
		{
			name: "rewrite keeps unchanged neighbors",
			log: func(l *slog.Logger) {
				l.Info("m", "a", 1, "mode", namedString("subtree"), "z", "last")
			},
			want: map[string]attribute.Value{
				"a":    attribute.Int64Value(1),
				"mode": attribute.StringValue("subtree"),
				"z":    attribute.StringValue("last"),
			},
		},
	}
}

// TestOTelHandlerNormalizesNamedValues sends records through NewOTelHandler
// into a real OTel SDK logger provider and checks the exported attribute
// values, so otelslog's own conversion is on the path.
func TestOTelHandlerNormalizesNamedValues(t *testing.T) {
	for _, tt := range namedValueCases() {
		t.Run(tt.name, func(t *testing.T) {
			proc := &captureProcessor{}
			lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(proc))
			t.Cleanup(func() { _ = lp.Shutdown(context.Background()) })

			tt.log(slog.New(NewOTelHandler(lp)))

			if len(proc.records) != 1 {
				t.Fatalf("exported %d records, want 1", len(proc.records))
			}
			got := flattenAttrs(proc.records[0])
			for key, want := range tt.want {
				v, ok := got[key]
				if !ok {
					t.Errorf("attribute %q missing; got %v", key, got)
					continue
				}
				if v != want {
					t.Errorf("attribute %q = %s, want %s", key, strconv.Quote(v.String()), strconv.Quote(want.String()))
				}
			}
			if len(got) != len(tt.want) {
				t.Errorf("exported %d attributes %v, want %d", len(got), got, len(tt.want))
			}
		})
	}
}
