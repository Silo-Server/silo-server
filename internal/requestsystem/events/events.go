// Package events keeps what a request_system.v1 plugin has to be told until
// the plugin says it has dealt with it: a title changed in the library, an
// account or profile with requests was deleted, or a requested title left its
// watchlist.
//
// An event is stored in the transaction that causes it and delivered at least
// once, under the same ID each time. While one waits, a newer event about the
// same title or person replaces it under a new ID, so acknowledging the older
// one never loses the newer. That also bounds what a plugin that is down for
// days leaves behind.
//
// Deletions of accounts and profiles are recorded by a database trigger
// (request_system_person_removed), whatever code deletes them.
package events

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// DeliverInterval is how often each server calls Deliver. A pass with nothing
// to do is one indexed query.
const DeliverInterval = 5 * time.Second

const (
	// The wait after a call the plugin did not answer, doubled each time.
	minPluginRetry = 5 * time.Second
	maxPluginRetry = 5 * time.Minute
	// The wait for an event the plugin answered without acknowledging it,
	// doubled each time. It holds up no other event.
	minEventRetry = 30 * time.Second
	maxEventRetry = time.Hour
)

const (
	kindLibraryChanged   = "library_changed"
	kindPersonRemoved    = "person_removed"
	kindWatchlistRemoved = "watchlist_removed"
)

// Execer is a transaction or the pool.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// replaceWaiting makes a new event take the place of a waiting one. The new
// ID keeps a delivery in progress from acknowledging it. That the plugin may be
// at work on the old one stays noted (handed_claim).
const replaceWaiting = `
	ON CONFLICT (plugin_id, capability_id, kind, subject) DO UPDATE
	SET id = gen_random_uuid()::text, title = EXCLUDED.title, created_at = now(), attempts = 0, retry_at = now()`

// LibraryChanged records, in the caller's transaction, that these titles
// changed in the library. subjects names each title for replacing an event
// that is still waiting.
func LibraryChanged(ctx context.Context, tx pgx.Tx, owner requestsystem.Owner, subjects []string, titles []*pluginv1.RequestTitle) error {
	encoded := make([]string, len(titles))
	for i, title := range titles {
		raw, err := protojson.Marshal(title)
		if err != nil {
			return fmt.Errorf("encoding a changed title: %w", err)
		}
		encoded[i] = string(raw)
	}
	// In subject order, as finishing a delivery locks them.
	if _, err := tx.Exec(ctx, `
		INSERT INTO request_system_events (plugin_id, capability_id, kind, subject, title)
		SELECT $1, $2, '`+kindLibraryChanged+`', w.subject, w.title::jsonb
		FROM unnest($3::text[], $4::text[]) AS w(subject, title)
		ORDER BY w.subject`+replaceWaiting, owner.PluginID, owner.CapabilityID, subjects, encoded); err != nil {
		return fmt.Errorf("recording library changes: %w", err)
	}
	return nil
}

// WatchlistRemoved records that a person took a title off their watchlist, for
// every plugin that has a request of theirs for it that is not over: one that
// is not in use hears of it when it is back. Pass the transaction that removes
// the entry when there is one. ids are the title's external IDs by provider.
func WatchlistRemoved(ctx context.Context, db Execer, person requestsystem.Person, mediaType string, ids map[string]string) error {
	keys := make([]string, 0, len(ids))
	for provider, id := range ids {
		if id != "" {
			keys = append(keys, mediaType+":"+provider+":"+id)
		}
	}
	// One event per request's title, named as the plugin named it.
	if _, err := db.Exec(ctx, `
		INSERT INTO request_system_events (plugin_id, capability_id, kind, subject, user_id, profile_id, title)
		SELECT r.plugin_id, r.capability_id, '`+kindWatchlistRemoved+`', $1::int || ':' || $2 || ':' || md5(array_to_string(r.title_keys, E'\n')), $1, $2, r.title
		FROM (
			SELECT DISTINCT ON (plugin_id, capability_id, title_keys) plugin_id, capability_id, title_keys,
				jsonb_build_object('mediaType', media_type, 'externalIds', external_ids, 'name', name, 'year', year) AS title
			FROM request_system_records
			WHERE user_id = $1 AND profile_id = $2 AND title_keys && $3 AND phase <> 'ended'
			ORDER BY plugin_id, capability_id, title_keys, created_at DESC
		) r
		ORDER BY 1, 2, 4`+replaceWaiting,
		person.AccountID, person.ProfileID, keys); err != nil {
		return fmt.Errorf("recording a watchlist removal: %w", err)
	}
	return nil
}

// Open returns the running plugin, starting it if need be. Deliver calls it
// only when an event is due.
type Open func(ctx context.Context) (requestsystem.Plugin, error)

// Outbox delivers events. Its methods are safe to call from several servers
// at once.
type Outbox struct {
	pool *pgxpool.Pool
}

// NewOutbox creates the outbox.
func NewOutbox(pool *pgxpool.Pool) *Outbox { return &Outbox{pool: pool} }

// KeepOnly forgets what every plugin but the active one was told about the
// library and the changes that wait for it: one that becomes active again is
// told what is there then. That a person was removed or took a title off their
// watchlist is told only once, so it waits until the plugin is back. nil means
// no plugin runs requests. Call it before each delivery pass, but not when the
// active plugin could not be determined. A server that has not noticed a switch
// yet leaves the new plugin's rows alone.
func (o *Outbox) KeepOnly(ctx context.Context, active *requestsystem.Owner) error {
	var owner requestsystem.Owner // names no plugin
	if active != nil {
		owner = *active
	}
	// Events go before what the plugin was told: a change recorded in between is
	// then told once more, and not lost.
	for _, forget := range []struct{ table, rows string }{
		{"request_system_events", "kind = '" + kindLibraryChanged + "'"},
		{"request_system_library", "true"},
		// Someone may be waiting for a delivery that is still under way.
		{"request_system_turns", "(deliver_until IS NULL OR deliver_until <= now())"},
	} {
		// A locked row belongs to someone who is about to be done with it.
		if _, err := o.pool.Exec(ctx, `
			DELETE FROM `+forget.table+` t USING (
				SELECT ctid FROM `+forget.table+` WHERE `+forget.rows+` AND (plugin_id, capability_id) <> ($1, $2)
					AND (plugin_id, capability_id) NOT IN (SELECT plugin_id, capability_id FROM request_system_settings WHERE plugin_id IS NOT NULL)
				FOR UPDATE SKIP LOCKED
			) old WHERE t.ctid = old.ctid`,
			owner.PluginID, owner.CapabilityID); err != nil {
			return fmt.Errorf("forgetting events of inactive request plugins: %w", err)
		}
	}
	return nil
}

// Deliver hands the plugin every event that is due, oldest first, and reports
// how many it acknowledged. One server delivers for a plugin at a time; a call
// that finds another at it does nothing. timeout bounds one call to the
// plugin. After an error the plugin is left alone for a while, longer each
// time, and then gets the events one by one: one it cannot take is put off
// and holds up no other.
func (o *Outbox) Deliver(ctx context.Context, owner requestsystem.Owner, open Open, timeout time.Duration) (int, error) {
	// The turn outlives the call: a plugin that ran out of time may still be
	// at work on the events.
	turn := timeout + timeout/4
	claim, failures, err := o.claim(ctx, owner, turn)
	if err != nil || claim == "" {
		return 0, err
	}
	batch := contract.MaxEvents
	if failures > 0 {
		batch = 1
	}
	// A server on its way out still gives the turn back.
	settle := context.WithoutCancel(ctx)
	delivered, callErr := o.deliver(ctx, owner, open, timeout, claim, turn, batch)
	if ctx.Err() != nil {
		callErr = nil // it is this server that stopped, not the plugin
	}
	if _, err := o.pool.Exec(settle, `
		UPDATE request_system_turns SET deliver_claim = NULL, deliver_until = NULL,
			failures = CASE WHEN $4 THEN failures + 1 ELSE 0 END,
			retry_at = CASE WHEN $4 THEN now() + make_interval(secs => LEAST($6, $5 * power(2, LEAST(failures, 20)))) END
		WHERE plugin_id = $1 AND capability_id = $2 AND deliver_claim = $3`,
		owner.PluginID, owner.CapabilityID, claim, callErr != nil, minPluginRetry.Seconds(), maxPluginRetry.Seconds()); err != nil {
		return delivered, errors.Join(callErr, fmt.Errorf("ending event delivery: %w", err))
	}
	return delivered, callErr
}

// claim takes the turn to deliver and says how often in a row the plugin
// failed. It returns "" when nothing is due, the plugin is being left alone,
// or another server has the turn.
func (o *Outbox) claim(ctx context.Context, owner requestsystem.Owner, turn time.Duration) (string, int, error) {
	claim, failures := uuid.NewString(), 0
	err := o.pool.QueryRow(ctx, `
		INSERT INTO request_system_turns AS t (plugin_id, capability_id, deliver_claim, deliver_until)
		SELECT $1, $2, $3, now() + make_interval(secs => $4)
		WHERE EXISTS (SELECT 1 FROM request_system_events WHERE plugin_id = $1 AND capability_id = $2 AND retry_at <= now())
		ON CONFLICT (plugin_id, capability_id) DO UPDATE
		SET deliver_claim = EXCLUDED.deliver_claim, deliver_until = EXCLUDED.deliver_until
		WHERE (t.deliver_until IS NULL OR t.deliver_until <= now()) AND (t.retry_at IS NULL OR t.retry_at <= now())
		RETURNING failures`,
		owner.PluginID, owner.CapabilityID, claim, turn.Seconds()).Scan(&failures)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("claiming event delivery: %w", err)
	}
	return claim, failures, nil
}

func (o *Outbox) deliver(ctx context.Context, owner requestsystem.Owner, open Open, timeout time.Duration, claim string, turn time.Duration, batch int) (int, error) {
	plugin, err := open(ctx)
	if err != nil {
		return 0, fmt.Errorf("starting the request plugin: %w", err)
	}
	delivered := 0
	// Each round removes or puts off every event it reads.
	for {
		events, err := o.take(ctx, owner, claim, turn, batch)
		if err != nil || len(events) == 0 {
			return delivered, err
		}
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		response, err := plugin.Handle(callCtx, events)
		cancel()
		if err != nil {
			err = fmt.Errorf("handing events to the request plugin: %w", err)
			if batch == 1 && ctx.Err() == nil {
				_, putOff := o.settle(ctx, events, nil)
				err = errors.Join(err, putOff)
			}
			return delivered, err
		}
		n, err := o.settle(ctx, events, response.GetHandledIds())
		if err != nil {
			return delivered, err
		}
		delivered += n
	}
}

// take returns the events that are due, oldest first, marked as in the hands of
// this delivery, and extends its turn. It returns none when another server took
// over: starting the plugin, or the last round, can have taken that long.
func (o *Outbox) take(ctx context.Context, owner requestsystem.Owner, claim string, turn time.Duration, limit int) (events []*pluginv1.RequestEvent, err error) {
	err = pgx.BeginFunc(ctx, o.pool, func(tx pgx.Tx) error {
		// The turn is locked before events, as library.Watcher does. Nobody takes
		// it over while this waits for an event.
		held, err := tx.Exec(ctx, `
			SELECT FROM request_system_turns WHERE plugin_id = $1 AND capability_id = $2 AND deliver_claim = $3 FOR UPDATE`,
			owner.PluginID, owner.CapabilityID, claim)
		if err != nil || held.RowsAffected() == 0 {
			return err
		}
		// Chosen by age, and then locked in the order writers take them.
		rows, err := tx.Query(ctx, `
			WITH due AS MATERIALIZED (
				SELECT id FROM request_system_events
				WHERE plugin_id = $1 AND capability_id = $2 AND retry_at <= now()
				ORDER BY created_at, id
				LIMIT $3
			), taken AS (
				UPDATE request_system_events e SET handed_claim = $4
				FROM (SELECT id FROM request_system_events WHERE id IN (SELECT id FROM due) ORDER BY kind, subject FOR UPDATE) w
				WHERE e.id = w.id
				RETURNING e.id, e.kind, e.user_id, e.profile_id, e.title, e.created_at
			)
			SELECT id, kind, COALESCE(user_id::text, ''), COALESCE(profile_id, ''), COALESCE(title, '{}')
			FROM taken ORDER BY created_at, id`, owner.PluginID, owner.CapabilityID, limit, claim)
		if err != nil {
			return err
		}
		if events, err = pgx.CollectRows(rows, scanEvent); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE request_system_turns SET deliver_until = clock_timestamp() + make_interval(secs => $3)
			WHERE plugin_id = $1 AND capability_id = $2`, owner.PluginID, owner.CapabilityID, turn.Seconds())
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("taking request events: %w", err)
	}
	return events, nil
}

func scanEvent(row pgx.CollectableRow) (*pluginv1.RequestEvent, error) {
	event := &pluginv1.RequestEvent{}
	var kind, account, profile string
	var raw []byte
	if err := row.Scan(&event.Id, &kind, &account, &profile, &raw); err != nil {
		return nil, err
	}
	title := &pluginv1.RequestTitle{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, title); err != nil {
		return nil, fmt.Errorf("title of request event %s: %w", event.Id, err)
	}
	switch kind {
	case kindLibraryChanged:
		event.Event = &pluginv1.RequestEvent_LibraryChanged{LibraryChanged: title}
	case kindPersonRemoved:
		event.Event = &pluginv1.RequestEvent_PersonRemoved{PersonRemoved: &pluginv1.RequestPersonRemoved{
			AccountId: account, ProfileId: profile,
		}}
	case kindWatchlistRemoved:
		event.Event = &pluginv1.RequestEvent_WatchlistRemoved{WatchlistRemoved: &pluginv1.RequestWatchlistRemoved{
			AccountId: account, ProfileId: profile, Title: title,
		}}
	}
	return event, nil
}

// settle removes the events the plugin acknowledged, reports how many, and
// puts the others off. An event replaced meanwhile has another ID and stays.
func (o *Outbox) settle(ctx context.Context, events []*pluginv1.RequestEvent, handled []string) (int, error) {
	var done, again []string
	for _, event := range events {
		if slices.Contains(handled, event.GetId()) {
			done = append(done, event.GetId())
		} else {
			again = append(again, event.GetId())
		}
	}
	// Locked in the order writers take them.
	const locked = `(SELECT id FROM request_system_events WHERE id = ANY($1) ORDER BY kind, subject FOR UPDATE) w`
	if _, err := o.pool.Exec(ctx, `DELETE FROM request_system_events e USING `+locked+` WHERE e.id = w.id`, done); err != nil {
		return 0, fmt.Errorf("removing handled request events: %w", err)
	}
	if _, err := o.pool.Exec(ctx, `
		UPDATE request_system_events e SET handed_claim = NULL, attempts = attempts + 1,
			retry_at = now() + make_interval(secs => LEAST($3, $2 * power(2, LEAST(attempts, 20))))
		FROM `+locked+` WHERE e.id = w.id`, again, minEventRetry.Seconds(), maxEventRetry.Seconds()); err != nil {
		return len(done), fmt.Errorf("putting off request events: %w", err)
	}
	return len(done), nil
}
