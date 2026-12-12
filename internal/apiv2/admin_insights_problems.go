package apiv2

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// The Insights Problems read: closed playback sessions that failed to start,
// ended before a picture or rebuffered heavily, and starts the server refused.
// The shared problem mapping and window validation live in admin_insights.go.

type AdminInsightsProblemsInput struct {
	Range            string `query:"range" enum:"7d,30d,90d,1y,all,custom" default:"30d" doc:"Preset time window or custom"`
	FromDate         string `query:"from_date" format:"date" doc:"Inclusive local start date (YYYY-MM-DD in tz), required when range=custom"`
	ToDate           string `query:"to_date" format:"date" doc:"Inclusive local end date (YYYY-MM-DD in tz), required when range=custom"`
	TZ               string `query:"tz" maxLength:"128" default:"UTC" doc:"IANA timezone identifier"`
	LibraryID        ID     `query:"library_id" doc:"Restrict to media belonging to this library"`
	UserID           ID     `query:"user_id" doc:"Restrict to this login account"`
	ProfileID        string `query:"profile_id" maxLength:"1024" doc:"Restrict to this household profile of user_id; requires user_id"`
	ClientName       string `query:"client_name" maxLength:"1024" doc:"Restrict to one client name, as a group row names it; Unknown matches sessions and refusals that report none"`
	DevicePlatform   string `query:"device_platform" maxLength:"1024" doc:"Restrict to one device platform, as a group row names it"`
	DeviceModel      string `query:"device_model" maxLength:"1024" doc:"Restrict to sessions with a plan reported by this device model, as a group row names it"`
	PlayMethod       string `query:"play_method" enum:"direct,remux,transcode" doc:"Restrict to the plan that carries the evidence being counted: the stalled plan for heavy buffering, the failed plan for a failed start, any plan otherwise. Leaves refused starts out"`
	AdaptationReason string `query:"adaptation_reason" maxLength:"128" doc:"Restrict to plans adapted for this reason, matched like play_method. Leaves refused starts out"`
	GroupBy          string `query:"group_by" enum:"client,platform,device,play_method,adaptation_reason" default:"client" doc:"Group rows by client name, device platform, device model, play method or adaptation reason. With play_method or adaptation_reason a session counts under each group one of its plans belongs to, so rows can add up to more than the totals, and no refused starts are shown. Those groups hold the keys unknown (the route was not recorded) and, for adaptation_reason, none (the plan was not adapted)"`
	Refresh          bool   `query:"refresh" default:"false" doc:"Invalidate cached insights aggregates before reading; ignored for scoped API keys"`
}

type AdminInsightsProblemsCoverage struct {
	Sessions              int64           `json:"sessions" doc:"Closed sessions in scope: those whose history row has an end reason"`
	ReportingSessions     int64           `json:"reporting_sessions" doc:"Sessions whose app reported a first frame, a failure or a playback summary"`
	PicturedSessions      int64           `json:"pictured_sessions" doc:"Sessions whose app reported a first frame"`
	UnreportedSessions    int64           `json:"unreported_sessions" doc:"Sessions with no first frame, plan failure or playback summary from the player. These never count as failed starts."`
	UnverifiedWebSessions int64           `json:"unverified_web_sessions" doc:"Sessions with a Silo Web summary from a player that does not mark how it counted stall time; its numbers are left out"`
	ReportsSince          NullableInstant `json:"reports_since" doc:"When the oldest stored plan row was created. Null when none is stored"`
	RefusalsSince         Instant         `json:"refusals_since" doc:"Start of the 90 day retention window for refused starts"`
}

type AdminInsightsProblemsRefusedStarts struct {
	Fault        int64 `json:"fault" doc:"Refused starts that point at the server or its media, counted as problems"`
	NotSupported int64 `json:"not_supported" doc:"Refused starts for a route the client or the file cannot take, counted beside the problems"`
	Policy       int64 `json:"policy" doc:"Refused starts for a limit or setting the admin chose, counted beside the problems"`
}

type AdminInsightsProblemsTotals struct {
	Problems           int64                              `json:"problems" doc:"failed_starts + heavy_buffering + refused_starts.fault"`
	FailedStarts       int64                              `json:"failed_starts"`
	RefusedStarts      AdminInsightsProblemsRefusedStarts `json:"refused_starts"`
	HeavyBuffering     int64                              `json:"heavy_buffering"`
	EndedBeforePicture int64                              `json:"ended_before_picture" doc:"Sessions that reported, showed no picture and did not fail; not counted in problems"`
}

type AdminInsightsNotSupportedReason struct {
	Reason  string   `json:"reason" doc:"Refusal reason code"`
	Count   int64    `json:"count"`
	Clients []string `json:"clients" doc:"Up to 10 client names the refusals came from"`
}

type AdminInsightsProblemsGroup struct {
	Key                   string `json:"key" doc:"The group's client name, platform, device model, play method or adaptation reason"`
	Sessions              int64  `json:"sessions"`
	PicturedSessions      int64  `json:"pictured_sessions"`
	FailedStarts          int64  `json:"failed_starts"`
	EndedBeforePicture    int64  `json:"ended_before_picture"`
	HeavyBuffering        int64  `json:"heavy_buffering"`
	UnverifiedWebSessions int64  `json:"unverified_web_sessions"`
	RefusedStarts         int64  `json:"refused_starts" doc:"Refused starts that are server faults; zero for play method and adaptation reason groups"`
}

type AdminInsightsProblemSession struct {
	Kind                  string   `json:"kind" enum:"failed_start,heavy_buffering,ended_before_picture"`
	SessionID             string   `json:"session_id" doc:"Playback history session id; read the session with getAdminPlaybackHistoryEntry"`
	StartedAt             Instant  `json:"started_at"`
	EndedAt               Instant  `json:"ended_at"`
	MediaItemID           string   `json:"media_item_id"`
	MediaType             string   `json:"media_type" doc:"episode, movie or another item type; empty when the item is gone"`
	Title                 string   `json:"title"`
	SeriesTitle           string   `json:"series_title" doc:"The episode's series; empty for other items"`
	SeasonNumber          *int     `json:"season_number" nullable:"true"`
	EpisodeNumber         *int     `json:"episode_number" nullable:"true"`
	UserID                ID       `json:"user_id"`
	UserName              string   `json:"user_name"`
	ProfileID             ID       `json:"profile_id"`
	ProfileName           string   `json:"profile_name"`
	ClientName            string   `json:"client_name"`
	DevicePlatform        string   `json:"device_platform"`
	DeviceModel           string   `json:"device_model"`
	PlayMethod            string   `json:"play_method" doc:"The play method of the plan that carries the evidence; empty when it was not recorded"`
	AdaptationReasons     []string `json:"adaptation_reasons" doc:"Why that plan's route adapts; empty when none or not recorded"`
	EndReason             string   `json:"end_reason"`
	PlayedMs              int64    `json:"played_ms" doc:"The evidence plan's verified played time in the session"`
	StallTotalMs          int64    `json:"stall_total_ms" doc:"The evidence plan's verified stall time in the session"`
	StallCount            int64    `json:"stall_count"`
	FailureClassification *string  `json:"failure_classification" nullable:"true" doc:"The failure class the player supplied for the plan shown in this row, or null if it supplied none for that plan."`
}

type AdminInsightsProblemRefusal struct {
	Reason         string  `json:"reason" doc:"Refusal reason code"`
	Kind           string  `json:"kind" enum:"fault,not_supported,policy"`
	Count          int64   `json:"count" doc:"Refused starts with the same viewer, profile, title, reason and client"`
	LastAt         Instant `json:"last_at"`
	MediaItemID    string  `json:"media_item_id"`
	MediaType      string  `json:"media_type"`
	Title          string  `json:"title"`
	UserID         ID      `json:"user_id"`
	UserName       string  `json:"user_name"`
	ProfileID      ID      `json:"profile_id"`
	ProfileName    string  `json:"profile_name"`
	ClientName     string  `json:"client_name"`
	DevicePlatform string  `json:"device_platform"`
	DeviceModel    string  `json:"device_model"`
}

type AdminInsightsProblems struct {
	From                Instant                           `json:"from"`
	To                  Instant                           `json:"to"`
	TZ                  string                            `json:"tz"`
	Coverage            AdminInsightsProblemsCoverage     `json:"coverage"`
	Totals              AdminInsightsProblemsTotals       `json:"totals"`
	NotSupportedReasons []AdminInsightsNotSupportedReason `json:"not_supported_reasons" doc:"Each not-supported refusal reason in the window, most frequent first"`
	GroupBy             string                            `json:"group_by" enum:"client,platform,device,play_method,adaptation_reason"`
	Groups              []AdminInsightsProblemsGroup      `json:"groups" doc:"Most sessions first, at most 200"`
	GroupsTruncated     bool                              `json:"groups_truncated" doc:"More than 200 groups matched; groups holds the 200 with the most sessions"`
	Problems            []AdminInsightsProblemSession     `json:"problems" doc:"The newest 100 sessions that failed to start, ended before a picture or buffered heavily, newest first"`
	ProblemsTruncated   bool                              `json:"problems_truncated" doc:"More than 100 problems matched; problems holds the newest 100"`
	Refusals            []AdminInsightsProblemRefusal     `json:"refusals" doc:"The newest 100 refusal groups of every kind, newest first"`
	RefusalsTruncated   bool                              `json:"refusals_truncated" doc:"More than 100 refusal groups matched; refusals holds the newest 100"`
}

type AdminInsightsProblemsOutput struct {
	Body AdminInsightsProblems
}

func registerAdminInsightsProblems(reg *Registry) {
	Register(reg, insightsOp("problems", "getAdminInsightsProblems", "Read closed playback sessions that failed to start, ended before a picture or buffered heavily, and the starts the server refused, grouped by client, platform, device, play method or adaptation reason."), func(ctx context.Context, in *AdminInsightsProblemsInput) (*AdminInsightsProblemsOutput, error) {
		if reg.deps.AdminInsights == nil {
			return nil, unavailable("insights")
		}
		q, p := insightsWindowQueryOf(in.Range, in.FromDate, in.ToDate, in.TZ, in.LibraryID, in.UserID, in.ProfileID)
		if p != nil {
			return nil, p
		}
		res, err := reg.deps.AdminInsights.ReadAdminInsightsProblems(ctx, handlers.AdminInsightsProblemsQuery{
			AdminInsightsWindowQuery: q,
			ClientName:               strings.TrimSpace(in.ClientName), DevicePlatform: strings.TrimSpace(in.DevicePlatform),
			DeviceModel: strings.TrimSpace(in.DeviceModel), PlayMethod: in.PlayMethod,
			AdaptationReason: strings.TrimSpace(in.AdaptationReason), GroupBy: in.GroupBy,
		}, cacheRefresh(ctx, in.Refresh))
		if errors.Is(err, handlers.ErrInvalidInsightsQuery) {
			// Only the time zone and custom window can fail after schema and scope validation.
			if _, zoneErr := time.LoadLocation(strings.TrimSpace(q.TZ)); zoneErr != nil {
				return nil, validationProblem("query.tz", codeInvalid, "Expected an IANA time zone.")
			}
			return nil, validationProblem("query.range", codeInvalid, "Invalid Insights date range.")
		}
		if err != nil || res == nil {
			return nil, adminInsightsProblem(err)
		}
		return &AdminInsightsProblemsOutput{Body: adminInsightsProblemsOf(res)}, nil
	})
}

func adminInsightsProblemsOf(res *handlers.AdminInsightsProblems) AdminInsightsProblems {
	body := AdminInsightsProblems{
		From: NewInstant(res.From), To: NewInstant(res.To), TZ: res.TZ,
		Coverage: AdminInsightsProblemsCoverage{
			Sessions: res.Coverage.Sessions, ReportingSessions: res.Coverage.ReportingSessions,
			PicturedSessions: res.Coverage.PicturedSessions, UnreportedSessions: res.Coverage.UnreportedSessions,
			UnverifiedWebSessions: res.Coverage.UnverifiedWebSessions,
			ReportsSince:          destinationInstant(res.Coverage.ReportsSince), RefusalsSince: NewInstant(res.Coverage.RefusalsSince),
		},
		Totals: AdminInsightsProblemsTotals{
			Problems: res.Totals.Problems, FailedStarts: res.Totals.FailedStarts, HeavyBuffering: res.Totals.HeavyBuffering,
			EndedBeforePicture: res.Totals.EndedBeforePicture,
			RefusedStarts:      AdminInsightsProblemsRefusedStarts(res.Totals.RefusedStarts),
		},
		NotSupportedReasons: make([]AdminInsightsNotSupportedReason, 0, len(res.NotSupportedReasons)),
		GroupBy:             res.GroupBy,
		Groups:              make([]AdminInsightsProblemsGroup, 0, len(res.Groups)),
		GroupsTruncated:     res.GroupsTruncated,
		Problems:            make([]AdminInsightsProblemSession, 0, len(res.Problems)),
		ProblemsTruncated:   res.ProblemsTruncated,
		Refusals:            make([]AdminInsightsProblemRefusal, 0, len(res.Refusals)),
		RefusalsTruncated:   res.RefusalsTruncated,
	}
	for _, r := range res.NotSupportedReasons {
		clients := r.Clients
		if clients == nil {
			clients = []string{}
		}
		body.NotSupportedReasons = append(body.NotSupportedReasons, AdminInsightsNotSupportedReason{Reason: r.Reason, Count: r.Count, Clients: clients})
	}
	for _, g := range res.Groups {
		body.Groups = append(body.Groups, AdminInsightsProblemsGroup(g))
	}
	for _, p := range res.Problems {
		reasons := p.AdaptationReasons
		if reasons == nil {
			reasons = []string{}
		}
		body.Problems = append(body.Problems, AdminInsightsProblemSession{
			Kind: p.Kind, SessionID: p.SessionID, StartedAt: NewInstant(p.StartedAt), EndedAt: NewInstant(p.EndedAt),
			MediaItemID: p.MediaItemID, MediaType: p.MediaType, Title: p.Title, SeriesTitle: p.SeriesTitle,
			SeasonNumber: p.SeasonNumber, EpisodeNumber: p.EpisodeNumber,
			UserID: IDFromInt(int64(p.UserID)), UserName: p.UserName, ProfileID: ID(p.ProfileID), ProfileName: p.ProfileName,
			ClientName: p.ClientName, DevicePlatform: p.DevicePlatform, DeviceModel: p.DeviceModel,
			PlayMethod: p.PlayMethod, AdaptationReasons: reasons, EndReason: p.EndReason,
			PlayedMs: p.PlayedMs, StallTotalMs: p.StallTotalMs, StallCount: p.StallCount,
			FailureClassification: p.FailureClassification,
		})
	}
	for _, r := range res.Refusals {
		body.Refusals = append(body.Refusals, AdminInsightsProblemRefusal{
			Reason: r.Reason, Kind: r.Kind, Count: r.Count, LastAt: NewInstant(r.LastAt),
			MediaItemID: r.MediaItemID, MediaType: r.MediaType, Title: r.Title,
			UserID: IDFromInt(int64(r.UserID)), UserName: r.UserName, ProfileID: ID(r.ProfileID), ProfileName: r.ProfileName,
			ClientName: r.ClientName, DevicePlatform: r.DevicePlatform, DeviceModel: r.DeviceModel,
		})
	}
	return body
}
