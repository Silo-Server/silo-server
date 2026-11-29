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
		claimed, err := s.deliverOne(ctx, sink)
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
// nothing was due or the claim failed.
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
	// Both outcomes are written only while this claim's lease is the one
	// stored: a send that outlived its lease leaves the entry to the server
	// that claimed it next.
	if err := s.sendNotice(ctx, sink, id); err != nil {
		// Retry later: 1, 2, 4, 8, 16 minutes, then give up.
		_, _ = s.store.pool.Exec(ctx, `
			UPDATE media_issue_activity SET notify_attempts = notify_attempts + 1,
				notify_after = now() + $2::interval,
				notify_state = CASE WHEN notify_attempts + 1 >= $3 THEN 'failed' ELSE 'pending' END
			WHERE id = $1 AND notify_state = 'pending' AND notify_after = $4`,
			id, (time.Minute << min(attempts, 4)).String(), noticeMaxAttempts, lease)
		return true, fmt.Errorf("issues: notify reporters of %s: %w", id, err)
	}
	if _, err := s.store.pool.Exec(ctx, `UPDATE media_issue_activity SET notify_state = 'done'
		WHERE id = $1 AND notify_state = 'pending' AND notify_after = $2`, id, lease); err != nil {
		return true, fmt.Errorf("issues: finish notice: %w", err)
	}
	return true, nil
}

// sendNotice tells each reporter the entry is addressed to.
func (s *Service) sendNotice(ctx context.Context, sink NotificationSink, activityID string) error {
	act, err := scanActivity(s.store.pool.QueryRow(ctx, `SELECT `+activityColumns+` FROM media_issue_activity a`+activityJoins+`
		WHERE a.id = $1`, activityID))
	if err != nil {
		return fmt.Errorf("read entry: %w", err)
	}
	issue, err := s.store.Issue(ctx, act.IssueID)
	if err != nil {
		return fmt.Errorf("read issue: %w", err)
	}
	query := `SELECT DISTINCT ON (user_id, profile_id) user_id, profile_id, id FROM media_issue_reports WHERE issue_id = $1`
	args := []any{act.IssueID}
	if act.Audience == AudienceReport {
		query += ` AND id = $2`
		args = append(args, act.ReportID)
	}
	query += ` ORDER BY user_id, profile_id, created_at`
	rows, err := s.store.pool.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("list recipients: %w", err)
	}
	recipients, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ReporterNotice, error) {
		n := ReporterNotice{Activity: act, Issue: issue}
		return n, row.Scan(&n.UserID, &n.ProfileID, &n.ReportID)
	})
	if err != nil {
		return fmt.Errorf("list recipients: %w", err)
	}
	for _, n := range recipients {
		// The person who acted is not told about their own action.
		if act.AuthorUserID != nil && *act.AuthorUserID == n.UserID && act.AuthorProfileID == n.ProfileID {
			continue
		}
		if n.Visible, err = sink.CanOpen(ctx, n.UserID, n.ProfileID, issue.AccessContentID()); err != nil {
			return err
		}
		sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = sink.NotifyReporter(sendCtx, n)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}
