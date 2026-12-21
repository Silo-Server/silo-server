package logfilter

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
)

// Handler wraps an slog.Handler and drops records whose message starts
// with any of the configured quiet prefixes (e.g. "metadata:").
//
// The prefix list is shared through an atomic pointer so SetQuiet applies
// to every clone produced by WithAttrs/WithGroup, and is safe to call
// concurrently with logging.
type Handler struct {
	inner    slog.Handler
	prefixes *atomic.Pointer[[]string]
}

// New returns a Handler that delegates to inner but silences messages
// matching any prefix in quietCSV (comma-separated, e.g. "metadata,scanner").
// A bare prefix matches a whole message or a label followed by a colon or
// space, at any severity. Use "apiv2 request" to keep "apiv2 handler panic"
// visible, or "rate:" to mute only messages starting with that literal label.
// The Handler is always returned (even for an empty quietCSV) so the quiet
// list can be changed later via SetQuiet.
func New(inner slog.Handler, quietCSV string) *Handler {
	prefixes := &atomic.Pointer[[]string]{}
	parsed := parseQuiet(quietCSV)
	prefixes.Store(&parsed)
	return &Handler{inner: inner, prefixes: prefixes}
}

// SetQuiet replaces the quiet prefix list. It applies immediately to this
// handler and every WithAttrs/WithGroup clone derived from it.
func (h *Handler) SetQuiet(quietCSV string) {
	parsed := parseQuiet(quietCSV)
	h.prefixes.Store(&parsed)
}

func parseQuiet(quietCSV string) []string {
	trimmed := strings.TrimSpace(quietCSV)
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, ",")
	prefixes := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if label, ok := strings.CutSuffix(p, ":"); ok {
			p = strings.TrimSpace(label) + ":"
		}
		if p != "" && p != ":" {
			prefixes = append(prefixes, p)
		}
	}
	return prefixes
}

type bypassQuietKey struct{}

// BypassQuiet preserves a diagnostic that has no other reporting path.
// The inner handler still applies its level and redaction rules.
func BypassQuiet(ctx context.Context) context.Context {
	return context.WithValue(ctx, bypassQuietKey{}, true)
}

func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	msg := r.Message
	for _, prefix := range *h.prefixes.Load() {
		rest, ok := strings.CutPrefix(msg, prefix)
		if ok && (strings.HasSuffix(prefix, ":") || rest == "" || rest[0] == ':' || rest[0] == ' ') {
			if ctx != nil && ctx.Value(bypassQuietKey{}) != nil {
				break
			}
			return nil
		}
	}
	return h.inner.Handle(ctx, r)
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &Handler{inner: h.inner.WithAttrs(attrs), prefixes: h.prefixes}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{inner: h.inner.WithGroup(name), prefixes: h.prefixes}
}
