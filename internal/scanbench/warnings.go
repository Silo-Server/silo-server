package scanbench

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
)

// warningCounter counts Silo's warnings and errors by message and passes every
// record on.
type warningCounter struct {
	slog.Handler
	counts *warningCounts
}

type warningCounts struct {
	mu       sync.Mutex
	messages map[string]int64
}

// countWarnings watches the default logger until restore is called.
func countWarnings() (counts *warningCounts, restore func()) {
	previous := slog.Default()
	counts = &warningCounts{messages: make(map[string]int64)}
	slog.SetDefault(slog.New(warningCounter{Handler: previous.Handler(), counts: counts}))
	return counts, func() { slog.SetDefault(previous) }
}

func (h warningCounter) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn || h.Handler.Enabled(ctx, level)
}

func (h warningCounter) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		h.counts.mu.Lock()
		h.counts.messages[r.Message]++
		h.counts.mu.Unlock()
	}
	if !h.Handler.Enabled(ctx, r.Level) {
		return nil
	}
	return h.Handler.Handle(ctx, r)
}

func (h warningCounter) WithAttrs(attrs []slog.Attr) slog.Handler {
	return warningCounter{Handler: h.Handler.WithAttrs(attrs), counts: h.counts}
}

func (h warningCounter) WithGroup(name string) slog.Handler {
	return warningCounter{Handler: h.Handler.WithGroup(name), counts: h.counts}
}

func (c *warningCounts) snapshot() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.messages)
}

func formatWarnings(warnings map[string]int64) string {
	if len(warnings) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nSilo logged these warnings:\n")
	for _, message := range slices.Sorted(maps.Keys(warnings)) {
		fmt.Fprintf(&b, "- %d x %s\n", warnings[message], message)
	}
	return b.String()
}
