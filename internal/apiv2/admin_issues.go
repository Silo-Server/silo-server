package apiv2

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/issues"
)

const (
	opListAdminIssues = "listAdminIssues"
	adminIssuesSort   = "created_at:desc"
	adminIssuesTie    = "id:desc"
)

// AdminIssueTracker is an issue's mirroring state in the outside tracker.
type AdminIssueTracker struct {
	ConnectionID ID              `json:"connection_id,omitempty"`
	State        string          `json:"state" enum:"none,pending,sent,unsupported,failed,detached" doc:"none: not mirrored. pending: waiting to be filed. sent: mirrored; a status change waiting to be sent shows in last_error while it retries. unsupported: the tracker can't take this title. failed: gave up filing; forward again. detached: no longer mirrored"`
	ExternalID   string          `json:"external_id,omitempty"`
	ExternalURL  string          `json:"external_url,omitempty" format:"uri"`
	LastError    string          `json:"last_error,omitempty"`
	SyncedAt     NullableInstant `json:"synced_at"`
}

// AdminIssue is one problem in the admin queue.
type AdminIssue struct {
	ETag              string            `json:"etag" doc:"Validator for PATCH and DELETE"`
	ID                ID                `json:"id"`
	Status            string            `json:"status" enum:"open,resolved,dismissed"`
	Category          string            `json:"category"`
	Target            IssueTarget       `json:"target"`
	Version           *IssueVersion     `json:"version" doc:"The version the issue is about; null for all versions"`
	Numbering         string            `json:"numbering,omitempty" doc:"The provider whose season order the target's numbers follow"`
	ResolutionNote    string            `json:"resolution_note,omitempty"`
	ResolvedByUserID  ID                `json:"resolved_by_user_id,omitempty"`
	ResolvedAt        NullableInstant   `json:"resolved_at"`
	ReportCount       int               `json:"report_count"`
	PosterURL         string            `json:"poster_url,omitempty" format:"uri-reference" doc:"Card-size poster as a signed path on this server when the title is in the library and has a poster; absent otherwise"`
	LatestDescription string            `json:"latest_description,omitempty" doc:"Newest non-empty reporter description, for previewing in the queue"`
	Tracker           AdminIssueTracker `json:"tracker"`
	CreatedAt         Instant           `json:"created_at"`
	UpdatedAt         Instant           `json:"updated_at"`
}

// AdminIssueReport is one person's report on a problem.
type AdminIssueReport struct {
	ID                 ID                       `json:"id"`
	UserID             ID                       `json:"user_id"`
	ProfileID          string                   `json:"profile_id"`
	ReporterName       string                   `json:"reporter_name"`
	Description        string                   `json:"description"`
	PositionMS         *int64                   `json:"position_ms,omitempty"`
	PlaybackContext    *AdminIssuePlayback      `json:"playback_context,omitempty" doc:"What the server knew about the reporter's playback session when they reported; absent when none was attached"`
	ClientObservations *IssueClientObservations `json:"client_observations,omitempty" doc:"Facts the client reported about itself"`
	RelayState         string                   `json:"relay_state,omitempty" enum:"pending,sent,failed,canceled" doc:"For a report that joined an issue already filed: whether its words reached the tracker. Absent when they were never shared"`
	CreatedAt          Instant                  `json:"created_at"`
}

// AdminIssuePlayback is the server's snapshot of a reporter's playback
// session, taken when they reported.
type AdminIssuePlayback struct {
	SessionID         string                                  `json:"session_id"`
	Ended             bool                                    `json:"ended" doc:"The session had already ended when the report was made"`
	PlayMethod        string                                  `json:"play_method,omitempty" doc:"direct, remux or transcode"`
	ClientName        string                                  `json:"client_name,omitempty"`
	ClientVersion     string                                  `json:"client_version,omitempty"`
	ClientBuild       string                                  `json:"client_build,omitempty" doc:"Build of that version the client reported, an opaque identifier"`
	DevicePlatform    string                                  `json:"device_platform,omitempty"`
	AdaptationReasons []string                                `json:"adaptation_reasons,omitempty"`
	AudioTrackIndex   *int                                    `json:"audio_track_index,omitempty"`
	TargetResolution  string                                  `json:"target_resolution,omitempty"`
	TargetVideoCodec  string                                  `json:"target_video_codec,omitempty"`
	TargetAudioCodec  string                                  `json:"target_audio_codec,omitempty"`
	TargetBitrateKbps int                                     `json:"target_bitrate_kbps,omitempty"`
	OutputContainer   string                                  `json:"output_container,omitempty"`
	OutputProtocol    string                                  `json:"output_protocol,omitempty"`
	HardwareAccel     string                                  `json:"hardware_accel,omitempty"`
	ToneMapMode       string                                  `json:"tone_map_mode,omitempty"`
	PlanID            string                                  `json:"plan_id,omitempty"`
	VideoDecision     string                                  `json:"video_decision,omitempty"`
	AudioDecision     string                                  `json:"audio_decision,omitempty"`
	EndReason         string                                  `json:"end_reason,omitempty"`
	Subtitle          NullableObject[PlaybackSessionSubtitle] `json:"subtitle" doc:"The subtitle the session's plan delivered when the issue was reported; null when it showed none or the server didn't record it"`
}

// AdminIssueActivity is one entry of a problem's full timeline.
type AdminIssueActivity struct {
	ID         ID      `json:"id"`
	Kind       string  `json:"kind" enum:"comment,status"`
	Audience   string  `json:"audience" enum:"reporters,report,admins" doc:"reporters: every reporter sees it. report: one reporter (report_id) and administrators. admins: administrators only"`
	ReportID   ID      `json:"report_id,omitempty"`
	Author     string  `json:"author" enum:"reporter,admin,tracker,system"`
	AuthorName string  `json:"author_name,omitempty"`
	Body       string  `json:"body"`
	StatusFrom string  `json:"status_from,omitempty"`
	StatusTo   string  `json:"status_to,omitempty"`
	RelayState string  `json:"relay_state,omitempty" enum:"pending,sent,failed,canceled" doc:"For a comment shared with the tracker: pending, sent, failed (the tracker refused it or Silo couldn't confirm it), or canceled (sharing stopped first). Absent when it was never shared"`
	CreatedAt  Instant `json:"created_at"`
}

// AdminIssueFile is one media file behind an issue, for administrators.
type AdminIssueFile struct {
	FileID      ID     `json:"file_id"`
	FilePath    string `json:"file_path" doc:"The file's path as the scanning server stores it"`
	LibraryName string `json:"library_name,omitempty"`
	Label       string `json:"label,omitempty" doc:"English version label, such as \"Director's Cut · 2160p HDR · HEVC\""`
	Edition     string `json:"edition,omitempty"`
	Resolution  string `json:"resolution,omitempty"`
	HDR         bool   `json:"hdr"`
	VideoCodec  string `json:"video_codec,omitempty"`
	AudioCodec  string `json:"audio_codec,omitempty"`
	Container   string `json:"container,omitempty"`
	FileSize    int64  `json:"file_size,omitempty" doc:"Bytes"`
	Present     bool   `json:"present" doc:"True when the file is still present in the library"`
}

// AdminIssueDetail is a problem with its files, reports and timeline.
type AdminIssueDetail struct {
	AdminIssue
	ProviderIDs        map[string]string    `json:"provider_ids,omitempty" doc:"External metadata ids snapshotted when reported (such as tmdb, imdb, tvdb)"`
	EpisodeProviderIDs map[string]string    `json:"episode_provider_ids,omitempty" doc:"External metadata ids of the season or episode, when reported"`
	Files              []AdminIssueFile     `json:"files,omitempty" doc:"Media files behind this issue: the reported version's file, or up to 50 current files of a movie or episode reported for all versions"`
	FolderPaths        []string             `json:"folder_paths,omitempty" doc:"Up to 20 distinct folder paths on disk for a series or season issue"`
	Reports            []AdminIssueReport   `json:"reports"`
	Activity           []AdminIssueActivity `json:"activity"`
}

type AdminIssueOutput struct {
	ETag string `header:"ETag"`
	Body AdminIssue
}

type AdminIssueDetailOutput struct {
	ETag string `header:"ETag"`
	Body AdminIssueDetail
}

type AdminIssueListOutput struct {
	Body Collection[AdminIssue]
}

type AdminIssueCounts struct {
	Enabled   bool `json:"enabled" doc:"Whether reporting issues is switched on"`
	Open      int  `json:"open"`
	Resolved  int  `json:"resolved"`
	Dismissed int  `json:"dismissed"`
}

type AdminIssueCountsOutput struct{ Body AdminIssueCounts }

type AdminIssueListInput struct {
	Status       string `query:"status" enum:"open,resolved,dismissed"`
	Category     string `query:"category" enum:"video,audio,subtitles,metadata,version,other"`
	ContentID    string `query:"content_id" maxLength:"64" doc:"Only issues on this title, matching a series' seasons and episodes too"`
	UserID       string `query:"user_id" pattern:"^[1-9][0-9]{0,9}$" doc:"Only issues this account reported"`
	TrackerState string `query:"tracker_state" enum:"none,pending,sent,unsupported,failed,detached"`
	Q            string `query:"q" maxLength:"200" doc:"Only issues whose title or episode title contains this text"`
	Limit        int    `query:"limit" minimum:"1" maximum:"100" default:"50"`
	Cursor       string `query:"cursor"`
}

type AdminIssueGetInput struct {
	ID string `path:"id" maxLength:"64"`
}

type AdminIssueUpdateBody struct {
	Status string  `json:"status" enum:"open,resolved,dismissed"`
	Note   *string `json:"note,omitempty" maxLength:"2000" doc:"Shown to the reporters with a resolve or dismiss"`
}

type AdminIssueUpdateInput struct {
	ID          string `path:"id" maxLength:"64"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminIssueUpdateBody
}

type AdminIssueDeleteInput struct {
	ID          string `path:"id" maxLength:"64"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}

type AdminIssueReplyBody struct {
	Body     string `json:"body" minLength:"1" maxLength:"2000"`
	ReportID ID     `json:"report_id,omitempty" doc:"Address one reporter only; leave out to reply to every reporter"`
}

type AdminIssueReplyInput struct {
	ID   string `path:"id" maxLength:"64"`
	Body AdminIssueReplyBody
}

type AdminIssueReplyOutput struct{ Body AdminIssueActivity }

// AdminIssueSettings are the server-wide issue settings.
type AdminIssueSettings struct {
	ETag                      string `json:"etag"`
	Enabled                   bool   `json:"enabled" doc:"Users may report issues"`
	ActiveTrackerConnectionID ID     `json:"active_tracker_connection_id,omitempty" doc:"The tracker connection new issues are sent to; absent when they stay in Silo only"`
}

type AdminIssueSettingsOutput struct {
	ETag string `header:"ETag"`
	Body AdminIssueSettings
}

type AdminIssueSettingsBody struct {
	Enabled                   *bool   `json:"enabled,omitempty"`
	ActiveTrackerConnectionID *string `json:"active_tracker_connection_id,omitempty" maxLength:"64" doc:"A tracker connection id, or an empty string to keep new issues in Silo only"`
}

type AdminIssueSettingsInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminIssueSettingsBody
}

func adminIssueTag(id string, revision int64) EntityTag { return RenderETag("issue", id, revision) }

func adminIssueSettingsTag(revision int64) EntityTag {
	return RenderETag("issue-settings", "server", revision)
}

func adminIssueOf(ctx context.Context, posters *artworkurl.ItemPosters, it issues.Issue) AdminIssue {
	out := AdminIssue{
		ETag: adminIssueTag(it.ID, it.Revision).String(), ID: ID(it.ID), Status: it.Status, Category: it.Category,
		Target: issueTargetOf(it), Version: issueVersionOf(it.Version), Numbering: it.Numbering,
		ResolutionNote: it.ResolutionNote, ResolvedAt: nullableInstantOf(it.ResolvedAt), ReportCount: it.ReportCount,
		PosterURL: posters.URL(ctx, it.AccessContentID(), it.PosterPath), LatestDescription: it.LatestDescription,
		Tracker: AdminIssueTracker{ConnectionID: ID(it.Tracker.ConnectionID), State: it.Tracker.State, ExternalID: it.Tracker.ExternalID,
			ExternalURL: it.Tracker.ExternalURL, LastError: it.Tracker.LastError, SyncedAt: nullableInstantOf(it.Tracker.SyncedAt)},
		CreatedAt: NewInstant(it.CreatedAt), UpdatedAt: NewInstant(it.UpdatedAt),
	}
	if it.ResolvedByUserID != nil {
		out.ResolvedByUserID = ID(strconv.Itoa(*it.ResolvedByUserID))
	}
	return out
}

func adminIssueActivityOf(a issues.Activity) AdminIssueActivity {
	return AdminIssueActivity{ID: ID(a.ID), Kind: a.Kind, Audience: a.Audience, ReportID: ID(a.ReportID), Author: a.AuthorKind,
		AuthorName: a.AuthorName, Body: a.Body, StatusFrom: a.StatusFrom, StatusTo: a.StatusTo, RelayState: a.RelayState,
		CreatedAt: NewInstant(a.CreatedAt)}
}

func adminIssueReportOf(r issues.Report) AdminIssueReport {
	out := AdminIssueReport{ID: ID(r.ID), UserID: ID(strconv.Itoa(r.UserID)), ProfileID: r.ProfileID, ReporterName: r.ReporterName,
		Description: r.Description, PositionMS: r.PositionMS, RelayState: r.RelayState, CreatedAt: NewInstant(r.CreatedAt)}
	if pc := r.PlaybackContext; pc != nil {
		out.PlaybackContext = &AdminIssuePlayback{SessionID: pc.SessionID, Ended: pc.Ended, PlayMethod: pc.PlayMethod,
			ClientName: pc.ClientName, ClientVersion: pc.ClientVersion, ClientBuild: pc.ClientBuild, DevicePlatform: pc.DevicePlatform,
			AdaptationReasons: pc.AdaptationReasons, AudioTrackIndex: pc.AudioTrackIndex, TargetResolution: pc.TargetResolution,
			TargetVideoCodec: pc.TargetVideoCodec, TargetAudioCodec: pc.TargetAudioCodec, TargetBitrateKbps: pc.TargetBitrateKbps,
			OutputContainer: pc.OutputContainer, OutputProtocol: pc.OutputProtocol, HardwareAccel: pc.HardwareAccel,
			ToneMapMode: pc.ToneMapMode, PlanID: pc.PlanID, VideoDecision: pc.VideoDecision, AudioDecision: pc.AudioDecision,
			EndReason: pc.EndReason, Subtitle: playbackSessionSubtitleOf(pc.Subtitle)}
	}
	if o := r.ClientObservations; o != nil {
		out.ClientObservations = &IssueClientObservations{SubtitleDelayMS: o.SubtitleDelayMS, DroppedFrames: o.DroppedFrames, DecodeEngine: o.DecodeEngine}
	}
	return out
}

func adminIssueFileOf(f issues.IssueFile) AdminIssueFile {
	return AdminIssueFile{
		FileID:      ID(strconv.Itoa(f.FileID)),
		FilePath:    f.FilePath,
		LibraryName: f.LibraryName,
		Label:       f.Label(),
		Edition:     f.EditionRaw,
		Resolution:  f.Resolution,
		HDR:         f.HDR,
		VideoCodec:  f.VideoCodec,
		AudioCodec:  f.AudioCodec,
		Container:   f.Container,
		FileSize:    f.FileSize,
		Present:     f.Present,
	}
}

func adminIssueActor(ctx context.Context) issues.Admin {
	return issues.Admin{UserID: claimsFrom(ctx).UserID, ProfileID: profileFrom(ctx)}
}

func registerAdminIssues(reg *Registry) {
	registerAdminIssueQueue(reg)
	registerAdminIssueDetail(reg)
	registerAdminIssueWrites(reg)
	registerAdminIssueRemoval(reg)
	registerAdminIssueSettings(reg)
}

func adminIssueOp(method, path, id, summary string) Operation {
	o := Operation{Operation: humaOp(method, Prefix+path, id, "admin", summary), Class: ClassActingAdmin, ServiceBacked: true}
	o.Errors = []int{http.StatusNotFound, http.StatusConflict}
	if method != http.MethodGet {
		o.DemoRestricted = true
		o.RetrySafety = RetrySafetyNonRetryable
	}
	return o
}

func registerAdminIssueQueue(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, adminIssueOp(http.MethodGet, "/admin/issues", opListAdminIssues, "List reported issues, newest first."),
		func(ctx context.Context, in *AdminIssueListInput) (*AdminIssueListOutput, error) {
			svc, p := reg.issueService()
			if p != nil {
				return nil, p
			}
			scope := CursorScope{OperationID: opListAdminIssues, Security: "admin",
				Filter: strings.Join([]string{in.Status, in.Category, in.ContentID, in.UserID, in.TrackerState, in.Q}, "|"),
				Sort:   adminIssuesSort, Tiebreaker: adminIssuesTie}
			filter := issues.AdminFilter{Status: in.Status, Category: in.Category, ContentID: in.ContentID,
				TrackerState: in.TrackerState, Query: in.Q, Limit: in.Limit}
			if in.UserID != "" {
				filter.UserID, _ = strconv.Atoi(in.UserID)
			}
			if in.Cursor != "" {
				var c issueCursor
				if p := cursors.Decode(scope, in.Cursor, &c); p != nil {
					return nil, p
				}
				filter.AfterCreatedAt, filter.AfterID = &c.CreatedAt, c.ID
			}
			rows, err := svc.AdminList(ctx, filter)
			if err != nil {
				return nil, issueProblem(err)
			}
			more := len(rows) > in.Limit
			if more {
				rows = rows[:in.Limit]
			}
			items := make([]AdminIssue, 0, len(rows))
			for _, row := range rows {
				items = append(items, adminIssueOf(ctx, reg.deps.ItemPosters, row))
			}
			next := ""
			if more {
				last := rows[len(rows)-1]
				if next, err = cursors.Encode(scope, issueCursor{CreatedAt: last.CreatedAt, ID: last.ID}); err != nil {
					return nil, serviceProblem(err)
				}
			}
			return &AdminIssueListOutput{Body: Paginated(items, next)}, nil
		})
}

func registerAdminIssueDetail(reg *Registry) {
	Register(reg, adminIssueOp(http.MethodGet, "/admin/issues/counts", "getAdminIssueCounts", "Count reported issues by status."),
		func(ctx context.Context, _ *struct{}) (*AdminIssueCountsOutput, error) {
			svc, p := reg.issueService()
			if p != nil {
				return nil, p
			}
			c, err := svc.AdminCounts(ctx)
			if err != nil {
				return nil, issueProblem(err)
			}
			settings, err := svc.Settings(ctx)
			if err != nil {
				return nil, issueProblem(err)
			}
			return &AdminIssueCountsOutput{Body: AdminIssueCounts{Enabled: settings.Enabled, Open: c.Open, Resolved: c.Resolved, Dismissed: c.Dismissed}}, nil
		})

	Register(reg, adminIssueOp(http.MethodGet, "/admin/issues/{id}", "getAdminIssue", "Get a reported issue with every report and its full timeline."),
		func(ctx context.Context, in *AdminIssueGetInput) (*AdminIssueDetailOutput, error) {
			svc, p := reg.issueService()
			if p != nil {
				return nil, p
			}
			detail, err := svc.AdminGet(ctx, in.ID)
			if err != nil {
				return nil, issueProblem(err)
			}
			out := AdminIssueDetail{
				AdminIssue:         adminIssueOf(ctx, reg.deps.ItemPosters, detail.Issue),
				ProviderIDs:        detail.Issue.ProviderIDs,
				EpisodeProviderIDs: detail.Issue.EpisodeProviderIDs,
				FolderPaths:        detail.FolderPaths,
				Reports:            []AdminIssueReport{},
				Activity:           []AdminIssueActivity{},
			}
			for _, f := range detail.Files {
				out.Files = append(out.Files, adminIssueFileOf(f))
			}
			for _, r := range detail.Reports {
				out.Reports = append(out.Reports, adminIssueReportOf(r))
			}
			for _, a := range detail.Activity {
				out.Activity = append(out.Activity, adminIssueActivityOf(a))
			}
			return &AdminIssueDetailOutput{ETag: out.ETag, Body: out}, nil
		})
}

func registerAdminIssueWrites(reg *Registry) {
	update := adminIssueOp(http.MethodPatch, "/admin/issues/{id}", "updateAdminIssue", "Resolve, dismiss or reopen an issue. A mirrored issue's status is sent to its tracker after the change commits.")
	update.Guarded = true
	update.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, update, func(ctx context.Context, in *AdminIssueUpdateInput) (*AdminIssueOutput, error) {
		svc, p := reg.issueService()
		if p != nil {
			return nil, p
		}
		it, err := svc.AdminUpdate(ctx, adminIssueActor(ctx), in.ID, in.Body.Status, in.Body.Note, func(revision int64) error {
			if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, adminIssueTag(in.ID, revision)); p != nil {
				return p
			}
			return nil
		})
		if err != nil {
			return nil, issueProblem(err)
		}
		body := adminIssueOf(ctx, reg.deps.ItemPosters, it)
		return &AdminIssueOutput{ETag: body.ETag, Body: body}, nil
	})

	reply := adminIssueOp(http.MethodPost, "/admin/issues/{id}/replies", "replyAdminIssue", "Reply to every reporter of an issue, or to one report.")
	reply.DefaultStatus = http.StatusCreated
	reply.MaxBodyBytes = 8192
	Register(reg, reply, func(ctx context.Context, in *AdminIssueReplyInput) (*AdminIssueReplyOutput, error) {
		svc, p := reg.issueService()
		if p != nil {
			return nil, p
		}
		act, err := svc.AdminReply(ctx, adminIssueActor(ctx), in.ID, string(in.Body.ReportID), in.Body.Body)
		if err != nil {
			return nil, issueProblem(err)
		}
		return &AdminIssueReplyOutput{Body: adminIssueActivityOf(act)}, nil
	})
}

func registerAdminIssueRemoval(reg *Registry) {
	remove := adminIssueOp(http.MethodDelete, "/admin/issues/{id}", "deleteAdminIssue", "Delete an issue with its reports and timeline. A copy in the outside tracker stays there.")
	remove.Guarded = true
	remove.DefaultStatus = http.StatusNoContent
	remove.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, remove, func(ctx context.Context, in *AdminIssueDeleteInput) (*struct{}, error) {
		svc, p := reg.issueService()
		if p != nil {
			return nil, p
		}
		err := svc.AdminDelete(ctx, in.ID, func(revision int64) error {
			if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, adminIssueTag(in.ID, revision)); p != nil {
				return p
			}
			return nil
		})
		if err != nil {
			return nil, issueProblem(err)
		}
		return nil, nil
	})

	forward := adminIssueOp(http.MethodPost, "/admin/issues/{id}/forward", "forwardAdminIssue", "Send a failed or unsupported issue to its tracker again now.")
	forward.DefaultStatus = http.StatusAccepted
	forward.RetrySafety = RetrySafetyCoalescing
	Register(reg, forward, func(ctx context.Context, in *AdminIssueGetInput) (*struct{}, error) {
		svc, p := reg.issueService()
		if p != nil {
			return nil, p
		}
		if err := svc.AdminForward(ctx, in.ID); err != nil {
			return nil, issueProblem(err)
		}
		return nil, nil
	})
}

func registerAdminIssueSettings(reg *Registry) {
	Register(reg, adminIssueOp(http.MethodGet, "/admin/issue-settings", "getAdminIssueSettings", "Get the server-wide issue settings."),
		func(ctx context.Context, _ *struct{}) (*AdminIssueSettingsOutput, error) {
			svc, p := reg.issueService()
			if p != nil {
				return nil, p
			}
			s, err := svc.Settings(ctx)
			if err != nil {
				return nil, issueProblem(err)
			}
			body := adminIssueSettingsOf(s)
			return &AdminIssueSettingsOutput{ETag: body.ETag, Body: body}, nil
		})

	settings := adminIssueOp(http.MethodPatch, "/admin/issue-settings", "updateAdminIssueSettings", "Change the server-wide issue settings.")
	settings.Guarded = true
	settings.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, settings, func(ctx context.Context, in *AdminIssueSettingsInput) (*AdminIssueSettingsOutput, error) {
		svc, p := reg.issueService()
		if p != nil {
			return nil, p
		}
		s, err := svc.UpdateSettings(ctx, issues.SettingsUpdate{Enabled: in.Body.Enabled, ActiveTrackerConnectionID: in.Body.ActiveTrackerConnectionID},
			func(revision int64) error {
				if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, adminIssueSettingsTag(revision)); p != nil {
					return p
				}
				return nil
			})
		if err != nil {
			return nil, issueProblem(err)
		}
		body := adminIssueSettingsOf(s)
		return &AdminIssueSettingsOutput{ETag: body.ETag, Body: body}, nil
	})
}

func adminIssueSettingsOf(s issues.Settings) AdminIssueSettings {
	return AdminIssueSettings{ETag: adminIssueSettingsTag(s.Revision).String(), Enabled: s.Enabled, ActiveTrackerConnectionID: ID(s.ActiveTrackerConnectionID)}
}
