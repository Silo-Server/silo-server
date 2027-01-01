package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// AdminRecommendationsService is the existing process-local recommendation worker.
type AdminRecommendationsService interface {
	StatusCounts(context.Context) (int, int, int, int, int, error)
	IsRunning(recommendations.JobName) bool
	LastRuns(context.Context) (map[recommendations.JobName]recommendations.JobRuns, error)
	EmbeddingLockConflict(context.Context) (text, key string, args map[string]string, err error)
	CacheRefreshedAt(context.Context) (*time.Time, error)
	StaleSweep(context.Context) (recommendations.StaleSweepStatus, error)
	ExternalStatus(context.Context) (recommendations.ExternalStatus, error)
	TriggerEmbeddings() error
	TriggerTasteProfiles() error
	TriggerCowatch() error
	TriggerRecommendations() error
	TriggerExternal() error
	ResetEmbeddings(context.Context) (recommendations.EmbeddingsReset, error)
}
type AdminRecommendationJobStatus struct {
	Running bool                       `json:"running"`
	Count   int                        `json:"count"`
	Total   *int                       `json:"total,omitempty"`
	LastRun *AdminRecommendationJobRun `json:"last_run,omitempty" doc:"The newest finished full run of this job on any server: scheduled or triggered. Absent until one finishes."`
	// LastPartialRun is recorded apart from LastRun so frequent partial runs
	// never hide a failed full run.
	LastPartialRun *AdminRecommendationJobRun `json:"last_partial_run,omitempty" doc:"The newest finished partial run on any server: the embedding catch-up pass for embeddings, the startup global-row build for recommendations. Absent for other jobs and until one finishes."`
}
type AdminRecommendationJobRun struct {
	Status      string         `json:"status" enum:"completed,failed" doc:"completed also covers runs that finished with partial failures; result counts them."`
	StartedAt   Instant        `json:"started_at"`
	CompletedAt Instant        `json:"completed_at"`
	Error       string         `json:"error,omitempty" doc:"Why the run failed, with credentials masked. Present only when status is failed."`
	Result      map[string]any `json:"result,omitempty" doc:"Counts the run reported. Keys differ by job and may grow."`
}

// AdminRecommendationExternalStatus is the outside-title job: titles the
// library does not have, fetched from TMDB, embedded and ranked per profile.
type AdminRecommendationExternalStatus struct {
	Enabled       bool                       `json:"enabled" doc:"Whether outside-title recommendations are on: recommendations are enabled and recommendations.external.enabled is set. When off, the job only deletes expired outside titles."`
	Running       bool                       `json:"running"`
	Count         int                        `json:"count" doc:"Outside titles stored."`
	Rows          int                        `json:"rows" doc:"Stored outside rows, one per profile and media type."`
	Phase         string                     `json:"phase,omitempty" doc:"Current phase while the job is running: sources, titles, or rows. Absent when idle."`
	ProgressDone  int                        `json:"progress_done,omitempty" doc:"Items completed in the current phase while running."`
	ProgressTotal int                        `json:"progress_total,omitempty" doc:"Total items in the current phase while running."`
	LastRun       *AdminRecommendationJobRun `json:"last_run,omitempty" doc:"The newest finished run on any server. Its result counts titles stored, details fetched, TMDB requests, embeddings and rows built, says whether a per-run budget ran out, and gives vectors_skipped and vectors_skipped_reason when no vectors could be stored. Absent until one finishes."`
}
type AdminRecommendationsStatus struct {
	Embeddings       AdminRecommendationJobStatus      `json:"embeddings"`
	TasteProfiles    AdminRecommendationJobStatus      `json:"taste_profiles"`
	Cowatch          AdminRecommendationJobStatus      `json:"cowatch"`
	Recommendations  AdminRecommendationJobStatus      `json:"recommendations"`
	External         AdminRecommendationExternalStatus `json:"external" required:"false" doc:"The outside-title job."`
	LockConflict     string                            `json:"lock_conflict" doc:"Why the stored embedding lock rejects the embedding settings this server runs with; empty when it does not."`
	LockConflictKey  string                            `json:"lock_conflict_key,omitempty" doc:"Translation catalog key of lock_conflict, which clients show in a non-English interface. Absent when lock_conflict is empty."`
	LockConflictArgs map[string]string                 `json:"lock_conflict_args,omitempty" doc:"Values for lock_conflict_key's placeholders, by name. Absent when lock_conflict is empty."`
	StaleSweep       AdminRecommendationStaleSweep     `json:"stale_sweep" doc:"The stale profile sweep, which rebuilds profiles after their signals or access change."`
	CacheRefreshedAt *Instant                          `json:"cache_refreshed_at,omitempty" doc:"When the newest cached recommendation row was written, by the cache job or a profile refresh. It is not job health: profile refreshes keep it recent while the cache job fails; read recommendations.last_run for that. Absent when nothing is cached."`
}
type AdminRecommendationStaleSweep struct {
	Pending int                        `json:"pending" doc:"Profiles whose recommendations wait for a rebuild. Each server tries a sweep 2 minutes after its last try ended, one server at a time; a sweep starts rebuilds, oldest first, for up to a minute, and a rebuild it started finishes even past that minute. A profile whose rebuild fails stays pending."`
	LastRun *AdminRecommendationJobRun `json:"last_run,omitempty" doc:"The newest sweep on any server that rebuilt or failed at least one profile. Absent until one does."`
}
type AdminRecommendationsStatusOutput struct{ Body AdminRecommendationsStatus }
type AdminRecommendationStarted struct {
	Status string `json:"status" enum:"started" doc:"This process started background work; no durable job is created."`
}
type AdminRecommendationStartedOutput struct{ Body AdminRecommendationStarted }
type AdminRecommendationEmbeddingsReset struct {
	Embeddings    int64 `json:"embeddings" doc:"Item embeddings deleted."`
	TasteProfiles int64 `json:"taste_profiles" doc:"Taste profiles whose vectors were cleared. Each is rebuilt once the embedding job stores its titles' vectors again."`
	TasteClusters int64 `json:"taste_clusters" doc:"Taste clusters deleted."`
	CachedRows    int64 `json:"cached_rows" doc:"Per-profile cached recommendation rows deleted. Global rows are kept."`
	// Outside titles themselves are kept: they do not depend on the model.
	ExternalEmbeddings int64 `json:"external_embeddings" required:"false" doc:"Outside-title vectors deleted. The titles are kept and embedded again by the next outside-title run."`
	ExternalRows       int64 `json:"external_rows" required:"false" doc:"Profiles' outside-title rows deleted."`
}
type AdminRecommendationEmbeddingsResetOutput struct {
	Body AdminRecommendationEmbeddingsReset
}

func registerAdminRecommendations(reg *Registry) {
	op := func(method, path, id, summary string) Operation {
		o := Operation{Operation: humaOp(method, Prefix+"/admin/recommendations"+path, id, "admin-recommendations", summary), Class: ClassActingAdmin, ServiceBacked: true, DemoRestricted: isMutatingMethod(method)}
		if method != http.MethodGet {
			o.RetrySafety = RetrySafetyNonRetryable
		}
		return o
	}
	Register(reg, op(http.MethodGet, "/status", "getAdminRecommendationsStatus", "Read persisted counts, each job's last run, the embedding lock conflict and this process's running flags."), reg.getAdminRecommendationsStatus)
	for _, action := range []struct {
		path, id string
		start    func(AdminRecommendationsService) error
	}{
		{"embeddings", "triggerAdminRecommendationEmbeddings", AdminRecommendationsService.TriggerEmbeddings},
		{"taste-profiles", "triggerAdminRecommendationTasteProfiles", AdminRecommendationsService.TriggerTasteProfiles},
		{"cowatch", "triggerAdminRecommendationCowatch", AdminRecommendationsService.TriggerCowatch},
		{"recommendations", "triggerAdminRecommendationRefresh", AdminRecommendationsService.TriggerRecommendations},
		{"external", "triggerAdminRecommendationExternal", AdminRecommendationsService.TriggerExternal},
	} {
		trigger := op(http.MethodPost, "/trigger/"+action.path, action.id, "Start process-local recommendation work without a durable job receipt.")
		// A job already running on this process or another server is 409.
		trigger.Errors = append(trigger.Errors, http.StatusConflict)
		Register(reg, trigger, func(ctx context.Context, _ *struct{}) (*AdminRecommendationStartedOutput, error) {
			if reg.deps.AdminRecommendations == nil {
				return nil, unavailable("recommendations")
			}
			if err := action.start(reg.deps.AdminRecommendations); err != nil {
				switch {
				case errors.Is(err, recommendations.ErrJobRunningElsewhere):
					return nil, NewProblem(TypeConflict, "This recommendation job is already running on another server.")
				case errors.Is(err, recommendations.ErrJobRunning):
					return nil, NewProblem(TypeConflict, "This recommendation job is already running on this process.")
				default:
					return nil, serviceProblem(err)
				}
			}
			return &AdminRecommendationStartedOutput{Body: AdminRecommendationStarted{Status: "started"}}, nil
		})
	}
	reset := op(http.MethodPost, "/embeddings/reset", "resetAdminRecommendationEmbeddings", "Delete the embedding lock, every item and outside-title embedding, taste clusters, per-profile cached rows and outside rows, and clear taste profile vectors, in one transaction.")
	reset.Description = "Recovers a server whose embedding lock pins a model it can no longer use, or switches embedding models. " +
		"It refuses with 409 while the embedding, taste profile, recommendation or outside-title job, or a stale profile sweep, runs on any server, " +
		"while a catalog import with embeddings runs, and while a saved embedding model or base URL waits for a server restart. " +
		"Run the embedding job afterwards to build the new embedding space."
	reset.Errors = append(reset.Errors, http.StatusConflict)
	Register(reg, reset, reg.resetAdminRecommendationEmbeddings)
}

func (reg *Registry) resetAdminRecommendationEmbeddings(ctx context.Context, _ *struct{}) (*AdminRecommendationEmbeddingsResetOutput, error) {
	w := reg.deps.AdminRecommendations
	if w == nil {
		return nil, unavailable("recommendations")
	}
	res, err := w.ResetEmbeddings(ctx)
	if err != nil {
		if errors.Is(err, recommendations.ErrJobRunning) || errors.Is(err, recommendations.ErrJobRunningElsewhere) || errors.Is(err, recommendations.ErrStaleSweepRunning) {
			return nil, NewProblem(TypeConflict, "Recommendation work that uses embeddings is running on this or another server. Reset embeddings after it finishes.")
		}
		if errors.Is(err, recommendations.ErrCatalogImportRunning) {
			return nil, NewProblem(TypeConflict, "A catalog import with embeddings is running. Reset embeddings after it finishes.")
		}
		if errors.Is(err, recommendations.ErrEmbeddingSettingsPendingRestart) {
			return nil, NewProblem(TypeConflict, "The saved embedding model or base URL takes effect after a server restart. Restart the server, then reset embeddings.")
		}
		return nil, serviceProblem(err)
	}
	return &AdminRecommendationEmbeddingsResetOutput{Body: AdminRecommendationEmbeddingsReset{
		Embeddings: res.Embeddings, TasteProfiles: res.TasteProfiles, TasteClusters: res.TasteClusters, CachedRows: res.CachedRows,
		ExternalEmbeddings: res.ExternalEmbeddings, ExternalRows: res.ExternalRows,
	}}, nil
}

func (reg *Registry) getAdminRecommendationsStatus(ctx context.Context, _ *struct{}) (*AdminRecommendationsStatusOutput, error) {
	w := reg.deps.AdminRecommendations
	if w == nil {
		return nil, unavailable("recommendations")
	}
	embedded, total, taste, cache, cowatch, err := w.StatusCounts(ctx)
	if err != nil {
		return nil, serviceProblem(err)
	}
	lastRuns, err := w.LastRuns(ctx)
	if err != nil {
		return nil, serviceProblem(err)
	}
	conflict, conflictKey, conflictArgs, err := w.EmbeddingLockConflict(ctx)
	if err != nil {
		return nil, serviceProblem(err)
	}
	refreshedAt, err := w.CacheRefreshedAt(ctx)
	if err != nil {
		return nil, serviceProblem(err)
	}
	sweep, err := w.StaleSweep(ctx)
	if err != nil {
		return nil, serviceProblem(err)
	}
	external, err := w.ExternalStatus(ctx)
	if err != nil {
		return nil, serviceProblem(err)
	}
	jobStatus := func(name recommendations.JobName, count int) AdminRecommendationJobStatus {
		status := AdminRecommendationJobStatus{Running: w.IsRunning(name), Count: count}
		runs := lastRuns[name]
		if runs.Full != nil {
			status.LastRun = adminRecommendationJobRunOf(*runs.Full)
		}
		if runs.Partial != nil {
			status.LastPartialRun = adminRecommendationJobRunOf(*runs.Partial)
		}
		return status
	}
	out := &AdminRecommendationsStatusOutput{Body: AdminRecommendationsStatus{
		Embeddings:       jobStatus(recommendations.JobEmbeddings, embedded),
		TasteProfiles:    jobStatus(recommendations.JobTasteProfiles, taste),
		Cowatch:          jobStatus(recommendations.JobCowatch, cowatch),
		Recommendations:  jobStatus(recommendations.JobRecommendations, cache),
		LockConflict:     conflict,
		LockConflictKey:  conflictKey,
		LockConflictArgs: conflictArgs,
		External: AdminRecommendationExternalStatus{
			Enabled:       external.Enabled,
			Running:       w.IsRunning(recommendations.JobExternal),
			Count:         external.Titles,
			Rows:          external.Rows,
			Phase:         external.Progress.Phase,
			ProgressDone:  external.Progress.Done,
			ProgressTotal: external.Progress.Total,
		},
		StaleSweep:       AdminRecommendationStaleSweep{Pending: sweep.Pending},
		CacheRefreshedAt: instantPtr(refreshedAt),
	}}
	if runs := lastRuns[recommendations.JobExternal]; runs.Full != nil {
		out.Body.External.LastRun = adminRecommendationJobRunOf(*runs.Full)
	}
	if sweep.LastRun != nil {
		out.Body.StaleSweep.LastRun = adminRecommendationJobRunOf(*sweep.LastRun)
	}
	if total != 0 {
		out.Body.Embeddings.Total = new(total)
	}
	return out, nil
}

func adminRecommendationJobRunOf(run taskmanager.ExecutionResult) *AdminRecommendationJobRun {
	out := &AdminRecommendationJobRun{Status: run.Status, StartedAt: NewInstant(run.StartedAt), CompletedAt: NewInstant(run.CompletedAt)}
	if run.ErrorMessage != "" {
		// Job errors can quote provider responses; mask credentials the
		// way stored diagnostics are masked.
		out.Error = logredact.SanitizeText(run.ErrorMessage)
	}
	if len(run.ResultData) > 0 {
		var result map[string]any
		if json.Unmarshal(run.ResultData, &result) == nil {
			out.Result = result
		}
	}
	return out
}
