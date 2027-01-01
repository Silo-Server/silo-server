package requestsystem

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// keepTimeout bounds the wait for a plugin that was already handed a removal.
// A person is waiting.
const keepTimeout = 10 * time.Second

// KeepWatchlisted takes back what plugins have not dealt with of a person
// taking this title off their watchlist: they want it after all. Call it before
// looking at what is requested. The title needs its TMDB ID, the one thing a
// watchlist names it by.
//
// A plugin may have a removal in hand already. What it then makes of the
// request decides whether to ask again, so this waits for it to finish. One
// that takes longer than keepTimeout can still end the request.
func (s *Store) KeepWatchlisted(ctx context.Context, person Person, title *pluginv1.RequestTitle) error {
	// Locked in the order a delivery locks them (events.Outbox).
	rows, err := s.pool.Query(ctx, `
		DELETE FROM request_system_events e USING (
			SELECT id FROM request_system_events
			WHERE kind = 'watchlist_removed' AND user_id = $1 AND profile_id = $2
			  AND title ->> 'mediaType' = $3 AND title -> 'externalIds' ->> 'tmdb' = $4
			ORDER BY kind, subject FOR UPDATE
		) kept WHERE e.id = kept.id
		RETURNING e.plugin_id, e.capability_id`, person.AccountID, person.ProfileID, title.GetMediaType(), title.GetExternalIds()["tmdb"])
	if err != nil {
		return fmt.Errorf("taking back a watchlist removal: %w", err)
	}
	owners, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Owner])
	if err != nil {
		return fmt.Errorf("taking back a watchlist removal: %w", err)
	}
	if len(owners) == 0 {
		return nil
	}
	plugins, capabilities := make([]string, len(owners)), make([]string, len(owners))
	for i, owner := range owners {
		plugins[i], capabilities[i] = owner.PluginID, owner.CapabilityID
	}
	waiting, cancel := context.WithTimeout(ctx, keepTimeout)
	defer cancel()
	for delay := 20 * time.Millisecond; ; delay = min(2*delay, 500*time.Millisecond) {
		var delivering bool
		err := s.pool.QueryRow(waiting, `
			SELECT EXISTS (
				SELECT 1 FROM request_system_turns t
				JOIN unnest($1::text[], $2::text[]) AS o (plugin_id, capability_id) USING (plugin_id, capability_id)
				WHERE t.deliver_until > clock_timestamp())`, plugins, capabilities).Scan(&delivering)
		if waiting.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("waiting for a watchlist removal: %w", err)
		}
		if !delivering {
			return nil
		}
		select {
		case <-waiting.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}
