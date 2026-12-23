package logredact

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func logAndCapture(t *testing.T, fn func(l *slog.Logger)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	base := slog.NewJSONHandler(&buf, nil)
	l := slog.New(New(base))
	fn(l)
	var out map[string]any
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v (raw: %s)", err, buf.String())
	}
	return out
}

func TestHandlerRedactsWithAttrs(t *testing.T) {
	out := logAndCapture(t, func(l *slog.Logger) {
		l.With("password", "hunter2", "component", "auth").InfoContext(context.Background(), "bound")
	})
	if out["password"] != Placeholder {
		t.Errorf("bound password = %v, want %s", out["password"], Placeholder)
	}
	if out["component"] != "auth" {
		t.Errorf("component = %v, want auth", out["component"])
	}
}

func TestHandlerRedactsGroup(t *testing.T) {
	out := logAndCapture(t, func(l *slog.Logger) {
		l.InfoContext(context.Background(), "grp", slog.Group("creds", "authorization", "Bearer x", "kind", "oauth"))
	})
	creds, ok := out["creds"].(map[string]any)
	if !ok {
		t.Fatalf("creds group missing: %v", out)
	}
	if creds["authorization"] != Placeholder {
		t.Errorf("grouped authorization = %v, want %s", creds["authorization"], Placeholder)
	}
	if creds["kind"] != "oauth" {
		t.Errorf("grouped kind = %v, want oauth", creds["kind"])
	}
}

func TestHandlerRedactsSecretGroupKey(t *testing.T) {
	// A group whose OWN key is a secret marker must have its entire subtree
	// masked, not just secret leaf keys within it.
	out := logAndCapture(t, func(l *slog.Logger) {
		l.InfoContext(context.Background(), "x",
			slog.Group("authorization", "scheme", "Bearer", "value", "abc123SECRET"))
	})
	if out["authorization"] != Placeholder {
		t.Errorf("secret group key = %v, want %s (whole subtree masked)", out["authorization"], Placeholder)
	}
	if strings.Contains(mustJSON(t, out), "abc123SECRET") {
		t.Error("secret value leaked from secret-keyed group")
	}
}

type secretValuer struct{ tok string }

func (s secretValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.String("token", s.tok))
}

func TestHandlerResolvesLogValuer(t *testing.T) {
	out := logAndCapture(t, func(l *slog.Logger) {
		l.InfoContext(context.Background(), "x", "creds", secretValuer{tok: "abc123SECRET"})
	})
	if strings.Contains(mustJSON(t, out), "abc123SECRET") {
		t.Errorf("secret behind LogValuer leaked: %v", out)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}
