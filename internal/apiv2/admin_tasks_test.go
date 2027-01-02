package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

type fakeAdminTasks struct {
	schedule              taskmanager.Schedule
	starts, writes, reads int
	expected              int64
	publicLinks           bool
}

func newFakeAdminTasks() *fakeAdminTasks {
	return &fakeAdminTasks{schedule: taskmanager.Schedule{Revision: 2, Triggers: []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeInterval, IntervalMs: 1000}}}}
}
func (f *fakeAdminTasks) ListTasks(bool) []taskmanager.TaskInfo {
	return []taskmanager.TaskInfo{f.GetTaskInfo("fixture")}
}
func (f *fakeAdminTasks) ListRelevantTasks(context.Context) []taskmanager.TaskInfo {
	return f.ListTasks(false)
}
func (f *fakeAdminTasks) GetTaskInfo(key string) taskmanager.TaskInfo {
	return taskmanager.TaskInfo{Key: key, Name: "Fixture task", Category: taskmanager.TaskCategorySystem, State: taskmanager.TaskStateIdle, Triggers: f.schedule.Triggers}
}
func (f *fakeAdminTasks) StartTask(key string) (taskmanager.TaskInfo, error) {
	f.starts++
	info := f.GetTaskInfo(key)
	info.State = taskmanager.TaskStateRunning
	return info, nil
}
func (f *fakeAdminTasks) CancelTask(key string) (taskmanager.TaskInfo, error) {
	return f.GetTaskInfo(key), nil
}
func (f *fakeAdminTasks) GetSchedule(context.Context, string) (taskmanager.Schedule, error) {
	f.reads++
	return f.schedule, nil
}
func (f *fakeAdminTasks) UpdateSchedule(_ context.Context, _ string, revision int64, triggers []taskmanager.TriggerConfig) (taskmanager.Schedule, error) {
	f.writes++
	f.expected = revision
	f.schedule.Revision++
	f.schedule.Triggers = triggers
	return f.schedule, nil
}
func (f *fakeAdminTasks) ListPage(_ context.Context, key string, _ time.Time, before int64, limit int) ([]taskmanager.ExecutionResult, error) {
	out := []taskmanager.ExecutionResult{}
	for id := int64(3); id > 0; id-- {
		out = append(out, taskmanager.ExecutionResult{ID: id, TaskKey: key, StartedAt: fixedTime(), CompletedAt: fixedTime(), Status: "failed", ErrorMessage: "private database endpoint", ResultData: []byte(`{"path":"private"}`)})
		if len(out) == limit {
			break
		}
	}
	return out, nil
}
func (f *fakeAdminTasks) GetMetrics(context.Context, int) (*models.MetadataRefreshMetrics, error) {
	return &models.MetadataRefreshMetrics{}, nil
}
func (f *fakeAdminTasks) ListAdminTaskJobs(_ context.Context, _ string, _ time.Time, before string, limit int) ([]*models.AdminJob, error) {
	out := []*models.AdminJob{}
	for _, id := range []string{"c", "b", "a"} {
		job, _ := f.GetAdminTaskJob(context.Background(), id)
		out = append(out, job)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}
func (f *fakeAdminTasks) GetAdminTaskJob(_ context.Context, id string) (*models.AdminJob, error) {
	return &models.AdminJob{ID: id, JobType: adminjob.JobTypeItemRefresh, CreatedByUserID: 1, Status: adminjob.StatusCompleted, RequestedAt: fixedTime(), RequestPayload: []byte(`{"scan_path":"private"}`), ResultPayload: []byte(`{"requested_content_id":"item","refresh_content_id":"item","detail_content_id":"detail","scan_path":"private","scan_result":{"New":3},"artwork_cache_warning":"private cache failure"}`)}, nil
}
func (f *fakeAdminTasks) AdminTaskJobDownload(context.Context, *models.AdminJob) (string, *time.Time) {
	return "", nil
}
func (f *fakeAdminTasks) AdminTaskJobPublicLinkSupported() bool { return f.publicLinks }

type fakeStorageTransitionJobs struct {
	job *models.AdminJob
}

func (f *fakeStorageTransitionJobs) ListAdminTaskJobs(context.Context, string, time.Time, string, int) ([]*models.AdminJob, error) {
	return []*models.AdminJob{f.job}, nil
}
func (f *fakeStorageTransitionJobs) GetAdminTaskJob(_ context.Context, id string) (*models.AdminJob, error) {
	return f.job, nil
}
func (f *fakeStorageTransitionJobs) AdminTaskJobDownload(context.Context, *models.AdminJob) (string, *time.Time) {
	panic("unused")
}
func (f *fakeStorageTransitionJobs) AdminTaskJobPublicLinkSupported() bool { return false }
func (f *fakeStorageTransitionJobs) RequestAdminTaskJobCancellation(_ context.Context, id string) (*models.AdminJob, error) {
	panic("unused")
}

func TestStorageTransitionJobProjectsSafeProgressAndFailure(t *testing.T) {
	job := &models.AdminJob{
		ID: "transition", JobType: adminjob.JobTypeStorageTransition, Status: adminjob.StatusRunning,
		RequestedAt: fixedTime(), ProgressCurrent: 19, Message: "copying private/key", ErrorMessage: "secret endpoint",
		ResultPayload: json.RawMessage(`{"phase":"copying","verified_objects":19,"failure_category":"secret endpoint","source_identity":"private/bucket"}`),
	}
	deps, _ := libraryDeps(t)
	deps.AdminTaskJobs = &fakeStorageTransitionJobs{job: job}
	h := newTestHandler(t, deps)
	path := Prefix + "/admin/jobs/transition"
	for _, requestPath := range []string{path, Prefix + "/admin/jobs?kind=storage_transition"} {
		response := do(t, h, http.MethodGet, requestPath, "", bearer(adminToken))
		if response.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", requestPath, response.Code, response.Body)
		}
		if strings.Contains(response.Body.String(), "private/key") || strings.Contains(response.Body.String(), "private/bucket") || strings.Contains(response.Body.String(), "secret endpoint") {
			t.Fatalf("private transition details leaked in %s: %s", requestPath, response.Body)
		}
		var projected AdminTaskJob
		if requestPath == path {
			decodeJSON(t, response.Body, &projected)
		} else {
			var page Collection[AdminTaskJob]
			decodeJSON(t, response.Body, &page)
			projected = page.Items[0]
		}
		if projected.StorageTransitionResult == nil || projected.StorageTransitionResult.Phase != "copying" || projected.StorageTransitionResult.VerifiedObjects != 19 || projected.StorageTransitionResult.FailureCategory != "" {
			t.Fatalf("safe progress projection = %+v", projected.StorageTransitionResult)
		}
	}
	job.Status = adminjob.StatusFailed
	job.ResultPayload = json.RawMessage(`{"phase":"secret endpoint","verified_objects":19,"failure_category":"target_check_failed","failure_reason":"not_writable"}`)
	response := do(t, h, http.MethodGet, path, "", bearer(adminToken))
	var failed AdminTaskJob
	decodeJSON(t, response.Body, &failed)
	if response.Code != http.StatusOK || failed.StorageTransitionResult == nil || failed.StorageTransitionResult.Phase != "failed" || failed.StorageTransitionResult.FailureCategory != "target_check_failed" || failed.StorageTransitionResult.FailureReason != "not_writable" || strings.Contains(response.Body.String(), "secret endpoint") {
		t.Fatalf("safe failure projection = %d %s", response.Code, response.Body)
	}
	job.ResultPayload = json.RawMessage(`{"phase":"failed","failure_category":"target_check_failed","failure_reason":"secret endpoint"}`)
	if response = do(t, h, http.MethodGet, path, "", bearer(adminToken)); strings.Contains(response.Body.String(), "failure_reason") {
		t.Fatalf("unknown failure reason was exposed: %s", response.Body)
	}
}

// TestJobPollsFollowActingProfile: the job polls outside the admin class
// give admin reach only to the acting admin. A non-primary profile on the
// admin's account gets the 404 any other non-owner gets.
func TestJobPollsFollowActingProfile(t *testing.T) {
	deps, _ := libraryDeps(t)
	deps.AdminTaskJobs = &fakeStorageTransitionJobs{job: &models.AdminJob{ID: "transition", JobType: adminjob.JobTypeStorageTransition, Status: adminjob.StatusRunning, RequestedAt: fixedTime()}}
	deps.LibraryJobs = &fakeLibraryJobs{job: &models.AdminJob{ID: "job-1", JobType: adminjob.JobTypeLibraryRefresh, Status: adminjob.StatusRunning, RequestedAt: fixedTime()}}
	h := newTestHandler(t, deps)
	child := with(bearer(adminToken), "X-Profile-Id", "p-owner")
	primary := with(bearer(adminToken), "X-Profile-Id", "p-primary")
	for _, path := range []string{Prefix + "/admin/jobs/transition", Prefix + "/library-jobs/job-1"} {
		requireProblem(t, do(t, h, http.MethodGet, path, "", child), TypeNotFound)
		if rec := do(t, h, http.MethodGet, path, "", primary); rec.Code != http.StatusOK {
			t.Fatalf("%s as the primary profile: %d %s", path, rec.Code, rec.Body)
		}
	}
}

// Saved history rows keep only the sentence, so rewording it would leave every
// run already recorded without a stop_reason.
func TestTaskExecutionReadsMaxRuntimeFromSavedMessage(t *testing.T) {
	for message, want := range map[string][2]any{
		"Stopped after reaching the max runtime of 1h30m0.5s":  {"max_runtime", 5_400_500.0},
		"Stopped after reaching the max runtime of an unknown": {nil, nil},
	} {
		body, err := json.Marshal(taskExecutionOf(taskmanager.ExecutionResult{StartedAt: fixedTime(), CompletedAt: fixedTime(), Status: adminjob.StatusCancelled, ErrorMessage: message}))
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if got["error_message"] != message || got["stop_reason"] != want[0] || got["max_runtime_ms"] != want[1] {
			t.Errorf("want stop_reason %v and max_runtime_ms %v: %s", want[0], want[1], body)
		}
	}
}

// A cleanup task's generated schedule shows the interval setting from the last
// server start, so a restart can change it without a new revision. An editor
// opened before the restart must get 412 rather than save over the new one.
func TestTaskScheduleTagCoversShownTriggers(t *testing.T) {
	tasks := newFakeAdminTasks()
	deps, _ := libraryDeps(t)
	deps.AdminTasks = tasks
	h := newTestHandler(t, deps)
	path := Prefix + "/admin/tasks/cleanup_operational_log/triggers"
	opened := do(t, h, http.MethodGet, path, "", bearer(adminToken)).Header().Get("ETag")

	tasks.schedule.Triggers = []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeInterval, IntervalMs: 3_600_000}}
	stale := do(t, h, http.MethodPut, path, `{"triggers":[]}`, with(bearer(adminToken), "If-Match", opened))
	requireProblem(t, stale, TypePreconditionFailed)
	current := do(t, h, http.MethodGet, path, "", bearer(adminToken)).Header().Get("ETag")
	if tasks.writes != 0 || stale.Header().Get("ETag") != current {
		t.Fatalf("%d writes and ETag %s; want none and %s", tasks.writes, stale.Header().Get("ETag"), current)
	}

	// The tag a save returns must match the next read, which drops the fields
	// the trigger type doesn't use.
	saved := do(t, h, http.MethodPut, path, `{"triggers":[{"type":"daily","time_of_day":"03:30","day_of_week":2}]}`, with(bearer(adminToken), "If-Match", current))
	tasks.schedule.Triggers = []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeDaily, TimeOfDay: "03:30"}}
	reread := do(t, h, http.MethodGet, path, "", bearer(adminToken)).Header().Get("ETag")
	if saved.Code != http.StatusOK || saved.Header().Get("ETag") != reread {
		t.Fatalf("save answered %d with ETag %s; the next read has %s", saved.Code, saved.Header().Get("ETag"), reread)
	}
}
