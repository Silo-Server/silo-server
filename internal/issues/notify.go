package issues

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// NotificationSink delivers reporter notices; *notifications.IssueNotifier
// implements it.
type NotificationSink interface {
	CanOpen(ctx context.Context, userID int, profileID, contentID string) (bool, error)
	NotifyReporter(ctx context.Context, notice ReporterNotice) error
}

// ReporterNotice is one timeline entry for one reporter.
type ReporterNotice struct {
	UserID    int
	ProfileID string
	ReportID  string
	Activity  Activity
	Issue     Issue
	// Visible is whether the reporter may open the target now; an invisible
	// notice names nothing.
	Visible bool
}

const (
	// noticeLease is how long a claimed entry stays with one server before
	// another may send it again.
	noticeLease = 2 * time.Minute
	// noticeMaxAttempts failed sends of one entry give up on it.
	noticeMaxAttempts = 6
)

// errNoticeOutOfTime means a pass ran out of time partway through an entry's
// reporters: no failure, the entry goes on from its progress on the next pass.
var errNoticeOutOfTime = errors.New("issues: notice pass out of time")

// DeliverNotifications sends the reporter notices that timeline entries
// queued, at most limit entries per call, and reports how many it finished.
// Each entry is claimed on its own with a lease (notify_after), so servers
// running the pass at once share the work and nothing is held while notices
// go out. Deliveries are deduped per recipient and entry, so an entry sent
// again after a failure or a lost lease tells nobody twice. A failed entry is
// retried later on its own schedule and doesn't hold back the others.
func (s *Service) DeliverNotifications(ctx context.Context, sink NotificationSink, limit int) (int, error) {
	if sink == nil {
		return 0, nil
	}
	done := 0
	var errs []error
	for range limit {
		// Out of time is not a failure: what's left goes on the next pass.
		if ctx.Err() != nil {
			break
		}
		claimed, err := s.deliverOne(ctx, sink)
		if errors.Is(err, errNoticeOutOfTime) || errors.Is(err, errFenced) || (err != nil && ctx.Err() != nil) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
		}
		if !claimed {
			break
		}
		if err == nil {
			done++
		}
	}
	return done, errors.Join(errs...)
}

// deliverOne claims the next due entry and sends it. claimed is false when
// nothing was due or the claim failed. An entry left unfinished (out of time,
// or its lease lost) answers errNoticeOutOfTime or errFenced.
func (s *Service) deliverOne(ctx context.Context, sink NotificationSink) (claimed bool, err error) {
	var id string
	var attempts int
	var lease time.Time
	err = s.store.pool.QueryRow(ctx, `
		WITH next AS (
			SELECT id FROM media_issue_activity
			WHERE notify_state = 'pending' AND notify_after <= now()
			ORDER BY notify_after, created_at, id
			LIMIT 1 FOR UPDATE SKIP LOCKED)
		UPDATE media_issue_activity a SET notify_after = now() + $1::interval
		FROM next WHERE a.id = next.id
		RETURNING a.id, a.notify_attempts, a.notify_after`, noticeLease.String()).Scan(&id, &attempts, &lease)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("issues: claim notice: %w", err)
	}
	// Every outcome is written only while this claim's lease is the one
	// stored: a send that outlived its lease leaves the entry to the server
	// that claimed it next. The writes outlive the pass's own deadline.
	err = s.sendNotice(ctx, sink, id, lease)
	// The pass's deadline can end the send before it reaches a reporter, as
	// it reads the entry; that is running out of time too, not a failure.
	if err != nil && !errors.Is(err, errFenced) && ctx.Err() != nil {
		err = errNoticeOutOfTime
	}
	// The timer starts once the send is over, however long it took.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if errors.Is(err, errNoticeOutOfTime) || errors.Is(err, errFenced) {
		_, _ = s.store.pool.Exec(wctx, `UPDATE media_issue_activity SET notify_after = now()
			WHERE id = $1 AND notify_state = 'pending' AND notify_after = $2`, id, lease)
		return true, err
	}
	if err != nil {
		// Retry later: 1, 2, 4, 8, 16 minutes, then give up.
		_, _ = s.store.pool.Exec(wctx, `
			UPDATE media_issue_activity SET notify_attempts = notify_attempts + 1,
				notify_after = now() + $2::interval,
				notify_state = CASE WHEN notify_attempts + 1 >= $3 THEN 'failed' ELSE 'pending' END
			WHERE id = $1 AND notify_state = 'pending' AND notify_after = $4`,
			id, (time.Minute << min(attempts, 4)).String(), noticeMaxAttempts, lease)
		return true, fmt.Errorf("issues: notify reporters of %s: %w", id, err)
	}
	if _, err := s.store.pool.Exec(wctx, `UPDATE media_issue_activity SET notify_state = 'done'
		WHERE id = $1 AND notify_state = 'pending' AND notify_after = $2`, id, lease); err != nil {
		return true, fmt.Errorf("issues: finish notice: %w", err)
	}
	return true, nil
}

// sendNotice tells each reporter the entry is addressed to, in (user,
// profile) order from where an earlier pass stopped, and records each one
// told under the claim's lease. A reporter who can't be told doesn't hold
// back the ones after them: the pass goes on, the recorded progress stays
// before the first failure so the retry starts there, and the deliveries'
// per-recipient key keeps those already told from hearing twice.
func (s *Service) sendNotice(ctx context.Context, sink NotificationSink, activityID string, lease time.Time) error {
	act, err := scanActivity(s.store.pool.QueryRow(ctx, `SELECT `+activityColumns+` FROM media_issue_activity a`+activityJoins+`
		WHERE a.id = $1`, activityID))
	if err != nil {
		return fmt.Errorf("read entry: %w", err)
	}
	var doneUser *int
	var doneProfile string
	if err := s.store.pool.QueryRow(ctx, `SELECT notify_done_user_id, notify_done_profile_id FROM media_issue_activity
		WHERE id = $1`, activityID).Scan(&doneUser, &doneProfile); err != nil {
		return fmt.Errorf("read progress: %w", err)
	}
	// The entry's issue as it is now: a merge may have moved the entry and its
	// reporters together since it was read, and finding none would end it here.
	query := `SELECT DISTINCT ON (user_id, profile_id) user_id, profile_id, id FROM media_issue_reports
		WHERE issue_id = (SELECT a.issue_id FROM media_issue_activity a WHERE a.id = $1)
		  AND ($2::integer IS NULL OR (user_id, profile_id) > ($2, $3))`
	args := []any{act.ID, doneUser, doneProfile}
	if act.Audience == AudienceReport {
		query += ` AND id = $4`
		args = append(args, act.ReportID)
	}
	query += ` ORDER BY user_id, profile_id, created_at`
	rows, err := s.store.pool.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("list recipients: %w", err)
	}
	recipients, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ReporterNotice, error) {
		var n ReporterNotice
		if err := row.Scan(&n.UserID, &n.ProfileID, &n.ReportID); err != nil {
			return ReporterNotice{}, err
		}
		return n, nil
	})
	if err != nil {
		return fmt.Errorf("list recipients: %w", err)
	}
	// The entry and its reports move together. Read its current issue
	// after collecting recipients so a move doesn't send the old title.
	issue, err := scanIssue(s.store.pool.QueryRow(ctx, `SELECT `+issueColumns+`
		FROM media_issues i JOIN media_issue_activity a ON a.issue_id = i.id WHERE a.id = $1`, act.ID))
	if err != nil {
		return fmt.Errorf("read issue: %w", err)
	}
	act.IssueID = issue.ID
	targetExists, err := s.store.targetExists(ctx, issue.Snapshot)
	if err != nil {
		return fmt.Errorf("check target: %w", err)
	}
	var failed error
	for _, n := range recipients {
		if ctx.Err() != nil {
			return errNoticeOutOfTime
		}
		n.Issue, n.Activity = issue, act
		if err := s.tellReporter(ctx, sink, issue, targetExists, n); err != nil {
			if ctx.Err() != nil {
				return errNoticeOutOfTime
			}
			if failed == nil {
				failed = fmt.Errorf("notify user %d: %w", n.UserID, err)
			}
			continue
		}
		if failed != nil {
			continue // progress stays before the first failure
		}
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		// Dispatch can skip a title that moved after CanOpen. Leave the
		// cursor in place in that case. The delivery key deduplicates a
		// notice that did reach the reporter before the move.
		tag, err := s.store.pool.Exec(wctx, `UPDATE media_issue_activity
			SET notify_done_user_id = $2, notify_done_profile_id = $3
			WHERE id = $1 AND notify_state = 'pending' AND notify_after = $4 AND issue_id = $5
			  AND EXISTS (SELECT 1 FROM media_issues WHERE id = $5 AND target_content_id = $6
			              AND COALESCE(series_content_id, '') = $7)`,
			activityID, n.UserID, n.ProfileID, lease, issue.ID, issue.ContentID, issue.SeriesContentID)
		cancel()
		if err != nil {
			return fmt.Errorf("record progress: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return errFenced
		}
	}
	return failed
}

// tellReporter sends one reporter the notice, unless they made the entry.
// targetExists is whether the target is still in the catalog, the same for
// every reporter.
func (s *Service) tellReporter(ctx context.Context, sink NotificationSink, issue Issue, targetExists bool, n ReporterNotice) error {
	act := n.Activity
	if act.AuthorUserID != nil && *act.AuthorUserID == n.UserID && act.AuthorProfileID == n.ProfileID {
		return nil
	}
	visible, err := sink.CanOpen(ctx, n.UserID, n.ProfileID, issue.AccessContentID())
	if err != nil {
		return err
	}
	n.Visible = visible && targetExists
	sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return sink.NotifyReporter(sendCtx, n)
}
