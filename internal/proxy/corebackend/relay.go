package corebackend

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/proxy"
)

const (
	// relayPermitTimeout bounds the one core call a group of coalesced relays
	// waits for, apart from any one request's own context. The core answers
	// inside it even when it waits for a transport to move
	// (nodecontrol.RelayMoveWait).
	relayPermitTimeout = 10 * time.Second
	// relayExpiryMargin is how long before a credential stops signing a new
	// relay no longer starts with it.
	relayExpiryMargin = time.Second
	// relayRefusedRemint is how often a node's 401 may drop one target's
	// credential. A 401 does not say whether the node refused the permit or
	// the stream token the relay forwarded (a progressive remux answers 401
	// for a token the core calls invalid), so a refusal that repeats must not
	// become a call to the core per request.
	relayRefusedRemint = 10 * time.Second
	// relayRetryAfterSeconds is the Retry-After of a relay the core could
	// not be asked about.
	relayRetryAfterSeconds = 1
	// relayIdle is how long an unused target's credential is kept, and
	// relayPruneEvery how often the cache is walked.
	relayIdle       = 2 * time.Minute
	relayPruneEvery = time.Minute
	// relayRefusalTTL is how long the core's refusal of a relay (403, 404,
	// 409, 410) is answered again without asking it: a player retrying a
	// segment it was refused must not turn every retry into a call to the
	// core, which spends this proxy's request budget there. The refusal is
	// kept per target and per credential the client showed, so another
	// token or proof is asked about at once.
	relayRefusalTTL = 3 * time.Second
)

// PermitRequester is the part of nodecontrol.ProxyCore relays need.
type PermitRequester interface {
	RelayPermit(ctx context.Context, req nodecontrol.RelayPermitRequest) (*nodecontrol.RelayPermitResponse, error)
}

// RelayOptions is what Relay works from. ProxyID and OwnKey are required.
type RelayOptions struct {
	// ProxyID is this proxy's stream_nodes id, false while it is unknown
	// (nodeconfig.Remote.NodeRowID).
	ProxyID func() (int, bool)
	// OwnKey returns this proxy's own node key, which opens the signing key
	// the core wraps for it.
	OwnKey func() string
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Relay is the proxy.RelayAuthority of a proxy that holds only its node key.
// It holds no transcode node's key. For each relay target it asks the core
// (POST self/proxy/relay-permits) which node to relay to and for a relay
// permit for exactly that target on that node, and signs with the permit.
//
// A credential is kept per target and reused until half its lifetime has
// passed (sooner for a store-backed transport, whose node can change), then
// replaced in the background while the old one still signs. Concurrent
// requests for one target share one call to the core. Two targets never
// share a credential: a permit covers one transport or artifact.
type Relay struct {
	core PermitRequester
	opts RelayOptions

	flight singleflight.Group

	mu         sync.Mutex
	entries    map[relayKey]*relayEntry
	refusals   map[refusalKey]refusal
	lastPruned time.Time
}

// refusalKey is one target as one client credential asks for it: the
// target's key and a digest of the stream token or relay proof shown.
type refusalKey struct {
	relayKey
	authority [sha256.Size]byte
}

func refusalKeyOf(key relayKey, target proxy.RelayTarget) refusalKey {
	return refusalKey{relayKey: key, authority: sha256.Sum256([]byte(target.StreamToken + "\x00" + target.RelayProof))}
}

// refusal is a refusal of the core kept until.
type refusal struct {
	err   error
	until time.Time
}

var _ proxy.RelayAuthority = (*Relay)(nil)

// NewRelay returns the authority over core.
func NewRelay(core PermitRequester, opts RelayOptions) *Relay {
	return &Relay{core: core, opts: opts, entries: make(map[relayKey]*relayEntry), refusals: make(map[refusalKey]refusal)}
}

// relayKey identifies one relay target: what is relayed, and under which
// kind of authority.
type relayKey struct {
	artifact bool
	// id is the transport or artifact id; session the playback session of a
	// transport.
	id, session string
	// tokenNode is the node the token or grant names, normalized. An
	// artifact id is only unique on its node.
	tokenNode string
	// grant is a relay under a relay proof, which is handed a forward token.
	grant bool
}

func keyOf(target proxy.RelayTarget) relayKey {
	key := relayKey{
		id: target.TransportID, session: target.PlaybackSessionID,
		tokenNode: nodepool.NormalizeNodeURL(target.TokenNode), grant: target.RelayProof != "",
	}
	if target.ArtifactID != "" {
		key.artifact, key.id, key.session = true, target.ArtifactID, ""
	}
	return key
}

func (k relayKey) flightKey(failed []string) string {
	kind := "t"
	if k.artifact {
		kind = "a"
	}
	if k.grant {
		kind += "g"
	}
	return strings.Join(append([]string{kind, k.id, k.session, k.tokenNode}, failed...), "\x00")
}

// relayCredential is one answer of the core, opened: it never changes.
type relayCredential struct {
	nodeURL      string
	forwardToken string
	signer       *nodeauth.PermitSigner
	// usableUntil is when a new relay stops starting with it.
	usableUntil time.Time
}

type relayEntry struct {
	cred *relayCredential
	// refreshAt is when the next request asks for a replacement; refreshing
	// is set while one is on its way.
	refreshAt  time.Time
	refreshing bool
	// lastRemint is when a node's 401 last dropped this target's credential.
	lastRemint time.Time
	usedAt     time.Time
}

func (r *Relay) now() time.Time {
	if r.opts.Now != nil {
		return r.opts.Now()
	}
	return time.Now()
}

// Prepare implements proxy.RelayAuthority. A refusal of the core is a
// *proxy.RelayError where the client should see more than a 502: 410 for a
// session that ended, 404 for a transport the core no longer holds, 503 with
// Retry-After while the core cannot be asked. A relay the core refuses for
// this proxy or this node (403, 409) is a plain error, answered 502 like any
// node this proxy cannot sign for.
//
// A refusal (403, 404, 409, 410) is answered again for relayRefusalTTL
// without asking the core, for the same target and client credential.
func (r *Relay) Prepare(ctx context.Context, target proxy.RelayTarget) (proxy.PreparedRelay, error) {
	key := keyOf(target)
	cred, refresh := r.cached(key)
	if cred == nil {
		refused := refusalKeyOf(key, target)
		if err := r.recentRefusal(refused); err != nil {
			return proxy.PreparedRelay{}, relayError(err)
		}
		fresh, err := r.fetch(ctx, key, target, nil, nil)
		if err != nil {
			r.noteRefusal(refused, err)
			return proxy.PreparedRelay{}, relayError(err)
		}
		cred = fresh
	} else if refresh {
		r.refreshSoon(ctx, key, target)
	}
	return r.prepared(key, target, cred), nil
}

// coreRefusal reports whether err is the core refusing the relay itself,
// which asking again soon would only repeat.
func coreRefusal(err error) bool {
	switch nodecontrol.Status(err) {
	case http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusGone:
		statusErr, _ := errors.AsType[*nodecontrol.StatusError](err)
		// A 404 without a reason is a core from before the route, not a
		// refusal.
		return statusErr != nil && (statusErr.Status != http.StatusNotFound || statusErr.Reason != "")
	}
	return false
}

// noteRefusal keeps a refusal of the core for relayRefusalTTL.
func (r *Relay) noteRefusal(key refusalKey, err error) {
	if !coreRefusal(err) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refusals[key] = refusal{err: err, until: r.now().Add(relayRefusalTTL)}
}

// recentRefusal returns the core's refusal of key while it is kept.
func (r *Relay) recentRefusal(key refusalKey) error {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	kept, ok := r.refusals[key]
	if !ok {
		return nil
	}
	if !now.Before(kept.until) {
		delete(r.refusals, key)
		return nil
	}
	return kept.err
}

// Moved implements proxy.RelayAuthority: the node a store-backed transport
// runs on now that deadNode did not answer. The core moves it off deadNode
// and target.FailedNodes if it still runs there, and answers with a permit
// for the new node.
func (r *Relay) Moved(ctx context.Context, target proxy.RelayTarget, deadNode string) (proxy.PreparedRelay, bool) {
	if !target.StoreBacked || target.TransportID == "" || deadNode == "" {
		return proxy.PreparedRelay{}, false
	}
	failed := append(slices.Clone(target.FailedNodes), deadNode)
	if len(failed) > nodecontrol.MaxRelayFailedNodes {
		failed = failed[len(failed)-nodecontrol.MaxRelayFailedNodes:]
	}
	key := keyOf(target)
	cred, err := r.fetch(ctx, key, target, failed, nil)
	if err != nil {
		return proxy.PreparedRelay{}, false
	}
	if slices.ContainsFunc(failed, func(node string) bool { return noderecipe.SameNode(node, cred.nodeURL) }) {
		// The core still names a node this request could not reach.
		r.drop(key, cred)
		return proxy.PreparedRelay{}, false
	}
	return r.prepared(key, target, cred), true
}

func (r *Relay) prepared(key relayKey, target proxy.RelayTarget, cred *relayCredential) proxy.PreparedRelay {
	target.FailedNodes = nil
	keys := &relayKeys{relay: r, key: key, target: target, nodeURL: cred.nodeURL}
	keys.cred.Store(cred)
	return proxy.PreparedRelay{NodeURL: cred.nodeURL, ForwardToken: cred.forwardToken, Keys: keys}
}

// cached returns the target's credential while a relay may still start with
// it, and whether it is due for a replacement nobody is fetching yet.
func (r *Relay) cached(key relayKey) (cred *relayCredential, refresh bool) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)
	entry := r.entries[key]
	if entry == nil {
		return nil, false
	}
	entry.usedAt = now
	if entry.cred == nil || !r.usable(entry.cred, now) {
		return nil, false
	}
	if !entry.refreshing && !now.Before(entry.refreshAt) {
		entry.refreshing = true
		return entry.cred, true
	}
	return entry.cred, false
}

// refreshSoon replaces the target's credential in the background. The
// request that noticed is served with the one it has.
func (r *Relay) refreshSoon(ctx context.Context, key relayKey, target proxy.RelayTarget) {
	detached := context.WithoutCancel(ctx)
	old := r.current(key)
	go func() {
		_, err := r.fetch(detached, key, target, nil, old)
		r.mu.Lock()
		defer r.mu.Unlock()
		entry := r.entries[key]
		if entry == nil {
			return
		}
		entry.refreshing = false
		if err == nil {
			return
		}
		if status := nodecontrol.Status(err); status == http.StatusForbidden || status == http.StatusNotFound ||
			status == http.StatusConflict || status == http.StatusGone {
			// The core no longer stands behind the relay: the next request
			// asks again itself and answers what the core answers.
			if entry.cred == old {
				entry.cred = nil
			}
			return
		}
		// The core could not be asked. The credential signs until it lapses;
		// ask again in a moment, not on every request.
		entry.refreshAt = r.now().Add(relayRetryAfterSeconds * time.Second)
	}()
}

func (r *Relay) current(key relayKey) *relayCredential {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry := r.entries[key]; entry != nil {
		return entry.cred
	}
	return nil
}

func (r *Relay) drop(key relayKey, cred *relayCredential) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry := r.entries[key]; entry != nil && entry.cred == cred {
		entry.cred = nil
	}
}

// fetch asks the core for target's credential and caches it. Concurrent
// calls for one target and one set of failed nodes share one request; one
// caller's cancellation does not fail the others. stale is the credential
// the caller cannot use (nil for none): when the cache already holds another
// one that still signs, a call that finished a moment ago for someone else,
// that one is returned and the core is not asked again. A request that names
// failed nodes always asks.
func (r *Relay) fetch(ctx context.Context, key relayKey, target proxy.RelayTarget, failed []string, stale *relayCredential) (*relayCredential, error) {
	results := r.flight.DoChan(key.flightKey(failed), func() (any, error) {
		if len(failed) == 0 {
			if cred := r.current(key); cred != nil && cred != stale && r.usable(cred, r.now()) {
				return cred, nil
			}
		}
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), relayPermitTimeout)
		defer cancel()
		return r.request(callCtx, key, target, failed)
	})
	select {
	case result := <-results:
		if result.Err != nil {
			return nil, result.Err
		}
		cred, _ := result.Val.(*relayCredential)
		return cred, nil
	case <-ctx.Done():
		return nil, ctx.Err() //nolint:wrapcheck // The request's own cancellation.
	}
}

// usable reports whether a new relay may still start with cred.
func (r *Relay) usable(cred *relayCredential, now time.Time) bool {
	return now.Before(cred.usableUntil) && !cred.signer.Expired()
}

var (
	errRelayNoAuthority = errors.New("relay has neither a stream token nor a relay proof to show the core")
	errRelayNoIdentity  = errors.New("this proxy does not know its node id or holds no node key")
	errRelayWrongTarget = errors.New("the core's relay permit is for another target")
	// errRelayCredential is an answer of the core this proxy cannot use: the
	// wrapped key does not open under its key, or the permit is not its own.
	errRelayCredential = errors.New("the core's relay permit cannot be used by this proxy")
)

func (r *Relay) request(ctx context.Context, key relayKey, target proxy.RelayTarget, failed []string) (*relayCredential, error) {
	if target.StreamToken == "" && target.RelayProof == "" {
		return nil, errRelayNoAuthority
	}
	proxyID, known := 0, false
	if r.opts.ProxyID != nil {
		proxyID, known = r.opts.ProxyID()
	}
	ownKey := ""
	if r.opts.OwnKey != nil {
		ownKey = r.opts.OwnKey()
	}
	if !known || proxyID <= 0 || ownKey == "" {
		return nil, errRelayNoIdentity
	}
	answer, err := r.core.RelayPermit(ctx, nodecontrol.RelayPermitRequest{
		TransportID: target.TransportID, ArtifactID: target.ArtifactID, PlaybackSessionID: target.PlaybackSessionID,
		StreamToken: target.StreamToken, RelayProof: target.RelayProof, TokenNode: target.TokenNode,
		FailedNodes: failed,
	})
	if err != nil {
		return nil, err //nolint:wrapcheck // Classified by relayError.
	}
	if answer == nil {
		return nil, errors.New("the core answered no relay permit")
	}
	valid := time.Duration(answer.ValidMillis) * time.Millisecond
	if valid <= 0 || valid > nodeauth.RelayPermitLifetime {
		valid = nodeauth.RelayPermitLifetime
	}
	obtained := r.now()
	signer, err := nodeauth.NewPermitSigner(ownKey, proxyID, nodeauth.RelayCredential{
		NodeURL: answer.NodeURL, Permit: answer.Permit, WrappedKey: answer.WrappedKey, ValidFor: valid,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRelayCredential, err)
	}
	if permit := signer.Permit(); permit.Transport != target.TransportID || permit.Artifact != target.ArtifactID {
		return nil, errRelayWrongTarget
	}
	cred := &relayCredential{
		nodeURL: answer.NodeURL, forwardToken: answer.ForwardToken, signer: signer,
		usableUntil: obtained.Add(valid - relayExpiryMargin),
	}
	// Replaced at half its lifetime, so a relay always starts with at least
	// half of it left. A store-backed transport is asked about as often as a
	// proxy that reads the record itself re-reads it, so a move made for
	// another relay is followed as soon.
	refresh := valid / 2
	if target.StoreBacked && refresh > noderecipe.MovedRecheck {
		refresh = noderecipe.MovedRecheck
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entries[key]
	if entry == nil {
		entry = &relayEntry{}
		r.entries[key] = entry
	}
	entry.cred, entry.refreshAt, entry.usedAt = cred, obtained.Add(refresh), obtained
	entry.refreshing = false
	return cred, nil
}

// refused notes that a node answered 401 to a request cred signed. The
// credential is dropped, so the next relay asks the core for a fresh one, at
// most once every relayRefusedRemint per target: within that time the
// credential stays, whatever the node answers.
func (r *Relay) refused(key relayKey, cred *relayCredential) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entries[key]
	if entry == nil || entry.cred != cred {
		return
	}
	if !entry.lastRemint.IsZero() && now.Sub(entry.lastRemint) < relayRefusedRemint {
		return
	}
	entry.lastRemint = now
	entry.cred = nil
}

// pruneLocked drops targets no relay has used for relayIdle. It walks the
// cache at most every relayPruneEvery.
func (r *Relay) pruneLocked(now time.Time) {
	if now.Sub(r.lastPruned) < relayPruneEvery {
		return
	}
	r.lastPruned = now
	for key, entry := range r.entries {
		if !entry.refreshing && now.Sub(entry.usedAt) >= relayIdle {
			delete(r.entries, key)
		}
	}
	for key, kept := range r.refusals {
		if !now.Before(kept.until) {
			delete(r.refusals, key)
		}
	}
}

// Len is the number of relay targets the cache holds.
func (r *Relay) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// relayError turns a failed relay-permits call into what Prepare returns.
func relayError(err error) error {
	statusErr, _ := errors.AsType[*nodecontrol.StatusError](err)
	status := 0
	if statusErr != nil {
		status = statusErr.Status
	}
	switch {
	case errors.Is(err, errRelayNoAuthority), errors.Is(err, errRelayWrongTarget), errors.Is(err, errRelayCredential):
		// Not the core being away: this proxy cannot relay the target. 502.
		return err
	case status == http.StatusGone:
		return &proxy.RelayError{Status: http.StatusGone, Err: err}
	case status == http.StatusNotFound && statusErr.Reason == nodecontrol.ProxyRefusalNotFound:
		return &proxy.RelayError{Status: http.StatusNotFound, Err: err}
	case status == http.StatusForbidden, status == http.StatusConflict:
		// The core refuses this relay for this proxy or for the node. The
		// client's own credential was accepted here, so this is the node
		// being unavailable to it: 502.
		return err
	case status == http.StatusTooManyRequests:
		retry := int((statusErr.RetryAfter + time.Second - 1) / time.Second)
		return &proxy.RelayError{Status: http.StatusServiceUnavailable, RetryAfter: max(retry, relayRetryAfterSeconds), Err: err}
	}
	// The core could not be asked or could not answer: a transport error, a
	// 5xx, a core from before the route (404 without a reason, 501), this
	// proxy's own key refused (401), or an identity it has not learned yet.
	return &proxy.RelayError{Status: http.StatusServiceUnavailable, RetryAfter: relayRetryAfterSeconds, Err: err}
}

// relayKeys is the nodeauth.Keyring of one prepared relay. It signs under
// the credential the relay was prepared with and, once that has lapsed (the
// acknowledgement of a segment that took long to deliver), under the
// target's current one for the same node, asking the core when there is
// none. It holds no key and belongs to its relay alone: each Prepare returns
// a new one, and the permit signers behind it never change.
type relayKeys struct {
	relay   *Relay
	key     relayKey
	target  proxy.RelayTarget
	nodeURL string
	// cred is the credential this relay last signed with.
	cred atomic.Pointer[relayCredential]
}

var (
	_ nodeauth.Keyring       = (*relayKeys)(nil)
	_ nodeauth.RequestSigner = (*relayKeys)(nil)
	_ nodeauth.KeyReloader   = (*relayKeys)(nil)
)

var errRelayMovedAway = errors.New("the relay's transport no longer runs on this node")

// KeyFor always fails: a relay permit holds no key to hand out.
func (k *relayKeys) KeyFor(target nodeauth.Target, nodeURL string) (string, error) {
	return k.cred.Load().signer.KeyFor(target, nodeURL)
}

// SignRequest implements nodeauth.RequestSigner. It signs only requests to
// the relay's own node, for the relay's own target.
func (k *relayKeys) SignRequest(req *http.Request, target nodeauth.Target, nodeURL string) error {
	cred := k.cred.Load()
	if cred.signer.Expired() {
		fresh, err := k.relay.credentialFor(req.Context(), k)
		if err != nil {
			return &nodeauth.RelaySignError{Err: err}
		}
		k.cred.Store(fresh)
		cred = fresh
	}
	return cred.signer.SignRequest(req, target, nodeURL) //nolint:wrapcheck // nodeauth's own errors pick the relay's answer.
}

// ReloadKeysSoon implements nodeauth.KeyReloader: the node answered 401 to a
// request this relay signed.
func (k *relayKeys) ReloadKeysSoon() {
	k.relay.refused(k.key, k.cred.Load())
}

// credentialFor returns a credential that still signs for k's target on k's
// node: the cached one, else a fresh one from the core.
func (r *Relay) credentialFor(ctx context.Context, k *relayKeys) (*relayCredential, error) {
	cred := r.current(k.key)
	if cred == nil || cred.signer.Expired() {
		fresh, err := r.fetch(ctx, k.key, k.target, nil, cred)
		if err != nil {
			return nil, err
		}
		cred = fresh
	}
	if !noderecipe.SameNode(cred.nodeURL, k.nodeURL) {
		return nil, errRelayMovedAway
	}
	return cred, nil
}
