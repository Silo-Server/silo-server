package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/envutil"
	"github.com/Silo-Server/silo-server/internal/logthrottle"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodedeclare"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// A proxy that serves from the database (DATABASE_URL, REDIS_URL, SECRET_KEY)
// and is started with SILO_PROXY_CONTROL=shadow, SILO_CORE_URL and
// SILO_NODE_KEY (the two variables a transcode node starts from) runs the
// key-based control plane beside the database in shadow (proxy_mode.go picks
// the mode): it declares itself to the core, reads its configuration
// document and compares it with what its database watcher gives it, and sends
// its session reports marked shadow, which the core checks and discards. It
// acts on none of the answers. Nothing it does can stop the proxy starting,
// change what it serves or make its health fail; mismatches and failures are
// counted and logged. See docs/architecture/proxy-nodes.md#shadow-mode.

const (
	// proxyShadowMismatchGrace is how long a field must keep differing
	// before it counts. A settings change reaches the watcher on its event or
	// its 60-second poll and the document on the next read, so a field that
	// differs for less than both together is a change on its way.
	proxyShadowMismatchGrace = 2 * time.Minute
	// proxyShadowWarnInterval spaces the warnings of each kind: the counters
	// carry every occurrence, the log only says that something needs a look.
	proxyShadowWarnInterval = 5 * time.Minute
	// proxyShadowCallTimeout bounds one call to the core.
	proxyShadowCallTimeout = 10 * time.Second
	// proxyShadowStopTimeout bounds how long shutdown waits for the shadow
	// to stop; a call in flight is canceled, so it ends at once.
	proxyShadowStopTimeout = 5 * time.Second
)

// proxyShadowCheckInterval spaces the checks, as a transcode node polls its
// configuration document. A variable so tests can run checks quickly.
var proxyShadowCheckInterval = nodeconfig.RemotePollInterval

// The calls a shadow proxy makes, the call label of proxyShadowCalls.
const (
	shadowCallConfig       = "config"
	shadowCallRegistration = "registration"
	shadowCallReport       = "report"
)

// Outcomes of a call, the outcome label of proxyShadowCalls; see
// proxyShadowOutcome for the rest.
const (
	// shadowOutcomeOK: the core accepted the call.
	shadowOutcomeOK = "ok"
	// shadowOutcomeUnauthorized: the core refused the key (401).
	shadowOutcomeUnauthorized = "unauthorized"
	// shadowOutcomeError: no answer to classify, such as a document that
	// does not decode.
	shadowOutcomeError = "error"
	// shadowOutcomePartial: the core took a shadow report, but answered that
	// a real report with the same content would have lost something.
	shadowOutcomePartial = "partial"
)

// shadowStoppedPanic is ShadowStatus.Stopped after a panic in the shadow.
const shadowStoppedPanic = "panic"

// Fields of proxyShadowMismatches that are not configuration settings.
const (
	// shadowFieldNodeID: the key names another node than the proxy's row.
	shadowFieldNodeID = "node.id"
	// shadowFieldProxy: the document has no proxy section.
	shadowFieldProxy = "proxy"
	// shadowFieldRegistration: the core changed the row to match the
	// proxy's declaration, which the proxy had written to the database.
	shadowFieldRegistration = "registration"
)

var (
	proxyShadowMismatches = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "silo_proxy_shadow_config_mismatches_total",
		Help: "Checks in which a shadow proxy found its configuration document giving a field another value than its database watcher, by field. " +
			"A setting counts only after it has differed for two minutes, longer than a change takes to reach both.",
	}, []string{"field"})
	proxyShadowCalls = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "silo_proxy_shadow_calls_total",
		Help: "Calls a shadow proxy made to the core's node routes, by call (config, registration, report) and outcome " +
			"(ok, partial, unreachable, unauthorized, forbidden, unsupported, conflict, refused, throttled, core_error, error). " +
			"partial is a report a real one with the same content would have lost records of.",
	}, []string{"call", "outcome"})
	proxyShadowPanics = promauto.NewCounter(prometheus.CounterOpts{
		Name: "silo_proxy_shadow_panics_total",
		Help: "Panics in a shadow proxy's control plane. Each stops shadow mode until the proxy restarts; the proxy keeps serving.",
	})
)

// proxyShadowField is one configuration value proxy mode reads, as the
// database watcher's config and a config built from the document hold it.
type proxyShadowField struct {
	name string
	// proxySection is set for a value the document's proxy section carries.
	proxySection bool
	value        func(*config.Config) any
}

// proxyShadowFields are the configuration values proxy mode reads besides its
// row id and the shared secret, which the document never carries: the table
// in docs/architecture/proxy-nodes.md#configuration. The capture level is
// read once at startup from the settings, not through the watcher, and the
// row's name is not the name a database proxy runs under, so neither is
// compared.
var proxyShadowFields = []proxyShadowField{
	{name: "playback.ffmpeg_path", value: func(c *config.Config) any { return c.Playback.FFmpegPath }},
	{name: "playback.transcode_dir", value: func(c *config.Config) any { return c.Playback.TranscodeDir }},
	{name: "server.log_level", value: func(c *config.Config) any { return c.Server.LogLevel }},
	{name: "server.log_format", value: func(c *config.Config) any { return c.Server.LogFormat }},
	{name: "server.log_quiet", value: func(c *config.Config) any { return c.Server.LogQuiet }},
	{name: "clientip.trusted_proxies", proxySection: true, value: func(c *config.Config) any { return c.ClientIP.TrustedProxies }},
	{name: "download.server_bandwidth_bps", proxySection: true, value: func(c *config.Config) any { return c.Download.ServerBandwidthBPS }},
	{name: "download.user_bandwidth_bps", proxySection: true, value: func(c *config.Config) any { return c.Download.UserBandwidthBPS }},
}

// proxyShadowEnv is what shadow mode reads from the environment.
type proxyShadowEnv struct {
	coreURL  string
	coreSPKI string
	nodeKey  string
	// insecureCoreURL reports a plain-HTTP core URL off this host, as for a
	// transcode node.
	insecureCoreURL bool
}

// loadProxyShadowEnv reads SILO_CORE_URL, SILO_NODE_KEY (or its _FILE) and
// SILO_CORE_SPKI_SHA256 as a transcode node does. enabled is false with no
// error when neither of the first two is set. One without the other, or a
// malformed value, is an error. A proxy started in shadow mode needs both
// (startProxyShadow); in the other modes nothing reads them here.
func loadProxyShadowEnv(getenv func(string) string) (env proxyShadowEnv, enabled bool, err error) {
	env.coreURL = strings.TrimSpace(getenv(transcodenode.EnvCoreURL))
	keySet := strings.TrimSpace(getenv(transcodenode.EnvNodeKey)) != "" ||
		strings.TrimSpace(getenv(transcodenode.EnvNodeKey+envutil.SecretFileSuffix)) != ""
	switch {
	case env.coreURL == "" && !keySet:
		return proxyShadowEnv{}, false, nil
	case env.coreURL == "":
		return proxyShadowEnv{}, false, fmt.Errorf("%s is set but %s is not; shadow mode needs both", transcodenode.EnvNodeKey, transcodenode.EnvCoreURL)
	case !keySet:
		return proxyShadowEnv{}, false, fmt.Errorf("%s is set but %s is not; shadow mode needs both", transcodenode.EnvCoreURL, transcodenode.EnvNodeKey)
	}
	parsed, ok := transcodenode.ParseCoreURL(env.coreURL)
	if !ok {
		return proxyShadowEnv{}, false, fmt.Errorf("%s must be an absolute http or https URL", transcodenode.EnvCoreURL)
	}
	if env.nodeKey, err = transcodeNodeKey(getenv); err != nil {
		return proxyShadowEnv{}, false, err
	}
	env.coreSPKI = strings.TrimSpace(getenv(transcodenode.EnvCoreSPKI))
	env.insecureCoreURL = parsed.Scheme == "http" && env.coreSPKI == "" && !loopbackHost(parsed.Hostname())
	return env, true, nil
}

// proxyShadowConfig is what the shadow compares the document with: the
// proxy's database watcher. *nodeconfig.Watcher implements it.
type proxyShadowConfig interface {
	Config() *config.Config
	NodeRowID() (int, bool)
}

// proxyShadowSessions gives what a report carries: the sessions and their
// delivery records, read together. *nodesessions.Tracker implements it with
// or without Redis; the reporter acknowledges what an accepted report
// carried (nodesessions.SessionReport.Acknowledge).
type proxyShadowSessions interface {
	ReportSnapshot() *nodesessions.SessionReport
}

// startProxyShadow starts shadow mode for a proxy started with
// SILO_PROXY_CONTROL=shadow and wires its state into srv's health and status.
// The environment must name the core and the key: without them, or with a
// value that cannot be used, it returns an error and the proxy does not
// start, because the operator asked for a control plane that could not run.
// Once started nothing the shadow does can fail the proxy. It never blocks.
// stop ends it, waiting a bounded time; call it before the tracker's cleanup.
func startProxyShadow(ctx context.Context, getenv func(string) string, watcher proxyShadowConfig, tracker proxyShadowSessions,
	telemetry *streamtelemetry.Registry, srv *proxy.Server,
) (stop func(), err error) {
	shadow, env, err := proxyShadowFromEnv(getenv, watcher, tracker, telemetry)
	if err != nil {
		return nil, err
	}
	if shadow == nil {
		return nil, fmt.Errorf("%s and %s are required", transcodenode.EnvCoreURL, transcodenode.EnvNodeKey)
	}
	coreURL := urlWithoutUserinfo(shadow.client.CoreURL())
	if env.insecureCoreURL {
		slog.WarnContext(ctx, "shadow mode reaches the main server over plain HTTP: its reports carry viewers' addresses and user agents, "+
			"so the network between them must be trusted, or the URL must use HTTPS", "component", "proxyshadow", "core_url", coreURL)
	}
	srv.SetControlStatus(shadow.controlStatus)
	slog.InfoContext(ctx, "shadow mode: this proxy serves from the database and also runs the key-based control plane, acting on none of its answers",
		"component", "proxyshadow", "core_url", coreURL, "node_id", shadow.client.NodeID())
	return shadow.start(ctx), nil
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

// proxyShadowFromEnv builds the shadow the environment describes, or nil when
// it names neither the core nor the key.
func proxyShadowFromEnv(getenv func(string) string, watcher proxyShadowConfig, tracker proxyShadowSessions,
	telemetry *streamtelemetry.Registry,
) (*proxyShadow, proxyShadowEnv, error) {
	env, enabled, err := loadProxyShadowEnv(getenv)
	if err != nil || !enabled {
		return nil, env, err
	}
	declaration, err := nodedeclare.FromEnv(nodepool.NodeTypeProxy, getenv)
	if err != nil {
		return nil, env, err
	}
	client, err := nodecontrol.NewClient(env.coreURL, env.nodeKey)
	if err != nil {
		return nil, env, err
	}
	if err := client.PinCoreKey(env.coreSPKI); err != nil {
		return nil, env, err
	}
	var telemetrySnapshot func() streamtelemetry.Snapshot
	if telemetry.Enabled() {
		// Read-only: the proxy's own publisher keeps sweeping.
		telemetrySnapshot = telemetry.Snapshot
	}
	return newProxyShadow(client, watcher, tracker, telemetrySnapshot, nodecontrol.RegistrationFrom(declaration), normalizeLoadedConfig), env, nil
}

// proxyShadow runs a proxy's key-based control plane beside its database.
type proxyShadow struct {
	client       *nodecontrol.Client
	watcher      proxyShadowConfig
	normalizers  []func(*config.Config)
	registration nodecontrol.Registration
	reporter     *nodecontrol.Reporter
	now          func() time.Time
	warnings     *logthrottle.Throttle[string]

	// Owned by the check loop.
	etag   string
	doc    *nodecontrol.NodeConfig
	docCfg *config.Config
	// differing is when each field the last checks found differing first
	// did.
	differing        map[string]time.Time
	nextRegistration time.Time

	// cancel stops the whole shadow; set by start.
	cancel context.CancelFunc
	// reportRun is the reporter's current run, nil before the first. The
	// check loop starts and stops runs; the report poster stops the current
	// one when the key no longer names this proxy's row.
	reportRun atomic.Pointer[shadowReportRun]
	// panicLogged makes a panic log once.
	panicLogged sync.Once

	mu     sync.Mutex
	status proxy.ShadowStatus
}

// shadowReportRun is one run of the reporter, under a context of its own, so
// the identity gate can stop it and a later check start another.
type shadowReportRun struct {
	ctx    context.Context //nolint:containedctx // the run's own lifetime, which the poster checks
	cancel context.CancelFunc
	done   chan struct{}
}

func newProxyShadow(client *nodecontrol.Client, watcher proxyShadowConfig, sessions proxyShadowSessions,
	telemetry func() streamtelemetry.Snapshot, registration nodecontrol.Registration, normalizers ...func(*config.Config),
) *proxyShadow {
	p := &proxyShadow{
		client: client, watcher: watcher, normalizers: normalizers, registration: registration,
		now: time.Now, warnings: logthrottle.New[string](proxyShadowWarnInterval),
		differing: make(map[string]time.Time),
	}
	p.status.NodeID = client.NodeID()
	p.reporter = nodecontrol.NewReporter(shadowReportPoster{p}, nil, telemetry)
	// As a proxy without Redis would report: the reporter acknowledges what
	// a report the core accepted carried, a shadow one included, so a
	// delivery record is sent once per write and an ended session is not
	// listed once its last record went out. A report the gate held back
	// is not accepted, so it acknowledges nothing.
	p.reporter.SetSessionReports(sessions.ReportSnapshot)
	p.reporter.SetShadow(true)
	// The client's 401 hook stays unset: nothing here may mark the proxy
	// unhealthy (proxy.Server.SetKeyRejected), since it does not depend on
	// these calls.
	return p
}

// start runs the checks and, while the key names this proxy's row, the
// reports, until ctx ends or stop is called. A panic in either stops the
// shadow and never reaches the proxy.
func (p *proxyShadow) start(ctx context.Context) (stop func()) {
	ctx, p.cancel = context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer p.stopReports(true)
		defer func() { p.stopAfterPanic(ctx, "checks", recover()) }()
		p.run(ctx)
	}()
	return func() {
		p.cancel()
		select {
		case <-done:
		case <-time.After(proxyShadowStopTimeout):
			slog.WarnContext(ctx, "shadow mode did not stop in time; shutting down without it", "component", "proxyshadow")
		}
	}
}

func (p *proxyShadow) run(ctx context.Context) {
	ticker := time.NewTicker(proxyShadowCheckInterval)
	defer ticker.Stop()
	for {
		if p.check(ctx) {
			p.startReports(ctx)
		} else {
			p.stopReports(false)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// startReports starts a reporter run unless one is running. A run the gate
// stopped is waited for first, so two runs never share the reporter. Only the
// check loop calls it.
func (p *proxyShadow) startReports(ctx context.Context) {
	if previous := p.reportRun.Load(); previous != nil {
		if previous.ctx.Err() == nil {
			return
		}
		<-previous.done
	}
	runCtx, cancel := context.WithCancel(ctx)
	run := &shadowReportRun{ctx: runCtx, cancel: cancel, done: make(chan struct{})}
	p.reportRun.Store(run)
	p.setReporting(true)
	go func() {
		defer close(run.done)
		defer p.setReporting(false)
		defer func() { p.stopAfterPanic(ctx, "reports", recover()) }()
		p.reporter.Run(runCtx)
	}()
}

// stopReports stops the current reporter run, and with wait waits for it to
// end; a report in flight is canceled, so that is at once.
func (p *proxyShadow) stopReports(wait bool) {
	run := p.reportRun.Load()
	if run == nil {
		return
	}
	run.cancel()
	if wait {
		<-run.done
	}
}

func (p *proxyShadow) setReporting(reporting bool) {
	p.mu.Lock()
	p.status.Reporting = reporting
	p.mu.Unlock()
}

// stopAfterPanic stops the shadow after a panic in one of its goroutines,
// recovered by the deferred call that passes it: it is counted, logged once
// with its stack, and shown in status. The proxy keeps serving from the
// database. A nil recovered is no panic.
func (p *proxyShadow) stopAfterPanic(ctx context.Context, where string, recovered any) {
	if recovered == nil {
		return
	}
	proxyShadowPanics.Inc()
	p.mu.Lock()
	p.status.Stopped = shadowStoppedPanic
	p.mu.Unlock()
	p.panicLogged.Do(func() {
		slog.ErrorContext(ctx, "shadow mode stopped after a panic; this proxy keeps serving from the database, and shadow mode stays off until it restarts",
			"component", "proxyshadow", "in", where, "panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
	})
	p.cancel()
}

// shadowReportPoster sends the reporter's reports as shadow reports, and
// only while the key names this proxy's row: when it does not, it stops the
// reporter's run without sending. The check loop starts a new run once the
// key and the row agree again.
type shadowReportPoster struct{ p *proxyShadow }

func (g shadowReportPoster) PostReport(ctx context.Context, body []byte) error {
	p := g.p
	run := p.reportRun.Load()
	if !p.identityHolds() {
		if run != nil {
			run.cancel()
		}
		return context.Canceled
	}
	result, err := p.client.PostShadowReport(ctx, body)
	if run == nil || run.ctx.Err() == nil {
		p.recordReport(ctx, result, err)
	}
	return err
}

// recordReport counts a report and keeps its outcome, and what a real report
// would have lost, for /status. A report the core took but that would have
// lost records is partial.
func (p *proxyShadow) recordReport(ctx context.Context, result nodecontrol.ShadowReportResult, err error) {
	if err != nil || !result.Lost() {
		p.record(shadowCallReport, err)
		p.mu.Lock()
		if err == nil {
			p.status.ReportLoss = nil
		}
		p.mu.Unlock()
		return
	}
	p.recordOutcome(shadowCallReport, shadowOutcomePartial, true)
	p.mu.Lock()
	p.status.ReportLoss = &proxy.ShadowReportLoss{Truncated: result.Truncated,
		UnlistedDeliveries: result.UnlistedDeliveries, OverBudgetDeliveries: result.OverBudgetDeliveries}
	p.mu.Unlock()
	if p.warnings.Allow("report:" + shadowOutcomePartial) {
		slog.WarnContext(ctx, "the core answered that a real report from this proxy would have lost records: it was truncated, or delivery records would have been dropped",
			"component", "proxyshadow", "truncated", result.Truncated, "unlisted_deliveries", result.UnlistedDeliveries,
			"over_budget_deliveries", result.OverBudgetDeliveries)
	}
}

// check runs one round: the identity check, the configuration read and
// comparison, and the declaration when it is due. It reports whether the key
// belongs to this proxy's row, which reports wait for.
func (p *proxyShadow) check(ctx context.Context) bool {
	if !p.identityMatches(ctx) {
		return false
	}
	p.checkConfig(ctx)
	if !p.now().Before(p.nextRegistration) {
		p.register(ctx)
	}
	return true
}

// identityMatches reports whether the key names the row the database watcher
// resolved this proxy to. Until it does the shadow sends nothing that writes:
// a key copied from another node must not declare or report as that node.
func (p *proxyShadow) identityMatches(ctx context.Context) bool {
	if p.identityHolds() {
		return true
	}
	row, known := p.watcher.NodeRowID()
	if !known {
		if p.warnings.Allow("no_row") {
			slog.WarnContext(ctx, "shadow mode waits for this proxy's row: the database has none for its URL or name yet", "component", "proxyshadow")
		}
		return false
	}
	proxyShadowMismatches.WithLabelValues(shadowFieldNodeID).Inc()
	if p.warnings.Allow("node_id") {
		slog.WarnContext(ctx, "shadow mode sends nothing: the node key belongs to another node than this proxy's row; issue this proxy a key of its own",
			"component", "proxyshadow", "key_node_id", p.client.NodeID(), "row_id", row)
	}
	return false
}

// checkConfig reads the document, sending the last revision so an unchanged
// one costs a 304, and compares it with the watcher's config. The comparison
// runs on every read, since the watcher can change while the document does
// not.
func (p *proxyShadow) checkConfig(ctx context.Context) {
	callCtx, cancel := context.WithTimeout(ctx, proxyShadowCallTimeout)
	doc, notModified, err := p.client.FetchConfig(callCtx, p.etag)
	cancel()
	if ctx.Err() != nil {
		return
	}
	p.record(shadowCallConfig, err)
	if err != nil {
		p.warnCall(ctx, shadowCallConfig, err)
		return
	}
	if !notModified {
		cfg, buildErr := p.build(doc)
		if buildErr != nil {
			if p.warnings.Allow("config_build") {
				slog.WarnContext(ctx, "shadow mode cannot build a configuration from the core's document", "component", "proxyshadow", "error", buildErr)
			}
			return
		}
		p.doc, p.docCfg, p.etag = doc, cfg, `"`+doc.Revision+`"`
	}
	if p.doc == nil {
		return
	}
	p.compare(ctx)
}

// build is the config a key-based proxy would run with: the defaults, then
// the document, then the normalizers the watcher applies, as
// nodeconfig.Remote builds a transcode node's.
func (p *proxyShadow) build(doc *nodecontrol.NodeConfig) (*config.Config, error) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		return nil, err
	}
	doc.ApplyTo(cfg)
	for _, normalize := range p.normalizers {
		normalize(cfg)
	}
	return cfg, nil
}

// compare counts each field that has differed between the document and the
// watcher for proxyShadowMismatchGrace or longer, once per check.
func (p *proxyShadow) compare(ctx context.Context) {
	watcherCfg := p.watcher.Config()
	if watcherCfg == nil {
		return
	}
	now := p.now()
	differs := make(map[string]bool)
	for _, field := range proxyShadowFields {
		switch {
		case field.proxySection && p.doc.Proxy == nil:
			differs[shadowFieldProxy] = true
		case field.value(p.docCfg) != field.value(watcherCfg):
			differs[field.name] = true
		}
	}
	var confirmed []string
	for field := range p.differing {
		if !differs[field] {
			delete(p.differing, field)
		}
	}
	for field := range differs {
		first, seen := p.differing[field]
		if !seen {
			p.differing[field] = now
			continue
		}
		if now.Sub(first) >= proxyShadowMismatchGrace {
			confirmed = append(confirmed, field)
		}
	}
	slices.Sort(confirmed)
	for _, field := range confirmed {
		proxyShadowMismatches.WithLabelValues(field).Inc()
		// The field's name only: the shadow never logs a value.
		if p.warnings.Allow("mismatch:" + field) {
			slog.WarnContext(ctx, "the core's configuration document gives this proxy another value than its database for a field",
				"component", "proxyshadow", "field", field, "differing_since", p.differing[field])
		}
	}
	p.mu.Lock()
	p.status.ConfigMatch = len(differs) == 0
	p.status.ConfigMismatches = confirmed
	p.mu.Unlock()
}

// register sends the declaration the proxy wrote to the database at
// startup, so the core's copy of the route is exercised with the same values:
// it changes nothing unless the row drifted from the declaration. It is sent
// again every nodeconfig.DeclarationRefreshInterval, as a transcode node's
// is, and retried at the next check after a failure.
func (p *proxyShadow) register(ctx context.Context) {
	callCtx, cancel := context.WithTimeout(ctx, proxyShadowCallTimeout)
	result, err := p.client.Register(callCtx, p.registration)
	cancel()
	if ctx.Err() != nil {
		return
	}
	p.record(shadowCallRegistration, err)
	if err != nil {
		p.nextRegistration = p.now().Add(proxyShadowCheckInterval)
		p.warnCall(ctx, shadowCallRegistration, err)
		return
	}
	p.nextRegistration = p.now().Add(nodeconfig.DeclarationRefreshInterval)
	if result.Changed {
		proxyShadowMismatches.WithLabelValues(shadowFieldRegistration).Inc()
		if p.warnings.Allow("mismatch:" + shadowFieldRegistration) {
			slog.WarnContext(ctx, "the core put this proxy's row back in line with its declaration; the database copy had drifted from it",
				"component", "proxyshadow", "field", shadowFieldRegistration)
		}
	}
}

// identityHolds reports whether the key names the row the database watcher
// resolved this proxy to. It takes no I/O, so the poster asks it before
// every report.
func (p *proxyShadow) identityHolds() bool {
	row, known := p.watcher.NodeRowID()
	return known && row == p.client.NodeID()
}

// record counts a call and keeps its outcome for /status.
func (p *proxyShadow) record(call string, err error) {
	p.recordOutcome(call, proxyShadowOutcome(err), err == nil)
}

// recordOutcome counts a call with outcome and keeps it for /status; ok
// marks a call the core accepted.
func (p *proxyShadow) recordOutcome(call, outcome string, ok bool) {
	proxyShadowCalls.WithLabelValues(call, outcome).Inc()
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	var state *proxy.ShadowCall
	switch call {
	case shadowCallConfig:
		state = &p.status.Config
	case shadowCallRegistration:
		state = &p.status.Registration
	default:
		state = &p.status.Report
	}
	state.At, state.Outcome = now, outcome
	if ok {
		state.LastOK = now
	}
}

// warnCall logs a failed call, at most once per proxyShadowWarnInterval for
// each call and outcome. Reports are logged by the reporter.
func (p *proxyShadow) warnCall(ctx context.Context, call string, err error) {
	outcome := proxyShadowOutcome(err)
	if !p.warnings.Allow(call + ":" + outcome) {
		return
	}
	if outcome == shadowOutcomeUnauthorized {
		slog.WarnContext(ctx, "shadow mode: the core refuses this proxy's node key (a replaced key, a deleted row, or a clock more than 30 seconds off); "+
			"this proxy keeps serving from the database and stays healthy", "component", "proxyshadow", "call", call, "error", err)
		return
	}
	slog.WarnContext(ctx, "shadow mode: a call to the core failed; this proxy keeps serving from the database",
		"component", "proxyshadow", "call", call, "outcome", outcome, "error", err)
}

// controlStatus is the shadow's state for the proxy's health and /status.
func (p *proxyShadow) controlStatus() proxy.ControlStatus {
	p.mu.Lock()
	status := p.status
	p.mu.Unlock()
	status.ConfigMismatches = slices.Clone(status.ConfigMismatches)
	if status.ReportLoss != nil {
		loss := *status.ReportLoss
		status.ReportLoss = &loss
	}
	return proxy.ControlStatus{Control: proxy.ControlShadow, Shadow: &status}
}

// proxyShadowOutcome names how a call fared, for the counters and /status.
func proxyShadowOutcome(err error) string {
	if err == nil {
		return shadowOutcomeOK
	}
	if _, refused := errors.AsType[*nodecontrol.RegistrationError](err); refused {
		return "refused"
	}
	status := nodecontrol.Status(err)
	switch {
	case status == 0:
		if _, network := errors.AsType[*url.Error](err); network {
			return "unreachable"
		}
		return shadowOutcomeError
	case status == http.StatusUnauthorized:
		return shadowOutcomeUnauthorized
	case status == http.StatusForbidden:
		return "forbidden"
	case status == http.StatusNotFound, status == http.StatusMethodNotAllowed, status == http.StatusNotImplemented:
		return "unsupported"
	case status == http.StatusConflict:
		return "conflict"
	case status == http.StatusTooManyRequests:
		return "throttled"
	case status >= http.StatusInternalServerError:
		return "core_error"
	default:
		return "refused"
	}
}
