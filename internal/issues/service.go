package issues

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// AccessChecker answers whether a viewer may open a catalog item, as
// catalog.ItemRepository.EnsureAccessible does: nil when it may.
type AccessChecker interface {
	EnsureAccessible(ctx context.Context, contentID string, filter catalog.AccessFilter) error
	// EnsureAccessibleIDs is the batch form: the ids the viewer may access.
	EnsureAccessibleIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) (map[string]bool, error)
}

// PlaybackSessions finds a playback session, live or ended. It returns nil
// and no error when no such session exists.
type PlaybackSessions interface {
	SessionSnapshot(ctx context.Context, sessionID string) (*SessionSnapshot, error)
}

// Service is the issues domain.
type Service struct {
	store    *Store
	access   AccessChecker
	sessions PlaybackSessions
	kick     func()
}

// NewService creates a Service. sessions may be nil (reports then carry no
// playback context).
func NewService(store *Store, access AccessChecker, sessions PlaybackSessions) *Service {
	return &Service{store: store, access: access, sessions: sessions}
}

// SetKick installs what runs the background pass (notices and tracker work)
// after a commit queues either. It must not block; the scheduled pass is the
// backstop.
func (s *Service) SetKick(kick func()) { s.kick = kick }

func (s *Service) runKick() {
	if s.kick != nil {
		s.kick()
	}
}

// PurgeProfile removes a deleted profile's reports.
func (s *Service) PurgeProfile(ctx context.Context, userID int, profileID string) error {
	return s.store.PurgeProfile(ctx, userID, profileID)
}

// Enabled reports whether reporting is switched on.
func (s *Service) Enabled(ctx context.Context) (bool, error) {
	settings, err := s.store.Settings(ctx)
	if err != nil {
		return false, err
	}
	return settings.Enabled, nil
}

func (s *Service) ensureEnabled(ctx context.Context) error {
	enabled, err := s.Enabled(ctx)
	if err != nil {
		return err
	}
	if !enabled {
		return ErrDisabled
	}
	return nil
}

// canOpen reports whether the viewer may open the snapshot's target now. A
// target that left the catalog cannot be opened, an episode or season whose
// series stays included.
func (s *Service) canOpen(ctx context.Context, v Viewer, snap Snapshot) (bool, error) {
	if s.access == nil {
		return false, nil
	}
	err := s.access.EnsureAccessible(ctx, snap.AccessContentID(), v.Access)
	if errors.Is(err, catalog.ErrItemNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.store.targetExists(ctx, snap)
}

// Create files a report. It joins the open issue for the same problem or
// opens one; the answer has the same shape either way.
func (s *Service) Create(ctx context.Context, v Viewer, in CreateInput) (ReportView, error) {
	if err := in.validate(); err != nil {
		return ReportView{}, err
	}
	// A retry answers what the first try made, whatever changed since (the
	// feature switched off, a new version, an ended session).
	if replay, found, err := findReplay(ctx, s.store.pool, v, in); err != nil {
		return ReportView{}, err
	} else if found {
		return s.Get(ctx, v, replay.ReportID)
	}
	if err := s.ensureEnabled(ctx); err != nil {
		return ReportView{}, err
	}
	snap, err := resolveTarget(ctx, s.store.pool, in.Target)
	if err != nil {
		return ReportView{}, err
	}
	ok, err := s.canOpen(ctx, v, snap)
	if err != nil {
		return ReportView{}, err
	}
	if !ok {
		// 404, never 403: a report must not confirm a hidden title.
		return ReportView{}, ErrNotFound
	}

	playback, sessionVersion, err := s.sessionContext(ctx, v, in.Target, in.PlaybackSessionID)
	if err != nil {
		return ReportView{}, err
	}

	var version *VersionSnapshot
	switch {
	case in.MediaFileID != nil:
		if version, err = s.store.targetVersion(ctx, v.Access, in.Target, *in.MediaFileID); err != nil {
			if errors.Is(err, ErrNotFound) {
				return ReportView{}, invalid("media_file_id", "invalid", "That version is not part of this title.")
			}
			return ReportView{}, err
		}
	case sessionVersion != nil && (in.Target.Kind == KindMovie || in.Target.Kind == KindEpisode):
		// From the player, the version is the session's file.
		version = sessionVersion
	default:
		// One version: record it without asking.
		if version, err = s.store.soleVersion(ctx, v.Access, in.Target); err != nil {
			return ReportView{}, err
		}
	}

	res, err := s.store.createReport(ctx, createRecord{
		Viewer: v, Input: in, Snapshot: snap, Version: version, PlaybackContext: playback,
	})
	if err != nil {
		return ReportView{}, err
	}
	view, err := s.Get(ctx, v, res.ReportID)
	if err != nil {
		return ReportView{}, err
	}
	if res.Created && view.Issue.Tracker.State == TrackerPending {
		s.runKick()
	}
	return view, nil
}

// sessionContext checks a playback session named by a report and returns
// its snapshot and its file's version. The session must be the viewer's. Its context is
// kept only while its file still serves the target (for a season or series,
// an episode under it) and the viewer may play it; otherwise the report goes
// on without it, since the problem being reported may be that file.
func (s *Service) sessionContext(ctx context.Context, v Viewer, target Target, sessionID string) (*PlaybackContext, *VersionSnapshot, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" || s.sessions == nil {
		return nil, nil, nil
	}
	session, err := s.sessions.SessionSnapshot(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if session == nil || session.UserID != v.UserID || session.ProfileID != v.ProfileID {
		return nil, nil, invalid("playback_session_id", "invalid", "Playback session not found.")
	}
	served, err := s.store.versions(ctx, v.Access, target, &session.MediaFileID, 1)
	if err != nil || len(served) == 0 {
		return nil, nil, err
	}
	pc := session.Context
	pc.SessionID = id
	return &pc, served[0], nil
}

// Get returns one of the viewer's reports.
func (s *Service) Get(ctx context.Context, v Viewer, reportID string) (ReportView, error) {
	// Turning reporting off takes the whole reporter side away, reads included.
	if err := s.ensureEnabled(ctx); err != nil {
		return ReportView{}, err
	}
	report, issue, err := s.store.viewerReport(ctx, v.UserID, v.ProfileID, reportID)
	if err != nil {
		return ReportView{}, err
	}
	view := ReportView{Report: report, Issue: issue}
	ok, err := s.canOpen(ctx, v, issue.Snapshot)
	if err != nil {
		return ReportView{}, err
	}
	if !ok {
		return receipt(view), nil
	}
	ids, err := s.store.viewerReportIDs(ctx, issue.ID, v.UserID, v.ProfileID)
	if err != nil {
		return ReportView{}, err
	}
	// Withdrawn since it was read. The timeline is filtered by these ids, so
	// none must never mean unfiltered.
	if len(ids) == 0 {
		return ReportView{}, ErrNotFound
	}
	if view.Activity, err = s.store.activity(ctx, issue, ids); err != nil {
		return ReportView{}, err
	}
	hideOtherReporters(view.Activity, v)
	return view, nil
}

// hideOtherReporters credits another reporter's entries to the system. A
// reporter's reopen reaches everyone on the issue, and showing it as the
// viewer's own would tell them someone else reported it.
func hideOtherReporters(activity []Activity, v Viewer) {
	for i, a := range activity {
		own := a.AuthorUserID != nil && *a.AuthorUserID == v.UserID && a.AuthorProfileID == v.ProfileID
		if a.AuthorKind == AuthorReporter && !own {
			activity[i].AuthorKind, activity[i].AuthorUserID, activity[i].AuthorProfileID = AuthorSystem, nil, ""
		}
	}
}

// receipt strips a view to what a viewer who can no longer open the target
// may see: category, status and dates.
func receipt(v ReportView) ReportView {
	v.Receipt = true
	v.Issue.Snapshot = Snapshot{Kind: v.Issue.Kind}
	v.Issue.Version = nil
	v.Issue.MediaFileID = nil
	v.Issue.ResolutionNote = ""
	v.Report.Description = ""
	v.Report.PositionMS = nil
	v.Report.PlaybackContext = nil
	v.Report.ClientObservations = nil
	v.Activity = nil
	return v
}

// List returns the viewer's reports, newest first, with one more row than the
// limit when another page follows. A content filter matches only targets the
// viewer can open.
func (s *Service) List(ctx context.Context, v Viewer, f ViewerFilter) ([]ReportView, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return nil, err
	}
	if f.ContentID != "" {
		ok, err := s.canOpenContent(ctx, v, f.ContentID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
	}
	reports, issues, err := s.store.viewerReports(ctx, v.UserID, v.ProfileID, f)
	if err != nil {
		return nil, err
	}
	snaps := make([]Snapshot, len(issues))
	for i := range issues {
		snaps[i] = issues[i].Snapshot
	}
	openable, err := s.canOpenAll(ctx, v, snaps)
	if err != nil {
		return nil, err
	}
	out := make([]ReportView, 0, len(reports))
	for i := range reports {
		view := ReportView{Report: reports[i], Issue: issues[i]}
		if !openable[snapshotKey(issues[i].Snapshot)] {
			view = receipt(view)
		}
		out = append(out, view)
	}
	return out, nil
}

// canOpenAll is canOpen for a page of targets, in two queries: which items
// the viewer may access, and which targets are still in the catalog. It is
// keyed by snapshotKey.
func (s *Service) canOpenAll(ctx context.Context, v Viewer, snaps []Snapshot) (map[string]bool, error) {
	openable := make(map[string]bool, len(snaps))
	if s.access == nil || len(snaps) == 0 {
		return openable, nil
	}
	ids := make([]string, 0, len(snaps))
	for _, snap := range snaps {
		ids = append(ids, snap.AccessContentID())
	}
	slices.Sort(ids)
	accessible, err := s.access.EnsureAccessibleIDs(ctx, slices.Compact(ids), v.Access)
	if err != nil {
		return nil, err
	}
	var check []Snapshot
	for _, snap := range snaps {
		if accessible[snap.AccessContentID()] {
			check = append(check, snap)
		}
	}
	exists, err := s.store.targetsExist(ctx, check)
	if err != nil {
		return nil, err
	}
	for _, snap := range check {
		openable[snapshotKey(snap)] = exists[snapshotKey(snap)]
	}
	return openable, nil
}

// canOpenContent checks a content id of any kind by the item whose access
// decides it.
func (s *Service) canOpenContent(ctx context.Context, v Viewer, contentID string) (bool, error) {
	id, err := s.store.accessContentID(ctx, contentID)
	if err != nil || id == "" {
		return false, err
	}
	return s.canOpen(ctx, v, Snapshot{ContentID: id})
}

// requireOpenable loads the viewer's report and refuses changes while
// reporting is off, or to a report on a target the viewer can no longer open.
func (s *Service) requireOpenable(ctx context.Context, v Viewer, reportID string) (Report, Issue, error) {
	if err := s.ensureEnabled(ctx); err != nil {
		return Report{}, Issue{}, err
	}
	report, issue, err := s.store.viewerReport(ctx, v.UserID, v.ProfileID, reportID)
	if err != nil {
		return Report{}, Issue{}, err
	}
	ok, err := s.canOpen(ctx, v, issue.Snapshot)
	if err != nil {
		return Report{}, Issue{}, err
	}
	if !ok {
		return Report{}, Issue{}, ErrNotFound
	}
	return report, issue, nil
}

// Comment adds the viewer's comment, addressed to admins through their own
// report. sharingShown says the client told the viewer that comments go to
// the connected tracker; without it the comment stays in Silo.
func (s *Service) Comment(ctx context.Context, v Viewer, reportID, body string, sharingShown bool) (Activity, error) {
	if err := validateText("body", body); err != nil {
		return Activity{}, err
	}
	if strings.TrimSpace(body) == "" {
		return Activity{}, invalid("body", "required", "Write a comment.")
	}
	report, issue, err := s.requireOpenable(ctx, v, reportID)
	if err != nil {
		return Activity{}, err
	}
	uid := v.UserID
	act, err := s.store.addComment(ctx, Activity{
		IssueID: issue.ID, Kind: ActivityComment, Audience: AudienceReport, ReportID: report.ID,
		AuthorKind: AuthorReporter, AuthorUserID: &uid, AuthorProfileID: v.ProfileID, Body: body,
	}, commentOptions{checked: &issue.Snapshot, limit: MaxCommentsPerReport, relay: sharingShown})
	if err != nil {
		return Activity{}, err
	}
	if act.RelayState != "" {
		s.runKick()
	}
	// Reporters never see the relay state.
	act.RelayState = ""
	return act, nil
}

// Resolve marks the viewer's issue resolved ("fixed for me"). Only the
// issue's sole reporter may; with others on it, it leaves the admins a note
// instead, once per report. A retry, or an issue already closed, answers the
// current view.
func (s *Service) Resolve(ctx context.Context, v Viewer, reportID string) (ReportView, error) {
	report, issue, err := s.requireOpenable(ctx, v, reportID)
	if err != nil {
		return ReportView{}, err
	}
	uid := v.UserID
	_, err = s.store.setStatus(ctx, statusChange{
		IssueID: issue.ID, From: []string{StatusOpen}, To: StatusResolved, Actor: AuthorReporter,
		UserID: &uid, Profile: v.ProfileID, ReportID: report.ID, Checked: &issue.Snapshot, SoleReporter: true,
	})
	switch {
	case errors.Is(err, ErrNotSoleReporter):
		// Others reported it too, so it isn't this reporter's to close.
		if _, err := s.store.addComment(ctx, Activity{
			IssueID: issue.ID, Kind: ActivityComment, Audience: AudienceReport, ReportID: report.ID,
			AuthorKind: AuthorReporter, AuthorUserID: &uid, AuthorProfileID: v.ProfileID, Body: FixedForMeNote,
		}, commentOptions{checked: &issue.Snapshot, skipRepeat: true}); err != nil {
			return ReportView{}, err
		}
	case errors.Is(err, ErrInvalidState):
		// Already closed.
	case err != nil:
		return ReportView{}, err
	default:
		s.runKick()
	}
	return s.Get(ctx, v, reportID)
}

// FixedForMeNote is the comment a reporter's "fixed for me" leaves when
// others reported the same problem. It is stored English data, compared by
// clients to show their own words.
const FixedForMeNote = "Fixed for me."

// Reopen reopens the viewer's issue. A retry, or an issue already open,
// answers the current view.
func (s *Service) Reopen(ctx context.Context, v Viewer, reportID string) (ReportView, error) {
	report, issue, err := s.requireOpenable(ctx, v, reportID)
	if err != nil {
		return ReportView{}, err
	}
	uid := v.UserID
	_, err = s.store.setStatus(ctx, statusChange{
		IssueID: issue.ID, From: []string{StatusResolved, StatusDismissed}, To: StatusOpen, Actor: AuthorReporter,
		UserID: &uid, Profile: v.ProfileID, ReportID: report.ID, Checked: &issue.Snapshot,
	})
	switch {
	case errors.Is(err, ErrInvalidState):
	case err != nil:
		return ReportView{}, err
	default:
		s.runKick()
	}
	return s.Get(ctx, v, reportID)
}

// Withdraw deletes the viewer's report.
func (s *Service) Withdraw(ctx context.Context, v Viewer, reportID string) error {
	if err := s.ensureEnabled(ctx); err != nil {
		return err
	}
	return s.store.withdrawReport(ctx, v.UserID, v.ProfileID, reportID)
}

// --- admin ------------------------------------------------------------------

// AdminList returns the queue page, with one more row than the limit when
// another page follows.
func (s *Service) AdminList(ctx context.Context, f AdminFilter) ([]Issue, error) {
	return s.store.adminIssues(ctx, f)
}

// AdminCounts returns the queue's count per status.
func (s *Service) AdminCounts(ctx context.Context) (Counts, error) { return s.store.counts(ctx) }

// AdminGet returns an issue with its files, reports and full timeline.
func (s *Service) AdminGet(ctx context.Context, id string) (IssueDetail, error) {
	it, err := s.store.adminIssue(ctx, id)
	if err != nil {
		return IssueDetail{}, err
	}
	files, folderPaths, err := s.store.issueFiles(ctx, it)
	if err != nil {
		return IssueDetail{}, err
	}
	reports, err := s.store.reports(ctx, id)
	if err != nil {
		return IssueDetail{}, err
	}
	activity, err := s.store.activity(ctx, it, nil)
	if err != nil {
		return IssueDetail{}, err
	}
	return IssueDetail{Issue: it, Files: files, FolderPaths: folderPaths, Reports: reports, Activity: activity}, nil
}

// AdminUpdate changes an issue's status (and note) after guard approves the
// stored revision.
func (s *Service) AdminUpdate(ctx context.Context, a Admin, id, status string, note *string, guard func(int64) error) (Issue, error) {
	if note != nil {
		if err := validateText("note", *note); err != nil {
			return Issue{}, err
		}
	}
	var from []string
	switch status {
	case StatusOpen:
		from = []string{StatusResolved, StatusDismissed}
	case StatusResolved, StatusDismissed:
		from = []string{StatusOpen}
	default:
		return Issue{}, invalid("status", "invalid", "Status is open, resolved or dismissed.")
	}
	uid := a.UserID
	it, err := s.store.setStatus(ctx, statusChange{
		IssueID: id, From: from, To: status, Note: note, Actor: AuthorAdmin, UserID: &uid, Profile: a.ProfileID, Guard: guard,
	})
	if err != nil {
		return Issue{}, err
	}
	s.runKick()
	return it, nil
}

// AdminReply adds an admin comment: to every reporter, or to one report.
func (s *Service) AdminReply(ctx context.Context, a Admin, id, reportID, body string) (Activity, error) {
	if err := validateText("body", body); err != nil {
		return Activity{}, err
	}
	if strings.TrimSpace(body) == "" {
		return Activity{}, invalid("body", "required", "Write a reply.")
	}
	audience := AudienceReporters
	if reportID != "" {
		audience = AudienceReport
	}
	uid := a.UserID
	// A reply to every reporter is shared with the tracker when its
	// connection shares comments; a reply to one report stays in Silo.
	act, err := s.store.addComment(ctx, Activity{
		IssueID: id, Kind: ActivityComment, Audience: audience, ReportID: reportID,
		AuthorKind: AuthorAdmin, AuthorUserID: &uid, AuthorProfileID: a.ProfileID, Body: body,
	}, commentOptions{notify: true, relay: reportID == ""})
	if err != nil {
		return Activity{}, err
	}
	s.runKick()
	return act, nil
}

// AdminDelete removes an issue after guard approves the stored revision.
func (s *Service) AdminDelete(ctx context.Context, id string, guard func(int64) error) error {
	return s.store.deleteIssue(ctx, id, guard)
}

// AdminForward retries a failed or unsupported forward now.
func (s *Service) AdminForward(ctx context.Context, id string) error {
	if err := s.store.requestForward(ctx, id); err != nil {
		return err
	}
	s.runKick()
	return nil
}

// Settings returns the server-wide settings.
func (s *Service) Settings(ctx context.Context) (Settings, error) { return s.store.Settings(ctx) }

// UpdateSettings applies a settings update after guard approves the revision.
func (s *Service) UpdateSettings(ctx context.Context, update SettingsUpdate, guard func(int64) error) (Settings, error) {
	return s.store.UpdateSettings(ctx, update, guard)
}
