package nodeconfig

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// RemotePollInterval is how often a transcode node asks the core whether its
// configuration changed. Server-wide settings reach a node within one poll;
// the core pushes changes to the node's own row at once through
// /admin/reload-config.
const RemotePollInterval = 30 * time.Second

// The server modes of the configs Remote builds: a transcode node's
// (NewRemote) and a proxy's (NewProxyRemote).
const (
	transcodeMode = "transcode"
	proxyMode     = "proxy"
)

// rejectedPollLogInterval spaces the poll warning while the core refuses the
// node's key. The change into and out of that state is logged at once; the
// polls in between fail the same way.
const rejectedPollLogInterval = 10 * time.Minute

// Startup backoff while the core does not answer.
const (
	remoteInitialBackoff = time.Second
	remoteMaxBackoff     = 30 * time.Second
)

// ConfigFetcher reads a node's configuration document from the core.
// *nodecontrol.Client implements it.
type ConfigFetcher interface {
	FetchConfig(ctx context.Context, etag string) (doc *nodecontrol.NodeConfig, notModified bool, err error)
}

// Remote is a node's configuration, read from the core rather than from the
// database: the counterpart of Watcher for a node that holds no database,
// Redis or secret, which is every transcode node (NewRemote) and a proxy that
// works from its node key alone (NewProxyRemote). It polls every
// RemotePollInterval with If-None-Match, and at once on ForceReload or
// RequestReload.
//
// The *config.Config it returns changes only when the configuration a node
// runs with does. Handlers refuse work when the pointer changes under them, so
// a document whose only change is the drain request or the node's name or URL
// keeps the pointer; a failed read keeps everything.
type Remote struct {
	fetcher ConfigFetcher
	// mode is the server mode of every config Remote builds.
	mode string
	// listen is the node's own listen address (from PORT), which the core
	// does not know.
	listen string

	// fetchMu makes one read atomic from the request through the swap and its
	// callbacks, so a slow read cannot put an older document back over a newer
	// one.
	fetchMu sync.Mutex

	mu          sync.RWMutex
	cfg         *config.Config
	doc         *nodecontrol.NodeConfig
	normalizers []func(*config.Config)
	// declared is what the node declares from its environment; see
	// SetDeclared. Set before Load and read-only after.
	declared nodecontrol.Registration
	onChange []func(old, updated *config.Config)
	onDrain  []func(requested bool)
	onProxy  []func()

	reloadCh chan struct{}

	// keyRejected is set when the core answered a read with 401 and cleared
	// by the next read it answers: the node's key was rotated or the node
	// deleted, so every call the node makes fails until it restarts with a
	// new key. The node reports itself unhealthy meanwhile, which takes it
	// out of placement.
	keyRejected atomic.Bool
	// rejectedReadAt is when a read last got 401, or ReportUnauthorized last
	// asked for one while the key was rejected, in Unix nanoseconds. It paces
	// ReportUnauthorized while the key stays rejected.
	rejectedReadAt atomic.Int64
	// rejectedPollWarnedAt spaces Run's warning about a poll the core
	// refused; only Run touches it.
	rejectedPollWarnedAt time.Time
}

// NewRemote returns a transcode node's Remote, which reads through fetcher.
// Call Load before using it and Run to keep it current.
func NewRemote(fetcher ConfigFetcher, listen string) *Remote {
	return &Remote{fetcher: fetcher, mode: transcodeMode, listen: listen, reloadCh: make(chan struct{}, 1)}
}

// NewProxyRemote is NewRemote for a proxy that works from its node key
// alone: the configs it builds are a proxy's. The document it reads must
// carry a proxy section, which only a proxy's row gets; Proxy reports it.
func NewProxyRemote(fetcher ConfigFetcher, listen string) *Remote {
	remote := NewRemote(fetcher, listen)
	remote.mode = proxyMode
	return remote
}

// OnLoad registers a normalization applied to every config Remote builds.
// Register before Load.
func (r *Remote) OnLoad(fn func(*config.Config)) {
	r.normalizers = append(r.normalizers, fn)
}

// OnChange registers fn to run after the config changes.
func (r *Remote) OnChange(fn func(old, updated *config.Config)) {
	r.mu.Lock()
	r.onChange = append(r.onChange, fn)
	r.mu.Unlock()
}

// OnNodeDrainChange registers fn to run whenever a read finds a different
// drain request. fn must not block.
func (r *Remote) OnNodeDrainChange(fn func(requested bool)) {
	r.mu.Lock()
	r.onDrain = append(r.onDrain, fn)
	r.mu.Unlock()
}

// OnProxyChange registers fn to run after a read finds a different proxy
// section: the stream token key set, the grant cache time or the sync
// interval, none of which is part of the Config, so OnChange says nothing
// about them, or a value OnChange also reports. fn must not block.
func (r *Remote) OnProxyChange(fn func()) {
	r.mu.Lock()
	r.onProxy = append(r.onProxy, fn)
	r.mu.Unlock()
}

// Load reads the configuration, retrying with backoff from one second up to
// thirty, until a read succeeds or ctx ends. Each failure is logged.
func (r *Remote) Load(ctx context.Context) error {
	backoff := remoteInitialBackoff
	for attempt := 1; ; attempt++ {
		err := r.refresh(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.WarnContext(ctx, "cannot read this node's configuration from the core; retrying",
			"component", "nodeconfig", "attempt", attempt, "retry_in", backoff, "error", err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff = min(2*backoff, remoteMaxBackoff)
	}
}

// Run polls every RemotePollInterval, and at once on RequestReload, until ctx
// ends. A failed poll keeps the last configuration. A rejected key is retried
// on the same cadence, so a node that a replica refused only until it loaded
// the key recovers within a poll.
func (r *Remote) Run(ctx context.Context) {
	ticker := time.NewTicker(RemotePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.reloadCh:
		}
		if err := r.refresh(ctx); err != nil && ctx.Err() == nil {
			r.warnPollFailed(ctx, err)
		}
	}
}

// ForceReload reads the configuration now and reports whether that worked.
// /admin/reload-config and /admin/force-reload call it.
func (r *Remote) ForceReload(ctx context.Context) error {
	return r.refresh(ctx)
}

// warnPollFailed logs a failed poll. A refused key is logged when it starts
// and ends (see refresh), and the polls between only every
// rejectedPollLogInterval: every one fails the same way until the node
// restarts with a new key.
func (r *Remote) warnPollFailed(ctx context.Context, err error) {
	if nodecontrol.Status(err) == http.StatusUnauthorized {
		now := time.Now()
		if now.Sub(r.rejectedPollWarnedAt) < rejectedPollLogInterval {
			return
		}
		r.rejectedPollWarnedAt = now
		slog.WarnContext(ctx, "node configuration poll failed; the core still refuses this node's signed requests "+
			"(a replaced key or deleted node, or a clock more than 30 seconds off)",
			"component", "nodeconfig", "error", err)
		return
	}
	slog.WarnContext(ctx, "node configuration poll failed; keeping the last configuration",
		"component", "nodeconfig", "error", err)
}

// RequestReload asks Run to read the configuration soon, without waiting.
func (r *Remote) RequestReload() {
	select {
	case r.reloadCh <- struct{}{}:
	default:
	}
}

// ReportUnauthorized is told that the core answered another call (a report,
// a log batch, a resolve) with 401. While the key is accepted it asks for a
// configuration read at once, so a rotated or deleted key shows in health
// promptly. While the key stays rejected every call the node makes gets 401,
// so it asks for a read at most once per RemotePollInterval after the last
// refused one, which Run's own poll already covers.
func (r *Remote) ReportUnauthorized() {
	if r.keyRejected.Load() {
		last, now := r.rejectedReadAt.Load(), time.Now().UnixNano()
		if now-last < int64(RemotePollInterval) || !r.rejectedReadAt.CompareAndSwap(last, now) {
			return
		}
	}
	r.RequestReload()
}

// refresh reads the document, sending the current revision so an unchanged
// one costs a 304, and applies a new one.
func (r *Remote) refresh(ctx context.Context) error {
	r.fetchMu.Lock()
	defer r.fetchMu.Unlock()
	etag := ""
	if doc := r.document(); doc != nil {
		etag = `"` + doc.Revision + `"`
	}
	doc, notModified, err := r.fetcher.FetchConfig(ctx, etag)
	if err != nil {
		if nodecontrol.Status(err) != http.StatusUnauthorized {
			return err
		}
		r.rejectedReadAt.Store(time.Now().UnixNano())
		if !r.keyRejected.Swap(true) {
			slog.ErrorContext(ctx, "the core refuses this node's signed requests; reporting unhealthy until it accepts them. "+
				"Either the key was replaced or the node deleted (restart with the current SILO_NODE_KEY), "+
				"or this host's clock differs from the server's by more than 30 seconds (fix its time sync)",
				"component", "nodeconfig")
		}
		return err
	}
	if r.keyRejected.Swap(false) {
		slog.InfoContext(ctx, "the core accepts this node's key again", "component", "nodeconfig")
	}
	if notModified {
		if etag == "" {
			return errors.New("core answered 304 to a read without a revision")
		}
		return nil
	}
	return r.apply(doc)
}

// KeyRejected reports whether the core refused the node's key on the last
// configuration read: 401, after a key rotation or the node's deletion, or
// when this host's clock is more than 30 seconds off the core's.
func (r *Remote) KeyRejected() bool {
	return r.keyRejected.Load()
}

func (r *Remote) apply(doc *nodecontrol.NodeConfig) error {
	if doc == nil {
		return errors.New("empty node configuration")
	}
	cfg, err := r.build(doc)
	if err != nil {
		return err
	}
	r.mu.Lock()
	old, oldDoc := r.cfg, r.doc
	changed := old == nil || !reflect.DeepEqual(*old, *cfg)
	if changed {
		r.cfg = cfg
	}
	r.doc = doc
	onChange := slices.Clone(r.onChange)
	onDrain := slices.Clone(r.onDrain)
	onProxy := slices.Clone(r.onProxy)
	r.mu.Unlock()

	if changed && old != nil {
		for _, fn := range onChange {
			fn(old, cfg)
		}
	}
	if oldDoc != nil && oldDoc.DrainRequested != doc.DrainRequested {
		for _, fn := range onDrain {
			fn(doc.DrainRequested)
		}
	}
	if oldDoc != nil && len(onProxy) > 0 && !reflect.DeepEqual(oldDoc.Proxy, doc.Proxy) {
		for _, fn := range onProxy {
			fn()
		}
	}
	return nil
}

// build turns a document into the config the node runs with: the defaults
// for everything the document does not carry, then the document, then the
// normalizers.
func (r *Remote) build(doc *nodecontrol.NodeConfig) (*config.Config, error) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		return nil, fmt.Errorf("default config: %w", err)
	}
	cfg.Server.Mode = r.mode
	if r.listen != "" {
		cfg.Server.Listen = r.listen
	}
	doc.ApplyTo(cfg)
	r.applyDeclared(cfg)
	for _, normalize := range r.normalizers {
		normalize(cfg)
	}
	return cfg, nil
}

func (r *Remote) document() *nodecontrol.NodeConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.doc
}

// Config returns the current config; nil before Load succeeds.
func (r *Remote) Config() *config.Config {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cfg
}

// NodeRowID returns the node's stream_nodes id.
func (r *Remote) NodeRowID() (int, bool) {
	doc := r.document()
	if doc == nil || doc.Node.ID <= 0 {
		return 0, false
	}
	return doc.Node.ID, true
}

// NodeName returns the node's registered name.
func (r *Remote) NodeName() string {
	if doc := r.document(); doc != nil {
		return doc.Node.Name
	}
	return ""
}

// NodeURL returns the node's registered URL: the address the core reaches
// it at.
func (r *Remote) NodeURL() string {
	if doc := r.document(); doc != nil {
		return doc.Node.URL
	}
	return ""
}

// NodeDrainRequested reports whether an administrator asked the node to
// drain, as of the last read.
func (r *Remote) NodeDrainRequested() bool {
	doc := r.document()
	return doc != nil && doc.DrainRequested
}

// CaptureLevel is the lowest log level the node ships to the core, as of the
// last read. A node reads it once at startup, as other servers read
// opslog.capture_level.
func (r *Remote) CaptureLevel() string {
	if doc := r.document(); doc != nil {
		return doc.Logging.CaptureLevel
	}
	return ""
}

// Proxy is the proxy section of the document as of the last read; nil before
// the first read and for a transcode node. Its accessors are nil-safe, so a
// proxy reads its grant cache time and sync interval through them directly.
func (r *Remote) Proxy() *nodecontrol.ProxyConfig {
	if doc := r.document(); doc != nil {
		return doc.Proxy
	}
	return nil
}

// StreamTokenKeys is the core's public Ed25519 stream token key set as of
// the last read, nil when the document carries none. It is read per call, so
// a verifier built over it (streamtoken.NewProxyVerifier) follows a rotation
// with the next poll, without a config change: the keys are not part of the
// Config.
func (r *Remote) StreamTokenKeys() streamtoken.KeySet {
	return r.Proxy().TokenKeys()
}

// SourceAccess is how the node reads its job sources: the mode it declares
// (SILO_NODE_SOURCE_ACCESS) when it declares one, otherwise the document's as
// of the last read: nodesource.ModeCore through the core, otherwise
// nodesource.ModeLocal. It is not part of the Config, so a change alone keeps
// the Config pointer and refuses no work.
func (r *Remote) SourceAccess() string {
	return r.sourceAccess(r.document())
}

func (r *Remote) sourceAccess(doc *nodecontrol.NodeConfig) string {
	if declared := r.declared.SourceAccess; declared != nil {
		if *declared == nodesource.ModeCore {
			return nodesource.ModeCore
		}
		return nodesource.ModeLocal
	}
	if doc != nil && doc.SourceAccess == nodesource.ModeCore {
		return nodesource.ModeCore
	}
	return nodesource.ModeLocal
}

// Access is SourceAccess and, with local access, the document's path
// mappings, both from one read of the document, so a reload between them
// cannot pair one version's mode with another's mappings. The source opener
// reads it at each open, so a change applies to jobs started after it while
// running jobs keep theirs.
func (r *Remote) Access() nodesource.Access {
	doc := r.document()
	access := nodesource.Access{Mode: r.sourceAccess(doc)}
	if access.Mode == nodesource.ModeLocal && doc != nil {
		access.PathMappings = doc.PathMappings
	}
	return access
}
