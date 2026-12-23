package main

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const (
	// loginStreamRecheckTimeout bounds one recheck of the login sessions
	// behind open media responses.
	loginStreamRecheckTimeout = 10 * time.Second
	// loginStreamRecheckEvery is how often a process rechecks the login
	// sessions behind all of its open media responses: the longest such a
	// response outlives a sign-out whose announcement the process missed, or
	// a login session that expired.
	loginStreamRecheckEvery = 30 * time.Second
)

// newStreamRevocation builds what ends a revoked playback in this process:
// the deny marker store, which answers the next request, and the registry of
// responses in flight, which a deny cuts. The store rereads the markers of
// the open responses every two seconds, so a deny another server wrote
// reaches the responses this process is writing. Without Redis the store is
// nil and only a revoked login session cuts a response.
//
// The store bounds its Redis calls with context deadlines while a segment or
// a stop waits on them, so its client's sockets must give up at that deadline
// rather than at the URL's read timeout. The caller closes that client with
// the returned function, which first lets pending marker writes finish.
func newStreamRevocation(ctx context.Context, cfg config.RedisConfig) (deny *playback.StreamDeny, streams *playback.OpenStreams, closeRedis func()) {
	client, err := cache.NewDeadlineRedisClientForRole(cfg, "api")
	if err != nil {
		slog.WarnContext(ctx, "redis client init failed; a stopped session's stream tokens stay valid until they expire", "component", "playback", "error", err)
	}
	streams = playback.NewOpenStreams()
	deny = playback.NewStreamDeny(client)
	deny.SetOpenStreams(streams)
	deny.WatchOpen(ctx)
	return deny, streams, func() {
		deny.WaitWrites()
		_ = cache.CloseRedisClient(client)
	}
}

// loginSessionChecker reports whether a login session of an account is still
// active. *auth.SessionRepository's ActiveSession, less its authority.
type loginSessionChecker func(ctx context.Context, loginSessionID string, userID int) (bool, error)

// recheckLoginStreams returns what a process runs when some of an account's
// login sessions ended: it checks the login sessions behind the account's
// open media responses again and ends the responses of those that are gone.
// It runs in the background, so the sign-out, or the event bus reader that
// delivered its announcement, does not wait on the database.
func recheckLoginStreams(ctx context.Context, streams *playback.OpenStreams, active loginSessionChecker) func(userID int) {
	return func(userID int) {
		go func() {
			checkCtx, cancel := context.WithTimeout(ctx, loginStreamRecheckTimeout)
			defer cancel()
			if ended := streams.CutEndedLogins(checkCtx, userID, active); ended > 0 {
				slog.InfoContext(checkCtx, "ended open media responses of revoked login sessions", "component", "playback", "user_id", userID, "responses", ended)
			}
		}()
	}
}

// liveLoginSessions reports which login sessions are still signed in, by
// session id. *auth.SessionRepository's LiveSessions.
type liveLoginSessions func(ctx context.Context, loginSessionIDs []string, userIDs []int) (map[string]bool, error)

// keepLoginStreamsChecked rechecks the login sessions behind every open media
// response until ctx ends, every loginStreamRecheckEvery, in one query, and
// ends the responses of those that are gone. It is the safety net under the
// announcements: one that never arrived, a check that failed when it did, and
// a login session that expired, which announces nothing. A round with no
// such response open asks nothing.
func keepLoginStreamsChecked(ctx context.Context, streams *playback.OpenStreams, live liveLoginSessions) {
	go func() {
		recheck := time.NewTicker(loginStreamRecheckEvery)
		defer recheck.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-recheck.C:
			}
			checkCtx, cancel := context.WithTimeout(ctx, loginStreamRecheckTimeout)
			ended, err := streams.RecheckLogins(checkCtx, live)
			cancel()
			switch {
			case err != nil && ctx.Err() == nil:
				slog.WarnContext(ctx, "recheck of the login sessions behind open media responses failed; retrying at the next round", "component", "playback", "error", err)
			case ended > 0:
				slog.InfoContext(ctx, "ended open media responses of login sessions that are no longer signed in", "component", "playback", "responses", ended)
			}
		}
	}()
}

// followLoginSessionEvents runs recheck for the account that each event of
// the given types names: the announcements, on the admin channel, that login
// sessions of an account ended.
func followLoginSessionEvents(ctx context.Context, bus cache.EventBus, recheck func(userID int), types ...string) error {
	return bus.Subscribe(ctx, cache.ChannelAdmin, func(event cache.Event) {
		if !slices.Contains(types, event.Type) {
			return
		}
		if userID, err := strconv.Atoi(event.Payload); err == nil {
			recheck(userID)
		}
	})
}

// loginSessionEnded is the hook that runs after login sessions of an account
// ended while the account stays signed in elsewhere. It rechecks this
// process's open responses at once, which is all there is to do without
// Redis, and announces the end to the other servers.
func loginSessionEnded(bus cache.EventBus, recheck func(userID int)) func(ctx context.Context, userID int) {
	return func(ctx context.Context, userID int) {
		recheck(userID)
		if err := bus.Publish(ctx, cache.ChannelAdmin, cache.Event{Type: cache.EventLoginSessionsEnded, Payload: strconv.Itoa(userID)}); err != nil {
			slog.WarnContext(ctx, "publish login session end failed; other servers keep the responses it is being sent", "user_id", userID, "error", err)
		}
	}
}
