package corebackend

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxy"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// NodeCore is everything a proxy asks the core: the proxy-only routes and
// its reports. *nodecontrol.Client implements it.
type NodeCore interface {
	nodecontrol.ProxyCore
	nodecontrol.ReportPoster
}

// NodeConfig is a proxy's configuration document, already read once. *nodeconfig.Remote (from nodeconfig.NewProxyRemote) implements it.
type NodeConfig interface {
	proxy.RuntimeConfig
	// Proxy is the proxy section of the last document; its accessors are
	// nil-safe.
	Proxy() *nodecontrol.ProxyConfig
	// StreamTokenKeys is the core's public stream token key set as last read.
	StreamTokenKeys() streamtoken.KeySet
	// KeyRejected reports whether the core refused the proxy's key on the
	// last configuration read.
	KeyRejected() bool
	// NodeName and NodeURL are the row's name and the URL the core reaches
	// the proxy at.
	NodeName() string
	NodeURL() string
}

// NodeOptions is what a proxy is assembled from. Core, Config and
// NodeKey are required.
type NodeOptions struct {
	// Core is the proxy's signed client to the core.
	Core NodeCore
	// Config is the proxy's configuration document, loaded.
	Config NodeConfig
	// NodeKey is the proxy's own node key. It verifies the core's requests
	// to the admin routes, opens the media paths of the proxy's stream
	// tokens, signs probe receipts and unwraps relay permit keys.
	NodeKey string
	// Reports replaces Core as the poster of the proxy's reports; nil is
	// Core. A test passes a poster that records what was sent.
	Reports nodecontrol.ReportPoster
	// Relays replaces the proxy's relay authority; nil is the one that
	// relays under the core's permits (relayAuthority). A test passes its
	// own.
	Relays proxy.RelayAuthority
	// Telemetry observes the media routes and is swept into each report;
	// nil observes nothing.
	Telemetry *streamtelemetry.Registry
	// ClientIP resolves viewers' addresses behind trusted reverse proxies;
	// nil leaves the connection's address.
	ClientIP *clientip.Resolver
	// Now is the clock of the grant cache and the revocation sync; nil is
	// time.Now.
	Now func() time.Time
}

// Node is a proxy: it holds its node key and nothing else, no database, no
// Redis, no shared secret, no event bus and no plugin host. Every seam of
// internal/proxy is filled from the core over the proxy's signed client:
//
//   - stream tokens are verified with the core's public Ed25519 keys and
//     opened with the node key (no HS256 token is accepted);
//   - /stream/v3 requests are decided by self/proxy/authorize, cached;
//   - revocations arrive by self/proxy/sync, which cuts open responses;
//   - sessions and delivery records leave in the proxy's reports;
//   - probe receipts are signed with the node key, artifact misses are
//     reported and download bytes leased over their routes;
//   - relays to transcode nodes are signed under relay permits the core
//     issues per transport or artifact (Relay); no node's key is held.
//
// NewNode only builds it. Start runs its loops, or a test drives
// Revocations.Reconcile and Reporter.Flush itself.
type Node struct {
	Server      *proxy.Server
	Tracker     *nodesessions.Tracker
	Streams     *playback.OpenStreams
	Grants      *Grants
	Revocations *Revocations
	Reporter    *nodecontrol.Reporter

	opts  NodeOptions
	keyID int

	mu     sync.Mutex
	report proxy.CoreCall

	loops sync.WaitGroup
}

// relayAuthority is the authority of a proxy's relays to transcode nodes,
// unless NodeOptions.Relays replaces it: for each relay it asks the core
// (POST self/proxy/relay-permits) which node to relay to and for a permit
// for exactly that transport or artifact on that node, and signs with the
// permit (Relay). The proxy holds no transcode node's key and follows no
// event bus: the core moves a transport and answers where it runs. Relay
// refreshes on the requests themselves and has no loop to run.
func relayAuthority(opts NodeOptions) proxy.RelayAuthority {
	return NewRelay(opts.Core, RelayOptions{
		ProxyID: opts.Config.NodeRowID,
		OwnKey:  func() string { return opts.NodeKey },
	})
}

// NewNode assembles the proxy. It starts nothing.
func NewNode(opts NodeOptions) (*Node, error) {
	if opts.Core == nil || opts.Config == nil {
		return nil, errors.New("corebackend: a proxy needs its client and its configuration")
	}
	keyID, err := nodepool.ParseNodeKey(opts.NodeKey)
	if err != nil {
		return nil, fmt.Errorf("corebackend: a proxy needs its node key: %w", err)
	}
	if opts.Config.Proxy() == nil {
		return nil, errors.New("corebackend: the configuration document has no proxy section; the node key is not a proxy's")
	}
	if opts.Reports == nil {
		opts.Reports = opts.Core
	}
	n := &Node{opts: opts, keyID: keyID}
	cfg := opts.Config
	nodeKey := func() string { return opts.NodeKey }

	n.Tracker = nodesessions.NewReportingTracker(cfg.NodeURL(), cfg.NodeName(), nodepool.NodeTypeProxy)
	n.Streams = playback.NewOpenStreams()
	srv := proxy.NewServer(cfg, n.Tracker)
	n.Server = srv
	srv.SetOpenStreams(n.Streams)
	srv.SetClientIPResolver(opts.ClientIP)
	srv.SetStreamTelemetry(opts.Telemetry)
	// No provider plugin runs beside a proxy, so no ingress token is ever
	// valid: the empty registry strips the ingress headers and
	// refuses a request that forges one.
	srv.SetIngressTokens(netaccess.NewRegistry())

	// The core's requests to the admin routes are signed with this proxy's
	// key and nothing else.
	srv.SetOwnNodeKey(opts.NodeKey)
	srv.SetKeyRejected(cfg.KeyRejected)
	srv.SetCoreStatus(n.coreStatus)

	srv.SetTokenVerifier(streamtoken.NewProxyVerifier(cfg.StreamTokenKeys, cfg.NodeRowID, nodeKey))
	srv.SetReceiptSigner(NewReceipts(cfg.NodeRowID, nodeKey))

	n.Grants = NewGrants(opts.Core, GrantsOptions{CacheMillis: func() int { return cfg.Proxy().GrantCacheMS() }, Now: opts.Now})
	srv.SetGrantAuthorizer(n.Grants)
	n.Revocations = NewRevocations(opts.Core, RevocationsOptions{
		SyncMillis: func() int { return cfg.Proxy().SyncMS() },
		Grants:     n.Grants, Streams: n.Streams, Now: opts.Now,
	})
	srv.SetPlaybackAdmission(n.Revocations)
	// The grant routes refuse what the sync has denied, as the token routes
	// do, without waiting for the core's own (cached) deny lookup.
	n.Grants.SetKillList(n.Revocations)

	srv.SetArtifactMissCallback(NewArtifacts(opts.Core).Report)
	srv.SetDownloadBandwidthManager(NewDownloadBandwidth(opts.Core))

	relays := opts.Relays
	if relays == nil {
		relays = relayAuthority(opts)
	}
	srv.SetRelayAuthority(relays)

	var sweep func() streamtelemetry.Snapshot
	if opts.Telemetry.Enabled() {
		sweep = opts.Telemetry.Sweep
	}
	n.Reporter = nodecontrol.NewReporter(opts.Reports, nil, sweep)
	n.Reporter.SetSessionReports(n.Tracker.ReportSnapshot)
	n.Reporter.SetOnResult(n.noteReport)
	return n, nil
}

// Start runs the proxy's loops until ctx ends: the revocation sync, the
// reports, the tracker's expiry, the capability snapshots and the resource
// sampler. Call Stop after ctx has ended.
func (n *Node) Start(ctx context.Context) {
	n.Tracker.StartRefresh(ctx)
	n.Server.StartCapabilitySnapshots(ctx)
	n.Server.StartMetricsSampler(ctx)
	n.loops.Go(func() { n.Revocations.Run(ctx) })
	n.loops.Go(func() { n.Reporter.Run(ctx) })
}

// Stop ends the proxy after the context given to Start has ended and its
// HTTP server has drained: it waits for the loops, sends what the last
// requests delivered, then drops the sessions and tells the core they are
// gone. It returns the error of a final report the core did not take; the
// core then expires this proxy's records within a minute on its own.
func (n *Node) Stop(ctx context.Context) error {
	stopped := make(chan struct{})
	go func() {
		n.loops.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-ctx.Done():
		return ctx.Err()
	}
	// Two reports: the tracker's cleanup forgets the delivery records no
	// report has carried, so they go out first, with the sessions they
	// belong to; the second lists no session.
	err := n.flush(ctx)
	n.Tracker.Cleanup(ctx)
	return errors.Join(err, n.flush(ctx))
}

func (n *Node) flush(ctx context.Context) error {
	err := n.Reporter.Flush(ctx)
	n.noteReport(err)
	return err
}

// noteReport keeps how the last report fared, for /status.
func (n *Node) noteReport(err error) {
	now := time.Now()
	outcome := "ok"
	switch {
	case err == nil:
	case nodecontrol.Status(err) == http.StatusUnauthorized:
		outcome = "unauthorized"
	default:
		outcome = "error"
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.report.At, n.report.Outcome = now, outcome
	if err == nil {
		n.report.LastOK = now
	}
}

// coreStatus is what /status says about this proxy's dealings with the core.
func (n *Node) coreStatus() proxy.CoreStatus {
	cfg := n.opts.Config
	n.mu.Lock()
	report := n.report
	n.mu.Unlock()
	return proxy.CoreStatus{
		NodeID:          n.keyID,
		KeyRejected:     cfg.KeyRejected(),
		StreamTokenKeys: len(cfg.StreamTokenKeys()),
		GrantCacheMS:    cfg.Proxy().GrantCacheMS(),
		SyncMS:          cfg.Proxy().SyncMS(),
		CachedGrants:    n.Grants.Len(),
		Report:          report,
	}
}
