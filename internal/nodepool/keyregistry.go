package nodepool

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/secret"
)

const (
	// keyRegistryRefreshInterval recovers from a missed node_pool_changed
	// event: a deleted node or a rotated key is gone within this long anyway.
	keyRegistryRefreshInterval = 60 * time.Second
	// keyRegistryMissInterval bounds how often a lookup for an unknown node
	// (or a keyless one) may reload the registry, so a stream of requests for
	// a node that does not exist cannot turn into a stream of queries.
	keyRegistryMissInterval = time.Second
	// keyRegistryOwnKeyInterval bounds how often a proxy checking a request
	// against its own key may reload the registry (ReloadProxyKey). Those
	// requests are not authenticated, and the bound is kept apart from the
	// miss interval so that they cannot use up the reloads a relay's lookup
	// of a new transcode node waits for.
	keyRegistryOwnKeyInterval = time.Second
	// keyRegistryRefreshTimeout bounds one reload.
	keyRegistryRefreshTimeout = 10 * time.Second
)

// KeyRegistry holds the credential of every stream node, enabled or not, by
// node id and by canonical URL: the decrypted key of each node that has one,
// transcode node or proxy, a "no key" marker for each that does not, and each
// node's type. The placement pools are no substitute: they hold only enabled
// nodes, and a disabled node keeps serving the streams it already has.
//
// It reloads on Invalidate (wired to node_pool_changed), every 60 seconds,
// and on a lookup miss at most once a second, so a deleted node or a rotated
// key disappears within one refresh. Concurrent reloads share one database
// read. A KeyRegistry is safe for concurrent use.
type KeyRegistry struct {
	load   func(context.Context) ([]nodeCredentialRow, error)
	cipher *secret.Cipher
	now    func() time.Time
	wake   chan struct{}

	// reloadMu guards inflight, lastDone and lastOwnKeyDone. inflight is the
	// reload running now, if any, which every caller that may share it waits
	// on. lastDone is when the last reload finished, successful or not, other
	// than one ReloadProxyKey started; the miss cooldown runs from it.
	// lastOwnKeyDone is when the last reload ReloadProxyKey started finished,
	// and only its own cooldown runs from that.
	reloadMu       sync.Mutex
	inflight       *registryReload
	lastDone       time.Time
	lastOwnKeyDone time.Time

	mu    sync.RWMutex
	byID  map[int]*nodeCredential
	byURL map[string]*nodeCredential
}

// registryReload is one reload in progress. err is set before done closes.
type registryReload struct {
	done chan struct{}
	err  error
}

// nodeCredential is one node as the registry holds it.
type nodeCredential struct {
	Identity
	// ciphertext is the stored key as the row holds it; empty when no key
	// was ever issued to the node.
	ciphertext string
	// key is the decrypted node key; empty when none is issued or the stored
	// one cannot be decrypted.
	key string
}

// NewKeyRegistry returns an empty registry that reads repo and decrypts keys
// with cipher. Call Refresh before relying on it and Start to keep it current.
func NewKeyRegistry(repo *Repository, cipher *secret.Cipher) *KeyRegistry {
	return newKeyRegistry(repo.listNodeCredentials, cipher)
}

func newKeyRegistry(load func(context.Context) ([]nodeCredentialRow, error), cipher *secret.Cipher) *KeyRegistry {
	return &KeyRegistry{
		load:   load,
		cipher: cipher,
		now:    time.Now,
		wake:   make(chan struct{}, 1),
		byID:   map[int]*nodeCredential{},
		byURL:  map[string]*nodeCredential{},
	}
}

// Start reloads the registry every 60 seconds and on Invalidate until ctx
// ends. It does not load first; call Refresh for that.
func (r *KeyRegistry) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(keyRegistryRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-r.wake:
			}
			if err := r.Refresh(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "node credential reload failed; keeping the credentials already loaded",
					"component", "nodepool", "error", err)
			}
		}
	}()
}

// Invalidate asks the Start loop to reload soon, without waiting for it. Wire
// it to node_pool_changed.
func (r *KeyRegistry) Invalidate() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Refresh reloads every node's credential and returns once the registry
// reflects the rows as they are now. A reload already running may have read
// them before the change the caller wants to see, so Refresh waits it out and
// then starts, or joins, the next one. On failure the registry keeps what it
// had. ctx bounds only the wait: the reload itself runs under its own timeout,
// since other callers may be sharing it.
func (r *KeyRegistry) Refresh(ctx context.Context) error {
	r.reloadMu.Lock()
	if running := r.inflight; running != nil {
		r.reloadMu.Unlock()
		select {
		case <-running.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		r.reloadMu.Lock()
	}
	// Whatever runs now started after this call did, so its rows are fresh
	// enough to share.
	reload := r.inflight
	if reload == nil {
		reload = r.startReloadLocked(ctx, false)
	}
	r.reloadMu.Unlock()
	select {
	case <-reload.done:
		return reload.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// refreshAfterMiss reloads after a lookup found nothing usable. A reload that
// is already running is joined rather than repeated, and within
// keyRegistryMissInterval of the last one finishing nothing is reloaded or
// waited for. Lookups that reach this may come from unauthenticated
// requests, so this bounds the database reads they can cause to one at a
// time, a second apart.
func (r *KeyRegistry) refreshAfterMiss() {
	r.reloadMu.Lock()
	reload := r.inflight
	if reload == nil {
		if !r.lastDone.IsZero() && r.now().Sub(r.lastDone) < keyRegistryMissInterval {
			r.reloadMu.Unlock()
			return
		}
		reload = r.startReloadLocked(context.Background(), false)
	}
	r.reloadMu.Unlock()
	<-reload.done
	if reload.err != nil {
		slog.Warn("node credential reload after a lookup miss failed", "component", "nodepool", "error", reload.err)
	}
}

// refreshForOwnKey is refreshAfterMiss for a proxy checking a request against
// its own key, under a bound of its own: a reload that is already running is
// joined, and within keyRegistryOwnKeyInterval of the last reload this
// started finishing nothing is reloaded or waited for. A reload it starts
// leaves the miss cooldown alone, so however many unauthenticated requests
// arrive at a proxy's admin routes, a lookup miss still reloads when it is
// due.
func (r *KeyRegistry) refreshForOwnKey() {
	r.reloadMu.Lock()
	reload := r.inflight
	if reload == nil {
		if !r.lastOwnKeyDone.IsZero() && r.now().Sub(r.lastOwnKeyDone) < keyRegistryOwnKeyInterval {
			r.reloadMu.Unlock()
			return
		}
		reload = r.startReloadLocked(context.Background(), true)
	}
	r.reloadMu.Unlock()
	<-reload.done
	if reload.err != nil {
		slog.Warn("node credential reload for this proxy's own key failed", "component", "nodepool", "error", reload.err)
	}
}

// ReloadSoon starts a reload in the background unless one is running or one
// finished within keyRegistryMissInterval, and never waits. A relay calls it
// (through its keyring's ReloadKeysSoon) when a transcode node refuses a
// signature made with the key this registry holds, so a key rotated on
// another server is picked up within seconds rather than at the next periodic
// reload. The refusals that prompt it are answers to this server's own
// requests, but one node can send many, so it is bounded like a lookup miss.
func (r *KeyRegistry) ReloadSoon() {
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	if r.inflight != nil || (!r.lastDone.IsZero() && r.now().Sub(r.lastDone) < keyRegistryMissInterval) {
		return
	}
	r.startReloadLocked(context.Background(), false)
}

// startReloadLocked starts a reload in the background and records it as the
// one in flight. The caller holds reloadMu. The reload keeps ctx's values but
// not its cancellation: other callers may join it. forOwnKey marks the reload
// refreshForOwnKey starts, which counts against that caller's cooldown and
// not against the miss cooldown.
func (r *KeyRegistry) startReloadLocked(ctx context.Context, forOwnKey bool) *registryReload {
	reload := &registryReload{done: make(chan struct{})}
	r.inflight = reload
	go func() {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keyRegistryRefreshTimeout)
		reload.err = r.reload(loadCtx)
		cancel()
		r.reloadMu.Lock()
		r.inflight = nil
		if forOwnKey {
			r.lastOwnKeyDone = r.now()
		} else {
			r.lastDone = r.now()
		}
		r.reloadMu.Unlock()
		close(reload.done)
	}()
	return reload
}

// reload reads every node's credential and replaces the registry's maps. On
// failure the registry keeps what it had. Only one runs at a time.
func (r *KeyRegistry) reload(ctx context.Context) error {
	rows, err := r.load(ctx)
	if err != nil {
		return err
	}
	r.mu.RLock()
	previous := r.byID
	r.mu.RUnlock()

	byID := make(map[int]*nodeCredential, len(rows))
	byURL := make(map[string]*nodeCredential, len(rows))
	for _, row := range rows {
		cred := &nodeCredential{Identity: row.Identity}
		if row.Ciphertext != nil && *row.Ciphertext != "" {
			cred.ciphertext = *row.Ciphertext
			if old := previous[row.ID]; old != nil && old.ciphertext == cred.ciphertext {
				// Unchanged since the last load: no need to decrypt (or warn)
				// again.
				cred.key = old.key
			} else if key, err := DecryptNodeKey(r.cipher, row.ID, cred.ciphertext); err == nil {
				cred.key = key
			} else {
				slog.WarnContext(ctx, "a stream node's stored key cannot be decrypted, so nothing can sign for it; issue it a new key",
					"component", "nodepool", "node_id", row.ID, "type", row.Type, "error", err)
			}
		}
		byID[row.ID] = cred
		canonical := CanonicalNodeURL(row.URL)
		if existing := byURL[canonical]; existing == nil || urlIndexPrefers(cred, existing) {
			byURL[canonical] = cred
		}
	}
	r.mu.Lock()
	r.byID, r.byURL = byID, byURL
	r.mu.Unlock()
	return nil
}

// urlIndexPrefers reports whether candidate should hold a canonical URL that
// existing holds. Stored URLs are unique per row but not after
// canonicalization ("http://n" and "http://N/"), and the admin API refuses a
// second transcode node at one canonical URL only from now on, so older rows
// may still collide. A transcode node wins over a proxy, because handing the
// shared secret to a transcode node is the one outcome that must never
// happen; between rows of one type the lowest id wins, so every replica
// resolves the tie the same way whatever order the rows arrive in.
func urlIndexPrefers(candidate, existing *nodeCredential) bool {
	candidateTranscode := candidate.Type == NodeTypeTranscode
	existingTranscode := existing.Type == NodeTypeTranscode
	if candidateTranscode != existingTranscode {
		return candidateTranscode
	}
	return candidate.ID < existing.ID
}

func (r *KeyRegistry) lookupID(nodeID int) *nodeCredential {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.byID[nodeID]
}

func (r *KeyRegistry) lookupURL(nodeURL string) *nodeCredential {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.byURL[CanonicalNodeURL(nodeURL)]
}

// keyed reports whether cred is a transcode node with a usable key.
func (c *nodeCredential) keyed() bool {
	return c != nil && c.Type == NodeTypeTranscode && c.key != ""
}

// hasKey reports whether cred is a node of either type with a usable key.
func (c *nodeCredential) hasKey() bool {
	return c != nil && c.key != ""
}

// isProxy reports whether cred is a proxy.
func (c *nodeCredential) isProxy() bool {
	return c != nil && c.Type == NodeTypeProxy
}

// transcodeByURL returns the credential of the node at nodeURL. A proxy at
// that URL, a keyless node, and no node at all are misses, which reload once:
// the URL may have been given to a transcode node since, or the node issued a
// key, and a cached proxy entry must never stand in for it.
func (r *KeyRegistry) transcodeByURL(nodeURL string) *nodeCredential {
	if cred := r.lookupURL(nodeURL); cred.keyed() {
		return cred
	}
	r.refreshAfterMiss()
	return r.lookupURL(nodeURL)
}

// proxyByURL returns the credential of the proxy registered at nodeURL, or nil
// when there is none, reloading once on a miss. A URL a transcode node shares
// is never a proxy's.
func (r *KeyRegistry) proxyByURL(nodeURL string) *nodeCredential {
	if cred := r.lookupURL(nodeURL); cred.isProxy() {
		return cred
	}
	r.refreshAfterMiss()
	if cred := r.lookupURL(nodeURL); cred.isProxy() {
		return cred
	}
	return nil
}

// nodeKey is NodeKey's answer for cred.
func nodeKey(cred *nodeCredential) (string, error) {
	switch {
	case cred == nil:
		return "", ErrNodeNotFound
	case cred.key == "":
		return "", ErrNoNodeKey
	}
	return cred.key, nil
}

// NodeKey returns the key of node nodeID, a transcode node or a proxy, whether
// or not the node is enabled, reloading once on a miss. A deleted or unknown
// node is ErrNodeNotFound, and a node without a usable key ErrNoNodeKey: a
// transcode node not yet issued one, or a proxy that works with the shared
// secret. The key says nothing about the node's type; Identity does.
func (r *KeyRegistry) NodeKey(nodeID int) (string, error) {
	if cred := r.lookupID(nodeID); cred.hasKey() {
		return cred.key, nil
	}
	r.refreshAfterMiss()
	return nodeKey(r.lookupID(nodeID))
}

// proxyKey is cred's key when cred is a proxy, and "" otherwise.
func (c *nodeCredential) proxyKey() string {
	if c.isProxy() {
		return c.key
	}
	return ""
}

// LoadedProxyKey returns proxy nodeID's own key as last loaded, or "" when
// the registry holds none for it or the row is not a proxy's. It never
// reloads, so a proxy can ask for its own key on every request it verifies;
// ReloadProxyKey is the bounded reload for the request that key did not
// verify.
//
// The type is part of the answer on purpose. A proxy finds its row by URL or
// name, and a proxy that found a transcode node's row must not take that
// node's key for its own: every API server and proxy signs its calls to the
// node with that key, so each of them could then call this proxy's admin
// routes.
func (r *KeyRegistry) LoadedProxyKey(nodeID int) string {
	return r.lookupID(nodeID).proxyKey()
}

// ReloadProxyKey is LoadedProxyKey after a reload, at most one every
// keyRegistryOwnKeyInterval: a signed request to proxy nodeID matched no key
// it holds, and its row may hold one issued since the last load. The requests
// that prompt it are not authenticated, so the reload has a bound of its own
// and cannot delay the reload a lookup miss waits for.
func (r *KeyRegistry) ReloadProxyKey(nodeID int) string {
	r.refreshForOwnKey()
	return r.lookupID(nodeID).proxyKey()
}

// ProxyKey returns proxy nodeID's own key, reloading once on a miss like
// NodeKey. A row that is not a proxy's, or a proxy that works with the shared
// secret, is ErrNoNodeKey: the answer is the key a stream token's media path
// is sealed with for that proxy, and a transcode node's key must never seal
// one.
func (r *KeyRegistry) ProxyKey(nodeID int) (string, error) {
	if key := r.lookupID(nodeID).proxyKey(); key != "" {
		return key, nil
	}
	r.refreshAfterMiss()
	cred := r.lookupID(nodeID)
	if cred == nil {
		return "", ErrNodeNotFound
	}
	if key := cred.proxyKey(); key != "" {
		return key, nil
	}
	return "", ErrNoNodeKey
}

// HasKeyedProxy reports whether any proxy row holds a usable key of its own,
// as last loaded. It never reloads.
func (r *KeyRegistry) HasKeyedProxy() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, cred := range r.byID {
		if cred.proxyKey() != "" {
			return true
		}
	}
	return false
}

// KeyUnreadable reports whether node nodeID's row holds a key this server
// cannot decrypt, as last loaded. It never reloads. Nothing can sign a
// request to such a node until it is issued a new key.
func (r *KeyRegistry) KeyUnreadable(nodeID int) bool {
	cred := r.lookupID(nodeID)
	return cred != nil && cred.ciphertext != "" && cred.key == ""
}

// ReloadNodeKey is NodeKey after a reload, under the same bound as a miss: a
// request from node nodeID failed to verify with the key loaded for it, and
// the node may hold one issued since.
func (r *KeyRegistry) ReloadNodeKey(nodeID int) (string, error) {
	r.refreshAfterMiss()
	return nodeKey(r.lookupID(nodeID))
}

// Identity returns node nodeID's id, name, type and URL as last loaded, and
// false when the registry does not hold it. It never reloads. A rename or a
// new URL reaches it with the reload node_pool_changed asks for, else within
// a minute.
func (r *KeyRegistry) Identity(nodeID int) (Identity, bool) {
	cred := r.lookupID(nodeID)
	if cred == nil {
		return Identity{}, false
	}
	return cred.Identity, true
}

// HasKey reports whether transcode node nodeID has a usable key in the
// registry as last loaded. It never reloads, so placement can ask it under
// its own lock. It is false for a proxy, keyed or not: placement asks it only
// whether a transcode node can be signed for.
func (r *KeyRegistry) HasKey(nodeID int) bool {
	return r.lookupID(nodeID).keyed()
}

// SignTarget is the kind of worker a request to n is signed for, from the
// type its row records. Anything not recorded as a proxy is signed for as a
// transcode node, which only ever gets its own key.
func (n *Node) SignTarget() nodeauth.Target {
	if n != nil && n.Type == NodeTypeProxy {
		return nodeauth.TargetProxy
	}
	return nodeauth.TargetTranscode
}

// Keyring returns the signing keyring for calls to stream nodes: a transcode
// node's own key, and for a proxy its own key once it has been issued one,
// else the shared secret sharedSecret returns (read per call, so a live
// configuration reload applies).
func (r *KeyRegistry) Keyring(sharedSecret func() string) nodeauth.Keyring {
	return registryKeyring{registry: r, sharedSecret: sharedSecret}
}

type registryKeyring struct {
	registry     *KeyRegistry
	sharedSecret func() string
}

// KeyFor implements nodeauth.Keyring. A transcode target gets only the key of
// the transcode node registered at nodeURL. A proxy target gets the key of the
// proxy registered at nodeURL when its row holds one, and the shared secret
// when it holds none. A proxy whose stored key does not decrypt is
// nodeauth.ErrNoNodeKey, like a transcode node: once a row holds a key,
// nothing signs for it with the shared secret again, so a proxy that has given
// that secret up never depends on it. Anything else is refused rather than
// signed with the shared secret: the URL may be a transcode node this registry
// has not loaded yet.
func (k registryKeyring) KeyFor(target nodeauth.Target, nodeURL string) (string, error) {
	switch target {
	case nodeauth.TargetTranscode:
		cred := k.registry.transcodeByURL(nodeURL)
		switch {
		case cred == nil || cred.Type != NodeTypeTranscode:
			return "", nodeauth.ErrUnknownNode
		case cred.key == "":
			return "", nodeauth.ErrNoNodeKey
		}
		return cred.key, nil
	case nodeauth.TargetProxy:
		cred := k.registry.proxyByURL(nodeURL)
		if cred == nil {
			return "", nodeauth.ErrUnknownNode
		}
		if cred.ciphertext != "" {
			if cred.key == "" {
				return "", nodeauth.ErrNoNodeKey
			}
			return cred.key, nil
		}
		if k.sharedSecret == nil {
			return "", nodeauth.ErrNoSecret
		}
		return k.sharedSecret(), nil
	}
	return "", errors.New("node auth: unsupported signing target")
}

// ReloadKeysSoon implements nodeauth.KeyReloader.
func (k registryKeyring) ReloadKeysSoon() { k.registry.ReloadSoon() }

// CanonicalNodeURL is the one form node URLs are compared in, for the
// registry's keys and its lookups alike, so that two spellings of one
// address find one node: surrounding whitespace dropped, scheme and host
// lowercased, a default port dropped, the path compared decoded and without
// a trailing slash. A URL that does not parse as absolute keeps the pools'
// trailing-slash normalization. It is only a lookup key: the path a request
// is signed over is never derived from it.
func CanonicalNodeURL(nodeURL string) string {
	trimmed := strings.TrimSpace(nodeURL)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return normalizeNodeURL(trimmed)
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host + strings.TrimRight(parsed.Path, "/")
}
