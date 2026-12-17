package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/proxy"
)

func envOf(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// SILO_PROXY_CONTROL names one of three modes; unset is database, and
// anything else refuses startup instead of picking a mode for the operator.
func TestProxyControlMode(t *testing.T) {
	for value, want := range map[string]string{
		"": proxy.ControlDatabase, "database": proxy.ControlDatabase, " Database ": proxy.ControlDatabase,
		"shadow": proxy.ControlShadow, "core": proxy.ControlCore, "CORE": proxy.ControlCore,
	} {
		if got, err := proxyControlMode(envOf(map[string]string{envProxyControl: value})); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", value, got, err, want)
		}
	}
	for _, value := range []string{"redis", "key", "true", "core,shadow"} {
		if got, err := proxyControlMode(envOf(map[string]string{envProxyControl: value})); err == nil {
			t.Errorf("%q was taken as %q", value, got)
		}
	}
}

// The mode is decided before the bootstrap, for a proxy only: another mode
// never reads the variable, an unknown value stops a proxy, and shadow mode
// is refused without the core URL and node key it runs on, so a proxy never
// starts in another mode than the one it was asked for.
func TestProxyStartupControl(t *testing.T) {
	key := nodeKeyFor(t, shadowProxyID)
	for _, tc := range []struct {
		name    string
		env     map[string]string
		want    string
		refused string
	}{
		{name: "not a proxy", env: map[string]string{"MODE": "api", envProxyControl: "nonsense"}},
		{name: "a transcode node", env: map[string]string{"MODE": "transcode", envProxyControl: "core"}},
		{name: "default", env: map[string]string{"MODE": "proxy"}, want: proxy.ControlDatabase},
		{name: "core URL and key alone are not a mode", env: map[string]string{"MODE": "proxy", "SILO_CORE_URL": "http://core:8080", "SILO_NODE_KEY": key}, want: proxy.ControlDatabase},
		{name: "database", env: map[string]string{"MODE": "proxy", envProxyControl: "database"}, want: proxy.ControlDatabase},
		{name: "core", env: map[string]string{"MODE": "proxy", envProxyControl: "core"}, want: proxy.ControlCore},
		{name: "shadow", env: map[string]string{"MODE": "proxy", envProxyControl: "shadow", "SILO_CORE_URL": "http://core:8080", "SILO_NODE_KEY": key}, want: proxy.ControlShadow},
		{name: "unknown", env: map[string]string{"MODE": "proxy", envProxyControl: "nonsense"}, refused: envProxyControl},
		{name: "shadow without the core", env: map[string]string{"MODE": "proxy", envProxyControl: "shadow"}, refused: "SILO_CORE_URL"},
		{name: "shadow without the key", env: map[string]string{"MODE": "proxy", envProxyControl: "shadow", "SILO_CORE_URL": "http://core:8080"}, refused: "SILO_NODE_KEY"},
		{name: "shadow with a malformed key", env: map[string]string{"MODE": "proxy", envProxyControl: "shadow", "SILO_CORE_URL": "http://core:8080", "SILO_NODE_KEY": "nope"}, refused: "SILO_NODE_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := proxyStartupControl("", envOf(tc.env))
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("mode %q, error %v; want a refusal naming %s", got, err, tc.refused)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("mode %q, error %v; want %q", got, err, tc.want)
			}
		})
	}
}

// A database proxy that is also given a core URL and a node key, as an
// environment file shared with a transcode node gives it, stays a database
// proxy: it says so in health, runs no key-based control plane and sends the
// core nothing. Only SILO_PROXY_CONTROL=shadow turns the shadow on.
func TestDefaultDatabaseModeDoesNotImplicitlyEnableShadow(t *testing.T) {
	c := newShadowCluster(t)
	// A proxy that earlier builds would have run in shadow mode is warned.
	logs := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	defer func() {
		if output := logs.String(); strings.Count(output, "level=WARN msg=\"this proxy serves from the database and does not use its core URL") != 2 ||
			!strings.Contains(output, envProxyControl+"=shadow") {
			t.Errorf("want one warning per start naming %s=shadow:\n%s", envProxyControl, output)
		}
	}()
	for name, env := range map[string]map[string]string{
		"unset":    {envProxyControl: ""},
		"database": {envProxyControl: proxy.ControlDatabase},
	} {
		srv := proxy.NewServer(c.watcher, c.tracker)
		stop, err := startProxyControl(t.Context(), c.getenv(env), c.watcher, c.tracker, nil, srv)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if health := c.health(srv, "/api/v1/health"); health.Status != "ok" || health.Control != proxy.ControlDatabase || health.KeyRejected {
			t.Fatalf("%s: health %+v, want a database proxy", name, health)
		}
		if status := c.health(srv, "/status"); status.Shadow != nil {
			t.Fatalf("%s: status carries a shadow state: %+v", name, status.Shadow)
		}
		// A shadow declares itself in its first check, at once.
		time.Sleep(200 * time.Millisecond) //nolint:forbidigo // gives a control plane that must not exist time to call the core
		stop()
		if declared, reports := c.nodes.declarations(), c.shadowReports(); len(declared) != 0 || len(reports) != 0 {
			t.Fatalf("%s: the core received %d declarations and %d reports from a database proxy", name, len(declared), len(reports))
		}
	}
}

// Shadow mode is asked for by name and leaves the database in charge: the
// proxy still verifies the core's requests with the shared secret, reports
// control shadow, and never reports a rejected key. Asked for without the
// core URL and key it does not start, instead of quietly serving as a
// database proxy.
func TestExplicitShadowPreservesDatabaseAuthority(t *testing.T) {
	c := newShadowCluster(t)
	srv := proxy.NewServer(c.watcher, c.tracker)
	stop := c.startShadow(c.getenv(nil), c.watcher, c.tracker, srv)
	defer stop()
	waitFor(t, "the first check", 10*time.Second, func() bool { return c.shadowStatus(srv).Registration.Outcome != "" })
	if health := c.health(srv, "/api/v1/health"); health.Status != "ok" || health.Control != proxy.ControlShadow || health.KeyRejected {
		t.Fatalf("health %+v, want a healthy shadow proxy", health)
	}
	signed := httptest.NewRequest(http.MethodGet, "/status", nil)
	nodeauthtest.Sign(t, signed, c.watcher.Config().Auth.JWTSecret)
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, signed)
	if recorder.Code != http.StatusOK {
		t.Fatalf("a request signed with the shared secret = %d on a shadow proxy, want 200", recorder.Code)
	}

	for name, env := range map[string]map[string]string{
		"no core URL or key": {"SILO_CORE_URL": "", "SILO_NODE_KEY": ""},
		"no key":             {"SILO_NODE_KEY": ""},
		"a malformed key":    {"SILO_NODE_KEY": "not-a-key"},
	} {
		refused := proxy.NewServer(c.watcher, c.tracker)
		if _, err := startProxyControl(t.Context(), c.getenv(env), c.watcher, c.tracker, nil, refused); err == nil {
			t.Errorf("shadow mode with %s started", name)
		}
	}
}
