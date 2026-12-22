package issues

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// Status between Silo and the tracker: pushing Silo's changes, reading the
// tracker's back, and settling status generations after a lost answer or a
// restore.

// push sends the issue's Silo status to the tracker. The attempted status is
// recorded first, so a pull that sees it after a lost answer takes it as this
// push landing rather than a change in the tracker. An earlier attempt with
// another status that was never confirmed may still land after this one, so
// it is kept as unsettled for pushSettleWindow.
func (w *TrackerWorker) push(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) error {
	mapped := StatusOpen
	if c.Status != StatusOpen {
		mapped = StatusResolved
	}
	gen := c.desiredGen
	if err := w.write(ctx, c, `
		push_unsettled_status = CASE WHEN push_attempted_status NOT IN ('', $1) THEN push_attempted_status ELSE push_unsettled_status END,
		push_unsettled_until = CASE WHEN push_attempted_status NOT IN ('', $1) THEN now() + $3::interval ELSE push_unsettled_until END,
		push_attempted_status = $1, push_attempted_gen = $2`, mapped, gen, pushSettleWindow.String()); err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, trackerCallTimeout)
	resp, err := b.client.SetIssueStatus(callCtx, &pluginv1.SetTrackerIssueStatusRequest{
		Connection: b.wire, ExternalId: c.Tracker.ExternalID, Status: mapped,
		Generation: gen, OperationId: c.ID + ":" + strconv.FormatInt(gen, 10),
	})
	cancel()
	if err != nil {
		return w.backoff(ctx, c, "The tracker plugin didn't respond.", res)
	}
	switch resp.GetOutcome() {
	case outcomeDone:
	case outcomeMissing:
		return w.countMissing(ctx, c, res)
	case outcomeRetry:
		return w.backoffAfter(ctx, c, b.text(resp.GetMessage(), "The tracker asked Silo to try the status change again later."), res,
			retryAfter(resp))
	default:
		return w.backoff(ctx, c, "The tracker plugin didn't confirm the status change.", res)
	}
	res.Pushed++
	// The tracker may keep the issue as it is (an automated tracker's failed
	// repair) and say which status it kept: that is what it shows now, so
	// reading it later is no change and Silo's status stands.
	seen := mapped
	if kept := resp.GetStatus(); kept == StatusOpen || kept == StatusResolved {
		seen = kept
	}
	// Acknowledge only the generation sent: a change made during the call
	// keeps the push due.
	return w.write(ctx, c, `remote_status_seen = $1, pushed_status_gen = GREATEST(pushed_status_gen, $2),
		push_attempted_status = '', push_attempted_gen = 0, tracker_attempts = 0, missing_count = 0, last_tracker_error = '',
		next_tracker_at = CASE WHEN desired_status_gen > GREATEST(pushed_status_gen, $2) THEN now() ELSE NULL END`, seen, gen)
}

// runSync checks synced issues in rotation, the longest unchecked first, so
// every one is checked in turn however many are open, and a reopen in the
// tracker is seen within 30 days of the close.
func (w *TrackerWorker) runSync(ctx context.Context, b *boundConnection, res *TrackerPassResult) {
	if ctx.Err() != nil {
		return
	}
	token := newLeaseToken()
	rows, err := w.store.pool.Query(ctx, `
		WITH batch AS (
			SELECT i.id FROM media_issues i
			WHERE i.tracker_connection_id = $1 AND `+syncedSQL+`
			  AND (i.last_synced_at IS NULL OR i.last_synced_at < now() - $2::interval)
			  AND (i.tracker_lease_until IS NULL OR i.tracker_lease_until < now())
			  AND `+connectionStillBound("$6")+`
			ORDER BY i.last_synced_at NULLS FIRST, i.id
			LIMIT $3 FOR UPDATE SKIP LOCKED)
		UPDATE media_issues i SET tracker_lease_until = now() + $4::interval, tracker_lease_token = $5
		FROM batch WHERE i.id = batch.id
		RETURNING `+claimedColumns, b.conn.ID, trackerSyncInterval.String(), trackerSyncBatch, trackerLease.String(), token,
		b.conn.Generation)
	if err != nil {
		w.logger.WarnContext(ctx, "issue tracker sync claim failed", "error", err)
		return
	}
	var batch []claimedIssue
	for rows.Next() {
		c, err := scanClaimed(rows, token)
		if err != nil {
			rows.Close()
			w.logger.WarnContext(ctx, "issue tracker sync scan failed", "error", err)
			return
		}
		c.connGeneration = b.conn.Generation
		batch = append(batch, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		w.logger.WarnContext(ctx, "issue tracker sync claim failed", "error", err)
		return
	}
	if len(batch) == 0 {
		return
	}
	defer func() {
		ids := make([]string, len(batch))
		for i := range batch {
			ids[i] = batch[i].ID
		}
		w.releaseBatch(ctx, ids, token)
	}()
	byExternal := map[string]*claimedIssue{}
	var ids []string
	for i := range batch {
		c := &batch[i]
		if c.trackerNamespace != "" && c.trackerNamespace != b.namespace {
			// Each detach has its own short deadline; none starts once the
			// pass is over, and the rest wait for the next one.
			if ctx.Err() != nil {
				return
			}
			res.Detached++
			_ = w.detach(ctx, c, "The tracker connection now points at a different tracker.")
			continue
		}
		byExternal[c.Tracker.ExternalID] = c
		ids = append(ids, c.Tracker.ExternalID)
	}
	if len(ids) == 0 {
		return
	}
	// Once the batch is claimed, the call gets its whole deadline and its
	// answers their own budget, past the pass's end if need be: otherwise
	// due work that used most of the pass would leave a slow tracker too
	// little time to answer, on every pass. The batch lease covers both.
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), trackerCallTimeout)
	resp, err := b.client.GetIssues(callCtx, &pluginv1.GetTrackerIssuesRequest{Connection: b.wire, ExternalIds: ids})
	cancel()
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncResultBudget)
	defer cancel()
	w.recordSync(recordCtx, b, byExternal, ids, resp, err, res)
}

// recordSync records one sync call's answer for each issue it asked about,
// until ctx (the syncResultBudget) ends; each write also has its own short
// deadline.
func (w *TrackerWorker) recordSync(ctx context.Context, b *boundConnection, byExternal map[string]*claimedIssue, ids []string,
	resp *pluginv1.GetTrackerIssuesResponse, err error, res *TrackerPassResult) {
	inBudget := func() bool { return ctx.Err() == nil }
	if err != nil {
		w.logger.WarnContext(ctx, "issue tracker sync call failed", "connection_id", b.conn.ID, "error", b.text(err.Error(), ""))
		for _, id := range ids {
			if !inBudget() {
				return
			}
			_ = w.write(ctx, byExternal[id], `last_synced_at = now(), last_tracker_error = 'The tracker plugin didn''t respond.'`)
		}
		return
	}
	seen := map[string]bool{}
	for _, state := range resp.GetStates() {
		if !inBudget() {
			return
		}
		c, ok := byExternal[state.GetExternalId()]
		if !ok || seen[state.GetExternalId()] {
			continue
		}
		seen[state.GetExternalId()] = true
		switch state.GetOutcome() {
		case outcomeFound:
			res.Synced++
			if err := w.applyPulled(ctx, c, state.GetStatus(), state.GetStatusGeneration(),
				b.info.Descriptor.GetReportsStatusGenerations()); err != nil {
				w.logger.WarnContext(ctx, "issue tracker status apply failed", "issue_id", c.ID, "error", err)
			}
			if err := w.recordNote(ctx, b, c, state.GetNote()); err != nil && !errors.Is(err, errFenced) {
				w.logger.WarnContext(ctx, "issue tracker note failed", "issue_id", c.ID, "error", err)
			}
		case outcomeMissing:
			_ = w.countMissing(ctx, c, res)
		default:
			_ = w.write(ctx, c, `last_synced_at = now(), last_tracker_error = $1`, b.text(state.GetMessage(), "Couldn't read the status from the tracker."))
		}
	}
	// An id the plugin left out counts as an error, as the SDK says.
	for _, id := range ids {
		if !inBudget() {
			return
		}
		if !seen[id] {
			_ = w.write(ctx, byExternal[id], `last_synced_at = now(), last_tracker_error = 'The tracker plugin didn''t return this issue''s status.'`)
		}
	}
}

// applyPulled applies a status read from the tracker. Status is
// edge-triggered: a status equal to the last one seen or set, or to a push
// whose answer was lost, is not a change in the tracker. Nor is one equal to
// an unsettled push a newer one replaced: that push landed late, and Silo's
// status is sent again.
func (w *TrackerWorker) applyPulled(ctx context.Context, c *claimedIssue, remote string, statusGen int64, generations bool) error {
	if remote != StatusOpen && remote != StatusResolved {
		return w.write(ctx, c, `last_synced_at = now()`)
	}
	if c.rebase {
		if err := w.rebase(ctx, c, statusGen); err != nil {
			return err
		}
		// A status change still wanted was renumbered above the tracker's
		// generation so the tracker takes it: send it, rather than taking
		// what the tracker shows as a change that replaces it.
		if c.desiredGen > c.pushedGen {
			return w.write(ctx, c, `last_synced_at = now(), missing_count = 0,
				next_tracker_at = CASE WHEN desired_status_gen > pushed_status_gen THEN now() ELSE next_tracker_at END`)
		}
	}
	if generations {
		return w.applyPulledGeneration(ctx, c, remote, statusGen)
	}
	if remote == c.remoteSeen {
		// A status change still waiting to be sent keeps its error visible.
		return w.write(ctx, c, `last_synced_at = now(), missing_count = 0,
			last_tracker_error = CASE WHEN desired_status_gen > pushed_status_gen THEN last_tracker_error ELSE '' END`)
	}
	if c.attemptedStatus != "" && remote == c.attemptedStatus {
		return w.write(ctx, c, `remote_status_seen = $1, pushed_status_gen = GREATEST(pushed_status_gen, push_attempted_gen),
			push_attempted_status = '', push_attempted_gen = 0, last_synced_at = now(), missing_count = 0, last_tracker_error = '',
			next_tracker_at = CASE WHEN desired_status_gen > GREATEST(pushed_status_gen, push_attempted_gen) THEN now() ELSE NULL END`, remote)
	}
	if c.unsettledStatus != "" && remote == c.unsettledStatus {
		return w.write(ctx, c, `remote_status_seen = $1, desired_status_gen = desired_status_gen + 1, next_tracker_at = now(),
			last_synced_at = now(), missing_count = 0`, remote)
	}
	return w.applyRemote(ctx, c, remote)
}

// applyRemote applies a change made in the tracker. It wins over a status
// change made in Silo that was waiting to be sent; the timeline shows both.
// The Silo status is read under the issue's lock, so a change made in Silo
// during the tracker call is either seen here or waits for this commit.
func (w *TrackerWorker) applyRemote(ctx context.Context, c *claimedIssue, remote string) error {
	tx, err := w.store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The connection is locked before the issue, the order its own edits
	// take: an edit or a pause either committed before this read, and fences
	// the result, or waits for this commit.
	var connID string
	var generation int64
	var enabled bool
	err = tx.QueryRow(ctx, `SELECT c.id, c.generation, c.enabled FROM issue_tracker_connections c
		WHERE c.id = (SELECT tracker_connection_id FROM media_issues WHERE id = $1) FOR SHARE`, c.ID).
		Scan(&connID, &generation, &enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return errFenced
	}
	if err != nil {
		return err
	}
	var token, status string
	var issueConn *string
	err = tx.QueryRow(ctx, `SELECT tracker_lease_token, status, tracker_connection_id FROM media_issues
		WHERE id = $1 FOR UPDATE`, c.ID).Scan(&token, &status, &issueConn)
	if errors.Is(err, pgx.ErrNoRows) {
		return errFenced
	}
	if err != nil {
		return err
	}
	if token != c.token || issueConn == nil || *issueConn != connID || generation != c.connGeneration || !enabled {
		return errFenced
	}
	var to string
	var from []string
	switch {
	case remote == StatusOpen && status != StatusOpen:
		to, from = StatusOpen, []string{StatusResolved, StatusDismissed}
	case remote == StatusResolved && status == StatusOpen:
		to, from = StatusResolved, []string{StatusOpen}
	}
	settle, note := `pushed_status_gen = desired_status_gen, push_attempted_status = '', push_attempted_gen = 0,
		next_tracker_at = NULL`, ""
	if to != "" {
		applied, err := w.applyTrackerStatus(ctx, tx, c.ID, from, to, remote)
		if err != nil {
			return err
		}
		if !applied {
			// Another open issue covers the same problem, so this one stays
			// closed; Silo is the system of record and sends its status back.
			settle = `desired_status_gen = desired_status_gen + 1, next_tracker_at = now()`
			note = "The tracker reopened this issue while another open issue covers the same problem, so Silo kept it closed."
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE media_issues SET `+settle+`, remote_status_seen = $2, last_synced_at = now(),
		missing_count = 0, last_tracker_error = $3, updated_at = now() WHERE id = $1`, c.ID, remote, note); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// applyTrackerStatus applies a tracker's status change in a savepoint, so a
// reopen that collides with another open issue (applied false) leaves tx
// usable.
func (w *TrackerWorker) applyTrackerStatus(ctx context.Context, tx pgx.Tx, id string, from []string, to, remote string) (bool, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = sp.Rollback(ctx) }()
	_, err = w.store.setStatusTx(ctx, sp, statusChange{IssueID: id, From: from, To: to, Actor: AuthorTracker,
		FromTracker: true, RemoteStatus: remote})
	if errors.Is(err, ErrConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, sp.Commit(ctx)
}

// --- request ----------------------------------------------------------------

// rebase settles a restored issue's status generations against the
// tracker's: the live server may have pushed newer ones after the backup. A
// push still wanted is renumbered above what the tracker holds, so the
// tracker takes it; otherwise Silo counts what the tracker holds as pushed.
// A tracker that reports no generations needs nothing.
func (w *TrackerWorker) rebase(ctx context.Context, c *claimedIssue, statusGen int64) error {
	// The rebase and the read of what it wrote are one transaction, so a
	// failed read leaves the issue to rebase on the next read. The read
	// sees a status change queued after the claim, which raised
	// desired_status_gen beyond what the claim saw; the caller decides from
	// it whether a push is still wanted.
	err := w.inLockedTx(ctx, c, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `UPDATE media_issues SET tracker_generation_rebase = false, updated_at = now(),
			desired_status_gen = CASE WHEN desired_status_gen > pushed_status_gen THEN GREATEST(desired_status_gen, $1::bigint + 1)
				ELSE GREATEST(desired_status_gen, $1::bigint) END,
			pushed_status_gen = CASE WHEN desired_status_gen > pushed_status_gen THEN pushed_status_gen
				ELSE GREATEST(pushed_status_gen, $1::bigint) END,
			push_attempted_status = CASE WHEN $1::bigint > 0 THEN '' ELSE push_attempted_status END,
			push_attempted_gen = CASE WHEN $1::bigint > 0 THEN 0 ELSE push_attempted_gen END
			WHERE id = $2
			RETURNING desired_status_gen, pushed_status_gen, push_attempted_status, push_attempted_gen`, statusGen, c.ID).
			Scan(&c.desiredGen, &c.pushedGen, &c.attemptedStatus, &c.attemptedGen)
	})
	if err != nil {
		return fmt.Errorf("issues: rebase status generations: %w", err)
	}
	c.rebase = false
	return nil
}

// applyPulledGeneration applies a status read from a tracker that reports
// the newest status generation it accepted. A push whose answer was lost is
// acknowledged by the generation alone, so timing never has to be guessed:
// once the tracker holds the attempted generation, that push landed, and a
// different status is a change made in the tracker after it.
func (w *TrackerWorker) applyPulledGeneration(ctx context.Context, c *claimedIssue, remote string, statusGen int64) error {
	if c.attemptedGen > 0 && statusGen >= c.attemptedGen {
		// The tracker holds the push. At exactly its generation, the status
		// it shows is taken as what that push left: the status sent, or one
		// the tracker kept instead (an automated tracker's failed repair).
		// With the answer lost, a change the tracker made itself before this
		// read can't be told from a kept status, and is taken the same way:
		// an administrator's close is never undone by a lost answer. The
		// newest desired generation is read in the write, so a change queued
		// during this read keeps its push due.
		settled := c.attemptedStatus
		if statusGen == c.attemptedGen {
			settled = remote
		}
		if err := w.write(ctx, c, `remote_status_seen = $1, pushed_status_gen = GREATEST(pushed_status_gen, $2::bigint),
			push_attempted_status = '', push_attempted_gen = 0, push_unsettled_status = '', push_unsettled_until = NULL,
			tracker_attempts = 0, last_synced_at = now(), missing_count = 0, last_tracker_error = '',
			next_tracker_at = CASE WHEN desired_status_gen > GREATEST(pushed_status_gen, $2::bigint) THEN now() ELSE NULL END`,
			settled, c.attemptedGen); err != nil {
			return err
		}
		c.remoteSeen, c.pushedGen = settled, max(c.pushedGen, c.attemptedGen)
		c.attemptedStatus, c.attemptedGen = "", 0
	}
	// A status from before the tracker took Silo's last change is older than
	// that change, not a change made in the tracker. A tracker that keeps a
	// finished issue as it is (an automated tracker's failed repair) still
	// records the generation it answered "done" to, so its own later changes
	// read at that generation and are followed.
	if statusGen < c.pushedGen {
		return w.write(ctx, c, `last_synced_at = now(), missing_count = 0`)
	}
	if remote == c.remoteSeen {
		return w.write(ctx, c, `last_synced_at = now(), missing_count = 0,
			last_tracker_error = CASE WHEN desired_status_gen > pushed_status_gen THEN last_tracker_error ELSE '' END`)
	}
	return w.applyRemote(ctx, c, remote)
}

// pullOne reads one claimed issue's status now, as a sync would.
func (w *TrackerWorker) pullOne(ctx context.Context, b *boundConnection, c *claimedIssue, res *TrackerPassResult) error {
	ids := []string{c.Tracker.ExternalID}
	callCtx, cancel := context.WithTimeout(ctx, trackerCallTimeout)
	resp, err := b.client.GetIssues(callCtx, &pluginv1.GetTrackerIssuesRequest{Connection: b.wire, ExternalIds: ids})
	cancel()
	w.recordSync(ctx, b, map[string]*claimedIssue{c.Tracker.ExternalID: c}, ids, resp, err, res)
	if c.rebase {
		// The read didn't settle it (the tracker didn't answer); try again
		// later rather than at once.
		return w.backoff(ctx, c, "Silo couldn't read the tracker's status after a restore.", res)
	}
	return nil
}
