package apiv2

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/subtitles/ai"
)

func adminTasksFixtureCases() []fixtureCase {
	const base = Prefix + "/admin/tasks/fixture"
	const schema = "#/components/schemas/"
	get := adminTaskReadFixture
	return []fixtureCase{
		get("admin_tasks", "listAdminTasks", Prefix+"/admin/tasks", "CollectionAdminTask", "Finite registered tasks report process-local state."),
		get("admin_task", "getAdminTask", base, "AdminTask", "Canonical runtime task state does not imply durable execution."),
		get("admin_task_schedule", "getAdminTaskSchedule", base+"/triggers", "AdminTaskSchedule", "Persisted schedule configuration is separate from runtime state."),
		get("admin_task_history", "listAdminTaskHistory", base+"/history?limit=2", "CollectionAdminTaskExecution", "Execution history uses string identities and signed continuation state."),
		get("admin_task_metrics", "getAdminTaskMetrics", Prefix+"/admin/tasks/refresh_metadata/metrics", "AdminTaskMetrics", "Bounded debt samples and metric groups use typed fields."),
		get("admin_jobs", "listAdminJobs", Prefix+"/admin/jobs?limit=2", "CollectionAdminTaskJob", "Administrator jobs use bounded pages and safe typed projections."),
		get("admin_job", "getAdminJob", Prefix+"/admin/jobs/a", "AdminTaskJob", "Job details omit raw request payloads and internal diagnostics."),
		{name: "admin_task_started", operationID: "runAdminTask", method: "POST", path: base + "/run", headers: bearer(adminToken), status: 200, assertHeaders: []string{"Content-Type"}, schema: schema + "AdminTask", scenario: "HTTP 200 acknowledges reserved local work without a durable accepted job."},
		{name: "admin_task_cancel", operationID: "cancelAdminTask", method: "POST", path: base + "/cancel", headers: bearer(adminToken), status: 200, assertHeaders: []string{"Content-Type"}, schema: schema + "AdminTask", scenario: "Cancellation reports process-local state; prior effects remain."},
		{name: "admin_task_schedule_updated", operationID: "updateAdminTaskSchedule", method: "PUT", path: base + "/triggers", headers: with(bearer(adminToken), "If-Match", "*"), body: `{"triggers":[]}`, status: 200, assertHeaders: []string{"Content-Type", "ETag"}, schema: schema + "AdminTaskSchedule", scenario: "An empty persisted schedule remains configured across restarts."},
		{name: "admin_task_schedule_guard_required", operationID: "updateAdminTaskSchedule", method: "PUT", path: base + "/triggers", headers: bearer(adminToken), body: `{"triggers":[]}`, status: 428, assertHeaders: []string{"Content-Type"}, schema: schema + "Problem", scenario: "Schedule edits require the captured validator."},
	}
}

func adminTaskReadFixture(name, operation, path, schema, scenario string) fixtureCase {
	return fixtureCase{name: name, operationID: operation, method: "GET", path: path, headers: bearer(adminToken), status: 200, assertHeaders: []string{"Content-Type"}, schema: "#/components/schemas/" + schema, scenario: scenario}
}

func adminSubtitleJobFixtureCases() []fixtureCase {
	get := adminTaskReadFixture
	return []fixtureCase{
		get("admin_subtitle_jobs", "listAdminSubtitleJobs", Prefix+"/admin/subtitle-jobs", "AdminSubtitleJobsOutputBody", "Active subtitle jobs preserve opaque IDs and requester names."),
		get("admin_subtitle_job_capabilities", "getAdminSubtitleJobCapabilities", Prefix+"/admin/subtitle-jobs/capabilities", "AdminSubtitleJobCapabilities", "An acting administrator can discover subtitle job monitoring."),
		get("admin_subtitle_job_history", "getAdminSubtitleJobHistory", Prefix+"/admin/subtitle-jobs/history?period=week", "AdminSubtitleJobHistoryOutputBody", "A finished job remains visible without its account or file."),
		{name: "admin_subtitle_job_cancel", operationID: "cancelAdminSubtitleJob", method: "POST", path: Prefix + "/admin/subtitle-jobs/9007199254740993/cancel", headers: bearer(adminToken), status: 204, assertHeaders: []string{"Cache-Control"}, scenario: "The acting administrator requests cancellation by exact job ID."},
	}
}

type fixtureSubtitleMonitor struct{}

func (fixtureSubtitleMonitor) ActiveJobs(context.Context, int64, int) ([]ai.MonitoredJob, error) {
	return []ai.MonitoredJob{{ID: 9007199254740993, MediaFileID: 42, Kind: ai.JobKindTranslate, Status: ai.JobStatusRunning, Progress: 0.5, Language: "de", Requester: "alex", Title: "Example", UpdatedAt: fixedTime(), Total: 1}}, nil
}

func (fixtureSubtitleMonitor) JobHistory(context.Context, time.Duration) (ai.JobHistory, error) {
	return ai.JobHistory{Completed: 1, Languages: []ai.LanguageCount{{Language: "fr", Completed: 1}}, Recent: []ai.MonitoredJob{{ID: 42, MediaFileID: 43, Kind: ai.JobKindTranscribe, Status: ai.JobStatusCompleted, Progress: 1, Language: "fr", UpdatedAt: fixedTime()}}}, nil
}

func (fixtureSubtitleMonitor) Cancel(_ context.Context, id int64) error {
	if id != 9007199254740993 {
		return ai.ErrJobNotFound
	}
	return nil
}
