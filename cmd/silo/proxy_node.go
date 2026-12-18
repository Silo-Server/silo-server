package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/Silo-Server/silo-server/internal/envutil"
	"github.com/Silo-Server/silo-server/internal/netadmin"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodedeclare"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/proxy/corebackend"
	"github.com/Silo-Server/silo-server/internal/tcpcongestion"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
	"github.com/Silo-Server/silo-server/internal/tuning"
)

// A proxy (MODE=proxy) works from its node key alone. Like a transcode node
// it branches before the bootstrap, reads SILO_CORE_URL, SILO_NODE_KEY (or
// SILO_NODE_KEY_FILE), PORT and what it declares, and takes everything else
// from the core over the node control plane: its configuration document, the
// decision on every /stream/v3 request, revocations, download budget and
// relay credentials. It opens no database and no Redis, holds no SECRET_KEY
// and no shared secret, joins no event bus, runs no plugin host and writes
// no setting. See docs/architecture/proxy-nodes.md#running-a-proxy.

// proxyNodeDocs is where a proxy that cannot start sends its operator.
const proxyNodeDocs = "docs/architecture/proxy-nodes.md#running-a-proxy"

// envNodePublicURL is the address clients are sent to for a proxy's media,
// and envNodeGroup the group whose placements it joins. A proxy declares
// neither: the core ignores both from a proxy's key, so only an
// administrator sets them (see proxyNodeIgnoredEnv).
const (
	envNodePublicURL = "SILO_NODE_PUBLIC_URL"
	envNodeGroup     = "SILO_NODE_GROUP"
)

// proxyNodeIgnoredEnv are the variables a proxy read while it served from
// the database and no longer does: the database, Redis and data cipher key;
// the URL and name it found its row by, which the key names now; the switch
// that let it create its own row; and the public URL and group, which only
// an administrator sets. Environment files from before still set them, so
// they are warned about, once and by name only, rather than refused.
var proxyNodeIgnoredEnv = []string{
	envDatabaseURL, envRedisURL, envSecretKey,
	envDatabaseURL + envutil.SecretFileSuffix, envRedisURL + envutil.SecretFileSuffix, envSecretKey + envutil.SecretFileSuffix,
	"SILO_NODE_URL", "SILO_NODE_NAME", envNodeURL, envNodeName, "SILO_NODE_REGISTER", envNodePublicURL, envNodeGroup,
}

// proxyNodeMode reports whether this process was started as a proxy. The
// .env file is already loaded (transcodeNodeMode).
func proxyNodeMode() bool {
	return strings.TrimSpace(os.Getenv("MODE")) == serverModeProxy
}

// errProxyNeedsKey is what a proxy started without its core URL or node key
// answers: an environment from before proxy keys names a database instead.
var errProxyNeedsKey = fmt.Errorf("MODE=%s needs %s and %s (or %s%s): a proxy works from the node key issued to it in the admin node settings "+
	"and the main server's URL, and no longer reads %s, %s or %s. See %s",
	serverModeProxy, transcodenode.EnvCoreURL, transcodenode.EnvNodeKey, transcodenode.EnvNodeKey, envutil.SecretFileSuffix,
	envDatabaseURL, envRedisURL, envSecretKey, proxyNodeDocs)

// proxyNodeEnv is what a proxy reads from its environment.
type proxyNodeEnv struct {
	coreURL string
	// coreSPKI pins the core's TLS key (transcodenode.EnvCoreSPKI).
	coreSPKI string
	nodeKey  string
	listen   string
	// ignored names the set variables a key-only proxy does not use.
	ignored []string
	// declaration is what the proxy declares from its environment
	// (nodedeclare): its caps, without the public URL or group.
	declaration nodepool.UpdateNodeInput
}

// loadProxyNodeEnv reads and checks a proxy's environment. A missing core
// URL or node key is errProxyNeedsKey, and a malformed one an error, as for
// a transcode node. So is a plain-HTTP core URL that leaves this host: every /stream/v3
// decision sends the viewer's access token to the core and brings a media
// path back, and a request signature keeps neither secret. HTTPS, a pinned
// core key (SILO_CORE_SPKI_SHA256, which makes the connection TLS whatever
// the scheme says) or a loopback address is required.
func loadProxyNodeEnv(getenv func(string) string) (proxyNodeEnv, error) {
	env := proxyNodeEnv{coreURL: strings.TrimSpace(getenv(transcodenode.EnvCoreURL))}
	if key, _, err := envutil.LookupSecret(getenv, transcodenode.EnvNodeKey); env.coreURL == "" || (err == nil && strings.TrimSpace(key) == "") {
		return proxyNodeEnv{}, errProxyNeedsKey
	}
	parsed, ok := transcodenode.ParseCoreURL(env.coreURL)
	if !ok {
		return proxyNodeEnv{}, fmt.Errorf("%s must be an absolute http or https URL", transcodenode.EnvCoreURL)
	}
	env.coreSPKI = strings.TrimSpace(getenv(transcodenode.EnvCoreSPKI))
	if plainHTTPOffHost(parsed, env.coreSPKI) {
		return proxyNodeEnv{}, fmt.Errorf("%s must use https, or name this host's loopback: a proxy sends viewers' access tokens "+
			"to the main server and reads media paths from its answers, so plain HTTP to another host is refused (%s also makes the connection TLS)",
			transcodenode.EnvCoreURL, transcodenode.EnvCoreSPKI)
	}
	key, err := transcodeNodeKey(getenv)
	if err != nil {
		return proxyNodeEnv{}, err
	}
	env.nodeKey = key
	port := strings.TrimSpace(getenv("PORT"))
	if port == "" {
		port = "8080"
	}
	env.listen = ":" + port
	// The public URL and group are not declared, so their values are not
	// checked either: a value the core would refuse must not stop a proxy
	// that never sends it.
	declared := func(name string) string {
		if name == envNodePublicURL || name == envNodeGroup {
			return ""
		}
		return getenv(name)
	}
	if env.declaration, err = nodedeclare.FromEnv(nodepool.NodeTypeProxy, declared); err != nil {
		return proxyNodeEnv{}, err
	}
	for _, name := range proxyNodeIgnoredEnv {
		if getenv(name) != "" {
			env.ignored = append(env.ignored, name)
		}
	}
	return env, nil
}

// errNotAProxyKey refuses a node key whose row is not a proxy's.
var errNotAProxyKey = errors.New("the node key is not a proxy's: the main server's configuration for it has no proxy section. " +
	"Issue this proxy a key of its own in the admin node settings")

// proxyNode is a running proxy: its assembly and the loops this
// process runs around it.
type proxyNode struct {
	*corebackend.Node
	client *nodecontrol.Client
	remote *nodeconfig.Remote
	// listener is the proxy's port, bound before anything is declared or
	// any loop starts.
	listener net.Listener
	// background are the loops beside the assembly's own: the configuration
	// poll.
	background sync.WaitGroup
	// stopLogging flushes the log shipped to the core.
	stopLogging func()
}

// proxyListen binds a proxy's port.
type proxyListen func(addr string) (net.Listener, error)

// startProxyNode reads the proxy's configuration from the core, binds its
// port, declares what its environment declares, assembles the proxy and
// starts its loops. loadCtx bounds the wait for the core; appCtx is the
// proxy's lifetime. It returns errNotAProxyKey, before anything is declared,
// for a key whose row is not a proxy's, and loadCtx's error when that ended
// first.
//
// The port is bound before the declaration and the loops: a second process
// started with the same key and port (a misfired restart) fails here, having
// only read the configuration. It never reports, so it cannot fence the live
// process's reports out with a newer boot (the core keeps the newest boot's
// sequence for two minutes) or send a last report that lists none of the
// live process's sessions.
func startProxyNode(loadCtx, appCtx context.Context, env proxyNodeEnv, listen proxyListen) (*proxyNode, error) {
	client, err := nodecontrol.NewClient(env.coreURL, env.nodeKey)
	if err == nil {
		err = client.PinCoreKey(env.coreSPKI)
	}
	if err != nil {
		return nil, err
	}
	remote := nodeconfig.NewProxyRemote(client, env.listen)
	remote.OnLoad(normalizeLoadedConfig)
	// A 401 from the core means the key was replaced or the row deleted:
	// health says so, which takes the proxy out of routing, until a
	// configuration read succeeds again.
	client.SetOnUnauthorized(remote.ReportUnauthorized)

	// The document is read before anything is declared: a node key does not
	// say which kind of node it names, and only a proxy's document has a
	// proxy section. A transcode node's key must not write a declaration.
	slog.InfoContext(loadCtx, "reading this proxy's configuration from the main server", "core_url", urlWithoutUserinfo(client.CoreURL()), "node_id", client.NodeID())
	if err := remote.Load(loadCtx); err != nil {
		return nil, err
	}
	if remote.Proxy() == nil {
		return nil, errNotAProxyKey
	}
	listener, err := listen(remote.Config().Server.Listen)
	if err != nil {
		return nil, fmt.Errorf("HTTP server listen: %w", err)
	}
	started := false
	defer func() {
		if !started {
			_ = listener.Close()
		}
	}()
	if !declareNode(loadCtx, appCtx, client, remote, nodepool.NodeTypeProxy, env.declaration) {
		return nil, context.Cause(loadCtx)
	}
	// The row as the declaration left it.
	if err := remote.ForceReload(loadCtx); err != nil && loadCtx.Err() != nil {
		return nil, context.Cause(loadCtx)
	}

	cfg := remote.Config()
	nodeName := remote.NodeName()
	node := &proxyNode{client: client, remote: remote, listener: listener}
	node.stopLogging = configureTranscodeNodeLogging(appCtx, cfg, remote, client, nodeName)
	slog.InfoContext(appCtx, "silo starting", "mode", serverModeProxy, "listen", cfg.Server.Listen,
		"log_level", cfg.Server.LogLevel, "node_id", client.NodeID(), "node_name", nodeName)

	resolver, err := clientIPResolverFromConfig(cfg)
	if err != nil {
		node.stopLogging()
		return nil, fmt.Errorf("load trusted CIDRs: %w", err)
	}
	registerClientIPConfigReload(remote, resolver)
	node.Node, err = corebackend.NewNode(corebackend.NodeOptions{
		Core: client, Config: remote, NodeKey: env.nodeKey,
		Telemetry: newNodeStreamTelemetry(nodeName), ClientIP: resolver,
	})
	if err != nil {
		node.stopLogging()
		return nil, err
	}
	node.Start(appCtx)
	node.background.Go(func() { remote.Run(appCtx) })
	started = true
	return node, nil
}

// shutdown ends the proxy once appCtx has ended and the HTTP server has
// drained: every loop stops, the last deliveries are reported and the core
// is told the sessions are gone.
func (n *proxyNode) shutdown(ctx context.Context) error {
	err := n.Stop(ctx)
	if err != nil {
		slog.WarnContext(ctx, "final report to the main server failed; this proxy's sessions expire from the admin views within a minute",
			"component", "proxy", "error", err)
	}
	stopped := make(chan struct{})
	go func() {
		n.background.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	}
	return nil
}

// runProxyNode runs this process as a proxy. It returns when the proxy has
// shut down; a broken environment, or a key that is not a proxy's, exits the
// process.
func runProxyNode() {
	env, err := loadProxyNodeEnv(os.Getenv)
	if err != nil {
		slog.Error("proxy cannot start", "error", err)
		os.Exit(1)
	}
	if len(env.ignored) > 0 {
		slog.Warn("a proxy ignores these variables; the main server supplies its configuration, and an administrator its public URL and group",
			"variables", env.ignored)
	}
	stopDebugListener, err := startBootstrapDebugListener(true)
	if err != nil {
		slog.Error("local profiling configuration", "error", err)
		os.Exit(1)
	}
	defer stopDebugListener()

	tuningCfg, adjustments := tuning.Parse(os.Getenv)
	opts := tcpcongestion.Options{
		Congestion: tuningCfg.TCPCongestion == tuning.TCPCongestionBBR,
		SendBuffer: tuningCfg.TCPSendBuffer,
	}
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()
	opts.Limits = tcpcongestion.ReadLimits(appCtx)
	listen := func(addr string) (net.Listener, error) {
		listener, _, err := tcpcongestion.Listen(appCtx, "tcp", addr, tcpcongestion.ListenerProxy, opts)
		return listener, err //nolint:wrapcheck // startProxyNode names the listen.
	}
	// The port is bound only once the configuration is read, and served
	// only once the proxy is assembled; a signal that arrives while the
	// proxy waits for the core stops it cleanly.
	loadCtx, stopLoadSignals := signal.NotifyContext(appCtx, syscall.SIGTERM, syscall.SIGINT)
	node, err := startProxyNode(loadCtx, appCtx, env, listen)
	interrupted := loadCtx.Err() != nil
	stopLoadSignals()
	switch {
	case err != nil && interrupted:
		slog.Info("proxy stopped before it started serving", "reason", context.Cause(loadCtx))
		return
	case err != nil:
		slog.Error("proxy cannot start", "error", err)
		appCancel()
		os.Exit(1) //nolint:gocritic // exitAfterDefer: nothing was started that a deferred call must stop
	}
	defer node.stopLogging()

	tuning.LogAdjustments(appCtx, adjustments)
	netadmin.LogState(appCtx)
	startStandaloneServer(serverModeProxy, node.remote.Config().Server.Listen, node.Server.Handler(), appCancel, node.shutdown,
		standaloneServerHooks{listener: node.listener}, opts)
}

// urlWithoutUserinfo is raw without any user name or password, for the log.
func urlWithoutUserinfo(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	parsed.User = nil
	return parsed.String()
}
