package apiv2

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/subtitles/ai"
)

type AdminSubtitleJobReader interface {
	ActiveJobs(context.Context, int64, int) ([]ai.MonitoredJob, error)
	JobHistory(context.Context, time.Duration) (ai.JobHistory, error)
}

type AdminSubtitleJobControl interface {
	Cancel(context.Context, int64) error
}

type AdminSubtitleJob struct {
	ID          ID      `json:"id"`
	MediaFileID ID      `json:"media_file_id"`
	Title       string  `json:"title" doc:"Movie or series title, empty when unavailable."`
	Season      *int    `json:"season,omitempty"`
	Episode     *int    `json:"episode,omitempty"`
	Requester   string  `json:"requester" doc:"Requesting account's username, empty if unavailable."`
	Kind        string  `json:"kind" enum:"transcribe,translate,transcribe_translate"`
	Status      string  `json:"status" enum:"pending,running,completed,failed"`
	Language    string  `json:"language" doc:"BCP 47 translation target or transcription hint. Empty for automatic detection."`
	Progress    float64 `json:"progress" minimum:"0" maximum:"1"`
	UpdatedAt   Instant `json:"updated_at"`
}

type AdminSubtitleJobsInput struct {
	LimitParam
	Cursor string `query:"cursor" doc:"Copy page.next_cursor from the preceding response. Omit it for the first page."`
}

type AdminSubtitleJobsOutput struct {
	Body AdminSubtitleJobPage
}

type AdminSubtitleJobPage struct {
	Items []AdminSubtitleJob `json:"items"`
	Page  PageInfo           `json:"page"`
	Total *int               `json:"total,omitempty" doc:"Active jobs across all pages. Present only on the first page, including zero for an empty queue."`
}

type AdminSubtitleJobHistoryInput struct {
	Period string `query:"period" enum:"day,week,month" default:"day" doc:"Rolling 24 hours, 7 days or 30 days by finish time."`
}

type AdminSubtitleLanguageCount struct {
	Language  string `json:"language" doc:"BCP 47 translation target or transcription hint. Empty for automatic detection."`
	Completed int    `json:"completed"`
}

type AdminSubtitleJobHistoryOutput struct {
	Body AdminSubtitleJobHistory
}

type AdminSubtitleJobHistory struct {
	Recent    []AdminSubtitleJob           `json:"recent" maxItems:"5"`
	Completed int                          `json:"completed"`
	Failed    int                          `json:"failed"`
	Languages []AdminSubtitleLanguageCount `json:"languages" maxItems:"5" doc:"Most requested languages among completed jobs."`
}

type AdminSubtitleJobCapabilities struct {
	Capability
	Available bool `json:"available"`
}

func (c AdminSubtitleJobCapabilities) capabilityState() string {
	return configuredCapabilityState(c.Available)
}

type AdminSubtitleJobCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AdminSubtitleJobCapabilities
}

func registerAdminSubtitleJobs(reg *Registry) {
	get := func(path, id, summary string) Operation {
		return Operation{Operation: humaOp("GET", Prefix+"/admin/subtitle-jobs"+path, id, "admin", summary), Class: ClassActingAdmin, ServiceBacked: true}
	}
	Register(reg, get("/capabilities", "getAdminSubtitleJobCapabilities", "Discover AI subtitle monitoring and cancellation."), func(_ context.Context, _ *CapabilityInput) (*AdminSubtitleJobCapabilitiesOutput, error) {
		out := new(AdminSubtitleJobCapabilitiesOutput)
		out.Body.Available = reg.deps.AdminSubtitleJobs != nil && reg.deps.AdminSubtitleJobControl != nil
		return out, nil
	})
	Register(reg, get("", "listAdminSubtitleJobs", "List active AI subtitle jobs across accounts, oldest ID first."), reg.listAdminSubtitleJobs)
	Register(reg, get("/history", "getAdminSubtitleJobHistory", "Read recent AI subtitle outcomes and counts for one rolling period."), reg.adminSubtitleJobHistory)
	cancel := Operation{
		Operation: humaOp("POST", Prefix+"/admin/subtitle-jobs/{job_id}/cancel", "cancelAdminSubtitleJob", "admin", "Request cancellation across accounts. Completion may win the race and earlier output remains."),
		Class:     ClassActingAdmin, ServiceBacked: true, DemoRestricted: true, RetrySafety: RetrySafetyNaturalIdempotent,
	}
	cancel.DefaultStatus = http.StatusNoContent
	Register(reg, cancel, reg.cancelAdminSubtitleJob)
}

func adminSubtitleJobs(rows []ai.MonitoredJob) []AdminSubtitleJob {
	items := make([]AdminSubtitleJob, 0, len(rows))
	for _, row := range rows {
		items = append(items, AdminSubtitleJob{
			ID: IDFromInt(row.ID), MediaFileID: IDFromInt(int64(row.MediaFileID)), Title: row.Title,
			Season: row.Season, Episode: row.Episode, Requester: row.Requester, Kind: string(row.Kind),
			Status: string(row.Status), Language: row.Language, Progress: row.Progress, UpdatedAt: NewInstant(row.UpdatedAt),
		})
	}
	return items
}

func (reg *Registry) listAdminSubtitleJobs(ctx context.Context, in *AdminSubtitleJobsInput) (*AdminSubtitleJobsOutput, error) {
	if reg.deps.AdminSubtitleJobs == nil {
		return nil, unavailable("subtitle jobs")
	}
	scope := adminScope(ctx, "listAdminSubtitleJobs", "", "id")
	cursors := NewCursors(reg.deps.CursorSecret)
	var after int64
	if in.Cursor != "" {
		if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
			return nil, p
		}
	}
	rows, err := reg.deps.AdminSubtitleJobs.ActiveJobs(ctx, after, in.Limit+1)
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := new(AdminSubtitleJobsOutput)
	if in.Cursor == "" {
		total := 0
		if len(rows) > 0 {
			total = rows[0].Total
		}
		out.Body.Total = &total
	}
	if len(rows) > in.Limit {
		rows = rows[:in.Limit]
		next, err := cursors.Encode(scope, rows[len(rows)-1].ID)
		if err != nil {
			return nil, err
		}
		out.Body.Page = PageInfo{NextCursor: next, HasMore: true}
	}
	out.Body.Items = adminSubtitleJobs(rows)
	return out, nil
}

func (reg *Registry) adminSubtitleJobHistory(ctx context.Context, in *AdminSubtitleJobHistoryInput) (*AdminSubtitleJobHistoryOutput, error) {
	if reg.deps.AdminSubtitleJobs == nil {
		return nil, unavailable("subtitle jobs")
	}
	days := map[string]int{"day": 1, "week": 7, "month": 30}
	history, err := reg.deps.AdminSubtitleJobs.JobHistory(ctx, time.Duration(days[in.Period])*24*time.Hour)
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := new(AdminSubtitleJobHistoryOutput)
	out.Body.Recent = adminSubtitleJobs(history.Recent)
	out.Body.Completed = history.Completed
	out.Body.Failed = history.Failed
	out.Body.Languages = make([]AdminSubtitleLanguageCount, len(history.Languages))
	for i, count := range history.Languages {
		out.Body.Languages[i] = AdminSubtitleLanguageCount(count)
	}
	return out, nil
}

func (reg *Registry) cancelAdminSubtitleJob(ctx context.Context, in *SubtitleAIJobInput) (*struct{}, error) {
	id, p := in.JobID.positive64("path.job_id")
	if p != nil {
		return nil, p
	}
	if reg.deps.AdminSubtitleJobControl == nil {
		return nil, unavailable("subtitle jobs")
	}
	err := reg.deps.AdminSubtitleJobControl.Cancel(ctx, id)
	if errors.Is(err, ai.ErrJobNotFound) {
		return nil, NewProblem(TypeNotFound, "Job not found")
	}
	if err != nil {
		return nil, serviceProblem(err)
	}
	return nil, nil
}
