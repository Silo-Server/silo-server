package issues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/idgen"
)

// Store owns the media_issue* and issue_* tables.
type Store struct {
	pool  *pgxpool.Pool
	newID func() (string, error)
}

// NewStore creates a Store.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, newID: idgen.NextID}
}

// --- settings ---------------------------------------------------------------

func (s *Store) Settings(ctx context.Context) (Settings, error) {
	var out Settings
	var active *string
	err := s.pool.QueryRow(ctx, `
		SELECT st.enabled, st.active_tracker_connection_id, st.revision,
		       COALESCE(c.relay_comments AND c.relays_messages, false), c.tracker_categories
		FROM issue_settings st LEFT JOIN issue_tracker_connections c ON c.id = st.active_tracker_connection_id
		WHERE st.id`).
		Scan(&out.Enabled, &active, &out.Revision, &out.ActiveTrackerSharesComments, &out.ActiveTrackerCategories)
	if errors.Is(err, pgx.ErrNoRows) {
		return Settings{Enabled: true, Revision: 1}, nil
	}
	if err != nil {
		return Settings{}, fmt.Errorf("issues: read settings: %w", err)
	}
	if active != nil {
		out.ActiveTrackerConnectionID = *active
	}
	return out, nil
}

// SettingsUpdate changes server-wide settings. A nil field is unchanged; an
// empty ActiveTrackerConnectionID clears the active tracker.
type SettingsUpdate struct {
	Enabled                   *bool
	ActiveTrackerConnectionID *string
}

// UpdateSettings applies an update after guard approves the stored revision.
func (s *Store) UpdateSettings(ctx context.Context, update SettingsUpdate, guard func(int64) error) (Settings, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Settings{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var revision int64
	var current string
	if err := tx.QueryRow(ctx, `SELECT revision, COALESCE(active_tracker_connection_id, '') FROM issue_settings WHERE id FOR UPDATE`).
		Scan(&revision, &current); err != nil {
		return Settings{}, fmt.Errorf("issues: lock settings: %w", err)
	}
	if guard != nil {
		if err := guard(revision); err != nil {
			return Settings{}, err
		}
	}
	var active any
	setActive := update.ActiveTrackerConnectionID != nil
	if setActive && *update.ActiveTrackerConnectionID != "" {
		var enabled bool
		err := tx.QueryRow(ctx, `SELECT enabled FROM issue_tracker_connections WHERE id = $1 FOR SHARE`, *update.ActiveTrackerConnectionID).Scan(&enabled)
		if errors.Is(err, pgx.ErrNoRows) {
			return Settings{}, invalid("active_tracker_connection_id", "invalid", "No such tracker connection.")
		}
		if err != nil {
			return Settings{}, fmt.Errorf("issues: read connection: %w", err)
		}
		// A paused connection stays active; only choosing one needs it on.
		if !enabled && *update.ActiveTrackerConnectionID != current {
			return Settings{}, invalid("active_tracker_connection_id", "invalid", "Turn the connection on first.")
		}
		active = *update.ActiveTrackerConnectionID
	}
	if _, err := tx.Exec(ctx, `
		UPDATE issue_settings SET
			enabled = COALESCE($1, enabled),
			active_tracker_connection_id = CASE WHEN $2 THEN $3::text ELSE active_tracker_connection_id END,
			revision = revision + 1, updated_at = now()
		WHERE id`, update.Enabled, setActive, active); err != nil {
		return Settings{}, fmt.Errorf("issues: update settings: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Settings{}, err
	}
	return s.Settings(ctx)
}

// --- create -----------------------------------------------------------------

// trackerAssignment is the tracker a new issue goes to.
type trackerAssignment struct {
	ConnectionID string
	Generation   int64
	Namespace    string
	// Categories the tracker takes, as its plugin last declared; nil takes
	// every category.
	Categories []string
}

// takes reports whether the tracker takes issues in category.
func (t *trackerAssignment) takes(category string) bool {
	return t.Categories == nil || slices.Contains(t.Categories, category)
}

// createRecord is a validated create: what the client sent, and what the
// server resolved from it.
type createRecord struct {
	Viewer          Viewer
	Input           CreateInput
	Snapshot        Snapshot
	Version         *VersionSnapshot
	PlaybackContext *PlaybackContext
}

type createResult struct {
	ReportID string
	IssueID  string
	// Created is true when this report opened a new issue.
	Created bool
}

// createReport stores a report, joining the open issue for the same problem
// or opening one, in one transaction under the account's lock. A replayed
// submission returns the original report.
func (s *Store) createReport(ctx context.Context, rec createRecord) (createResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return createResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockAccount(ctx, tx, rec.Viewer.UserID); err != nil {
		return createResult{}, err
	}

	// 1. Replay before anything else, so a retry after the first create
	// filled the quota still finds its report.
	if replay, found, err := findReplay(ctx, tx, rec.Viewer, rec.Input); found || err != nil {
		return replay, err
	}

	// 2. Quota: open reports of the account.
	if err := checkOpenQuota(ctx, tx, rec.Viewer.UserID, 1); err != nil {
		return createResult{}, err
	}

	// 3. The open issue for the problem, or a new one. The conflict path locks
	// the open row, so a concurrent resolve either commits first (the row no
	// longer conflicts and a new issue is inserted) or waits for this report.
	tracker, err := activeTracker(ctx, tx)
	if err != nil {
		return createResult{}, err
	}
	issueID, err := s.newID()
	if err != nil {
		return createResult{}, err
	}
	snap := rec.Snapshot
	var fileID *int
	var version []byte
	if rec.Version != nil {
		fileID = &rec.Version.FileID
		version, _ = json.Marshal(rec.Version)
	}
	providers, _ := json.Marshal(nonNilMap(snap.ProviderIDs))
	episodeProviders, _ := json.Marshal(nonNilMap(snap.EpisodeProviderIDs))
	var trackerConn, trackerNamespace any
	var trackerGen any
	trackerState := TrackerNone
	var nextTracker any
	// A category the tracker doesn't take stays in Silo: such an issue gets
	// no connection, so a reopen never files it either.
	if tracker != nil && !tracker.takes(rec.Input.Category) {
		tracker = nil
	}
	if tracker != nil {
		trackerConn, trackerGen, trackerNamespace = tracker.ConnectionID, tracker.Generation, tracker.Namespace
		trackerState, nextTracker = TrackerPending, time.Now()
	}
	var gotID string
	var inserted bool
	err = tx.QueryRow(ctx, `
		INSERT INTO media_issues (
			id, target_kind, target_content_id, series_content_id, season_number, episode_number, numbering,
			title_snapshot, year_snapshot, episode_title_snapshot, episode_air_date, provider_ids, episode_provider_ids,
			media_file_id, version_snapshot, category,
			tracker_connection_id, tracker_generation, tracker_namespace, tracker_state, next_tracker_at, opened_by_user_id)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
			$17, $18, COALESCE($19::text, ''), $20, $21, $22)
		ON CONFLICT (target_kind, target_content_id, (COALESCE(media_file_id, 0)), category) WHERE status = 'open'
		DO UPDATE SET updated_at = media_issues.updated_at
		RETURNING id, (xmax = 0)`,
		issueID, snap.Kind, snap.ContentID, snap.SeriesContentID, snap.SeasonNumber, snap.EpisodeNumber, snap.Numbering,
		snap.Title, snap.Year, snap.EpisodeTitle, snap.EpisodeAirDate, providers, episodeProviders,
		fileID, nullJSON(version), rec.Input.Category,
		trackerConn, trackerGen, trackerNamespace, trackerState, nextTracker, rec.Viewer.UserID).Scan(&gotID, &inserted)
	if err != nil {
		return createResult{}, fmt.Errorf("issues: upsert issue: %w", err)
	}
	if inserted {
		if err := checkDailyWrites(ctx, tx, rec.Viewer.UserID); err != nil {
			return createResult{}, err
		}
	}

	// 4. The report.
	reportID, err := s.insertReport(ctx, tx, gotID, rec)
	if err != nil {
		return createResult{}, err
	}
	if !inserted {
		// Read again now that the issue is locked: its series may have been
		// merged into another since the first read.
		snap, err := resolveTarget(ctx, tx, Target{Kind: snap.Kind, ContentID: snap.ContentID})
		if err == nil {
			err = refreshSnapshot(ctx, tx, gotID, snap, true)
		} else if errors.Is(err, ErrNotFound) {
			_, err = tx.Exec(ctx, `UPDATE media_issues SET revision = revision + 1, updated_at = now() WHERE id = $1`, gotID)
		}
		if err != nil {
			return createResult{}, err
		}
		// A report joining a mirrored issue adds its words to the tracker's
		// copy, as a comment would, when the connection shares comments. Only
		// for the active connection: the reporter was told about that one
		// (shared_with_tracker), not a connection the issue was filed with
		// before the active one changed. Words that go out count against the
		// daily limit, which joining doesn't otherwise.
		if strings.TrimSpace(rec.Input.Description) != "" && tracker != nil {
			queued, err := s.queueForTracker(ctx, tx, gotID, "", reportID, tracker.ConnectionID, rec.Viewer.UserID)
			if err != nil {
				return createResult{}, err
			}
			if queued {
				if err := checkDailyWrites(ctx, tx, rec.Viewer.UserID); err != nil {
					return createResult{}, err
				}
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return createResult{}, err
	}
	return createResult{ReportID: reportID, IssueID: gotID, Created: inserted}, nil
}

// refreshSnapshot records an issue's title as the catalog has it now, when
// someone joins the issue. The one recorded before may be from an earlier
// match, which would show them a title they couldn't open and tell them that
// someone else reported it first.
func refreshSnapshot(ctx context.Context, tx pgx.Tx, issueID string, snap Snapshot, reportAdded bool) error {
	providers, _ := json.Marshal(nonNilMap(snap.ProviderIDs))
	episodeProviders, _ := json.Marshal(nonNilMap(snap.EpisodeProviderIDs))
	if _, err := tx.Exec(ctx, `
		UPDATE media_issues SET series_content_id = NULLIF($2, ''), season_number = $3, episode_number = $4, numbering = $5,
			title_snapshot = $6, year_snapshot = $7, episode_title_snapshot = $8, episode_air_date = $9,
			provider_ids = $10, episode_provider_ids = $11, revision = revision + 1, updated_at = now()
		WHERE id = $1 AND ($12 OR
			(series_content_id, season_number, episode_number, numbering, title_snapshot, year_snapshot,
			 episode_title_snapshot, episode_air_date, provider_ids, episode_provider_ids)
			IS DISTINCT FROM (NULLIF($2, ''), $3, $4, $5, $6, $7, $8, $9, $10, $11))`,
		issueID, snap.SeriesContentID, snap.SeasonNumber, snap.EpisodeNumber, snap.Numbering,
		snap.Title, snap.Year, snap.EpisodeTitle, snap.EpisodeAirDate, providers, episodeProviders, reportAdded); err != nil {
		return fmt.Errorf("issues: refresh snapshot: %w", err)
	}
	return nil
}

// rowQuerier is the pool or a transaction.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// findReplay returns the report an earlier create with the same submission
// id made, refusing a reuse for a different report. It compares what the
// client sent, not what the server derived (a version recorded because it
// was the only one), so a retry still matches after the catalog changed.
func findReplay(ctx context.Context, q rowQuerier, v Viewer, in CreateInput) (createResult, bool, error) {
	var replay createResult
	var profile, kind, target, category, description, session string
	var file *int
	var position *int64
	err := q.QueryRow(ctx, `
		SELECT r.id, r.issue_id, r.profile_id, i.target_kind, i.target_content_id, i.category, r.submitted_media_file_id,
		       r.description, r.position_ms, r.playback_session_id
		FROM media_issue_reports r JOIN media_issues i ON i.id = r.issue_id
		WHERE r.user_id = $1 AND r.submission_id = $2`, v.UserID, in.SubmissionID).
		Scan(&replay.ReportID, &replay.IssueID, &profile, &kind, &target, &category, &file, &description, &position, &session)
	if errors.Is(err, pgx.ErrNoRows) {
		return createResult{}, false, nil
	}
	if err != nil {
		return createResult{}, true, fmt.Errorf("issues: read replay: %w", err)
	}
	sameFile := (file == nil) == (in.MediaFileID == nil) && (file == nil || *file == *in.MediaFileID)
	samePosition := (position == nil) == (in.PositionMS == nil) && (position == nil || *position == *in.PositionMS)
	// A synthetic season is stored in the catalog's spelling, so S3 matches S03.
	sameTarget := target == in.Target.ContentID || target == canonicalContentID(in.Target.Kind, in.Target.ContentID)
	if profile != v.ProfileID || kind != in.Target.Kind || !sameTarget || category != in.Category ||
		!sameFile || description != strings.TrimSpace(in.Description) || !samePosition ||
		session != strings.TrimSpace(in.PlaybackSessionID) {
		return createResult{}, true, ErrSubmissionReuse
	}
	return replay, true, nil
}

// lockAccount serializes the account's writes as a reporter, which the
// open-report quota and the daily limit count: creates, comments and status
// changes. It is taken before any issue row lock.
func lockAccount(ctx context.Context, tx pgx.Tx, userID int) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('media_issue_reports', $1))`, userID); err != nil {
		return fmt.Errorf("issues: lock account: %w", err)
	}
	return nil
}

// checkDailyWrites refuses a reporter's write once what the account's
// reporting left in the last day (issues it opened, its comments and status
// changes, and its words queued for a tracker) passes MaxDailyReporterWrites.
// It runs after the write, in its transaction under the account's lock, so a
// refusal rolls the write back. A report withdrawn takes its comments with
// it, and the issue too unless a tracker holds a copy; what stays counts, and
// words queued for a tracker always do (recordShare), once each.
func checkDailyWrites(ctx context.Context, tx pgx.Tx, userID int) error {
	var n int
	var wait float64
	if err := tx.QueryRow(ctx, `
		WITH written AS (
			SELECT created_at FROM media_issues WHERE opened_by_user_id = $1 AND created_at > now() - interval '1 day'
			UNION ALL
			SELECT a.created_at FROM media_issue_activity a
			WHERE a.author_user_id = $1 AND a.author_kind = 'reporter' AND a.created_at > now() - interval '1 day'
			  AND NOT EXISTS (SELECT 1 FROM media_issue_tracker_shares s WHERE s.user_id = $1 AND s.activity_id = a.id)
			UNION ALL
			SELECT shared_at FROM media_issue_tracker_shares WHERE user_id = $1 AND shared_at > now() - interval '1 day')
		SELECT count(*), COALESCE(EXTRACT(EPOCH FROM min(created_at) + interval '1 day' - now()), 0)::float8 FROM written`,
		userID).Scan(&n, &wait); err != nil {
		return fmt.Errorf("issues: count the day's writes: %w", err)
	}
	if n > MaxDailyReporterWrites {
		return &DailyLimitError{RetryAfter: time.Duration(wait * float64(time.Second))}
	}
	return nil
}

// checkOpenQuota refuses opening more reports than the account may have
// open, under lockAccount: one for a create, every one of the account's
// reports on the issue for a reopen.
func checkOpenQuota(ctx context.Context, tx pgx.Tx, userID, adding int) error {
	var open int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM media_issue_reports r JOIN media_issues i ON i.id = r.issue_id
		WHERE r.user_id = $1 AND i.status = 'open'`, userID).Scan(&open); err != nil {
		return fmt.Errorf("issues: count open reports: %w", err)
	}
	if open+adding > MaxOpenReportsPerAccount {
		return ErrQuota
	}
	return nil
}

// insertReport stores the report row of a create.
func (s *Store) insertReport(ctx context.Context, tx pgx.Tx, issueID string, rec createRecord) (string, error) {
	reportID, err := s.newID()
	if err != nil {
		return "", err
	}
	var playback, observations []byte
	if rec.PlaybackContext != nil {
		playback, _ = json.Marshal(rec.PlaybackContext)
	}
	if rec.Input.ClientObservations != nil {
		observations, _ = json.Marshal(rec.Input.ClientObservations)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO media_issue_reports (id, issue_id, user_id, profile_id, submission_id, description, position_ms,
			submitted_media_file_id, playback_session_id, playback_context, client_observations)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		reportID, issueID, rec.Viewer.UserID, rec.Viewer.ProfileID, rec.Input.SubmissionID, strings.TrimSpace(rec.Input.Description),
		rec.Input.PositionMS, rec.Input.MediaFileID, strings.TrimSpace(rec.Input.PlaybackSessionID), nullJSON(playback), nullJSON(observations)); err != nil {
		return "", fmt.Errorf("issues: insert report: %w", err)
	}
	return reportID, nil
}

// activeTracker returns the connection new issues go to, or nil. A turned-off
// connection is paused, so its issues queue until it is turned back on.
func activeTracker(ctx context.Context, tx pgx.Tx) (*trackerAssignment, error) {
	var t trackerAssignment
	err := tx.QueryRow(ctx, `
		SELECT c.id, c.generation, c.tracker_namespace, c.tracker_categories
		FROM issue_settings st JOIN issue_tracker_connections c ON c.id = st.active_tracker_connection_id
		WHERE st.id`).Scan(&t.ConnectionID, &t.Generation, &t.Namespace, &t.Categories)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("issues: read active tracker: %w", err)
	}
	return &t, nil
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func nullJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

// --- reads ------------------------------------------------------------------

const issueColumns = `i.id, i.target_kind, i.target_content_id, COALESCE(i.series_content_id, ''), i.season_number, i.episode_number,
	i.numbering, i.title_snapshot, i.year_snapshot, i.episode_title_snapshot, i.episode_air_date, i.provider_ids,
	i.episode_provider_ids, i.media_file_id, i.version_snapshot, i.category, i.status, i.resolution_note,
	i.resolved_by_user_id, i.resolved_at, i.revision, i.created_at, i.updated_at,
	(SELECT count(*) FROM media_issue_reports rc WHERE rc.issue_id = i.id),
	COALESCE(i.tracker_connection_id, ''), i.tracker_state, i.external_id, i.external_url, i.last_tracker_error,
	i.last_synced_at,
	i.tracker_state IN ('pending', 'sent', 'unsupported', 'failed') AND COALESCE((SELECT tc.relay_comments AND tc.relays_messages
		FROM issue_tracker_connections tc WHERE tc.id = i.tracker_connection_id), false)`

// issueDest is the scan destinations of issueColumns into it; finish decodes
// the JSON columns once the row is scanned. Every issue scanner shares it.
func issueDest(it *Issue) (dest []any, finish func()) {
	var providers, episodeProviders, version []byte
	dest = []any{&it.ID, &it.Kind, &it.ContentID, &it.SeriesContentID, &it.SeasonNumber, &it.EpisodeNumber,
		&it.Numbering, &it.Title, &it.Year, &it.EpisodeTitle, &it.EpisodeAirDate, &providers,
		&episodeProviders, &it.MediaFileID, &version, &it.Category, &it.Status, &it.ResolutionNote,
		&it.ResolvedByUserID, &it.ResolvedAt, &it.Revision, &it.CreatedAt, &it.UpdatedAt,
		&it.ReportCount,
		&it.Tracker.ConnectionID, &it.Tracker.State, &it.Tracker.ExternalID, &it.Tracker.ExternalURL, &it.Tracker.LastError,
		&it.Tracker.SyncedAt, &it.Tracker.SharesComments}
	return dest, func() { decodeIssueJSON(it, providers, episodeProviders, version) }
}

func scanIssue(row pgx.Row) (Issue, error) {
	var it Issue
	dest, finish := issueDest(&it)
	if err := row.Scan(dest...); err != nil {
		return Issue{}, err
	}
	finish()
	return it, nil
}

const reportColumns = `r.id, r.issue_id, r.user_id, r.profile_id, r.submission_id, r.description, r.position_ms,
	r.playback_context, r.client_observations, r.created_at,
	COALESCE(NULLIF(p.name, ''), u.username, ''),
	COALESCE((SELECT o.state FROM media_issue_tracker_outbox o WHERE o.report_id = r.id), '')`

const reportJoins = ` JOIN users u ON u.id = r.user_id
	LEFT JOIN user_profiles p ON p.user_id = r.user_id AND p.id = r.profile_id`

// reportDest is the scan destinations of reportColumns into r, as issueDest.
func reportDest(r *Report) (dest []any, finish func()) {
	var playback, observations []byte
	dest = []any{&r.ID, &r.IssueID, &r.UserID, &r.ProfileID, &r.SubmissionID, &r.Description, &r.PositionMS,
		&playback, &observations, &r.CreatedAt, &r.ReporterName, &r.RelayState}
	return dest, func() {
		if len(playback) > 0 {
			var pc PlaybackContext
			if json.Unmarshal(playback, &pc) == nil {
				r.PlaybackContext = &pc
			}
		}
		if len(observations) > 0 {
			var co ClientObservations
			if json.Unmarshal(observations, &co) == nil {
				r.ClientObservations = &co
			}
		}
	}
}

func scanReport(row pgx.Row) (Report, error) {
	var r Report
	dest, finish := reportDest(&r)
	if err := row.Scan(dest...); err != nil {
		return Report{}, err
	}
	finish()
	return r, nil
}

// viewerReport returns one of the viewer's reports with its issue.
func viewerReport(ctx context.Context, q rowQuerier, userID int, profileID, reportID string) (Report, Issue, error) {
	row := q.QueryRow(ctx, `SELECT `+reportColumns+`, `+issueColumns+`
		FROM media_issue_reports r`+reportJoins+` JOIN media_issues i ON i.id = r.issue_id
		WHERE r.id = $1 AND r.user_id = $2 AND r.profile_id = $3`, reportID, userID, profileID)
	return scanReportIssue(row)
}

func scanReportIssue(row pgx.Row) (Report, Issue, error) {
	var r Report
	var it Issue
	reportFields, finishReport := reportDest(&r)
	issueFields, finishIssue := issueDest(&it)
	err := row.Scan(append(reportFields, issueFields...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Report{}, Issue{}, ErrNotFound
	}
	if err != nil {
		return Report{}, Issue{}, fmt.Errorf("issues: read report: %w", err)
	}
	finishReport()
	finishIssue()
	return r, it, nil
}

// viewerReports lists the viewer's reports, newest first. accessible, when
// filter.ContentID is set, has already been checked by the caller.
func (s *Store) viewerReports(ctx context.Context, userID int, profileID string, filter ViewerFilter) ([]Report, []Issue, error) {
	args := []any{userID, profileID}
	where := []string{"r.user_id = $1", "r.profile_id = $2"}
	if filter.Status != "" {
		args = append(args, filter.Status)
		where = append(where, fmt.Sprintf("i.status = $%d", len(args)))
	}
	if filter.ContentID != "" {
		args = append(args, filter.ContentID)
		where = append(where, fmt.Sprintf("(i.target_content_id = $%d OR i.series_content_id = $%d)", len(args), len(args)))
	}
	if filter.AfterCreatedAt != nil {
		args = append(args, *filter.AfterCreatedAt, filter.AfterID)
		where = append(where, fmt.Sprintf("(r.created_at, r.id) < ($%d, $%d)", len(args)-1, len(args)))
	}
	args = append(args, pageSize(filter.Limit)+1)
	rows, err := s.pool.Query(ctx, `SELECT `+reportColumns+`, `+issueColumns+`
		FROM media_issue_reports r`+reportJoins+` JOIN media_issues i ON i.id = r.issue_id
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, nil, fmt.Errorf("issues: list reports: %w", err)
	}
	defer rows.Close()
	var reports []Report
	var issues []Issue
	for rows.Next() {
		r, it, err := scanReportIssue(rows)
		if err != nil {
			return nil, nil, err
		}
		reports, issues = append(reports, r), append(issues, it)
	}
	return reports, issues, rows.Err()
}

func pageSize(limit int) int {
	if limit <= 0 || limit > MaxPageSize {
		return MaxPageSize
	}
	return limit
}

const activityColumns = `a.id, a.issue_id, a.kind, a.audience, COALESCE(a.report_id, ''), a.author_kind, a.author_user_id,
	a.author_profile_id, a.body, a.status_from, a.status_to, a.created_at,
	COALESCE(NULLIF(a.author_name, ''), NULLIF(p.name, ''), u.username, ''),
	COALESCE((SELECT o.state FROM media_issue_tracker_outbox o WHERE o.activity_id = a.id), '')`

const activityJoins = ` LEFT JOIN users u ON u.id = a.author_user_id
	LEFT JOIN user_profiles p ON p.user_id = a.author_user_id AND p.id = a.author_profile_id`

func scanActivity(row pgx.Row) (Activity, error) {
	var a Activity
	err := row.Scan(&a.ID, &a.IssueID, &a.Kind, &a.Audience, &a.ReportID, &a.AuthorKind, &a.AuthorUserID,
		&a.AuthorProfileID, &a.Body, &a.StatusFrom, &a.StatusTo, &a.CreatedAt, &a.AuthorName, &a.RelayState)
	return a, err
}

// maxTimeline is how many timeline entries a read returns: the newest.
const maxTimeline = 500

// reportView reads the report and its timeline from one snapshot. A merge
// can change the target and audience while keeping the issue ID. Release
// the connection before the caller checks current access to that target.
func (s *Store) reportView(ctx context.Context, v Viewer, reportID string) (ReportView, error) {
	var view ReportView
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		view.Report, view.Issue, err = viewerReport(ctx, tx, v.UserID, v.ProfileID, reportID)
		if err != nil {
			return err
		}
		view.Activity, err = activity(ctx, tx, view.Issue.ID, &v)
		return err
	})
	return view, err
}

// activity lists the issue's timeline, limited for a reporter to entries
// addressed to everyone or to one of that profile's own reports.
func activity(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, issueID string, viewer *Viewer) ([]Activity, error) {
	where := `a.issue_id = $1`
	args := []any{issueID}
	if viewer != nil {
		args = append(args, viewer.UserID, viewer.ProfileID)
		where += ` AND (a.audience = 'reporters' OR (a.audience = 'report' AND a.report_id IN (
			SELECT id FROM media_issue_reports WHERE issue_id = $1 AND user_id = $2 AND profile_id = $3)))`
	}
	// The newest entries, oldest first: a long thread drops its oldest.
	query := `SELECT ` + activityColumns + ` FROM media_issue_activity a` + activityJoins + `
		WHERE a.id IN (SELECT a.id FROM media_issue_activity a WHERE ` + where + `
		               ORDER BY a.created_at DESC, a.id DESC LIMIT ` + strconv.Itoa(maxTimeline) + `)
		ORDER BY a.created_at, a.id`
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("issues: list activity: %w", err)
	}
	defer rows.Close()
	var out []Activity
	for rows.Next() {
		a, err := scanActivity(rows)
		if err != nil {
			return nil, fmt.Errorf("issues: scan activity: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Issue returns one issue.
func (s *Store) Issue(ctx context.Context, id string) (Issue, error) {
	it, err := scanIssue(s.pool.QueryRow(ctx, `SELECT `+issueColumns+` FROM media_issues i WHERE i.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Issue{}, ErrNotFound
	}
	if err != nil {
		return Issue{}, fmt.Errorf("issues: read issue: %w", err)
	}
	return it, nil
}

// reports lists an issue's reports, oldest first.
func (s *Store) reports(ctx context.Context, issueID string) ([]Report, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+reportColumns+` FROM media_issue_reports r`+reportJoins+`
		WHERE r.issue_id = $1 ORDER BY r.created_at, r.id`, issueID)
	if err != nil {
		return nil, fmt.Errorf("issues: list reports: %w", err)
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, fmt.Errorf("issues: scan report: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// adminIssues lists issues for the queue, newest first.
func (s *Store) adminIssues(ctx context.Context, f AdminFilter) ([]Issue, error) {
	var args []any
	var where []string
	add := func(cond string, values ...any) {
		for _, v := range values {
			args = append(args, v)
			cond = strings.Replace(cond, "?", fmt.Sprintf("$%d", len(args)), 1)
		}
		where = append(where, cond)
	}
	if f.Status != "" {
		add("i.status = ?", f.Status)
	}
	if f.Category != "" {
		add("i.category = ?", f.Category)
	}
	if f.ContentID != "" {
		add("(i.target_content_id = ? OR i.series_content_id = ?)", f.ContentID, f.ContentID)
	}
	if f.UserID > 0 {
		add("EXISTS (SELECT 1 FROM media_issue_reports ur WHERE ur.issue_id = i.id AND ur.user_id = ?)", f.UserID)
	}
	if f.TrackerState != "" {
		add("i.tracker_state = ?", f.TrackerState)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%"
		add("(i.title_snapshot ILIKE ? OR i.episode_title_snapshot ILIKE ?)", like, like)
	}
	if f.AfterCreatedAt != nil {
		add("(i.created_at, i.id) < (?, ?)", *f.AfterCreatedAt, f.AfterID)
	}
	query := `SELECT ` + adminIssueColumns + ` FROM media_issues i` + adminIssueJoins
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	args = append(args, pageSize(f.Limit)+1)
	query += fmt.Sprintf(` ORDER BY i.created_at DESC, i.id DESC LIMIT $%d`, len(args))
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("issues: list issues: %w", err)
	}
	defer rows.Close()
	var out []Issue
	for rows.Next() {
		it, err := scanAdminIssue(rows)
		if err != nil {
			return nil, fmt.Errorf("issues: scan issue: %w", err)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) counts(ctx context.Context) (Counts, error) {
	var c Counts
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE status = 'open'), count(*) FILTER (WHERE status = 'resolved'),
		       count(*) FILTER (WHERE status = 'dismissed')
		FROM media_issues`).Scan(&c.Open, &c.Resolved, &c.Dismissed)
	if err != nil {
		return Counts{}, fmt.Errorf("issues: count issues: %w", err)
	}
	return c, nil
}

// --- writes -----------------------------------------------------------------

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// insertActivity writes a timeline entry and returns it as stored; notify
// queues it for reporters.
func (s *Store) insertActivity(ctx context.Context, tx pgx.Tx, a Activity, notify bool) (Activity, error) {
	id, err := s.newID()
	if err != nil {
		return Activity{}, err
	}
	notifyState := "none"
	if notify && a.Audience != AudienceAdmins {
		notifyState = "pending"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO media_issue_activity (id, issue_id, kind, audience, report_id, author_kind, author_user_id,
			author_profile_id, body, status_from, status_to, notify_state, author_name)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, $7, $8, $9, $10, $11, $12, $13)`,
		id, a.IssueID, a.Kind, a.Audience, a.ReportID, a.AuthorKind, a.AuthorUserID, a.AuthorProfileID,
		strings.TrimSpace(a.Body), a.StatusFrom, a.StatusTo, notifyState, trackerAuthorName(a)); err != nil {
		return Activity{}, fmt.Errorf("issues: insert activity: %w", err)
	}
	stored, err := scanActivity(tx.QueryRow(ctx, `SELECT `+activityColumns+` FROM media_issue_activity a`+activityJoins+`
		WHERE a.id = $1`, id))
	if err != nil {
		return Activity{}, fmt.Errorf("issues: read activity: %w", err)
	}
	return stored, nil
}

// commentOptions shape addComment.
type commentOptions struct {
	// checked is the target a reporter could open before the write.
	checked reportTarget
	// notify queues the comment for the reporters it is addressed to.
	notify bool
	// skipRepeat writes nothing when the report's latest comment from its
	// reporter already says the same, and answers that comment.
	skipRepeat bool
	// limit refuses a reporter's comment once the report has this many from
	// its reporter (ErrCommentLimit); 0 sets none.
	limit int
	// relay queues the comment for the issue's tracker when its connection
	// shares comments.
	relay bool
}

// addComment writes a comment on an issue. A reporter's comment is addressed
// to their own report; an admin's to every reporter or to one report.
func (s *Store) addComment(ctx context.Context, a Activity, opts commentOptions) (Activity, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Activity{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	reporter := a.AuthorKind == AuthorReporter && a.AuthorUserID != nil
	if reporter {
		if err := lockAccount(ctx, tx, *a.AuthorUserID); err != nil {
			return Activity{}, err
		}
	}
	// Locking the issue serializes comments on it, so a repeated note is
	// seen by the retry that would write it twice.
	var contentID, seriesID string
	if err := tx.QueryRow(ctx, `SELECT target_content_id, COALESCE(series_content_id, '')
		FROM media_issues WHERE id = $1 FOR UPDATE`, a.IssueID).Scan(&contentID, &seriesID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Activity{}, ErrNotFound
		}
		return Activity{}, err
	}
	if reporter {
		if err := opts.checked.check(ctx, tx, contentID, seriesID); err != nil {
			return Activity{}, err
		}
	}
	if a.ReportID != "" {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_issue_reports WHERE id = $1 AND issue_id = $2)`,
			a.ReportID, a.IssueID).Scan(&ok); err != nil {
			return Activity{}, err
		}
		if !ok {
			return Activity{}, invalid("report_id", "invalid", "That report is not on this issue.")
		}
	}
	if opts.limit > 0 {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM media_issue_activity
			WHERE report_id = $1 AND kind = 'comment' AND author_kind = 'reporter'`, a.ReportID).Scan(&count); err != nil {
			return Activity{}, fmt.Errorf("issues: count comments: %w", err)
		}
		if count >= opts.limit {
			return Activity{}, ErrCommentLimit
		}
	}
	if opts.skipRepeat {
		latest, err := scanActivity(tx.QueryRow(ctx, `SELECT `+activityColumns+` FROM media_issue_activity a`+activityJoins+`
			WHERE a.report_id = $1 AND a.kind = 'comment' AND a.author_kind = 'reporter'
			ORDER BY a.created_at DESC, a.id DESC LIMIT 1`, a.ReportID))
		if err == nil && latest.Body == strings.TrimSpace(a.Body) {
			return latest, nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Activity{}, err
		}
	}
	stored, err := s.insertActivity(ctx, tx, a, opts.notify)
	if err != nil {
		return Activity{}, err
	}
	if opts.relay {
		sharedBy := 0
		if reporter {
			sharedBy = *a.AuthorUserID
		}
		queued, err := s.queueForTracker(ctx, tx, a.IssueID, stored.ID, "", "", sharedBy)
		if err != nil {
			return Activity{}, err
		}
		if queued {
			stored.RelayState = OutboxPending
		}
	}
	if reporter {
		if err := checkDailyWrites(ctx, tx, *a.AuthorUserID); err != nil {
			return Activity{}, err
		}
	}
	// A new comment is something an earlier ETag didn't show, so a guarded
	// action read before it (a delete) fails instead of going through.
	if _, err := tx.Exec(ctx, `UPDATE media_issues SET revision = revision + 1, updated_at = now() WHERE id = $1`, a.IssueID); err != nil {
		return Activity{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Activity{}, err
	}
	return stored, nil
}

// withdrawReport deletes one of the viewer's reports. The trigger removes an
// issue left with no reports when no tracker may hold a copy.
func (s *Store) withdrawReport(ctx context.Context, userID int, profileID, reportID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The issue is locked before its report, the order a delete of the whole
	// issue takes, so the two never wait on each other. The delete trigger
	// bumps the issue's revision.
	var issueID string
	err = tx.QueryRow(ctx, `SELECT i.id FROM media_issues i JOIN media_issue_reports r ON r.issue_id = i.id
		WHERE r.id = $1 AND r.user_id = $2 AND r.profile_id = $3 FOR UPDATE OF i`, reportID, userID, profileID).Scan(&issueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("issues: lock issue: %w", err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM media_issue_reports WHERE id = $1 AND user_id = $2 AND profile_id = $3`,
		reportID, userID, profileID)
	if err != nil {
		return fmt.Errorf("issues: delete report: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return tx.Commit(ctx)
}

// deleteIssue removes an issue, its reports and timeline, after guard
// approves the stored revision.
func (s *Store) deleteIssue(ctx context.Context, id string, guard func(int64) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var revision int64
	err = tx.QueryRow(ctx, `SELECT revision FROM media_issues WHERE id = $1 FOR UPDATE`, id).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("issues: lock issue: %w", err)
	}
	if guard != nil {
		if err := guard(revision); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_issues WHERE id = $1`, id); err != nil {
		return fmt.Errorf("issues: delete issue: %w", err)
	}
	return tx.Commit(ctx)
}

// requestForward makes a failed or unsupported issue's tracker work due now.
func (s *Store) requestForward(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE media_issues SET tracker_state = 'pending', tracker_attempts = 0, unsupported_since = NULL,
			next_tracker_at = now(), last_tracker_error = '', updated_at = now(),
			-- An administrator's Retry settles an unconfirmed create the
			-- tracker held, which asked them to check it. After any other
			-- failure the create is still sent as unconfirmed, so a tracker
			-- that isn't idempotent can hold it for that check.
			tracker_create_attempted = CASE WHEN filing_held THEN false ELSE tracker_create_attempted END,
			filing_held = false
		WHERE id = $1 AND status = 'open' AND tracker_state IN ('failed', 'unsupported')
		  AND tracker_connection_id IS NOT NULL`, id)
	if err != nil {
		return fmt.Errorf("issues: request forward: %w", err)
	}
	if tag.RowsAffected() == 0 {
		if _, err := s.Issue(ctx, id); err != nil {
			return err
		}
		return ErrInvalidState
	}
	return nil
}

// PurgeProfile removes a deleted profile's reports. The trigger removes an
// issue left with no reports when no tracker may hold a copy, and each
// report's private timeline entries go with it.
func (s *Store) PurgeProfile(ctx context.Context, userID int, profileID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The issues first, in id order, as a withdrawal locks them; the delete
	// trigger then bumps each one's revision.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM media_issues WHERE id IN (
		SELECT issue_id FROM media_issue_reports WHERE user_id = $1 AND profile_id = $2) ORDER BY id FOR UPDATE`,
		userID, profileID); err != nil {
		return fmt.Errorf("issues: lock profile issues: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_issue_reports WHERE user_id = $1 AND profile_id = $2`, userID, profileID); err != nil {
		return fmt.Errorf("issues: purge profile reports: %w", err)
	}
	return tx.Commit(ctx)
}

// filingRef is the ref of an issue's filing attempt: a UUID derived from the
// deployment's identity, the issue and how many earlier refs the tracker
// confirmed left no copy (filing_seq). A restore that rolls back the record
// of an attempt therefore sends the tracker the ref the live server sent, and
// it answers with the copy it holds instead of filing a second one. Unique
// across Silo servers that share a tracker account, as trackers that scope
// refs to the account need.
func filingRef(server, issueID string, seq int) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("silo-issue-filing/"+server+"/"+issueID+"/"+strconv.Itoa(seq))).String()
}

// randomRef is a random UUID for what a tracker keys idempotency on (relayed
// comments): unique across Silo servers that share a tracker
// account, as trackers that scope references to the account need.
func randomRef() string {
	return uuid.NewString()
}

// trackerAuthorName is the name stored with a tracker's entry; other authors'
// names come from their account.
func trackerAuthorName(a Activity) string {
	if a.AuthorKind != AuthorTracker {
		return ""
	}
	return a.AuthorName
}
