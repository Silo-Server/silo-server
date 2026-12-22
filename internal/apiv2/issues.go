package apiv2

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/issues"
)

const (
	issuesTag           = "issues"
	opListIssueReports  = "listIssueReports"
	issueReportsSort    = "created_at:desc"
	issueReportsTiebrkr = "id:desc"
)

// IssueService is the issues seam, implemented by *issues.Service.
type IssueService interface {
	Create(context.Context, issues.Viewer, issues.CreateInput) (issues.ReportView, error)
	Get(context.Context, issues.Viewer, string) (issues.ReportView, error)
	List(context.Context, issues.Viewer, issues.ViewerFilter) ([]issues.ReportView, error)
	Comment(context.Context, issues.Viewer, string, string, bool) (issues.Activity, error)
	Resolve(context.Context, issues.Viewer, string) (issues.ReportView, error)
	Reopen(context.Context, issues.Viewer, string) (issues.ReportView, error)
	Withdraw(context.Context, issues.Viewer, string) error

	AdminList(context.Context, issues.AdminFilter) ([]issues.Issue, error)
	AdminCounts(context.Context) (issues.Counts, error)
	AdminGet(context.Context, string) (issues.IssueDetail, error)
	AdminUpdate(context.Context, issues.Admin, string, string, *string, func(int64) error) (issues.Issue, error)
	AdminReply(context.Context, issues.Admin, string, string, string) (issues.Activity, error)
	AdminDelete(context.Context, string, func(int64) error) error
	AdminForward(context.Context, string) error
	Settings(context.Context) (issues.Settings, error)
	UpdateSettings(context.Context, issues.SettingsUpdate, func(int64) error) (issues.Settings, error)
}

// IssueFeatureStatus is the issues capability for the viewer.
type IssueFeatureStatus struct {
	Capability
	Categories        []string `json:"categories" doc:"Categories a report may name, in display order. Render a category you don't know as other"`
	CommentsSupported bool     `json:"comments_supported" doc:"POST /issues/{id}/comments adds a comment for the server's administrators"`
	SharedWithTracker bool     `json:"shared_with_tracker" doc:"New issues also go to an outside issue tracker the administrators chose, with the reporter's words and profile name; say so where people report"`
	TrackerCategories []string `json:"tracker_categories" doc:"The categories that go to the tracker when shared_with_tracker is true; empty means every category"`
	// CommentsSharedWithTracker is for the report dialog's notice.
	CommentsSharedWithTracker bool `json:"comments_shared_with_tracker" doc:"Comments on new issues, and the words of a report that joins an issue already filed, also go to the tracker; say so where people write them"`
}

type IssueFeatureStatusOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         IssueFeatureStatus
}

// IssueTarget is what a problem is about. The title fields are absent on a
// receipt.
type IssueTarget struct {
	Kind          string `json:"kind" enum:"movie,series,season,episode"`
	ContentID     ID     `json:"content_id" doc:"The movie, series, season or episode; empty on a receipt"`
	SeriesID      ID     `json:"series_id,omitempty" doc:"The series of a season or episode"`
	SeasonNumber  *int   `json:"season_number,omitempty"`
	EpisodeNumber *int   `json:"episode_number,omitempty"`
	Title         string `json:"title,omitempty" doc:"The movie's or the series' title, as it was when reported"`
	EpisodeTitle  string `json:"episode_title,omitempty"`
	Year          *int   `json:"year,omitempty"`
}

// IssueVersion is the version (file) a problem is about.
type IssueVersion struct {
	FileID     ID     `json:"file_id"`
	Label      string `json:"label" doc:"English label, such as \"Director's Cut · 2160p HDR · HEVC\"; clients may build their own from the other fields"`
	EditionKey string `json:"edition_key,omitempty"`
	Edition    string `json:"edition,omitempty" doc:"The edition as the file names it"`
	Resolution string `json:"resolution,omitempty"`
	HDR        bool   `json:"hdr"`
	VideoCodec string `json:"video_codec,omitempty"`
	PartIndex  int    `json:"part_index,omitempty"`
	PartTotal  int    `json:"part_total,omitempty"`
}

// IssueActivityEntry is one entry of a report's timeline.
type IssueActivityEntry struct {
	ID         ID      `json:"id"`
	Kind       string  `json:"kind" enum:"comment,status"`
	Author     string  `json:"author" enum:"you,admin,system" doc:"Who wrote it. A change made in the server's outside issue tracker reads as admin"`
	AuthorName string  `json:"author_name,omitempty" doc:"An administrator's profile name, when shown"`
	Body       string  `json:"body"`
	StatusFrom string  `json:"status_from,omitempty"`
	StatusTo   string  `json:"status_to,omitempty"`
	CreatedAt  Instant `json:"created_at"`
}

// IssueReport is one of the viewer's reports and the status of its problem.
type IssueReport struct {
	ID                        ID                   `json:"id"`
	IssueID                   ID                   `json:"issue_id" doc:"The issue this report belongs to"`
	Status                    string               `json:"status" enum:"open,resolved,dismissed" doc:"The issue's status"`
	Category                  string               `json:"category" doc:"video, audio, subtitles, metadata, version (wrong version or edition) or other; render an unknown value as other"`
	Receipt                   bool                 `json:"receipt" doc:"True when the viewer can no longer open the title, or it left the library: target, version, description, note and activity are left out"`
	Target                    IssueTarget          `json:"target"`
	Version                   *IssueVersion        `json:"version" doc:"The version the issue is about; null for all versions"`
	Description               string               `json:"description"`
	PositionMS                *int64               `json:"position_ms,omitempty" doc:"Where playback was when reported"`
	ResolutionNote            string               `json:"resolution_note,omitempty" doc:"The administrator's note when the issue was resolved or dismissed"`
	PlaybackAttached          bool                 `json:"playback_attached" doc:"Playback details from the session were attached for the administrators"`
	CommentsSharedWithTracker bool                 `json:"comments_shared_with_tracker" doc:"Comments on this report go to the server's outside issue tracker as well as its administrators. Say so where the viewer writes one, and send tracker_disclosure_shown with the comment"`
	CreatedAt                 Instant              `json:"created_at"`
	UpdatedAt                 Instant              `json:"updated_at" doc:"When the issue last changed"`
	ResolvedAt                NullableInstant      `json:"resolved_at"`
	Activity                  []IssueActivityEntry `json:"activity,omitempty" doc:"Present on single-report answers: the timeline addressed to the viewer, oldest first"`
}

type IssueReportOutput struct{ Body IssueReport }

type IssueReportListOutput struct {
	Body Collection[IssueReport]
}

// IssueReportCreateBody files a report.
type IssueReportCreateBody struct {
	SubmissionID       string                   `json:"submission_id" minLength:"8" maxLength:"64" doc:"A client-generated id, such as a UUID. Repeating a create with the same id answers with the report it made"`
	Target             IssueTargetRef           `json:"target"`
	Category           string                   `json:"category" enum:"video,audio,subtitles,metadata,version,other"`
	Description        string                   `json:"description,omitempty" maxLength:"2000" doc:"What's wrong; required for other"`
	MediaFileID        ID                       `json:"media_file_id,omitempty" doc:"The version the issue is about, for a movie or episode. Leave it out for all versions; from the player, the playing version is used. A title with one version records it either way"`
	PositionMS         *int64                   `json:"position_ms,omitempty" minimum:"0"`
	PlaybackSessionID  string                   `json:"playback_session_id,omitempty" maxLength:"128" doc:"The viewer's playback session, from the player; the server attaches what it knows about the session for the administrators"`
	ClientObservations *IssueClientObservations `json:"client_observations,omitempty"`
}

// IssueTargetRef names a report's target.
type IssueTargetRef struct {
	Kind      string `json:"kind" enum:"movie,series,season,episode"`
	ContentID ID     `json:"content_id"`
}

// IssueClientObservations are facts only the client has.
type IssueClientObservations struct {
	SubtitleDelayMS *int   `json:"subtitle_delay_ms,omitempty" minimum:"-600000" maximum:"600000"`
	DroppedFrames   *int   `json:"dropped_frames,omitempty" minimum:"0"`
	DecodeEngine    string `json:"decode_engine,omitempty" maxLength:"64"`
}

type IssueReportCreateInput struct {
	Body IssueReportCreateBody
}

type IssueReportListInput struct {
	Status    string `query:"status" enum:"open,resolved,dismissed" doc:"Only reports whose issue has this status"`
	ContentID string `query:"content_id" maxLength:"64" doc:"Only reports on this title (a movie, series, season or episode, matching a series' seasons and episodes too)"`
	Limit     int    `query:"limit" minimum:"1" maximum:"100" default:"50"`
	Cursor    string `query:"cursor"`
}

type IssueReportGetInput struct {
	ID string `path:"id" maxLength:"64"`
}

type IssueCommentBody struct {
	Body string `json:"body" minLength:"1" maxLength:"2000"`
	// TrackerDisclosureShown says the client showed the report's
	// comments_shared_with_tracker notice where the comment was written.
	TrackerDisclosureShown bool `json:"tracker_disclosure_shown,omitempty" doc:"Set when the client told the viewer, where they wrote the comment, that comments are shared with the server's outside issue tracker (the report's comments_shared_with_tracker). Without it the comment stays on this server"`
}

type IssueCommentInput struct {
	ID   string `path:"id" maxLength:"64"`
	Body IssueCommentBody
}

type IssueActivityOutput struct{ Body IssueActivityEntry }

type issueCursor struct {
	CreatedAt time.Time `json:"c"`
	ID        string    `json:"i"`
}

func (reg *Registry) issueService() (IssueService, *Problem) {
	if reg.deps.Issues == nil {
		return nil, unavailable("issues")
	}
	return reg.deps.Issues, nil
}

func issueViewer(ctx context.Context) (issues.Viewer, *Problem) {
	user, profile, p := viewerIdentity(ctx)
	if p != nil {
		return issues.Viewer{}, p
	}
	return issues.Viewer{UserID: user, ProfileID: profile, Access: handlers.AccessFilterFromContext(ctx, "")}, nil
}

// issueProblem maps the service's errors.
func issueProblem(err error) error {
	if p, ok := errors.AsType[*Problem](err); ok {
		return p
	}
	if field, ok := errors.AsType[*issues.FieldError](err); ok {
		return validationProblem(locationBody+"."+field.Field, field.Code, field.Message)
	}
	switch {
	case errors.Is(err, issues.ErrDisabled):
		return CapabilityProblem(StateDisabled, "issues")
	case errors.Is(err, issues.ErrNotFound):
		return NewProblem(TypeNotFound, "Not found.")
	case errors.Is(err, issues.ErrQuota):
		return NewProblem(TypeRateLimited, "Too many open reports: at most "+strconv.Itoa(issues.MaxOpenReportsPerAccount)+" per account until some are resolved.")
	case errors.Is(err, issues.ErrDailyLimit):
		p := NewProblem(TypeRateLimited, "Too many issue reports and updates today: at most "+strconv.Itoa(issues.MaxDailyReporterWrites)+" a day per account.")
		if limit, ok := errors.AsType[*issues.DailyLimitError](err); ok {
			p = p.WithRetryAfter(int(math.Ceil(limit.RetryAfter.Seconds())))
		}
		return p
	case errors.Is(err, issues.ErrCommentLimit):
		return NewProblem(TypeRateLimited, "Too many comments on this report: at most "+strconv.Itoa(issues.MaxCommentsPerReport)+".")
	case errors.Is(err, issues.ErrConflict):
		return NewProblem(TypeConflict, "Another open issue covers the same title, version and category.")
	case errors.Is(err, issues.ErrSubmissionReuse):
		return NewProblem(TypeConflict, "That submission_id was already used for a different report.")
	case errors.Is(err, issues.ErrInvalidState):
		return NewProblem(TypeConflict, "Not allowed in the issue's current status.")
	case errors.Is(err, issues.ErrStale):
		return NewProblem(TypePreconditionFailed, "The issue changed since it was read.")
	}
	return serviceProblem(err)
}

func issueTargetOf(it issues.Issue) IssueTarget {
	t := IssueTarget{Kind: it.Kind, ContentID: ID(it.ContentID), SeriesID: ID(it.SeriesContentID),
		SeasonNumber: it.SeasonNumber, EpisodeNumber: it.EpisodeNumber, Title: it.Title, EpisodeTitle: it.EpisodeTitle, Year: it.Year}
	return t
}

func issueVersionOf(v *issues.VersionSnapshot) *IssueVersion {
	if v == nil {
		return nil
	}
	return &IssueVersion{FileID: ID(strconv.Itoa(v.FileID)), Label: v.Label(), EditionKey: v.EditionKey, Edition: v.EditionRaw,
		Resolution: v.Resolution, HDR: v.HDR, VideoCodec: v.VideoCodec, PartIndex: v.PartIndex, PartTotal: v.PartTotal}
}

func issueActivityOf(a issues.Activity) IssueActivityEntry {
	author := a.AuthorKind
	name := ""
	switch a.AuthorKind {
	case issues.AuthorReporter:
		author = "you"
	case issues.AuthorAdmin:
		name = a.AuthorName
	case issues.AuthorTracker:
		// Viewers don't see the tracker plumbing: someone with admin
		// rights acted there.
		author = issues.AuthorAdmin
	}
	return IssueActivityEntry{ID: ID(a.ID), Kind: a.Kind, Author: author, AuthorName: name, Body: a.Body,
		StatusFrom: a.StatusFrom, StatusTo: a.StatusTo, CreatedAt: NewInstant(a.CreatedAt)}
}

func issueReportOf(v issues.ReportView, withActivity bool) IssueReport {
	out := IssueReport{
		ID: ID(v.Report.ID), IssueID: ID(v.Issue.ID), Status: v.Issue.Status, Category: v.Issue.Category, Receipt: v.Receipt,
		Target: issueTargetOf(v.Issue), Version: issueVersionOf(v.Issue.Version), Description: v.Report.Description,
		PositionMS: v.Report.PositionMS, ResolutionNote: v.Issue.ResolutionNote, PlaybackAttached: v.Report.PlaybackContext != nil,
		CommentsSharedWithTracker: v.Issue.Tracker.SharesComments && !v.Receipt,
		CreatedAt:                 NewInstant(v.Report.CreatedAt), UpdatedAt: NewInstant(v.Issue.UpdatedAt), ResolvedAt: nullableInstantOf(v.Issue.ResolvedAt),
	}
	if withActivity {
		out.Activity = make([]IssueActivityEntry, 0, len(v.Activity))
		for _, a := range v.Activity {
			out.Activity = append(out.Activity, issueActivityOf(a))
		}
	}
	return out
}

func registerIssues(reg *Registry) {
	registerIssueStatus(reg)
	registerIssueCreate(reg)
	registerIssueReads(reg)
	registerIssueWrites(reg)
}

func issueOp(method, path, id, summary string) Operation {
	o := Operation{Operation: humaOp(method, Prefix+path, id, issuesTag, summary), Class: ClassProfileScoped, ServiceBacked: true, Origins: grantedRefusedIssueReports}
	o.Errors = []int{http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests}
	if method != http.MethodGet {
		o.DemoRestricted = true
		o.RetrySafety = RetrySafetyNonRetryable
	}
	return o
}

func registerIssueStatus(reg *Registry) {
	Register(reg, issueOp(http.MethodGet, "/issues/status", "getIssueStatus", "Get the issues capability for the current viewer."),
		func(ctx context.Context, _ *CapabilityInput) (*IssueFeatureStatusOutput, error) {
			svc := reg.deps.Issues
			if svc == nil {
				return &IssueFeatureStatusOutput{Body: IssueFeatureStatus{Capability: Capability{State: StateNotConfigured}, Categories: []string{},
					TrackerCategories: []string{}}}, nil
			}
			if _, p := issueViewer(ctx); p != nil {
				return nil, p
			}
			settings, err := svc.Settings(ctx)
			if err != nil {
				return nil, issueProblem(err)
			}
			// Every signed-in viewer may report while the feature is on.
			allowed := settings.Enabled
			return &IssueFeatureStatusOutput{Body: IssueFeatureStatus{
				Capability: Capability{State: enabledCapabilityState(settings.Enabled), Allowed: &allowed},
				Categories: append([]string(nil), issues.Categories...), CommentsSupported: true,
				SharedWithTracker:         settings.ActiveTrackerConnectionID != "",
				TrackerCategories:         NonNil(settings.ActiveTrackerCategories),
				CommentsSharedWithTracker: settings.ActiveTrackerSharesComments,
			}}, nil
		})
}

func registerIssueCreate(reg *Registry) {
	create := issueOp(http.MethodPost, "/issues", "createIssueReport", "Report an issue with a movie, series, season or episode in the library. Joins the open issue for the same title, version and category, or opens one; the answer has the same shape either way. Retry-safe through submission_id.")
	create.DefaultStatus = http.StatusCreated
	create.RetrySafety = RetrySafetyUniqueConstraint
	create.MaxBodyBytes = 16384
	Register(reg, create, func(ctx context.Context, in *IssueReportCreateInput) (*IssueReportOutput, error) {
		svc, p := reg.issueService()
		if p != nil {
			return nil, p
		}
		viewer, p := issueViewer(ctx)
		if p != nil {
			return nil, p
		}
		input := issues.CreateInput{
			SubmissionID: in.Body.SubmissionID, Target: issues.Target{Kind: in.Body.Target.Kind, ContentID: string(in.Body.Target.ContentID)},
			Category: in.Body.Category, Description: in.Body.Description, PositionMS: in.Body.PositionMS,
			PlaybackSessionID: in.Body.PlaybackSessionID,
		}
		if in.Body.MediaFileID != "" {
			id, err := strconv.Atoi(string(in.Body.MediaFileID))
			if err != nil || id <= 0 {
				return nil, validationProblem(locationBody+".media_file_id", codeInvalid, "Unknown version.")
			}
			input.MediaFileID = &id
		}
		if o := in.Body.ClientObservations; o != nil {
			input.ClientObservations = &issues.ClientObservations{SubtitleDelayMS: o.SubtitleDelayMS, DroppedFrames: o.DroppedFrames, DecodeEngine: o.DecodeEngine}
		}
		view, err := svc.Create(ctx, viewer, input)
		if err != nil {
			return nil, issueProblem(err)
		}
		return &IssueReportOutput{Body: issueReportOf(view, true)}, nil
	})
}

func registerIssueReads(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, issueOp(http.MethodGet, "/issues", opListIssueReports, "List the viewer's issues, newest first."),
		func(ctx context.Context, in *IssueReportListInput) (*IssueReportListOutput, error) {
			svc, p := reg.issueService()
			if p != nil {
				return nil, p
			}
			viewer, p := issueViewer(ctx)
			if p != nil {
				return nil, p
			}
			scope := CursorScope{OperationID: opListIssueReports, Security: strconv.Itoa(viewer.UserID) + "/" + viewer.ProfileID,
				Filter: in.Status + "|" + in.ContentID, Sort: issueReportsSort, Tiebreaker: issueReportsTiebrkr}
			filter := issues.ViewerFilter{Status: in.Status, ContentID: in.ContentID, Limit: in.Limit}
			if in.Cursor != "" {
				var c issueCursor
				if p := cursors.Decode(scope, in.Cursor, &c); p != nil {
					return nil, p
				}
				filter.AfterCreatedAt, filter.AfterID = &c.CreatedAt, c.ID
			}
			rows, err := svc.List(ctx, viewer, filter)
			if err != nil {
				return nil, issueProblem(err)
			}
			more := len(rows) > in.Limit
			if more {
				rows = rows[:in.Limit]
			}
			items := make([]IssueReport, 0, len(rows))
			for _, row := range rows {
				items = append(items, issueReportOf(row, false))
			}
			next := ""
			if more {
				last := rows[len(rows)-1].Report
				if next, err = cursors.Encode(scope, issueCursor{CreatedAt: last.CreatedAt, ID: last.ID}); err != nil {
					return nil, serviceProblem(err)
				}
			}
			return &IssueReportListOutput{Body: Paginated(items, next)}, nil
		})

	Register(reg, issueOp(http.MethodGet, "/issues/{id}", "getIssueReport", "Get one of the viewer's issues with its timeline."),
		func(ctx context.Context, in *IssueReportGetInput) (*IssueReportOutput, error) {
			return reg.issueReportCall(ctx, func(svc IssueService, v issues.Viewer) (issues.ReportView, error) { return svc.Get(ctx, v, in.ID) })
		})
}

func registerIssueWrites(reg *Registry) {
	comment := issueOp(http.MethodPost, "/issues/{id}/comments", "addIssueReportComment", "Add a comment for the server's administrators. Only the viewer and administrators see it in Silo; with tracker_disclosure_shown, it also goes to the outside tracker when the report's comments_shared_with_tracker is true.")
	comment.DefaultStatus = http.StatusCreated
	comment.MaxBodyBytes = 8192
	Register(reg, comment, func(ctx context.Context, in *IssueCommentInput) (*IssueActivityOutput, error) {
		svc, p := reg.issueService()
		if p != nil {
			return nil, p
		}
		viewer, p := issueViewer(ctx)
		if p != nil {
			return nil, p
		}
		act, err := svc.Comment(ctx, viewer, in.ID, in.Body.Body, in.Body.TrackerDisclosureShown)
		if err != nil {
			return nil, issueProblem(err)
		}
		return &IssueActivityOutput{Body: issueActivityOf(act)}, nil
	})

	resolve := issueOp(http.MethodPost, "/issues/{id}/resolve", "resolveIssueReport", "Tell the administrators the issue is fixed for the viewer. Resolves it when nobody else reported it; otherwise leaves them a note. The answer has the same shape either way.")
	resolve.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, resolve, func(ctx context.Context, in *IssueReportGetInput) (*IssueReportOutput, error) {
		return reg.issueReportCall(ctx, func(svc IssueService, v issues.Viewer) (issues.ReportView, error) { return svc.Resolve(ctx, v, in.ID) })
	})

	reopen := issueOp(http.MethodPost, "/issues/{id}/reopen", "reopenIssueReport", "Reopen the viewer's resolved or dismissed issue. It counts against the account's open reports again: at the limit it answers 429.")
	reopen.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, reopen, func(ctx context.Context, in *IssueReportGetInput) (*IssueReportOutput, error) {
		return reg.issueReportCall(ctx, func(svc IssueService, v issues.Viewer) (issues.ReportView, error) { return svc.Reopen(ctx, v, in.ID) })
	})

	withdraw := issueOp(http.MethodDelete, "/issues/{id}", "withdrawIssueReport", "Withdraw one of the viewer's reports.")
	withdraw.DefaultStatus = http.StatusNoContent
	withdraw.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, withdraw, func(ctx context.Context, in *IssueReportGetInput) (*struct{}, error) {
		svc, p := reg.issueService()
		if p != nil {
			return nil, p
		}
		viewer, p := issueViewer(ctx)
		if p != nil {
			return nil, p
		}
		if err := svc.Withdraw(ctx, viewer, in.ID); err != nil {
			return nil, issueProblem(err)
		}
		return nil, nil
	})
}

func (reg *Registry) issueReportCall(ctx context.Context, call func(IssueService, issues.Viewer) (issues.ReportView, error)) (*IssueReportOutput, error) {
	svc, p := reg.issueService()
	if p != nil {
		return nil, p
	}
	viewer, p := issueViewer(ctx)
	if p != nil {
		return nil, p
	}
	view, err := call(svc, viewer)
	if err != nil {
		return nil, issueProblem(err)
	}
	return &IssueReportOutput{Body: issueReportOf(view, true)}, nil
}
