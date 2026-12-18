package requests

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
)

// The title row is stable across cancellation, failure and re-requests. Take
// an account's quota lock (if needed), then this lock, then selection rows.
// All admissions use a fresh statement snapshot after waiting for the lock.
func lockTitle(ctx context.Context, tx pgx.Tx, req *Request) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO media_request_titles (media_type, provider, tmdb_id)
		VALUES ($1,'tmdb',$2) ON CONFLICT DO NOTHING`, req.MediaType, req.TMDBID); err != nil {
		return fmt.Errorf("create request title: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		SELECT set_config('silo.request_selection', $3, true)
		FROM media_request_titles WHERE media_type=$1 AND provider='tmdb' AND tmdb_id=$2 FOR UPDATE`,
		req.MediaType, req.TMDBID, req.ID); err != nil {
		return fmt.Errorf("lock request title: %w", err)
	}
	return nil
}

// An optional copy can still be queued after all required work completed.
// Reserve only that outstanding copy. It is not a new followable request.
const liveSelections = `outcome='active' AND (status<>'completed' OR EXISTS (
	SELECT 1 FROM media_request_targets t WHERE t.request_id = media_requests.id
	AND t.status IN ('queued','downloading') AND t.job->>'optional' = 'true'))`

func readSelections(ctx context.Context, tx pgx.Tx, media MediaType, ids []int, locked bool) (map[int][]*Request, error) {
	out := map[int][]*Request{}
	if len(ids) == 0 {
		return out, nil
	}
	query := requestSelectSQL() + ` WHERE media_type=$1 AND provider='tmdb' AND tmdb_id=ANY($2)
		AND (` + liveSelections
	if locked {
		query += ` OR outcome='failed'`
	}
	query += `) ORDER BY created_at,id`
	if locked {
		query += ` FOR UPDATE`
	}
	rows, err := tx.Query(ctx, query, media, ids)
	if err != nil {
		return nil, err
	}
	selections, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Request, error) {
		return scanRequest(row)
	})
	if err != nil {
		return nil, err
	}
	requestIDs := make([]string, len(selections))
	for i, req := range selections {
		requestIDs[i] = req.ID
	}
	targets, err := listTargetsForRequests(ctx, tx, requestIDs)
	if err != nil {
		return nil, err
	}
	for _, req := range selections {
		req.Targets = targets[req.ID]
		if req.Status == StatusCompleted && req.Outcome == OutcomeActive {
			req.Targets = slices.DeleteFunc(req.Targets, func(t Target) bool { return !t.Optional || !isLiveTarget(t) })
			req.RequesterChoices = RequesterChoices{}
			if len(req.Targets) == 0 {
				continue
			}
		}
		out[req.TMDBID] = append(out[req.TMDBID], req)
	}
	return out, nil
}

// ListActiveSelections reads the selections and their orders together so
// that another worker cannot change the observed version between reads.
func (r *Repository) ListActiveSelections(ctx context.Context, media MediaType, ids []int) (map[int][]*Request, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	out, err := readSelections(ctx, tx, media, ids, false)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func checkSelection(ctx context.Context, tx pgx.Tx, candidate *Request, automatic bool) ([]string, error) {
	var failed []string
	selections, err := readSelections(ctx, tx, candidate.MediaType, []int{candidate.TMDBID}, true)
	if err != nil {
		return nil, err
	}
	for _, other := range selections[candidate.TMDBID] {
		if other.ID == candidate.ID {
			continue
		}
		if other.Outcome == OutcomeFailed {
			if requestVersion(other, false) == requestVersion(candidate, false) &&
				slices.Equal(normalizeSeasons(other.Seasons), normalizeSeasons(candidate.Seasons)) {
				failed = append(failed, other.ID)
			}
			continue
		}
		if automatic && other.Status != StatusCompleted || selectionOverlap(candidate, other) {
			return nil, ErrAlreadyRequested
		}
	}
	return failed, nil
}
