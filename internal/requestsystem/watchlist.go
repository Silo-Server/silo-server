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
// request decides whether to ask again, so this waits for it to finish, also
// when the person leaves, and reports that it had to. A plugin that takes longer
// than keepTimeout can still end the request.
func (s *Store) KeepWatchlisted(ctx context.Context, person Person, title *pluginv1.RequestTitle) (waited bool, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keepTimeout+finishTimeout)
	defer cancel()
	late := time.After(keepTimeout)
	for delay := 20 * time.Millisecond; ; delay = min(2*delay, 500*time.Millisecond) {
		inHand, err := s.takeBack(ctx, person, title, false)
		if err != nil || inHand == 0 {
			return waited, err
		}
		waited = true
		select {
		case <-late:
			// Not to be handed over again, at least.
			_, err := s.takeBack(ctx, person, title, true)
			return true, err
		case <-time.After(delay):
		}
	}
}

// takeBack removes the person's waiting removals of the title and returns how
// many stay because a plugin has them in hand, none with all.
func (s *Store) takeBack(ctx context.Context, person Person, title *pluginv1.RequestTitle, all bool) (inHand int, err error) {
	err = pgx.BeginTxFunc(ctx, s.pool, readCommitted, func(tx pgx.Tx) error {
		// Locked first, so a delivery that is taking them is seen below. The
		// order is that of events.WatchlistRemoved.
		rows, err := tx.Query(ctx, `
			SELECT id FROM request_system_events
			WHERE kind = 'watchlist_removed' AND user_id = $1 AND profile_id = $2
			  AND title ->> 'mediaType' = $3 AND title -> 'externalIds' ->> 'tmdb' = $4
			ORDER BY plugin_id, capability_id, subject FOR UPDATE`,
			person.AccountID, person.ProfileID, title.GetMediaType(), title.GetExternalIds()["tmdb"])
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ids) == 0 {
			return err
		}
		tag, err := tx.Exec(ctx, `
			DELETE FROM request_system_events e
			WHERE e.id = ANY($1) AND ($2 OR NOT EXISTS (
				SELECT 1 FROM request_system_turns t
				WHERE t.plugin_id = e.plugin_id AND t.capability_id = e.capability_id
				  AND t.deliver_claim = e.handed_claim AND t.deliver_until > clock_timestamp()))`, ids, all)
		inHand = len(ids) - int(tag.RowsAffected())
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("taking back a watchlist removal: %w", err)
	}
	return inHand, nil
}
