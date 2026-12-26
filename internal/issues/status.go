package issues

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Status changes, from administrators, reporters and the tracker, and what
// each does to the issue's tracker work.

// statusChange is one guarded status write.
type statusChange struct {
	IssueID  string
	From     []string
	To       string
	Note     *string
	Actor    string // AuthorAdmin, AuthorReporter, AuthorTracker
	UserID   *int
	Profile  string
	ReportID string       // the reporter's report, for AuthorReporter
	Checked  reportTarget // the target the reporter could open
	// SoleReporter requires the actor to be the issue's only reporter.
	SoleReporter bool
	// Guard checks the stored revision before the write (admin If-Match).
	Guard func(int64) error
	// FromTracker marks a status read from the tracker: it records the
	// tracker's status as seen and pushes nothing back.
	FromTracker  bool
	RemoteStatus string
}

// setStatus applies a guarded status change, writes its activity entry
// (notifying reporters), and marks a mirrored issue's status for pushing.
func (s *Store) setStatus(ctx context.Context, ch statusChange) (Issue, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Issue{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	reporter := ch.ReportID != "" && ch.UserID != nil
	if reporter {
		if err := lockAccount(ctx, tx, *ch.UserID); err != nil {
			return Issue{}, err
		}
	}
	it, err := s.setStatusTx(ctx, tx, ch)
	if err != nil {
		return Issue{}, err
	}
	if reporter {
		if err := checkDailyWrites(ctx, tx, *ch.UserID); err != nil {
			return Issue{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Issue{}, err
	}
	return it, nil
}

func (s *Store) setStatusTx(ctx context.Context, tx pgx.Tx, ch statusChange) (Issue, error) {
	var status, contentID, seriesID string
	var revision int64
	var facts trackerFacts
	err := tx.QueryRow(ctx, `
		SELECT status, revision, tracker_state, tracker_create_attempted,
		       COALESCE(tracker_lease_until > now(), false), tracker_connection_id IS NOT NULL,
		       target_content_id, COALESCE(series_content_id, '')
		FROM media_issues WHERE id = $1 FOR UPDATE`, ch.IssueID).
		Scan(&status, &revision, &facts.state, &facts.createAttempted, &facts.leased, &facts.hasConnection, &contentID, &seriesID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Issue{}, ErrNotFound
	}
	if err != nil {
		return Issue{}, fmt.Errorf("issues: lock issue: %w", err)
	}
	// A reporter acts through their report, which a withdrawal (under this
	// issue's lock too) may have removed.
	if ch.ReportID != "" {
		if err := ch.Checked.check(ctx, tx, contentID, seriesID); err != nil {
			return Issue{}, err
		}
		var owned bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_issue_reports
			WHERE id = $1 AND issue_id = $2 AND user_id = $3 AND profile_id = $4)`,
			ch.ReportID, ch.IssueID, ch.UserID, ch.Profile).Scan(&owned); err != nil {
			return Issue{}, fmt.Errorf("issues: check report: %w", err)
		}
		if !owned {
			return Issue{}, ErrNotFound
		}
	}
	if ch.Guard != nil {
		if err := ch.Guard(revision); err != nil {
			return Issue{}, err
		}
	}
	if !slices.Contains(ch.From, status) {
		return Issue{}, ErrInvalidState
	}
	// A reporter's reopen counts against their account's open reports; the
	// account is locked (setStatus) before this issue was.
	if reporterReopen(ch) {
		var reopening int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM media_issue_reports WHERE issue_id = $1 AND user_id = $2`,
			ch.IssueID, *ch.UserID).Scan(&reopening); err != nil {
			return Issue{}, fmt.Errorf("issues: count reopened reports: %w", err)
		}
		if err := checkOpenQuota(ctx, tx, *ch.UserID, reopening); err != nil {
			return Issue{}, err
		}
	}
	if ch.SoleReporter {
		var others int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM (SELECT DISTINCT user_id, profile_id FROM media_issue_reports WHERE issue_id = $1) d
			WHERE NOT (d.user_id = $2 AND d.profile_id = $3)`, ch.IssueID, derefInt(ch.UserID), ch.Profile).Scan(&others); err != nil {
			return Issue{}, fmt.Errorf("issues: count reporters: %w", err)
		}
		if others > 0 {
			return Issue{}, ErrNotSoleReporter
		}
	}

	tracker := trackerChange{state: facts.state, schedule: scheduleKeep}
	if !ch.FromTracker {
		tracker = trackerAfterStatus(facts, ch.To)
	}
	resolved := ch.To != StatusOpen
	_, err = tx.Exec(ctx, `
		UPDATE media_issues SET
			status = $2::text,
			resolution_note = CASE WHEN $3::text IS NOT NULL THEN $3::text WHEN $4::boolean THEN resolution_note ELSE '' END,
			resolved_by_user_id = CASE WHEN $4::boolean THEN $5::integer ELSE NULL END,
			resolved_at = CASE WHEN $4::boolean THEN now() ELSE NULL END,
			tracker_state = $6::text,
			desired_status_gen = desired_status_gen + CASE WHEN $7::boolean THEN 1 ELSE 0 END,
			next_tracker_at = CASE $8::text WHEN 'now' THEN now() WHEN 'clear' THEN NULL ELSE next_tracker_at END,
			tracker_attempts = CASE WHEN $11::boolean THEN 0 ELSE tracker_attempts END,
			last_tracker_error = CASE WHEN $6::text = 'none' THEN '' ELSE last_tracker_error END,
			remote_status_seen = CASE WHEN $9::boolean THEN $10::text ELSE remote_status_seen END,
			revision = revision + 1, updated_at = now()
		WHERE id = $1`,
		ch.IssueID, ch.To, ch.Note, resolved, ch.UserID, tracker.state, tracker.bumpDesired, tracker.schedule,
		ch.FromTracker, ch.RemoteStatus, tracker.resetAttempts)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return Issue{}, ErrConflict
		}
		return Issue{}, fmt.Errorf("issues: update status: %w", err)
	}
	body := ""
	if ch.Note != nil {
		body = strings.TrimSpace(*ch.Note)
	}
	if _, err := s.insertActivity(ctx, tx, Activity{
		IssueID: ch.IssueID, Kind: ActivityStatus, Audience: AudienceReporters, AuthorKind: ch.Actor,
		AuthorUserID: ch.UserID, AuthorProfileID: ch.Profile, Body: body, StatusFrom: status, StatusTo: ch.To,
	}, ch.Actor != AuthorReporter && ch.To != StatusOpen); err != nil {
		return Issue{}, err
	}
	it, err := scanIssue(tx.QueryRow(ctx, `SELECT `+issueColumns+` FROM media_issues i WHERE i.id = $1`, ch.IssueID))
	if err != nil {
		return Issue{}, fmt.Errorf("issues: reread issue: %w", err)
	}
	return it, nil
}

// reporterReopen reports whether a status change is a reporter reopening
// their own report's issue.
func reporterReopen(ch statusChange) bool {
	return ch.ReportID != "" && ch.To == StatusOpen && ch.UserID != nil
}

// trackerFacts is what a status change needs to know of an issue's tracker
// work.
type trackerFacts struct {
	state           string
	createAttempted bool
	leased          bool // a worker holds the issue now
	hasConnection   bool
}

// next_tracker_at after a status change.
const (
	scheduleKeep  = "keep"
	scheduleNow   = "now"
	scheduleClear = "clear"
)

// trackerChange is what a status change does to an issue's tracker work.
type trackerChange struct {
	state         string
	schedule      string
	resetAttempts bool
	bumpDesired   bool
}

// trackerAfterStatus decides an issue's tracker work after a status change
// made in Silo. An issue a tracker may hold, or may be about to hold, gets the
// new status queued (desired_status_gen), so a create that lands after the
// change is followed by a push. A close with no create out and no worker on
// the issue never files it; a close while a create's answer is unknown
// (pending or failed) looks the copy up at once. A reopen of an issue closed
// before it was filed files it.
func trackerAfterStatus(f trackerFacts, to string) trackerChange {
	c := trackerChange{state: f.state, schedule: scheduleKeep}
	switch f.state {
	case TrackerSent:
		c.bumpDesired, c.schedule = true, scheduleNow
	case TrackerPending, TrackerUnsupported:
		if to != StatusOpen && !f.createAttempted && !f.leased {
			c.state, c.schedule, c.resetAttempts = TrackerNone, scheduleClear, true
		} else {
			c.bumpDesired, c.schedule = true, scheduleNow
		}
	case TrackerFailed:
		c.bumpDesired = true
		if to != StatusOpen && f.createAttempted {
			c.state, c.schedule, c.resetAttempts = TrackerPending, scheduleNow, true
		}
	case TrackerNone:
		if to == StatusOpen && f.hasConnection {
			c.state, c.schedule = TrackerPending, scheduleNow
		}
	}
	return c
}
