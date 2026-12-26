package translation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/workmetrics"

	"github.com/Silo-Server/silo-server/internal/ai/jobrunner"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	aitranslate "github.com/Silo-Server/silo-server/internal/ai/translate"
	"github.com/Silo-Server/silo-server/internal/ai/usage"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Config holds the runtime configuration for metadata translation. The shared
// endpoint connection lives in the llm client this service is wired with.
type Config struct {
	// TextConfigSource reads live text settings and connection state before enqueue.
	TextConfigSource func(context.Context) (llm.Config, error)
	Enabled          bool
	Configured       bool   // shared AI endpoint has a base URL
	ChatModel        string // for job provenance and idempotency
	// OnView controls viewer-triggered translation: "off" | "button" | "auto".
	OnView string
}

// Ready reports whether metadata translation can currently run.
func (c Config) Ready() bool { return c.Enabled && c.Configured && c.ChatModel != "" }

// OnViewMode reports the viewer-triggered translation mode ("off" when the
// feature itself is not ready).
func (c Config) OnViewMode() string {
	if !c.Ready() || c.OnView == "" {
		return "off"
	}
	return c.OnView
}

// onViewFailureCooldown suppresses re-enqueueing after a failed job for the
// same target+language, so a broken endpoint is not retried on every page
// view. Admin-triggered jobs are unaffected.
const onViewFailureCooldown = 15 * time.Minute

// Service owns the metadata translation job semantics: enqueue validation,
// field collection with skip-if-filled, batched translation, and
// provenance-aware persistence. Lifecycle mechanics are delegated to the
// shared jobrunner.
type Service struct {
	// cfg is behind an atomic pointer so admin settings changes apply to
	// subsequent enqueues/view checks without rebuilding the service.
	cfg     atomic.Pointer[Config]
	repo    JobRepository
	content ContentReader
	locs    LocalizationStore
	chat    aitranslate.ChatFn
	runner  *jobrunner.Runner
	logger  *slog.Logger
	// failures counts the translations in a row that the provider failed, one
	// per job or item of a library job, and failedAt is when the last one did,
	// in Unix nanoseconds.
	failures atomic.Int32
	failedAt atomic.Int64
}

// UpdateConfig swaps the service config. Safe for concurrent use; running
// jobs finish with the config they started with.
func (s *Service) UpdateConfig(cfg Config) {
	s.cfg.Store(&cfg)
	// The new settings may be the ones that fix a failing provider.
	s.failures.Store(0)
}

// config returns a snapshot of the current service config.
func (s *Service) config() Config {
	return *s.cfg.Load()
}

// NewService wires a metadata translation service. sem is the dispatch
// semaphore shared with the other AI job services.
func NewService(
	appCtx context.Context,
	cfg Config,
	repo JobRepository,
	content ContentReader,
	locs LocalizationStore,
	chat aitranslate.ChatFn,
	sem chan struct{},
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{
		repo:    repo,
		content: content,
		locs:    locs,
		chat:    chat,
		runner:  jobrunner.New(appCtx, sem, repo, "metadata translation", logger),
		logger:  logger,
	}
	s.UpdateConfig(cfg)
	return s
}

// Enabled reports whether metadata translation can currently run.
func (s *Service) Enabled(ctx context.Context) bool {
	cfg, _ := s.translationConfig(ctx)
	return cfg.Ready()
}

func (s *Service) translationConfig(ctx context.Context) (Config, *llm.Config) {
	cfg := s.config()
	if cfg.TextConfigSource == nil || !cfg.Enabled {
		return cfg, nil
	}
	text, err := cfg.TextConfigSource(ctx)
	if err != nil || !text.TextConfigured() {
		cfg.Configured = false
		return cfg, nil
	}
	cfg.Configured, cfg.ChatModel = true, text.ChatModel
	return cfg, new(text)
}

// Recover clears jobs orphaned by a crashed worker and starts a background
// reaper that keeps doing so. Call once at startup.
func (s *Service) Recover(queues *workpoll.Poller) {
	s.runner.Recover(queues, "metadata_translation_jobs")
}

// Enqueue validates and queues a job, returning immediately. If a pending or
// running job already covers the request (same target and language, same or
// wider scope, and forced whenever the request is), that job is returned
// instead of a new one.
func (s *Service) Enqueue(ctx context.Context, req JobRequest) (*Job, error) {
	cfg, textConfig := s.translationConfig(ctx)
	if !cfg.Ready() {
		return nil, ErrNotConfigured
	}
	model := cfg.ChatModel
	req, existing, err := s.coveringJob(ctx, req, model)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}
	key := idempotencyKey(req.TargetKind, req.ContentID, req.TargetLanguage, model, req.IncludeChildren, req.Force)

	job := &Job{
		TargetKind:      req.TargetKind,
		ContentID:       req.ContentID,
		IncludeChildren: req.IncludeChildren,
		TargetLanguage:  req.TargetLanguage,
		Engine:          "openai",
		Model:           model,
		Status:          jobrunner.StatusPending,
		ProgressMessage: "Queued",
		Force:           req.Force,
		IdempotencyKey:  key,
		RequestedBy:     req.RequestedBy,
	}
	if !req.automatic {
		if err := s.dropQueuedAutomatic(ctx, key); err != nil {
			return nil, err
		}
	}
	err = s.repo.InsertJob(ctx, job)
	if err != nil && !req.automatic {
		// An automatic job may have been queued since.
		if dropErr := s.dropQueuedAutomatic(ctx, key); dropErr == nil {
			err = s.repo.InsertJob(ctx, job)
		}
	}
	if err != nil {
		// A racing duplicate trips the partial unique index; return the winner.
		if existing, lookupErr := s.repo.GetActiveJobByIdempotencyKey(ctx, key); lookupErr == nil && existing != nil {
			return existing, nil
		}
		return nil, err
	}

	s.dispatch(*job, req.automatic, textConfig)
	return job, nil
}

// queuedAutomatic reports whether job is one a refresh queued that has not
// started. Such a job can have thousands before it, so a request never joins it.
func queuedAutomatic(job *Job) bool {
	return job.RequestedBy == nil && job.TargetKind != TargetLibrary && job.Status == jobrunner.StatusPending
}

// dropQueuedAutomatic cancels the queued automatic job holding key, on whatever
// node it waits, so that a request can take its place.
func (s *Service) dropQueuedAutomatic(ctx context.Context, key string) error {
	existing, err := s.repo.GetActiveJobByIdempotencyKey(ctx, key)
	if err != nil || existing == nil || !queuedAutomatic(existing) {
		return err
	}
	// A job that has started since stays, and the request joins it.
	cancelled, err := s.repo.CancelPendingJob(ctx, existing.ID, "replaced by a request")
	if cancelled {
		s.runner.Cancel(existing.ID)
	}
	return err
}

// AutoEnqueue is the metadata-refresh fallback hook: when the library opted
// in and the providers left translatable fields without a localization for
// language, it queues a non-force item job covering the children. Cheap on
// repeat refreshes — a missing-field count guards the enqueue, and the run
// loop re-checks per field, so fully translated items never reach the model.
// Errors are logged, never returned: a refresh must not fail on this.
func (s *Service) AutoEnqueue(ctx context.Context, itemContentID, language string) {
	cfg, _ := s.translationConfig(ctx)
	if !cfg.Ready() {
		return
	}
	target := lang.TranslationTag(language)
	if target == "" {
		return
	}
	missing, err := s.content.CountMissingFields(ctx, itemContentID, target)
	if err != nil {
		s.logger.WarnContext(ctx, "metadata translation: missing-field count failed",
			"content_id", itemContentID, "language", target, "error", err)
		return
	}
	if missing == 0 {
		return
	}
	if _, err := s.Enqueue(ctx, JobRequest{
		TargetKind:      TargetItem,
		ContentID:       itemContentID,
		TargetLanguage:  target,
		IncludeChildren: true,
		automatic:       true,
	}); err != nil {
		s.logger.WarnContext(ctx, "metadata translation: auto-enqueue failed",
			"content_id", itemContentID, "language", target, "error", err)
	}
}

// EnqueueLibrary queues the prewarm of every item in a library that still
// misses a localization for language. An identical active prewarm is reused.
func (s *Service) EnqueueLibrary(ctx context.Context, libraryID int, language string, requestedBy *int) (*Job, error) {
	return s.Enqueue(ctx, JobRequest{
		TargetKind:     TargetLibrary,
		ContentID:      LibraryContentID(libraryID),
		TargetLanguage: language,
		RequestedBy:    requestedBy,
	})
}

// OnViewMode exposes the viewer-triggered translation mode for status probes.
func (s *Service) OnViewMode(ctx context.Context) string {
	cfg, _ := s.translationConfig(ctx)
	return cfg.OnViewMode()
}

// coveringJob normalizes req and returns it with the pending or running job
// that already does at least its work (same target and language, same or
// wider scope, and forced whenever req is), or nil when none does.
func (s *Service) coveringJob(ctx context.Context, req JobRequest, model string) (JobRequest, *Job, error) {
	if req.TargetKind == "" {
		req.TargetKind = TargetItem
	}
	switch req.TargetKind {
	case TargetItem, TargetSeason, TargetEpisode:
	case TargetLibrary:
		if _, ok := ParseLibraryContentID(req.ContentID); !ok {
			return req, nil, fmt.Errorf("%w: invalid library target %q", ErrInvalidRequest, req.ContentID)
		}
		// A prewarm only fills gaps; replacing existing text is an item action.
		req.Force = false
		req.IncludeChildren = true
	default:
		return req, nil, fmt.Errorf("%w: unsupported target kind %q", ErrInvalidRequest, req.TargetKind)
	}
	if strings.TrimSpace(req.ContentID) == "" {
		return req, nil, fmt.Errorf("%w: content id is required", ErrInvalidRequest)
	}
	target := lang.TranslationTag(req.TargetLanguage)
	if target == "" {
		return req, nil, fmt.Errorf("%w: invalid target language %q", ErrInvalidRequest, req.TargetLanguage)
	}
	req.TargetLanguage = target

	if req.TargetKind == TargetEpisode {
		// An episode has no children.
		req.IncludeChildren = false
	}
	if req.TargetKind == TargetItem && req.IncludeChildren {
		// Only a series has children; normalizing keeps a movie request
		// with and without the flag on one job.
		item, err := s.content.ItemText(ctx, req.ContentID)
		if err != nil {
			return req, nil, err
		}
		if item != nil && item.Type != "series" {
			req.IncludeChildren = false
		}
	}
	// A job a previous release queued carries the old key format; reuse it
	// when its stored flags cover this request.
	if existing, err := s.repo.GetActiveJobByIdempotencyKey(ctx, legacyIdempotencyKey(req.TargetKind, req.ContentID, req.TargetLanguage, model)); err != nil {
		return req, nil, err
	} else if existing != nil && existing.covers(req) {
		return req, existing, nil
	}
	for _, covering := range coveringKeys(req.TargetKind, req.ContentID, req.TargetLanguage, model, req.IncludeChildren, req.Force) {
		if existing, err := s.repo.GetActiveJobByIdempotencyKey(ctx, covering); err != nil {
			return req, nil, err
		} else if existing != nil && (req.automatic || !queuedAutomatic(existing)) {
			return req, existing, nil
		}
	}
	return req, nil, nil
}

// RequestOnView is the viewer-triggered enqueue path (detail-page button or
// auto-on-view). On top of the normal pipeline it suppresses retries for a
// cooldown window after a failed job for the same target+language: ordinary
// page views must never hammer a broken endpoint. Returns the resulting job
// (which may be the in-flight or recently failed one).
func (s *Service) RequestOnView(ctx context.Context, targetKind TargetKind, contentID, targetLanguage string, requestedBy *int) (*Job, error) {
	cfg, _ := s.translationConfig(ctx)
	if cfg.OnViewMode() == "off" {
		return nil, ErrNotConfigured
	}
	switch targetKind {
	case "":
		targetKind = TargetItem
	case TargetItem, TargetSeason, TargetEpisode:
	default:
		return nil, fmt.Errorf("%w: unsupported target kind %q", ErrInvalidRequest, targetKind)
	}
	target := lang.TranslationTag(targetLanguage)
	if target == "" {
		return nil, fmt.Errorf("%w: invalid target language %q", ErrInvalidRequest, targetLanguage)
	}

	jobs, err := s.repo.ListJobsByContent(ctx, contentID)
	if err != nil {
		return nil, err
	}
	for _, job := range jobs {
		if job.TargetKind != targetKind {
			continue
		}
		if job.TargetLanguage != target {
			continue
		}
		if job.Status == jobrunner.StatusFailed && time.Since(job.UpdatedAt) < onViewFailureCooldown {
			cooled := job
			return &cooled, nil
		}
		break // most recent job for this language decides; older history is irrelevant
	}

	return s.Enqueue(ctx, onViewRequest(targetKind, contentID, target, requestedBy))
}

// onViewRequest is the job a viewer-triggered request asks for. A view
// translates what that page shows: a movie or series its own description, a
// season its overview and its episode list, an episode itself. A series page
// therefore never translates a whole long-running show; each season is
// translated when someone opens it.
func onViewRequest(targetKind TargetKind, contentID, targetLanguage string, requestedBy *int) JobRequest {
	return JobRequest{
		TargetKind:      targetKind,
		ContentID:       contentID,
		TargetLanguage:  targetLanguage,
		IncludeChildren: targetKind == TargetSeason,
		RequestedBy:     requestedBy,
	}
}

// ActiveOnViewJob returns the pending or running job RequestOnView would
// join for the target and language, or nil when there is none. A caller
// retrying after a lost response gets that job back even after its first
// batch has filled the text the request was for.
func (s *Service) ActiveOnViewJob(ctx context.Context, targetKind TargetKind, contentID, targetLanguage string) (*Job, error) {
	if targetKind == "" {
		targetKind = TargetItem
	}
	cfg, _ := s.translationConfig(ctx)
	_, existing, err := s.coveringJob(ctx, onViewRequest(targetKind, contentID, targetLanguage, nil), cfg.ChatModel)
	return existing, err
}

// GetJob returns a job by ID.
func (s *Service) GetJob(ctx context.Context, id int64) (*Job, error) {
	job, err := s.repo.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, ErrJobNotFound
	}
	return job, nil
}

// ListJobs returns recent jobs for a content ID.
func (s *Service) ListJobs(ctx context.Context, contentID string) ([]Job, error) {
	return s.repo.ListJobsByContent(ctx, contentID)
}

// Cancel requests cancellation of a job.
func (s *Service) Cancel(ctx context.Context, id int64) error {
	job, err := s.repo.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if job == nil {
		return ErrJobNotFound
	}
	if s.runner.Cancel(id) {
		return nil
	}
	if !job.Status.Terminal() {
		return s.repo.FailJob(ctx, id, jobrunner.StatusCancelled, "cancelled")
	}
	return nil
}

// dispatch queues a job. An automatic one, which a refresh of a large library
// queues by the thousand, lets requested jobs go first and reads the settings
// again when it starts.
func (s *Service) dispatch(job Job, automatic bool, textConfig *llm.Config) {
	onAbort := func(ctx context.Context) {
		_ = s.repo.FailJob(ctx, job.ID, jobrunner.StatusCancelled, "cancelled before start")
	}
	run := func(ctx context.Context, textConfig *llm.Config) {
		if textConfig != nil {
			ctx = llm.WithTextConfig(ctx, *textConfig)
		}
		s.run(ctx, &job)
	}
	if !automatic {
		s.runner.Dispatch(job.ID, func(ctx context.Context) { run(ctx, textConfig) }, onAbort)
		return
	}
	s.runner.DispatchBackground(job.ID, func(ctx context.Context) {
		cfg, textConfig := s.translationConfig(ctx)
		if reason := s.automaticStopped(cfg); reason != "" {
			_ = s.repo.FailJob(ctx, job.ID, jobrunner.StatusCancelled, reason)
			workmetrics.FinishContext(ctx, string(jobrunner.StatusCancelled))
			return
		}
		// A request on any node may have replaced the job.
		if claimed, err := s.repo.ClaimPendingJob(ctx, job.ID); err != nil || !claimed {
			if err != nil {
				s.logger.WarnContext(ctx, "failed to start metadata translation job", "job", job.ID, "error", err)
				// Leave no active row that requests would join. A request that
				// replaced the job keeps its own.
				_ = s.repo.FailJob(context.WithoutCancel(ctx), job.ID, jobrunner.StatusCancelled, "could not be started")
			}
			workmetrics.FinishContext(ctx, string(jobrunner.StatusCancelled))
			return
		}
		run(ctx, textConfig)
	}, onAbort)
}

// automaticStopped is why queued automatic jobs must not start, or empty: an
// admin turned translation off, or the provider keeps failing. The text of a
// stopped job is translated on view, by the library's own job or after a
// refresh.
func (s *Service) automaticStopped(cfg Config) string {
	if !cfg.Ready() {
		return "AI translation was turned off"
	}
	if s.failures.Load() >= libraryMaxFailuresInRow && time.Since(time.Unix(0, s.failedAt.Load())) < onViewFailureCooldown {
		return "stopped after repeated AI provider failures"
	}
	return ""
}

// field is one translatable unit of a job.
type field struct {
	kind      TargetKind
	contentID string
	isTagline bool
	text      string
	// srcLanguage is the language text is written in; empty means the job's
	// source language.
	srcLanguage string
}

func (f field) segmentID() string {
	if f.kind == TargetItem && f.isTagline {
		return "item:tagline:" + f.contentID
	}
	return string(f.kind) + ":overview:" + f.contentID
}

func (s *Service) run(ctx context.Context, job *Job) {
	// Read the committed outcome; publication and cancellation can race and a
	// failed commit response alone cannot establish the durable state.
	defer func() {
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if finished, err := s.repo.GetJob(finishCtx, job.ID); err == nil && finished != nil {
			workmetrics.FinishContext(ctx, string(finished.Status))
		}
	}()

	if job.TargetKind == TargetLibrary {
		s.runLibrary(ctx, job)
		return
	}

	if err := s.repo.UpdateProgress(ctx, job.ID, jobrunner.StatusRunning, 0, "Loading content", 0, 0); err != nil {
		s.logger.WarnContext(ctx, "failed to mark metadata translation job running", "job", job.ID, "error", err)
	}

	fields, meta, err := s.collectFields(ctx, job)
	if err != nil {
		s.finishWithError(ctx, job, err)
		return
	}
	if len(fields) == 0 {
		if err := s.repo.CompleteJob(context.WithoutCancel(ctx), job.ID, "Nothing to translate", 0, 0); err != nil {
			s.logger.WarnContext(ctx, "failed to complete metadata translation job", "job", job.ID, "error", err)
		}
		return
	}

	total := len(fields)
	if err := s.repo.UpdateProgress(ctx, job.ID, jobrunner.StatusRunning, 0.05, "Translating", 0, total); err != nil {
		s.logger.WarnContext(ctx, "failed to update metadata translation job", "job", job.ID, "error", err)
	}
	done, err := s.translateFields(ctx, job, fields, meta, func(done, batchDone, batchTotal int) {
		progress := 0.05 + 0.9*float64(batchDone)/float64(batchTotal)
		_ = s.repo.UpdateProgress(context.WithoutCancel(ctx), job.ID, jobrunner.StatusRunning, progress, "Translating", done, total)
	})
	if err != nil {
		s.finishWithError(ctx, job, err)
		return
	}

	if err := s.repo.CompleteJob(context.WithoutCancel(ctx), job.ID, "", done, total); err != nil {
		s.logger.WarnContext(ctx, "failed to complete metadata translation job", "job", job.ID, "error", err)
	}
}

// translateFields translates fields in batches and persists each batch as it
// lands, so a cancellation keeps completed fields. Fields are sent in groups
// of one source language, each under a prompt naming that language, so a
// Spanish episode in an English series is not translated "from English".
// onBatch reports the fields persisted so far and the overall position. It
// returns the persisted count and the first persist or model error.
func (s *Service) translateFields(ctx context.Context, job *Job, fields []field, meta jobMeta, onBatch func(done, batchDone, batchTotal int)) (int, error) {
	byID := make(map[string]field, len(fields))
	for _, f := range fields {
		byID[f.segmentID()] = f
	}
	tgtName := aitranslate.LanguageDisplayName(job.TargetLanguage)

	// A persist failure cancels the remaining batches via persistCtx instead
	// of burning model calls whose output cannot be stored.
	persistCtx, cancelPersist := context.WithCancel(ctx)
	defer cancelPersist()
	var persistMu sync.Mutex
	var persistErr error
	done, sent := 0, 0

	var translateErr error
	groups := sourceGroups(fields, meta.srcLanguage)
	for _, group := range groups {
		segments := make([]aitranslate.Segment, len(group.fields))
		for i, f := range group.fields {
			segments[i] = aitranslate.Segment{ID: f.segmentID(), Text: f.text}
		}
		offset := sent
		_, translateErr = aitranslate.Translate(usage.WithFeature(persistCtx, usage.FeatureMetadataTranslation), s.chat, aitranslate.Request{
			Segments:         segments,
			SystemPrompt:     systemPrompt(group.srcName, tgtName, meta.title, meta.year),
			TargetName:       tgtName,
			EntryNoun:        "descriptions",
			BatchSize:        metadataBatchSize,
			ContextNeighbors: 0,
		}, func(batch []aitranslate.Segment, batchDone, _ int) {
			// Finished translations should not be thrown away by a late cancel.
			storeCtx := context.WithoutCancel(ctx)
			for _, seg := range batch {
				f, ok := byID[seg.ID]
				if !ok {
					continue
				}
				if err := s.persistField(storeCtx, job, f, seg.Text); err != nil {
					persistMu.Lock()
					if persistErr == nil {
						persistErr = err
					}
					persistMu.Unlock()
					cancelPersist()
					return
				}
				done++
			}
			if onBatch != nil {
				onBatch(done, offset+batchDone, len(fields))
			}
		})
		if translateErr != nil {
			if len(groups) > 1 {
				// Batch numbers count from the start of this language's group.
				translateErr = fmt.Errorf("source language %q: %w", group.srcName, translateErr)
			}
			break
		}
		sent += len(group.fields)
	}

	persistMu.Lock()
	failure := persistErr
	persistMu.Unlock()
	switch {
	case ctx.Err() != nil:
	case errors.Is(failure, errEmptyTranslation), failure == nil && translateErr != nil:
		s.failedAt.Store(time.Now().UnixNano())
		s.failures.Add(1)
	case failure == nil:
		s.failures.Store(0)
	}
	// Any other failure is text that could not be stored, which says nothing
	// about the provider.
	if failure == nil {
		failure = translateErr
	}
	return done, failure
}

// sourceGroup is the run of a job's fields written in one source language.
type sourceGroup struct {
	srcName string
	fields  []field
}

// sourceGroups splits fields by the language their text is written in, in
// the order each language first appears and keeping the job's order within a
// group. A field with no language of its own is in jobLanguage. Languages are
// matched by display name, the name the prompt carries.
func sourceGroups(fields []field, jobLanguage string) []sourceGroup {
	var groups []sourceGroup
	index := map[string]int{}
	for _, f := range fields {
		lang := f.srcLanguage
		if strings.TrimSpace(lang) == "" {
			lang = jobLanguage
		}
		name := aitranslate.LanguageDisplayName(lang)
		i, ok := index[name]
		if !ok {
			i = len(groups)
			index[name] = i
			groups = append(groups, sourceGroup{srcName: name})
		}
		groups[i].fields = append(groups[i].fields, f)
	}
	return groups
}

// libraryMaxFailuresInRow is how many items in a row may fail before a
// library prewarm, or the automatic jobs of a refresh, give up on the provider.
const libraryMaxFailuresInRow = 3

// runLibrary prewarms a library: it walks the library's items that still
// miss a localization for the language and translates each one with its
// seasons and episodes, one item at a time. It gives its AI slot back between
// items so queued on-view and subtitle jobs are not held up for the whole
// walk. Progress counts items. It never forces, so provider, manual and
// earlier AI values stay. An item that fails is skipped; several failures in a
// row stop the job, since then the provider itself is failing. Re-running
// after a failure or restart resumes with the items that are still missing.
func (s *Service) runLibrary(ctx context.Context, job *Job) {
	libraryID, ok := ParseLibraryContentID(job.ContentID)
	if !ok {
		s.finishWithError(ctx, job, fmt.Errorf("%w: invalid library target %q", ErrInvalidRequest, job.ContentID))
		return
	}
	if err := s.repo.UpdateProgress(ctx, job.ID, jobrunner.StatusRunning, 0, "Finding items to translate", 0, 0); err != nil {
		s.logger.WarnContext(ctx, "failed to mark metadata translation job running", "job", job.ID, "error", err)
	}
	itemIDs, err := s.content.LibraryItemsMissing(ctx, libraryID, job.TargetLanguage)
	if err != nil {
		s.finishWithError(ctx, job, fmt.Errorf("list library items: %w", err))
		return
	}
	total := len(itemIDs)
	if total == 0 {
		if err := s.repo.CompleteJob(context.WithoutCancel(ctx), job.ID, "Nothing to translate", 0, 0); err != nil {
			s.logger.WarnContext(ctx, "failed to complete metadata translation job", "job", job.ID, "error", err)
		}
		return
	}

	fieldsDone, failed, failedInRow := 0, 0, 0
	for i, itemID := range itemIDs {
		if err := ctx.Err(); err != nil {
			s.finishWithError(ctx, job, err)
			return
		}
		// A cancel sent to another node only marks the row; stop here rather
		// than wait for the next heartbeat to notice.
		if current, err := s.repo.GetJob(ctx, job.ID); err == nil && current != nil && current.Status.Terminal() {
			s.logger.InfoContext(ctx, "metadata translation library job stopped", "job", job.ID, "status", current.Status)
			return
		}
		if i > 0 {
			if err := jobrunner.Yield(ctx); err != nil {
				s.finishWithError(ctx, job, err)
				return
			}
		}
		message := fmt.Sprintf("Translating item %d of %d", i+1, total)
		_ = s.repo.UpdateProgress(context.WithoutCancel(ctx), job.ID, jobrunner.StatusRunning, float64(i)/float64(total), message, i, total)

		item := Job{
			TargetKind:      TargetItem,
			ContentID:       itemID,
			IncludeChildren: true,
			TargetLanguage:  job.TargetLanguage,
		}
		fields, meta, err := s.collectFields(ctx, &item)
		if errors.Is(err, ErrInvalidRequest) {
			continue // removed since the walk started
		}
		if err != nil {
			s.finishWithError(ctx, job, err)
			return
		}
		if len(fields) == 0 {
			continue
		}
		done, err := s.translateFields(ctx, &item, fields, meta, nil)
		fieldsDone += done
		if err != nil {
			if ctx.Err() != nil {
				s.finishWithError(ctx, job, err)
				return
			}
			// One item's text can fail on its own (an unusable model answer,
			// or the item removed mid-run); skip it so it cannot block every
			// later re-run. Failures in a row mean the provider is down; stop
			// rather than spend the remaining budget on errors.
			failed++
			failedInRow++
			if failedInRow >= libraryMaxFailuresInRow {
				s.finishWithError(ctx, job, fmt.Errorf("item %s: %w", itemID, err))
				return
			}
			s.logger.WarnContext(ctx, "metadata translation library item failed", "job", job.ID, "content_id", itemID, "error", err)
			continue
		}
		failedInRow = 0
	}

	message := fmt.Sprintf("Translated %d descriptions across %d items", fieldsDone, total)
	if failed > 0 {
		message += fmt.Sprintf("; %d of them failed and can be retried", failed)
	}
	if err := s.repo.CompleteJob(context.WithoutCancel(ctx), job.ID, message, total, total); err != nil {
		s.logger.WarnContext(ctx, "failed to complete metadata translation job", "job", job.ID, "error", err)
	}
}

// errEmptyTranslation is the provider's failure, found when storing its answer.
var errEmptyTranslation = errors.New("model returned an empty translation")

func (s *Service) persistField(ctx context.Context, job *Job, f field, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("%w for %s", errEmptyTranslation, f.segmentID())
	}
	switch f.kind {
	case TargetItem:
		if f.isTagline {
			return s.locs.UpsertItemAI(ctx, f.contentID, job.TargetLanguage, nil, &text, "", f.text, job.Force)
		}
		return s.locs.UpsertItemAI(ctx, f.contentID, job.TargetLanguage, &text, nil, f.text, "", job.Force)
	case TargetSeason:
		return s.locs.UpsertSeasonAI(ctx, f.contentID, job.TargetLanguage, text, f.text, job.Force)
	case TargetEpisode:
		return s.locs.UpsertEpisodeAI(ctx, f.contentID, job.TargetLanguage, text, f.text, job.Force)
	default:
		return fmt.Errorf("unknown field kind %q", f.kind)
	}
}

// jobMeta carries the prompt-grounding context for a job.
type jobMeta struct {
	title       string
	year        int
	srcLanguage string
}

// collectFields expands the job target into translatable fields, dropping any
// field whose localized value is already filled, unless the job is forced and
// an earlier AI translation wrote it (see translatableField).
func (s *Service) collectFields(ctx context.Context, job *Job) ([]field, jobMeta, error) {
	var meta jobMeta

	switch job.TargetKind {
	case TargetItem:
		item, err := s.content.ItemText(ctx, job.ContentID)
		if err != nil {
			return nil, meta, fmt.Errorf("load item: %w", err)
		}
		if item == nil {
			return nil, meta, fmt.Errorf("%w: item not found", ErrInvalidRequest)
		}
		meta = jobMeta{title: item.Title, year: item.Year, srcLanguage: item.DefaultLanguage}
		job.SourceLanguage = item.OverviewLanguage

		var fields []field
		itemFields, err := s.itemFields(ctx, job, item)
		if err != nil {
			return nil, meta, err
		}
		fields = append(fields, itemFields...)

		if job.IncludeChildren {
			childFields, err := s.childFields(ctx, job, job.ContentID)
			if err != nil {
				return nil, meta, err
			}
			fields = append(fields, childFields...)
		}
		return fields, meta, nil

	case TargetSeason:
		season, seriesID, err := s.content.SeasonByID(ctx, job.ContentID)
		if err != nil {
			return nil, meta, fmt.Errorf("load season: %w", err)
		}
		if season == nil {
			return nil, meta, fmt.Errorf("%w: season not found", ErrInvalidRequest)
		}
		meta, err = s.parentMeta(ctx, seriesID)
		if err != nil {
			return nil, meta, err
		}
		job.SourceLanguage = season.DefaultLanguage
		fields, err := s.filterSeasons(ctx, job, []ChildText{*season})
		if err != nil || !job.IncludeChildren {
			return fields, meta, err
		}
		seasonEpisodes, err := s.content.SeasonEpisodeTexts(ctx, season.ContentID)
		if err != nil {
			return nil, meta, fmt.Errorf("load episodes: %w", err)
		}
		episodeFields, err := s.filterEpisodes(ctx, job, seasonEpisodes)
		if err != nil {
			return nil, meta, err
		}
		return append(fields, episodeFields...), meta, nil

	case TargetEpisode:
		episode, seriesID, err := s.content.EpisodeByID(ctx, job.ContentID)
		if err != nil {
			return nil, meta, fmt.Errorf("load episode: %w", err)
		}
		if episode == nil {
			return nil, meta, fmt.Errorf("%w: episode not found", ErrInvalidRequest)
		}
		meta, err = s.parentMeta(ctx, seriesID)
		if err != nil {
			return nil, meta, err
		}
		job.SourceLanguage = episode.DefaultLanguage
		fields, err := s.filterEpisodes(ctx, job, []ChildText{*episode})
		return fields, meta, err

	default:
		return nil, meta, fmt.Errorf("%w: unsupported target kind %q", ErrInvalidRequest, job.TargetKind)
	}
}

func (s *Service) parentMeta(ctx context.Context, seriesID string) (jobMeta, error) {
	var meta jobMeta
	item, err := s.content.ItemText(ctx, seriesID)
	if err != nil {
		return meta, fmt.Errorf("load parent series: %w", err)
	}
	if item != nil {
		meta = jobMeta{title: item.Title, year: item.Year, srcLanguage: item.DefaultLanguage}
	}
	return meta, nil
}

// sameLanguage reports whether text in language a already reads as language
// b. It matches the catalog's pending check (case-insensitive, whole tag), so
// a field the catalog reports as missing is never skipped here. An unknown
// source language never matches.
func sameLanguage(a, b string) bool {
	a = strings.TrimSpace(a)
	return a != "" && strings.EqualFold(a, strings.TrimSpace(b))
}

// translatableField reports whether a field with base text and an existing
// localized value/source should be translated. Empty base text never
// translates, and a manual field never does, even when empty: the repository
// keeps manual values, so the model call would be wasted. Otherwise an empty
// localized value translates, and a filled one only when an earlier AI
// translation wrote it and the job is forced.
func translatableField(baseText, locValue, locSource string, force bool) bool {
	if strings.TrimSpace(baseText) == "" || locSource == models.LocalizationSourceManual {
		return false
	}
	if locValue == "" {
		return true
	}
	return force && locSource == models.LocalizationSourceAI
}

func (s *Service) itemFields(ctx context.Context, job *Job, item *ItemText) ([]field, error) {
	loc, err := s.locs.ItemLocalization(ctx, item.ContentID, job.TargetLanguage)
	if err != nil {
		return nil, fmt.Errorf("load item localization: %w", err)
	}
	var locOverview, locOverviewSrc, locTagline, locTaglineSrc string
	if loc != nil {
		locOverview, locOverviewSrc = loc.Overview, loc.OverviewSource
		locTagline, locTaglineSrc = loc.Tagline, loc.TaglineSource
	}
	if item.OverviewLocked {
		// A provider's text doesn't show over a locked one, so it is missing.
		if locOverviewSrc == models.LocalizationSourceProvider {
			locOverview = ""
		}
		if locTaglineSrc == models.LocalizationSourceProvider {
			locTagline = ""
		}
	}

	var fields []field
	// Text already in the target language needs no translation.
	if !sameLanguage(item.OverviewLanguage, job.TargetLanguage) && translatableField(item.Overview, locOverview, locOverviewSrc, job.Force) {
		fields = append(fields, field{kind: TargetItem, contentID: item.ContentID, text: item.Overview, srcLanguage: item.OverviewLanguage})
	}
	if !sameLanguage(item.TaglineLanguage, job.TargetLanguage) && translatableField(item.Tagline, locTagline, locTaglineSrc, job.Force) {
		fields = append(fields, field{kind: TargetItem, contentID: item.ContentID, isTagline: true, text: item.Tagline, srcLanguage: item.TaglineLanguage})
	}
	return fields, nil
}

func (s *Service) childFields(ctx context.Context, job *Job, seriesID string) ([]field, error) {
	seasons, err := s.content.SeasonTexts(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("load seasons: %w", err)
	}
	fields, err := s.filterSeasons(ctx, job, seasons)
	if err != nil {
		return nil, err
	}

	episodes, err := s.content.EpisodeTexts(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("load episodes: %w", err)
	}
	episodeFields, err := s.filterEpisodes(ctx, job, episodes)
	if err != nil {
		return nil, err
	}
	return append(fields, episodeFields...), nil
}

func (s *Service) filterSeasons(ctx context.Context, job *Job, seasons []ChildText) ([]field, error) {
	ids := make([]string, 0, len(seasons))
	for _, season := range seasons {
		ids = append(ids, season.ContentID)
	}
	locs, err := s.locs.SeasonLocalizations(ctx, ids, job.TargetLanguage)
	if err != nil {
		return nil, fmt.Errorf("load season localizations: %w", err)
	}
	var fields []field
	for _, season := range seasons {
		var locOverview, locSource string
		if loc := locs[season.ContentID]; loc != nil {
			locOverview, locSource = loc.Overview, loc.OverviewSource
		}
		if sameLanguage(season.DefaultLanguage, job.TargetLanguage) {
			continue
		}
		if translatableField(season.Overview, locOverview, locSource, job.Force) {
			fields = append(fields, field{kind: TargetSeason, contentID: season.ContentID, text: season.Overview, srcLanguage: season.DefaultLanguage})
		}
	}
	return fields, nil
}

func (s *Service) filterEpisodes(ctx context.Context, job *Job, episodes []ChildText) ([]field, error) {
	ids := make([]string, 0, len(episodes))
	for _, episode := range episodes {
		ids = append(ids, episode.ContentID)
	}
	locs, err := s.locs.EpisodeLocalizations(ctx, ids, job.TargetLanguage)
	if err != nil {
		return nil, fmt.Errorf("load episode localizations: %w", err)
	}
	var fields []field
	for _, episode := range episodes {
		var locOverview, locSource string
		if loc := locs[episode.ContentID]; loc != nil {
			locOverview, locSource = loc.Overview, loc.OverviewSource
		}
		if sameLanguage(episode.DefaultLanguage, job.TargetLanguage) {
			continue
		}
		if translatableField(episode.Overview, locOverview, locSource, job.Force) {
			fields = append(fields, field{kind: TargetEpisode, contentID: episode.ContentID, text: episode.Overview, srcLanguage: episode.DefaultLanguage})
		}
	}
	return fields, nil
}

func (s *Service) finishWithError(ctx context.Context, job *Job, err error) {
	status := jobrunner.StatusFailed
	msg := llm.Truncate(err.Error(), 500)
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		status = jobrunner.StatusCancelled
		msg = "cancelled"
	}
	if dbErr := s.repo.FailJob(context.WithoutCancel(ctx), job.ID, status, msg); dbErr != nil {
		s.logger.WarnContext(ctx, "failed to record metadata translation job failure", "job", job.ID, "error", dbErr)
	}
	if status == jobrunner.StatusFailed {
		s.logger.WarnContext(ctx, "metadata translation job failed", "job", job.ID, "content_id", job.ContentID, "error", err)
	}
}
