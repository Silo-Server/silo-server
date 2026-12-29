package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/pace"
)

const (
	// streamSigningRefreshEvery is how often an API server reads the stored
	// stream signing keys again. It is far inside
	// auth.StreamSigningIssuanceGrace and auth.StreamSigningPublishLead, so
	// a server always signs with a key it read recently and has read a new
	// key long before a token is signed with it.
	streamSigningRefreshEvery = 30 * time.Second
	streamSigningPassTimeout  = 15 * time.Second
)

// streamSigningKeeper keeps an API server's token service on the stored
// Ed25519 stream signing keys. Every API server reads them; the primary also
// creates them when they are missing and applies the rotation steps that are
// due.
//
// An API server from before this setting neither hides it from
// administrators nor refuses to overwrite it, so every API server is
// upgraded together (docs/update-to-1.0.md).
type streamSigningKeeper struct {
	tokens   *auth.StreamTokens
	store    auth.StreamSigningKeysStore
	primary  bool
	announce func(ctx context.Context)
	now      func() time.Time
}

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
		if keys, err = auth.EnsureStreamSigningKeys(ctx, k.store, k.now()); err != nil {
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

// run does a pass every streamSigningRefreshEvery, and at each wake, until
// ctx ends.
func (k *streamSigningKeeper) run(ctx context.Context, wake <-chan struct{}) {
	ticker := pace.NewTicker(streamSigningRefreshEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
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
		// The stored keys changed.
		if err := bus.Subscribe(ctx, cache.ChannelAdmin, func(event cache.Event) {
			if event.Type != cache.EventSettingsChanged || event.Payload != auth.StreamSigningKeysSettingKey {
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
