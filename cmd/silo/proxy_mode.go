package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/joho/godotenv"

	"github.com/Silo-Server/silo-server/internal/envutil"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// envProxyControl picks where a proxy (MODE=proxy) takes its configuration
// and authority from:
//
//   - database (the default, and what an unset variable means): the database,
//     Redis and the shared secret, as every proxy before the modes;
//   - shadow: the same, plus the key-based control plane beside it, acting on
//     none of its answers (proxy_shadow.go);
//   - core: the core alone, over the proxy's node key (proxy_node.go). No
//     database, Redis or SECRET_KEY is read.
//
// Any other value refuses startup. Nothing but this variable picks the mode:
// SILO_CORE_URL and SILO_NODE_KEY on a proxy without it are not a request for
// shadow mode, so an environment file shared with a transcode node cannot
// turn a control plane on by accident. See
// docs/architecture/proxy-nodes.md#modes.
const envProxyControl = "SILO_PROXY_CONTROL"

// proxyControlMode reads SILO_PROXY_CONTROL: one of proxy.ControlDatabase,
// proxy.ControlShadow and proxy.ControlCore.
func proxyControlMode(getenv func(string) string) (string, error) {
	switch value := strings.ToLower(strings.TrimSpace(getenv(envProxyControl))); value {
	case "", proxy.ControlDatabase:
		return proxy.ControlDatabase, nil
	case proxy.ControlShadow, proxy.ControlCore:
		return value, nil
	default:
		return "", fmt.Errorf("%s must be %s, %s or %s, not %q", envProxyControl,
			proxy.ControlDatabase, proxy.ControlShadow, proxy.ControlCore, value)
	}
}

// proxyStartupControl is the control mode of a process that starts as a
// proxy, and "" for every other mode, which does not read the variable. It
// loads the .env file as the bootstrap would, so it can run before it. A
// value that is not a mode is an error, and so is shadow mode without the
// core URL and node key it runs on: both are checked here, before the
// process opens a database, so a proxy never starts in another mode than the
// one it was asked for.
func proxyStartupControl(envFile string, getenv func(string) string) (string, error) {
	if envFile != "" {
		_ = godotenv.Load(envFile)
	}
	if strings.TrimSpace(getenv("MODE")) != serverModeProxy {
		return "", nil
	}
	control, err := proxyControlMode(getenv)
	if err != nil {
		return "", err
	}
	if control == proxy.ControlShadow {
		if _, enabled, err := loadProxyShadowEnv(getenv); err != nil {
			return "", fmt.Errorf("%s=%s: %w", envProxyControl, proxy.ControlShadow, err)
		} else if !enabled {
			return "", fmt.Errorf("%s=%s needs %s and %s (or %s%s): the key-based control plane it runs beside the database",
				envProxyControl, proxy.ControlShadow, transcodenode.EnvCoreURL, transcodenode.EnvNodeKey, transcodenode.EnvNodeKey, envutil.SecretFileSuffix)
		}
	}
	return control, nil
}

// startProxyControl wires what SILO_PROXY_CONTROL asks of a proxy that
// serves from the database: nothing in database mode, the shadow control
// plane in shadow mode. Health names the mode either way. An error is a mode
// that cannot run as asked, and the proxy must not start. stop ends what was
// started; call it before the tracker's cleanup.
func startProxyControl(ctx context.Context, getenv func(string) string, watcher proxyShadowConfig, tracker proxyShadowSessions,
	telemetry *streamtelemetry.Registry, srv *proxy.Server,
) (stop func(), err error) {
	control, err := proxyControlMode(getenv)
	if err != nil {
		return nil, err
	}
	switch control {
	case proxy.ControlShadow:
		stop, err := startProxyShadow(ctx, getenv, watcher, tracker, telemetry, srv)
		if err != nil {
			return nil, fmt.Errorf("%s=%s: %w", envProxyControl, proxy.ControlShadow, err)
		}
		return stop, nil
	case proxy.ControlCore:
		// main branches to runProxyNode before the bootstrap.
		return nil, errors.New(envProxyControl + "=core does not serve from the database")
	}
	srv.SetControlStatus(func() proxy.ControlStatus { return proxy.ControlStatus{Control: proxy.ControlDatabase} })
	if _, enabled, _ := loadProxyShadowEnv(getenv); enabled {
		// A warning, not a note: a build before the modes ran the shadow
		// control plane whenever both were set, and this one does not.
		slog.WarnContext(ctx, "this proxy serves from the database and does not use its core URL and node key; earlier builds ran the key-based "+
			"control plane beside the database whenever both were set, this one only when asked: set "+envProxyControl+
			"=shadow to run it beside the database, or =core to run on the key alone",
			"component", "proxy", "variables", []string{transcodenode.EnvCoreURL, transcodenode.EnvNodeKey})
	}
	return func() {}, nil
}

// exitUnlessProxyControl ends the process when a proxy's control mode could
// not start.
func exitUnlessProxyControl(err error) {
	if err != nil {
		slog.Error("proxy cannot start", "error", err)
		os.Exit(1)
	}
}
