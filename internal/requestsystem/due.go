package requestsystem

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// DueRecord is a record whose due_at has passed, claimed by one server.
type DueRecord struct {
	ID       string
	Revision int64
	// DueAt is the time that passed. With the ID it names the event: it is
	// the same on every delivery until the plugin sets another.
	DueAt time.Time
	// Claim is this delivery's. A later claim of the record has another.
	Claim string
}

// ClaimDue takes up to limit due records for the caller, longest due first.
// No other caller gets them until lease has passed, so a server that dies
// gives its records back. A record stays due until FinishDue, or until the
// plugin commits another due_at.
//
// One that was claimed before and not finished comes after the others and
// alone. If it is what stopped the plugin, it holds up no other.
func (s *Store) ClaimDue(ctx context.Context, owner Owner, limit int, lease time.Duration) ([]DueRecord, error) {
	due, err := s.claimDue(ctx, owner, false, limit, lease)
	if err != nil || len(due) > 0 {
		return due, err
	}
	return s.claimDue(ctx, owner, true, 1, lease)
}

func (s *Store) claimDue(ctx context.Context, owner Owner, again bool, limit int, lease time.Duration) ([]DueRecord, error) {
	claim := uuid.NewString()
	// Materialized, or a plan may run the limited query once for each record,
	// and every run claims others.
	rows, err := s.pool.Query(ctx, `
		WITH due AS MATERIALIZED (
			SELECT id FROM request_system_records
			WHERE plugin_id = $1 AND capability_id = $2 AND due_at <= now()
			  AND (claimed_until IS NULL OR claimed_until <= now()) AND (claim IS NOT NULL) = $6
			ORDER BY due_at, id
			LIMIT $5 FOR UPDATE SKIP LOCKED
		)
		UPDATE request_system_records r
		SET claim = $3, claimed_until = now() + make_interval(secs => $4)
		FROM due
		WHERE r.id = due.id
		RETURNING r.id, r.revision, r.due_at, r.claim`,
		owner.PluginID, owner.CapabilityID, claim, lease.Seconds(), limit, again)
	if err != nil {
		return nil, fmt.Errorf("claiming due request records: %w", err)
	}
	due, err := pgx.CollectRows(rows, pgx.RowToStructByPos[DueRecord])
	if err != nil {
		return nil, fmt.Errorf("claiming due request records: %w", err)
	}
	return due, nil
}

// FinishDue clears due_at of records the plugin has handled. It leaves alone
// a record claimed again since and one whose due_at the plugin changed.
func (s *Store) FinishDue(ctx context.Context, owner Owner, handled []DueRecord) error {
	ids, claims := make([]string, len(handled)), make([]string, len(handled))
	for i, record := range handled {
		ids[i], claims[i] = record.ID, record.Claim
	}
	// Locked in ID order, as a commit locks them.
	if _, err := s.pool.Exec(ctx, `
		UPDATE request_system_records r
		SET due_at = NULL, claim = NULL, claimed_until = NULL
		FROM (
			SELECT o.id FROM request_system_records o
			JOIN unnest($3::text[], $4::text[]) AS h(id, claim) ON h.id = o.id AND h.claim = o.claim
			WHERE o.plugin_id = $1 AND o.capability_id = $2
			ORDER BY o.id FOR UPDATE OF o
		) done
		WHERE r.id = done.id`, owner.PluginID, owner.CapabilityID, ids, claims); err != nil {
		return fmt.Errorf("finishing due request records: %w", err)
	}
	return nil
}
