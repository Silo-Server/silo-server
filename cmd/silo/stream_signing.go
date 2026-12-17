package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/logthrottle"
)

const (
	// streamSigningRefreshEvery is how often an API server reads the stored
	// stream signing keys again. It is far inside
	// auth.StreamSigningIssuanceGrace and auth.StreamSigningPublishLead, so
	// a server always signs with a key it read recently and has read a new
	// key long before a token is signed with it.
	streamSigningRefreshEvery = 30 * time.Second
	// streamSigningSettleDelay is how long a pass waits after an
	// announcement, so the node credential reload the same announcement
	// starts is done when the pass asks whether a proxy holds a key.
	streamSigningSettleDelay = 2 * time.Second
	streamSigningPassTimeout = 15 * time.Second
)

// streamSigningKeeper keeps an API server's token service on the stored
// Ed25519 stream signing keys. Every API server reads them; the primary also
// creates them and applies the rotation steps that are due.
//
// The keys are created the first time a proxy holds a node key of its own,
// not at startup: a deployment whose proxies all work from the database
// never has the row. An API server from before this setting neither hides it
// from administrators nor refuses to overwrite it, so the row is created
// only once every live API replica advertises streamSigningReplicaFeature
// (replicas): until the last older API server has stopped, a proxy's key
// does not bring the row into being.
type streamSigningKeeper struct {
	tokens     *auth.StreamTokens
	store      auth.StreamSigningKeysStore
	primary    bool
	keyedProxy func() bool
	// replicas says whether every live API replica protects the row. Nil
	// is a process with no other replica to ask.
	replicas *streamSigningReplicas
	announce func(ctx context.Context)
	now      func() time.Time
}

// streamSigningReplicaFeature is what an API replica that hides, redacts and
// write-protects auth.stream_signing_keys advertises beside its presence
// (cache.APIReplicaPresence.Advertise).
const streamSigningReplicaFeature = "stream-signing-keys-v1"

// streamSigningReplicas is the replica census the keeper asks before it
// creates the keys. The census is set once the API host has built it, after
// the keeper starts; until then the keys are not created.
type streamSigningReplicas struct {
	set      atomic.Bool
	presence atomic.Pointer[cache.APIReplicaPresence]
}

// use installs the census. A nil presence is a process without Redis, which
// no other API replica shares a database with through it.
func (r *streamSigningReplicas) use(presence *cache.APIReplicaPresence) {
	r.presence.Store(presence)
	r.set.Store(true)
}

// ready reports whether every live API replica advertises the feature, and
// how many do not.
func (r *streamSigningReplicas) ready(ctx context.Context) (bool, int, error) {
	if r == nil {
		return true, 0, nil
	}
	if !r.set.Load() {
		return false, 0, nil
	}
	return r.presence.Load().AllAdvertise(ctx, streamSigningReplicaFeature)
}

// olderReplicaLog spaces the notice that an older API server holds the
// keys' creation back.
var olderReplicaLog = logthrottle.New[int](10 * time.Minute)

// pass does one round: the primary's writes, then the read every server
// does. A failed write does not skip the read.
func (k *streamSigningKeeper) pass(ctx context.Context) error {
	var writeErr error
	if k.primary {
		writeErr = k.maintain(ctx)
	}
	if err := k.tokens.Refresh(ctx, k.store); err != nil {
		return err
	}
	return writeErr
}

func (k *streamSigningKeeper) maintain(ctx context.Context) error {
	keys, changed, err := auth.AdvanceStreamSigningKeys(ctx, k.store, k.now())
	if err != nil {
		return err
	}
	if keys == nil {
		if keys, err = k.create(ctx); err != nil || keys == nil {
			return err
		}
		changed = true
	}
	if changed {
		kid, _, _ := keys.Signing()
		slog.InfoContext(ctx, "stream signing keys changed", "component", "auth", "signing_kid", kid, "keys", len(keys.Keys()))
		if k.announce != nil {
			k.announce(ctx)
		}
	}
	return nil
}

// create makes the first key set once a proxy holds a node key of its own
// and every live API server protects the setting. It returns nil keys, and
// no error, while either is not so.
func (k *streamSigningKeeper) create(ctx context.Context) (*auth.StreamSigningKeys, error) {
	if k.keyedProxy == nil || !k.keyedProxy() {
		return nil, nil
	}
	ready, older, err := k.replicas.ready(ctx)
	if err != nil {
		return nil, err
	}
	if !ready {
		if older > 0 && olderReplicaLog.Allow(0) {
			slog.WarnContext(ctx, "not creating the stream signing keys a proxy's node key needs: an API server from before them is running; upgrade every API server first",
				"component", "auth", "older_api_servers", older)
		}
		return nil, nil
	}
	keys, err := auth.EnsureStreamSigningKeys(ctx, k.store, k.now())
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "created the stream signing keys: a proxy holds a node key of its own", "component", "auth")
	return keys, nil
}

// run does a pass every streamSigningRefreshEvery, and shortly after each
// wake, until ctx ends.
func (k *streamSigningKeeper) run(ctx context.Context, wake <-chan struct{}) {
	ticker := time.NewTicker(streamSigningRefreshEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
			select {
			case <-ctx.Done():
				return
			case <-time.After(streamSigningSettleDelay):
			}
		}
		passCtx, cancel := context.WithTimeout(ctx, streamSigningPassTimeout)
		err := k.pass(passCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "stream signing keys could not be refreshed", "component", "auth", "error", err)
		}
	}
}

// startStreamSigningKeys does the first pass and keeps the token service
// current until ctx ends. A failed first pass is logged, not fatal: the
// service then mints no Ed25519 token until a later pass succeeds, and
// everything that uses the shared secret is unaffected.
func startStreamSigningKeys(ctx context.Context, keeper *streamSigningKeeper, bus cache.EventBus) {
	if keeper.now == nil {
		keeper.now = time.Now
	}
	if keeper.announce == nil && bus != nil {
		keeper.announce = func(ctx context.Context) {
			_ = bus.Publish(ctx, cache.ChannelAdmin, cache.Event{Type: cache.EventSettingsChanged, Payload: auth.StreamSigningKeysSettingKey})
		}
	}
	passCtx, cancel := context.WithTimeout(ctx, streamSigningPassTimeout)
	if err := keeper.pass(passCtx); err != nil {
		slog.WarnContext(ctx, "stream signing keys could not be read at startup", "component", "auth", "error", err)
	}
	cancel()
	wake := make(chan struct{}, 1)
	if bus != nil {
		// The stored keys changed, or a node's row did: a proxy may have
		// been issued its first key.
		if err := bus.Subscribe(ctx, cache.ChannelAdmin, func(event cache.Event) {
			keysChanged := event.Type == cache.EventSettingsChanged && event.Payload == auth.StreamSigningKeysSettingKey
			if !keysChanged && event.Type != cache.EventNodePoolChanged {
				return
			}
			select {
			case wake <- struct{}{}:
			default:
			}
		}); err != nil {
			slog.WarnContext(ctx, "subscribe for stream signing key changes failed; they are read on the timer alone", "component", "auth", "error", err)
		}
	}
	go keeper.run(ctx, wake)
}
