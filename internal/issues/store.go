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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	err := s.pool.QueryRow(ctx, `SELECT enabled, active_tracker_connection_id, revision FROM issue_settings WHERE id`).
		Scan(&out.Enabled, &active, &out.Revision)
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
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('media_issue_reports', $1))`, rec.Viewer.UserID); err != nil {
		return createResult{}, fmt.Errorf("issues: lock account: %w", err)
	}

	// 1. Replay before anything else, so a retry after the first create
	// filled the quota still finds its report.
	if replay, found, err := findReplay(ctx, tx, rec.Viewer, rec.Input); found || err != nil {
		return replay, err
	}

	// 2. Quota: open reports of the account.
	var open int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM media_issue_reports r JOIN media_issues i ON i.id = r.issue_id
		WHERE r.user_id = $1 AND i.status = 'open'`, rec.Viewer.UserID).Scan(&open); err != nil {
		return createResult{}, fmt.Errorf("issues: count open reports: %w", err)
	}
	if open >= MaxOpenReportsPerAccount {
		return createResult{}, ErrQuota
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
			tracker_connection_id, tracker_generation, tracker_namespace, tracker_state, next_tracker_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
			$17, $18, COALESCE($19::text, ''), $20, $21)
		ON CONFLICT (target_kind, target_content_id, (COALESCE(media_file_id, 0)), category) WHERE status = 'open'
		DO UPDATE SET updated_at = media_issues.updated_at
		RETURNING id, (xmax = 0)`,
		issueID, snap.Kind, snap.ContentID, snap.SeriesContentID, snap.SeasonNumber, snap.EpisodeNumber, snap.Numbering,
		snap.Title, snap.Year, snap.EpisodeTitle, snap.EpisodeAirDate, providers, episodeProviders,
		fileID, nullJSON(version), rec.Input.Category,
		trackerConn, trackerGen, trackerNamespace, trackerState, nextTracker).Scan(&gotID, &inserted)
	if err != nil {
		return createResult{}, fmt.Errorf("issues: upsert issue: %w", err)
	}

	// 4. The report.
	reportID, err := s.insertReport(ctx, tx, gotID, rec)
	if err != nil {
		return createResult{}, err
	}
	if !inserted {
		if _, err := tx.Exec(ctx, `UPDATE media_issues SET revision = revision + 1, updated_at = now() WHERE id = $1`, gotID); err != nil {
			return createResult{}, fmt.Errorf("issues: bump revision: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return createResult{}, err
	}
	return createResult{ReportID: reportID, IssueID: gotID, Created: inserted}, nil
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
	var profile, kind, target, category string
	var file *int
	err := q.QueryRow(ctx, `
		SELECT r.id, r.issue_id, r.profile_id, i.target_kind, i.target_content_id, i.category, i.media_file_id
		FROM media_issue_reports r JOIN media_issues i ON i.id = r.issue_id
		WHERE r.user_id = $1 AND r.submission_id = $2`, v.UserID, in.SubmissionID).
		Scan(&replay.ReportID, &replay.IssueID, &profile, &kind, &target, &category, &file)
	if errors.Is(err, pgx.ErrNoRows) {
		return createResult{}, false, nil
	}
	if err != nil {
		return createResult{}, true, fmt.Errorf("issues: read replay: %w", err)
	}
	sameFile := in.MediaFileID == nil || (file != nil && *file == *in.MediaFileID)
	if profile != v.ProfileID || kind != in.Target.Kind || target != in.Target.ContentID || category != in.Category || !sameFile {
		return createResult{}, true, ErrSubmissionReuse
	}
	return replay, true, nil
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
			playback_context, client_observations)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		reportID, issueID, rec.Viewer.UserID, rec.Viewer.ProfileID, rec.Input.SubmissionID, strings.TrimSpace(rec.Input.Description),
		rec.Input.PositionMS, nullJSON(playback), nullJSON(observations)); err != nil {
		return "", fmt.Errorf("issues: insert report: %w", err)
	}
	return reportID, nil
}

// activeTracker returns the connection new issues go to, or nil. A turned-off
// connection is paused, so its issues queue until it is turned back on.
func activeTracker(ctx context.Context, tx pgx.Tx) (*trackerAssignment, error) {
	var t trackerAssignment
	err := tx.QueryRow(ctx, `
		SELECT c.id, c.generation, c.tracker_namespace
		FROM issue_settings st JOIN issue_tracker_connections c ON c.id = st.active_tracker_connection_id
		WHERE st.id`).Scan(&t.ConnectionID, &t.Generation, &t.Namespace)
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
	i.last_synced_at`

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
		&it.Tracker.SyncedAt}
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
	COALESCE(NULLIF(p.name, ''), u.username, '')`

const reportJoins = ` JOIN users u ON u.id = r.user_id
	LEFT JOIN user_profiles p ON p.user_id = r.user_id AND p.id = r.profile_id`

// reportDest is the scan destinations of reportColumns into r, as issueDest.
func reportDest(r *Report) (dest []any, finish func()) {
	var playback, observations []byte
	dest = []any{&r.ID, &r.IssueID, &r.UserID, &r.ProfileID, &r.SubmissionID, &r.Description, &r.PositionMS,
		&playback, &observations, &r.CreatedAt, &r.ReporterName}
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
func (s *Store) viewerReport(ctx context.Context, userID int, profileID, reportID string) (Report, Issue, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+reportColumns+`, `+issueColumns+`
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
	COALESCE(NULLIF(p.name, ''), u.username, '')`

const activityJoins = ` LEFT JOIN users u ON u.id = a.author_user_id
	LEFT JOIN user_profiles p ON p.user_id = a.author_user_id AND p.id = a.author_profile_id`

func scanActivity(row pgx.Row) (Activity, error) {
	var a Activity
	err := row.Scan(&a.ID, &a.IssueID, &a.Kind, &a.Audience, &a.ReportID, &a.AuthorKind, &a.AuthorUserID,
		&a.AuthorProfileID, &a.Body, &a.StatusFrom, &a.StatusTo, &a.CreatedAt, &a.AuthorName)
	return a, err
}

// maxTimeline is how many timeline entries a read returns: the newest.
const maxTimeline = 500

// activity lists an issue's timeline, oldest first. reportIDs, when non-nil,
// limits it to what reporters with those reports may see: entries for every
// reporter and entries addressed to one of those reports.
func (s *Store) activity(ctx context.Context, issueID string, reportIDs []string) ([]Activity, error) {
	where := `a.issue_id = $1`
	args := []any{issueID}
	if reportIDs != nil {
		args = append(args, reportIDs)
		where += ` AND (a.audience = 'reporters' OR (a.audience = 'report' AND a.report_id = ANY($2)))`
	}
	// The newest entries, oldest first: a long thread drops its oldest.
	query := `SELECT ` + activityColumns + ` FROM media_issue_activity a` + activityJoins + `
		WHERE a.id IN (SELECT a.id FROM media_issue_activity a WHERE ` + where + `
		               ORDER BY a.created_at DESC, a.id DESC LIMIT ` + strconv.Itoa(maxTimeline) + `)
		ORDER BY a.created_at, a.id`
	rows, err := s.pool.Query(ctx, query, args...)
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

// viewerReportIDs lists the viewer's report ids on an issue.
func (s *Store) viewerReportIDs(ctx context.Context, issueID string, userID int, profileID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM media_issue_reports WHERE issue_id = $1 AND user_id = $2 AND profile_id = $3`,
		issueID, userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("issues: list viewer reports: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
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
	query := `SELECT ` + issueColumns + ` FROM media_issues i`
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
		it, err := scanIssue(rows)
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

// statusChange is one guarded status write.
type statusChange struct {
	IssueID  string
	From     []string
	To       string
	Note     *string
	Actor    string // AuthorAdmin, AuthorReporter, AuthorTracker
	UserID   *int
	Profile  string
	ReportID string // the reporter's report, for AuthorReporter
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
	it, err := s.setStatusTx(ctx, tx, ch)
	if err != nil {
		return Issue{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Issue{}, err
	}
	return it, nil
}

func (s *Store) setStatusTx(ctx context.Context, tx pgx.Tx, ch statusChange) (Issue, error) {
	var status string
	var revision int64
	var facts trackerFacts
	err := tx.QueryRow(ctx, `
		SELECT status, revision, tracker_state, tracker_create_attempted,
		       COALESCE(tracker_lease_until > now(), false), tracker_connection_id IS NOT NULL
		FROM media_issues WHERE id = $1 FOR UPDATE`, ch.IssueID).
		Scan(&status, &revision, &facts.state, &facts.createAttempted, &facts.leased, &facts.hasConnection)
	if errors.Is(err, pgx.ErrNoRows) {
		return Issue{}, ErrNotFound
	}
	if err != nil {
		return Issue{}, fmt.Errorf("issues: lock issue: %w", err)
	}
	if ch.Guard != nil {
		if err := ch.Guard(revision); err != nil {
			return Issue{}, err
		}
	}
	if !slices.Contains(ch.From, status) {
		return Issue{}, ErrInvalidState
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
			c.state, c.schedule = TrackerNone, scheduleClear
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
			author_profile_id, body, status_from, status_to, notify_state)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, $7, $8, $9, $10, $11, $12)`,
		id, a.IssueID, a.Kind, a.Audience, a.ReportID, a.AuthorKind, a.AuthorUserID, a.AuthorProfileID,
		strings.TrimSpace(a.Body), a.StatusFrom, a.StatusTo, notifyState); err != nil {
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
	// notify queues the comment for the reporters it is addressed to.
	notify bool
	// skipRepeat writes nothing when the report's latest comment from its
	// reporter already says the same, and answers that comment.
	skipRepeat bool
}

// addComment writes a comment on an issue. A reporter's comment is addressed
// to their own report; an admin's to every reporter or to one report.
func (s *Store) addComment(ctx context.Context, a Activity, opts commentOptions) (Activity, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Activity{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Locking the issue serializes comments on it, so a repeated note is
	// seen by the retry that would write it twice.
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM media_issues WHERE id = $1 FOR UPDATE`, a.IssueID).Scan(&one); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Activity{}, ErrNotFound
		}
		return Activity{}, err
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
	if _, err := tx.Exec(ctx, `UPDATE media_issues SET updated_at = now() WHERE id = $1`, a.IssueID); err != nil {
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
	var issueID string
	err = tx.QueryRow(ctx, `DELETE FROM media_issue_reports WHERE id = $1 AND user_id = $2 AND profile_id = $3 RETURNING issue_id`,
		reportID, userID, profileID).Scan(&issueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("issues: delete report: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE media_issues SET revision = revision + 1, updated_at = now() WHERE id = $1`, issueID); err != nil {
		return fmt.Errorf("issues: bump revision: %w", err)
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
			next_tracker_at = now(), last_tracker_error = '', updated_at = now()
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
	if _, err := s.pool.Exec(ctx, `DELETE FROM media_issue_reports WHERE user_id = $1 AND profile_id = $2`, userID, profileID); err != nil {
		return fmt.Errorf("issues: purge profile reports: %w", err)
	}
	return nil
}
