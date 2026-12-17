package nodecontrol

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// ignoredOrigins reads node id's count of ignored public_url declarations
// from the default registry, 0 before the counter exists.
func ignoredOrigins(t *testing.T, id int) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "silo_node_registration_public_url_ignored_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "node" && label.GetValue() == strconv.Itoa(id) {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// proxyRegistrationFixture is a keyed proxy whose row has the public URL an
// administrator set, behind a registrar that writes what it is given.
func proxyRegistrationFixture(t *testing.T, id int, adminURL string) (*controlFixture, string, *validatingNodes) {
	t.Helper()
	f := newControlFixture(t)
	key := f.addKeyedProxy(id, "edge-"+strconv.Itoa(id))
	f.nodes.update(id, func(row *nodepool.Node) { row.PublicURL = &adminURL })
	registrar := &validatingNodes{nodes: f.nodes, declared: map[int]nodepool.UpdateNodeInput{}}
	f.server.opts.Registrar = registrar
	return f, key, registrar
}

// Whatever public_url a proxy's key declares (another host, a malformed or
// empty value, or none), the row keeps the administrator's, no lock is
// recorded for it, and the rest of the declaration applies. A transcode
// node, which has no public URL, is still refused one.
func TestProxyRegistrationCannotRedirectOrLockOrigin(t *testing.T) {
	adminURL := "https://edge.example.com"
	for _, tc := range []struct {
		name     string
		declared *string
	}{
		{"differing", new("https://elsewhere.example.net")},
		{"malformed", new("not a url")},
		{"empty", new("")},
		{"omitted", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, key, registrar := proxyRegistrationFixture(t, 4, adminURL)
			group := "rack-b"
			got := f.serve(4, key, http.MethodPut, PathRegistration, Registration{PublicURL: tc.declared, Group: &group}, nil)
			if got.Code != http.StatusOK {
				t.Fatalf("registration: %d %s, want 200", got.Code, got.Body.String())
			}
			var result RegistrationResult
			if err := json.Unmarshal(got.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(result.EnvManaged, nodepool.FieldPublicURL) || !slices.Contains(result.EnvManaged, nodepool.FieldGroup) {
				t.Fatalf("env_managed %v, want group locked and public_url not", result.EnvManaged)
			}
			if registrar.declared[4].PublicURL != nil {
				t.Fatal("the registrar was handed the proxy's public_url")
			}
			row, _ := f.nodes.GetByID(t.Context(), 4)
			if row.PublicURL == nil || *row.PublicURL != adminURL || row.Group == nil || *row.Group != group {
				t.Fatalf("row public_url %v, group %v", row.PublicURL, row.Group)
			}
		})
	}

	f := newControlFixture(t)
	key := f.addNode(7, "gpu-7")
	f.server.opts.Registrar = &validatingNodes{nodes: f.nodes, declared: map[int]nodepool.UpdateNodeInput{}}
	public := "https://gpu.example.com"
	got := f.serve(7, key, http.MethodPut, PathRegistration, Registration{PublicURL: &public}, nil)
	var refusal RegistrationRefusal
	if got.Code != http.StatusUnprocessableEntity || json.Unmarshal(got.Body.Bytes(), &refusal) != nil || refusal.Field != nodepool.FieldPublicURL {
		t.Fatalf("a transcode node declaring public_url: %d %s, want 422 naming public_url", got.Code, got.Body.String())
	}
}

// syncBuffer is a log destination the server's handlers can write while the
// test reads it.
type syncBuffer struct {
	mu  chan struct{}
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu <- struct{}{}
	defer func() { <-b.mu }()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu <- struct{}{}
	defer func() { <-b.mu }()
	return b.buf.String()
}

// A proxy restating the administrator's public_url, in any spelling, is
// silent; one declaring another value is counted every time and warned about
// at most once a minute, naming the node and never the value.
func TestProxyRegistrationWarnsOnlyOnDifference(t *testing.T) {
	logs := &syncBuffer{mu: make(chan struct{}, 1)}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const id = 5
	f, key, _ := proxyRegistrationFixture(t, id, "https://edge.example.com")
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	f.server.now = func() time.Time { return now }
	declare := func(publicURL string) {
		t.Helper()
		if got := f.serve(id, key, http.MethodPut, PathRegistration, Registration{PublicURL: &publicURL}, nil); got.Code != http.StatusOK {
			t.Fatalf("registration: %d %s", got.Code, got.Body.String())
		}
	}
	before := ignoredOrigins(t, id)

	declare("https://edge.example.com")
	declare("HTTPS://Edge.Example.com:443/")
	if got := ignoredOrigins(t, id) - before; got != 0 || logs.String() != "" {
		t.Fatalf("restating the stored public_url: counted %v, logged %q", got, logs.String())
	}

	declare("https://elsewhere.example.net")
	if got := ignoredOrigins(t, id) - before; got != 1 {
		t.Fatalf("a differing public_url counted %v, want 1", got)
	}
	logged := logs.String()
	if !strings.Contains(logged, "node_id="+strconv.Itoa(id)) || strings.Contains(logged, "elsewhere") {
		t.Fatalf("warning %q, want the node id and not the declared value", logged)
	}
	if strings.Count(logged, "\n") != 1 {
		t.Fatalf("warning %q, want one line", logged)
	}

	// The proxy re-sends every minute: each is counted, the warning waits
	// out its interval.
	declare("https://elsewhere.example.net")
	if got := ignoredOrigins(t, id) - before; got != 2 || strings.Count(logs.String(), "\n") != 1 {
		t.Fatalf("a repeat within the interval: counted %v, logged %q", got, logs.String())
	}
	now = now.Add(time.Minute)
	declare("https://elsewhere.example.net")
	if got := ignoredOrigins(t, id) - before; got != 3 || strings.Count(logs.String(), "\n") != 2 {
		t.Fatalf("a repeat after the interval: counted %v, logged %q", got, logs.String())
	}
}
