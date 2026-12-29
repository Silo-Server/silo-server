package jellycompat

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

type playbackSessionExpirer interface {
	DeleteExpired(ctx context.Context) (int64, error)
}

func cleanupExpiredCompatState(ctx context.Context, repo *SessionRepository, playbackExpirer playbackSessionExpirer, now time.Time) (int, int64, error) {
	var (
		authDeleted     int
		playbackDeleted int64
		authErr         error
		playbackErr     error
	)
	if repo != nil {
		authDeleted, authErr = repo.DeleteExpired(ctx, now)
	}
	if playbackExpirer != nil {
		playbackDeleted, playbackErr = playbackExpirer.DeleteExpired(ctx)
	}
	return authDeleted, playbackDeleted, errors.Join(authErr, playbackErr)
}

// StartSessionCleanupWithPlaybackStore also sweeps expired durable playback
// negotiation rows and batches of expired device registrations within each tick's deadline.
// Once, at startup, it shortens stored sessions that would outlast sessionTTL;
// a tick retries that only after a failure. Repeating it would let a server
// still running with a shorter limit cut sessions it does not serve. A session
// stored with a longer expiry later is shortened by its next lookup.
func StartSessionCleanupWithPlaybackStore(ctx context.Context, repo *SessionRepository, playbackStore CompatPlaybackStore, deviceProfiles *DeviceProfileStore, sessionTTL, interval time.Duration) {
	playbackExpirer, _ := playbackStore.(playbackSessionExpirer)
	if repo == nil && playbackExpirer == nil && deviceProfiles == nil {
		return
	}
	uncapped := repo != nil && sessionTTL > 0
	capSessions := func() {
		if !uncapped {
			return
		}
		capCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := repo.CapExpiry(capCtx, time.Now(), sessionTTL); err != nil {
			slog.WarnContext(ctx, "jellycompat session limit not applied", "component", "jellycompat", "error", err)
			return
		}
		uncapped = false
	}
	go func() {
		capSessions()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				capSessions()
				cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				authDeleted, playbackDeleted, err := cleanupExpiredCompatState(cleanupCtx, repo, playbackExpirer, time.Now())
				var profilesDeleted int64
				if deviceProfiles != nil {
					var profileErr error
					profilesDeleted, profileErr = cleanupExpiredDeviceProfiles(cleanupCtx, deviceProfiles)
					err = errors.Join(err, profileErr)
				}
				cancel()
				if err != nil {
					slog.WarnContext(ctx, "jellycompat session cleanup failed", "component", "jellycompat", "error", err)
					continue
				}
				if authDeleted > 0 || playbackDeleted > 0 || profilesDeleted > 0 {
					slog.DebugContext(ctx, "jellycompat session cleanup", "component", "jellycompat", "auth_sessions", authDeleted, "playback_sessions", playbackDeleted, "device_profiles", profilesDeleted)
				}
			}
		}
	}()
}

func cleanupExpiredDeviceProfiles(ctx context.Context, store playbackSessionExpirer) (int64, error) {
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		deleted, err := store.DeleteExpired(ctx)
		total += deleted
		if err != nil || deleted < deviceProfileExpiryBatchSize {
			return total, err
		}
	}
}
