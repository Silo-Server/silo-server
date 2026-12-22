package logfilter

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func newCapture() (*Handler, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	h := New(slog.NewTextHandler(buf, nil), "")
	return h, buf
}

func TestQuietMatchesMessagePrefixAtWordBoundary(t *testing.T) {
	for _, tc := range []struct{ quiet, muted, visible string }{
		{"apiv2", "apiv2 request", "apiv20 request"},
		{"apiv2 request", "apiv2 request", "apiv2 handler panic"},
		{"apiv2, rate:", "rate:limited", "rate limited"},
		{" rate : ", "rate: limited", "rate limited"},
	} {
		t.Run(tc.quiet, func(t *testing.T) {
			h, buf := newCapture()
			h.SetQuiet(tc.quiet)
			if err := h.Handle(t.Context(), slog.Record{Message: tc.muted}); err != nil {
				t.Fatal(err)
			}
			if buf.Len() != 0 {
				t.Errorf("muted message reached console: %s", buf.String())
			}
			buf.Reset()
			if err := h.Handle(t.Context(), slog.Record{Message: tc.visible}); err != nil {
				t.Fatal(err)
			}
			if buf.Len() == 0 {
				t.Errorf("unexpectedly muted %q", tc.visible)
			}
		})
	}
}

func TestSetQuietAppliesToClones(t *testing.T) {
	h, buf := newCapture()

	// Clone first (as slog.With does), then change the quiet list — the
	// clone must see the update because the prefix list is shared.
	clone := slog.New(h.WithAttrs([]slog.Attr{slog.String("node", "a")}))
	clone.Info("metadata: before quiet")
	h.SetQuiet("metadata")
	clone.Info("metadata: after quiet")
	clone.Info("other: still logged")

	out := buf.String()
	if !strings.Contains(out, "metadata: before quiet") {
		t.Fatalf("message before SetQuiet was dropped: %s", out)
	}
	if strings.Contains(out, "metadata: after quiet") {
		t.Fatalf("clone did not pick up SetQuiet: %s", out)
	}
	if !strings.Contains(out, "other: still logged") {
		t.Fatalf("unrelated message was dropped: %s", out)
	}
}
