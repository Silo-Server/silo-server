package requests

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Closed is a local disposition, never a provider status. Use the same
// immutable attempt journal as retirement, including for legacy targets.
const closedAttemptSQL = "(previous_attempts->-1->>'outcome') IS NOT DISTINCT FROM 'closed'"

func (r Request) closable(t Target) bool {
	if r.Outcome != OutcomeActive || (r.Status != StatusQueued && r.Status != StatusDownloading && r.Status != StatusCompleted) || t.Closed {
		return false
	}
	if t.OperationKey != "" {
		return t.Dispatch == dispatchAccepted && isLiveTarget(t)
	}
	if t.ExternalID == "" || t.Status == StatusFailed || (t.LibraryVerified != nil && *t.LibraryVerified) {
		return false
	}
	return len(r.Targets) > 1 || r.State() != StateAvailable
}

func (r Request) CanCloseQueued() bool {
	for _, t := range r.Targets {
		if t.Dispatch == dispatchSending || t.Dispatch == dispatchUncertain {
			return false
		}
	}
	return slices.ContainsFunc(r.Targets, r.closable)
}

func (r Request) CanCloseCopy(t Target) bool {
	return len(r.Targets) > 1 && r.closable(t)
}

// CloseQueued stops local tracking. A zero target ID means the entire request.
// No provider operations are sent and the original external IDs are retained.
func (s *Service) CloseQueued(ctx context.Context, viewer Viewer, requestID string, targetID int64, attempt int) (*Request, error) {
	if !viewer.IsAdmin {
		return nil, ErrForbidden
	}
	repo, ok := s.store.(*Repository)
	if !ok || targetID < 0 || attempt < 0 || targetID == 0 && attempt != 0 {
		return nil, ErrInvalidState
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	original, err := repo.GetRequestDetail(ctx, requestID)
	if err != nil {
		return nil, err
	}
	if !original.hasPlannedOrders() {
		if err = s.attachLibraryContent(ctx, original); err != nil {
			return nil, err
		}
		if err = s.attachLegacyCopies(ctx, original); err != nil {
			return nil, err
		}
	}
	tx, err := repo.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = lockTitle(ctx, tx, original); err != nil {
		return nil, err
	}
	req, err := lockRequestOrders(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	ids := original.closeIDs(req, targetID, attempt)
	if len(ids) == 0 {
		return nil, ErrInvalidState
	}
	tag, err := tx.Exec(ctx, `UPDATE media_request_targets SET
 previous_attempts=previous_attempts||jsonb_build_object('attempt',attempt,'outcome','closed','operation_key',operation_key,'external_id',external_id,'at',now()),
 dispatch=CASE WHEN operation_key IS NULL THEN '' ELSE 'rejected' END,
 status='failed',last_error='',updated_at=now(),`+clearTargetDownload+`
 WHERE request_id=$1 AND id=ANY($2) AND NOT (`+closedAttemptSQL+`)`, requestID, ids)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != int64(len(ids)) {
		return nil, ErrInvalidState
	}
	if err = repo.afterClose(ctx, tx, req, targetID, viewer); err != nil {
		return nil, err
	}
	event, msg := "request_closed", "Closed outstanding copies in Silo."
	if targetID != 0 {
		event, msg = "copy_closed", fmt.Sprintf("Closed copy %d in Silo.", targetID)
	}
	if err = repo.recordEvent(ctx, tx, requestID, event, viewer, msg); err != nil {
		return nil, err
	}
	updated, err := lockRequestOrders(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	// The close never changes target IDs, order or catalog evidence. Keep
	// the legacy verdicts used to decide which copies could be closed.
	for i := range updated.Targets {
		updated.Targets[i].LibraryVerified = original.Targets[i].LibraryVerified
	}
	return s.withLibraryContent(ctx, updated), nil
}

// Recheck the catalog snapshot against the locked rows. A plan may have
// gained an in-flight order or finished while the admin was confirming.
func (r Request) closeIDs(current *Request, targetID int64, attempt int) []int64 {
	if !r.UpdatedAt.Equal(current.UpdatedAt) || len(r.Targets) != len(current.Targets) || targetID == 0 && !r.CanCloseQueued() {
		return nil
	}
	var ids []int64
	for i, t := range current.Targets {
		old := r.Targets[i]
		if old.ID != t.ID || old.Status != t.Status || old.Attempt != t.Attempt || old.Dispatch != t.Dispatch {
			return nil
		}
		whole := targetID == 0 && (r.closable(old) || t.Dispatch == dispatchPrepared)
		copyOnly := t.ID == targetID && t.Attempt == attempt && r.CanCloseCopy(old)
		if whole || copyOnly {
			ids = append(ids, t.ID)
			current.Targets[i].Closed = true
		}
	}
	return ids
}

func (r *Repository) afterClose(ctx context.Context, tx pgx.Tx, req *Request, targetID int64, viewer Viewer) error {
	remaining := slices.DeleteFunc(req.Targets, func(t Target) bool { return t.Closed })
	if len(remaining) == 0 || targetID == 0 && req.Status != StatusCompleted {
		return cancelClosed(ctx, tx, req)
	}
	// If only automatic extras survive, they now decide when the request
	// finishes. The host flag changes, never the serialized provider job.
	if !slices.ContainsFunc(remaining, func(t Target) bool { return !t.Optional }) {
		tag, err := tx.Exec(ctx, `UPDATE media_request_targets SET job=`+promotedJobSQL+`
  WHERE request_id=$1 AND job->>'optional'='true' AND status<>'failed'`, req.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return cancelClosed(ctx, tx, req)
		}
		for i := range remaining {
			if remaining[i].Status != StatusFailed {
				remaining[i].Optional = false
			}
		}
	}
	if err := narrowSelection(ctx, tx, req, remaining); err != nil {
		return err
	}
	_, err := r.recomputeAggregate(ctx, tx, req.ID, viewer)
	return err
}

const promotedJobSQL = `(job - 'optional') || '{"promoted":true}'::jsonb`

func cancelClosed(ctx context.Context, tx pgx.Tx, req *Request) error {
	if _, err := tx.Exec(ctx, `UPDATE media_requests SET outcome='cancelled',last_error='',outcome_reason='Closed by an administrator.',updated_at=now() WHERE id=$1`, req.ID); err != nil {
		return err
	}
	return forgetTitleFollows(ctx, tx, req)
}

// Preserve the original binding for explicit retry planning. Only the
// surviving versions reserve this title and determine completion.
func narrowSelection(ctx context.Context, tx pgx.Tx, req *Request, remaining []Target) error {
	choices := &req.RequesterChoices
	changed, err := narrowResults(choices, remaining)
	if err != nil {
		return err
	}
	intent := choices.Intent
	if intent != nil {
		next, err := choices.remainingIntent(targetVersion(remaining, false), changed)
		if err != nil {
			return err
		}
		if next != intent && choices.OriginalIntent == nil {
			choices.OriginalIntent = intent
		}
		choices.Intent = next
	}
	if !changed && choices.Intent == intent {
		return nil
	}
	_, err = tx.Exec(ctx, `UPDATE media_requests SET requester_choices=$2 WHERE id=$1`, req.ID, req.RequesterChoices)
	return err
}

func narrowResults(c *RequesterChoices, remaining []Target) (bool, error) {
	if len(c.RequiredResults) == 0 {
		return false, nil
	}
	results, ok := plannedResults(remaining, false)
	if !ok || len(results) == 0 {
		return false, ErrInvalidState
	}
	if sameResults(c.RequiredResults, results) {
		return false, nil
	}
	for i, result := range results {
		if old := slices.IndexFunc(c.RequiredResults, result.sameIdentity); old >= 0 {
			results[i].Label = c.RequiredResults[old].Label
		}
	}
	if len(c.OriginalResults) == 0 {
		c.OriginalResults = c.RequiredResults
	}
	c.RequiredResults = results
	return true, nil
}

// Keep the selected result first whenever it survives. Closing the primary
// must also release its unique selection key for a future request.
func (c RequesterChoices) remainingIntent(tier string, changed bool) (*VersionIntent, error) {
	if !isResultRef(c.Intent.Selection) {
		if tier == versionAutomatic || tier == versionBoth || c.Intent.Selection == tier && len(c.Intent.Includes) == 0 {
			return c.Intent, nil
		}
		return &VersionIntent{Selection: tier, RequiresApproval: c.Intent.RequiresApproval}, nil
	}
	if !changed {
		return c.Intent, nil
	}
	next := &VersionIntent{RequiresApproval: c.Intent.RequiresApproval}
	labels := c.ResultLabels()
	if len(labels) != len(c.Intent.ResultRefs) {
		return nil, ErrInvalidState
	}
	for i, ref := range c.Intent.ResultRefs {
		if !slices.ContainsFunc(c.RequiredResults, func(r resultRequirement) bool { return r.selectionRef() == ref }) {
			continue
		}
		if next.Selection == "" && isResultRef(ref) {
			next.Selection, next.ResultLabel = ref, labels[i]
			continue
		}
		next.ResultRefs = append(next.ResultRefs, ref)
		next.Includes = append(next.Includes, labels[i])
	}
	if next.Selection == "" {
		if len(next.ResultRefs) == 0 || tier == versionAutomatic || !next.matchesResults(c.RequiredResults) {
			return nil, ErrInvalidState
		}
		return &VersionIntent{Selection: tier, RequiresApproval: next.RequiresApproval}, nil
	}
	next.ResultRefs = append([]string{next.Selection}, next.ResultRefs...)
	if !next.matchesResults(c.RequiredResults) {
		return nil, ErrInvalidState
	}
	return next, nil
}
