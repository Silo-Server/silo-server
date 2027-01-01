package ai

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/workmetrics"

	"github.com/Silo-Server/silo-server/internal/ai/jobrunner"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	aitranslate "github.com/Silo-Server/silo-server/internal/ai/translate"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

var (
	// ErrEngineNotConfigured is returned when translation is requested but the
	// engine is disabled or missing required settings.
	ErrEngineNotConfigured = errors.New("subtitle AI engine is not configured")
	// ErrInvalidRequest wraps caller-input validation failures (e.g. an invalid
	// target language) so handlers can map them to 400 rather than 500.
	ErrInvalidRequest = errors.New("invalid translation request")
	// ErrJobNotFound is returned for unknown job IDs.
	ErrJobNotFound = errors.New("subtitle ai job not found")
	// ErrSourceUnsupported is returned when the chosen source track cannot be
	// translated (bitmap track, or a styled/unsupported format in this version).
	ErrSourceUnsupported = errors.New("subtitle source is not supported for translation")
	// errSourceChanged is returned when a queued translation's source index
	// names a different track by the time the job runs.
	errSourceChanged = errors.New("the selected subtitle track changed while the job was queued")
)

// MediaFileResolver loads a media file (path + subtitle metadata) by ID.
type MediaFileResolver interface {
	GetByID(ctx context.Context, id int) (*models.MediaFile, error)
}

// SubtitleStore stores a generated subtitle and reads existing stored ones.
// Satisfied by *subtitles.Manager.
type SubtitleStore interface {
	StoreSubtitle(ctx context.Context, req subtitles.StoreSubtitleRequest) (*subtitles.DownloadedSubtitle, error)
	GetSubtitleContent(ctx context.Context, id int) (*subtitles.DownloadedSubtitle, []byte, error)
}

// SubtitleLister lists stored subtitles for a media file, used to resolve a
// downloaded-source track by its position. Satisfied by subtitles.Repository.
type SubtitleLister interface {
	ListDownloadedSubtitles(ctx context.Context, mediaFileID int) ([]subtitles.DownloadedSubtitle, error)
}

// Service owns the AI subtitle job semantics: enqueue validation, source
// resolution, translation, and result storage. Lifecycle mechanics (bounded
// dispatch, heartbeat, stale-job reaping, cancellation) are delegated to the
// shared jobrunner so they stay identical across Silo's AI job services.
type Service struct {
	// cfg is behind an atomic pointer so admin settings changes apply to
	// subsequent enqueues/quota checks without rebuilding the service.
	cfg         atomic.Pointer[Config]
	repo        JobRepository
	translator  Translator
	transcriber Transcriber // optional; nil disables ASR kinds
	store       SubtitleStore
	lister      SubtitleLister
	files       MediaFileResolver
	notifier    Notifier // optional
	// externalTimings applies sidecar timing corrections to sidecar sources;
	// optional.
	externalTimings subtitles.ExternalTimingLookup
	ffmpegPath      string
	logger          *slog.Logger
	runner          *jobrunner.Runner
	// subtitleCache, when set, holds complete embedded text extracts shared
	// with subtitle delivery, so a source track is demuxed once rather than
	// on every translation of it. Optional; nil extracts every time.
	subtitleCache *playback.SubtitleCache
	// extractEmbedded demuxes one embedded subtitle stream (ffmpeg's 0:s:N)
	// as SRT. Nil uses playback.ExtractSubtitle; tests replace it.
	extractEmbedded func(ctx context.Context, filePath string, ordinal int) ([]byte, error)
}

// SetExternalTimings makes a sidecar source carry its timing correction, as
// a stored source does. Call it before Recover.
func (s *Service) SetExternalTimings(timings subtitles.ExternalTimingLookup) {
	s.externalTimings = timings
}

// SetSubtitleCache shares the node's subtitle extract cache with translation
// source loading. Call it before Recover or the first Enqueue.
func (s *Service) SetSubtitleCache(cache *playback.SubtitleCache) {
	s.subtitleCache = cache
}

// UpdateConfig swaps the service config. Safe for concurrent use; running
// jobs finish with the config they started with.
func (s *Service) UpdateConfig(cfg Config) {
	s.cfg.Store(&cfg)
}

// config returns a snapshot of the current service config.
func (s *Service) config() Config {
	return *s.cfg.Load()
}

// NewService wires a translation service. notifier may be nil. appCtx is the
// application lifecycle context; jobs and the reaper derive from it so they stop
// on shutdown. A nil appCtx falls back to context.Background(). sem is the
// dispatch semaphore, normally shared with the other AI job services so the
// configured endpoint sees one global concurrency bound; nil gets a private
// default-size semaphore.
func NewService(
	appCtx context.Context,
	cfg Config,
	repo JobRepository,
	translator Translator,
	transcriber Transcriber,
	store SubtitleStore,
	lister SubtitleLister,
	files MediaFileResolver,
	notifier Notifier,
	ffmpegPath string,
	logger *slog.Logger,
	sem chan struct{},
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{
		repo:        repo,
		translator:  translator,
		transcriber: transcriber,
		store:       store,
		lister:      lister,
		files:       files,
		notifier:    notifier,
		ffmpegPath:  ffmpegPath,
		logger:      logger,
		runner:      jobrunner.New(appCtx, sem, repo, "subtitle ai", logger),
	}
	s.UpdateConfig(cfg)
	return s
}

// Enabled reports whether translation can currently run.
func (s *Service) Enabled(ctx context.Context) bool {
	cfg, _ := s.translationConfig(ctx)
	return cfg.TranslateReady()
}

func (s *Service) translationConfig(ctx context.Context) (Config, *llm.Config) {
	cfg := s.config()
	if cfg.TextConfigSource == nil || !cfg.TranslateEnabled {
		return cfg, nil
	}
	text, err := cfg.TextConfigSource(ctx)
	if err != nil || !text.TextConfigured() {
		cfg.TranslateEnabled = false
		return cfg, nil
	}
	cfg.ChatModel = text.ChatModel
	return cfg, new(text)
}

// TranscribeEnabled reports whether ASR subtitle generation can currently run.
func (s *Service) TranscribeEnabled() bool {
	return s.config().TranscribeReady() && s.transcriber != nil
}

// Recover clears jobs orphaned by a crashed worker and starts a background
// reaper that keeps doing so. Call once at startup.
func (s *Service) Recover(queues *workpoll.Poller) {
	s.runner.Recover(queues, "subtitle_ai_jobs")
}

// Enqueue validates and queues a job, returning immediately. If an identical
// job is already pending or running, that job is returned instead of a new one.
func (s *Service) Enqueue(ctx context.Context, req JobRequest) (*Job, error) {
	if req.Kind == "" {
		req.Kind = JobKindTranslate
	}
	// Snapshot once so the job's model provenance is internally consistent
	// even if the config reloads mid-enqueue.
	cfg := s.config()
	var textConfig *llm.Config
	if req.Kind == JobKindTranslate || req.Kind == JobKindTranscribeTranslate {
		cfg, textConfig = s.translationConfig(ctx)
	}
	jobModel := cfg.ChatModel
	switch req.Kind {
	case JobKindTranslate:
		if !cfg.TranslateReady() {
			return nil, ErrEngineNotConfigured
		}
	case JobKindTranscribe:
		if !cfg.TranscribeReady() || s.transcriber == nil {
			return nil, ErrEngineNotConfigured
		}
		jobModel = cfg.ASRModel
	case JobKindTranscribeTranslate:
		if !cfg.TranscribeReady() || s.transcriber == nil || !cfg.TranslateReady() {
			return nil, ErrEngineNotConfigured
		}
		jobModel = cfg.ASRModel + "+" + cfg.ChatModel
	default:
		return nil, fmt.Errorf("%w: unsupported job kind %q", ErrInvalidRequest, req.Kind)
	}

	target, err := normalizeJobTargetLanguage(req.Kind, req.TargetLanguage)
	if err != nil {
		return nil, err
	}
	req.TargetLanguage = target
	req.SourceLanguage = normalizeOptionalLanguageCode(req.SourceLanguage)

	source, stable := strconv.Itoa(req.SourceIndex), false
	if req.Kind == JobKindTranslate {
		source, stable = s.translationSource(ctx, req.MediaFileID, req.SourceIndex)
	}
	key := idempotencyKey(req.MediaFileID, req.Kind, source, req.TargetLanguage, jobModel)
	if existing, err := s.repo.GetActiveJobByIdempotencyKey(ctx, key); err != nil {
		return nil, err
	} else if existing != nil {
		return asRequested(existing, req.SourceIndex), nil
	}
	if stable {
		if existing, err := s.findTranslationByIndexOrReuse(ctx, req, key, jobModel); err != nil || existing != nil {
			return existing, err
		}
	}

	// Quota gates only the creation of a new job: collapsing onto an existing
	// in-flight job above costs nothing, so it stays allowed at the limit.
	// Enforcement happens inside InsertJob, atomically with the insert, so
	// concurrent requests cannot race past the limit.
	quota := s.jobQuotaSpec(req)

	job := &Job{
		MediaFileID:     req.MediaFileID,
		Kind:            req.Kind,
		SourceIndex:     req.SourceIndex,
		SourceLanguage:  req.SourceLanguage,
		TargetLanguage:  req.TargetLanguage,
		Engine:          "openai",
		Model:           jobModel,
		Status:          JobStatusPending,
		ProgressMessage: "Queued",
		IdempotencyKey:  key,
		RequestedBy:     req.RequestedBy,
		SessionID:       req.SessionID,
		LiveNotifier:    req.LiveNotifier,
		StartPosition:   req.StartPosition,
	}
	if err := s.repo.InsertJob(ctx, job, quota); err != nil {
		// A racing duplicate trips the partial unique index; return the winner.
		// The same lookup also covers a quota rejection that raced an identical
		// request: collapsing onto the winner is free, so it stays allowed.
		if existing, lookupErr := s.repo.GetActiveJobByIdempotencyKey(ctx, key); lookupErr == nil && existing != nil {
			return asRequested(existing, req.SourceIndex), nil
		}
		return nil, err
	}

	s.dispatch(*job, textConfig)
	return job, nil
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

// ListJobs returns recent jobs for a media file.
func (s *Service) ListJobs(ctx context.Context, mediaFileID int) ([]Job, error) {
	return s.repo.ListJobsByMediaFile(ctx, mediaFileID)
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

	// Persist the terminal transition even when this process owns the work.
	// Canceling a context alone cannot acknowledge a job-state change: the
	// provider may ignore it, and the process may exit before its cleanup runs.
	if !job.Status.Terminal() {
		err = s.repo.FailJob(ctx, id, JobStatusCancelled, storedCancelled)
	}
	// Still ask local work to stop if the database outcome is uncertain, but
	// return that error rather than reporting a successful cancellation. This
	// does not fence subtitle publication by an already-running worker.
	s.runner.Cancel(id)
	return err
}

// dispatch launches a bounded background goroutine to run the job.
func (s *Service) dispatch(job Job, textConfig *llm.Config) {
	s.runner.Dispatch(job.ID, func(ctx context.Context) {
		if textConfig != nil {
			ctx = llm.WithTextConfig(ctx, *textConfig)
		}
		s.run(ctx, &job)
	}, func(ctx context.Context) {
		s.stopBeforeStart(ctx, &job, context.Canceled)
	})
}

// The runner either aborted in the queue or failed to confirm admission.
// No provider ran, even if the database applied the start and lost its reply.
func (s *Service) stopBeforeStart(ctx context.Context, job *Job, err error) {
	if !errors.Is(err, jobrunner.ErrJobTerminal) {
		status, message := JobStatusFailed, storedAdmissionFailed
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			status, message = JobStatusCancelled, storedCancelledBeforeStart
		} else {
			s.logger.WarnContext(ctx, "failed to start subtitle ai job", "job", job.ID, "error", err)
		}
		if dbErr := s.recordStoppedJob(context.WithoutCancel(ctx), job.ID, status, message); dbErr != nil {
			s.logger.WarnContext(ctx, "failed to record subtitle ai job outcome", "job", job.ID, "error", dbErr)
		}
	}
	s.notifyStoppedJob(ctx, job)
}

// Retry a failed cleanup write within the original five-second budget.
// FailJob updates only active rows, so a retry preserves a cancellation or
// a committed write whose reply was lost.
func (s *Service) recordStoppedJob(ctx context.Context, id int64, status JobStatus, message string) error {
	finishCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for range 2 {
		attemptCtx, stop := context.WithTimeout(finishCtx, time.Second)
		err := s.repo.FailJob(attemptCtx, id, status, message)
		stop()
		if err == nil {
			return nil
		}
		select {
		case <-finishCtx.Done():
			return err
		case <-time.After(500 * time.Millisecond):
		}
	}
	// Leave the remaining time for a slow database.
	return s.repo.FailJob(finishCtx, id, status, message)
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

	// Another server may have canceled the job while it waited for a slot.
	// Require the guarded transition to running before starting any work.
	message := "Loading subtitle"
	if job.Kind.IsTranscribe() {
		message = "Preparing audio"
	}
	if err := s.repo.UpdateProgress(ctx, job.ID, JobStatusRunning, 0, message); err != nil {
		s.stopBeforeStart(ctx, job, err)
		return
	}
	if job.Kind.IsTranscribe() {
		s.runTranscribe(ctx, job)
		return
	}

	if s.sourceChanged(ctx, job) {
		s.finishWithError(ctx, job, errSourceChanged)
		return
	}
	cues, sourceLang, err := s.loadSource(ctx, job)
	if err != nil {
		s.finishWithError(ctx, job, err)
		return
	}
	// Players show drawing commands as text, so the translated track omits them.
	cues = slices.DeleteFunc(cues, isDrawing)
	if len(cues) == 0 {
		s.finishWithError(ctx, job, fmt.Errorf("%w: every cue is a drawing", errSourceEmpty))
		return
	}
	if job.SourceLanguage == "" {
		job.SourceLanguage = normalizeOptionalLanguageCode(sourceLang)
	}

	releaseName := translatedReleaseName(job.SourceLanguage, job.TargetLanguage)
	streaming := job.SessionID != "" && s.notifierFor(job) != nil
	trackKey := liveTrackKey(job.ID)
	if streaming {
		s.notifierFor(job).TranslationStarted(ctx, job.SessionID, job.MediaFileID, job.ID, trackKey,
			job.TargetLanguage, releaseName, len(cues))
	}

	// Translate from the viewer's playhead forward (then wrap to the start), so
	// the region they're watching fills first. Cues carry absolute timing, so
	// the player places streamed cues correctly regardless of arrival order.
	ordered := reorderFromPosition(cues, job.StartPosition)

	translated, err := s.translator.Translate(ctx, TranslateRequest{
		Cues:           ordered,
		SourceLanguage: job.SourceLanguage,
		TargetLanguage: job.TargetLanguage,
	}, func(batch []SubtitleCue, done, total int) {
		// Map cue progress into the 5%..95% band; push the batch live.
		_ = s.repo.UpdateProgress(ctx, job.ID, JobStatusRunning, progressInBand(0.05, 0.9, done, total), "Translating")
		if streaming {
			s.notifierFor(job).TranslationCues(ctx, job.SessionID, job.MediaFileID, job.ID, trackKey,
				toStreamCues(batch), done, total)
		}
	})
	if err != nil {
		s.finishWithError(ctx, job, err)
		return
	}

	// The database publication fence decides whether cancellation or output wins.
	storeCtx := context.WithoutCancel(ctx)

	// Persist in chronological order regardless of the playhead-first order used
	// for translation/streaming.
	if !s.finishTranslatedTrack(ctx, storeCtx, job, translated, releaseName, trackKey, streaming) {
		return
	}
}

// runTranscribe executes transcribe / transcribe_translate jobs: extract the
// audio track, transcribe it chunk by chunk (playhead-first), store the
// transcript as an ordinary downloaded subtitle, and for the chained kind run
// the regular translator over the transcript and store the translated track
// too. The transcript doubles as a cache: a later translation to another
// language can use it as a plain text source without re-running ASR.
func (s *Service) runTranscribe(ctx context.Context, job *Job) {
	file, err := s.files.GetByID(ctx, job.MediaFileID)
	if err != nil {
		s.finishWithError(ctx, job, fmt.Errorf("load media file: %w", err))
		return
	}
	if file == nil {
		s.finishWithError(ctx, job, fmt.Errorf("media file not found"))
		return
	}
	if len(file.AudioTracks) == 0 {
		s.finishWithError(ctx, job, fmt.Errorf("%w: file has no audio tracks", ErrSourceUnsupported))
		return
	}

	audioIdx := job.SourceIndex
	if audioIdx < 0 {
		audioIdx = playback.SelectAudioTrack(file.AudioTracks, "", nil)
	}
	if audioIdx >= len(file.AudioTracks) {
		s.finishWithError(ctx, job, fmt.Errorf("%w: audio track index out of range", errSourceMissing))
		return
	}

	// Language hint: an explicit source language wins; otherwise the track's
	// tagged language, when it normalizes to an ISO code.
	hint := normalizeOptionalLanguageCode(job.SourceLanguage)
	if hint == "" {
		hint = normalizeOptionalLanguageCode(file.AudioTracks[audioIdx].Language)
	}
	if job.Kind == JobKindTranscribe && hint == "" && job.TargetLanguage != "" {
		hint = normalizeOptionalLanguageCode(job.TargetLanguage)
	}

	streaming := job.SessionID != "" && s.notifierFor(job) != nil
	trackKey := liveTrackKey(job.ID)
	if streaming {
		liveLang, liveLabel := job.TargetLanguage, transcribedReleaseName(hint)
		if job.Kind == JobKindTranscribeTranslate {
			liveLabel = translatedReleaseName(hint, job.TargetLanguage)
		} else {
			liveLang = hint
		}
		// Cue total is unknown before transcription; 0 means indeterminate.
		s.notifierFor(job).TranslationStarted(ctx, job.SessionID, job.MediaFileID, job.ID, trackKey, liveLang, liveLabel, 0)
	}

	cfg := s.config()

	// Plain transcribe streams transcript cues. A live chained job translates
	// each non-empty ASR chunk immediately and streams translated cues from the
	// same callback, while background chained jobs keep the whole-file path.
	streamTranscript := streaming && job.Kind == JobKindTranscribe
	streamTranslated := streaming && job.Kind == JobKindTranscribeTranslate
	liveChunkSeconds := 0
	if streaming {
		liveChunkSeconds = cfg.LiveASRChunkSeconds
	}
	liveTranslate := liveTranslateState{sourceLanguage: hint}
	cues, detected, err := s.transcriber.Transcribe(ctx, TranscribeJobRequest{
		FilePath:        file.FilePath,
		AudioTrackIndex: audioIdx,
		LanguageHint:    hint,
		StartPosition:   job.StartPosition,
		DurationSeconds: float64(file.Duration),
		ChunkSeconds:    liveChunkSeconds,
		Incremental:     streaming,
	}, func(chunk []SubtitleCue, chunkLanguage string, done, total int) {
		if liveTranslate.sourceLanguage == "" && chunkLanguage != "" {
			liveTranslate.sourceLanguage = chunkLanguage
		}
		if streamTranslated {
			s.translateLiveChunk(ctx, job, trackKey, chunk, done, total, &liveTranslate)
			return
		}

		// Transcription occupies the 5%..70% progress band (chunk granularity).
		_ = s.repo.UpdateProgress(ctx, job.ID, JobStatusRunning, progressInBand(0.05, 0.65, done, total), "Transcribing")
		if streamTranscript {
			s.notifierFor(job).TranslationCues(ctx, job.SessionID, job.MediaFileID, job.ID, trackKey,
				toStreamCues(chunk), done, total)
		}
	})
	if err != nil {
		s.finishWithError(ctx, job, err)
		return
	}

	language := hint
	if language == "" {
		language = detected
	}
	if job.SourceLanguage == "" {
		job.SourceLanguage = language
	}

	// Upload may finish after context cancellation; the database still fences publication.
	storeCtx := context.WithoutCancel(ctx)

	transcriptCues := make([]SubtitleCue, len(cues))
	copy(transcriptCues, cues)
	sortCuesByStart(transcriptCues)
	transcriptLabel := transcribedReleaseName(language)
	transcript, err := s.store.StoreSubtitle(storeCtx, subtitles.StoreSubtitleRequest{
		Publication: &subtitles.AIJobPublication{JobID: job.ID, Complete: job.Kind == JobKindTranscribe},
		MediaFileID: job.MediaFileID,
		UserID:      job.RequestedBy,
		Provider:    subtitles.ProviderTranscribed,
		Language:    language,
		Format:      subtitles.FormatSRT,
		ReleaseName: transcriptLabel,
		Data:        SerializeSRT(transcriptCues),
	})
	if err != nil {
		s.finishWithErrorNotify(ctx, job, fmt.Errorf("store transcribed subtitle: %w", err), !liveTranslate.failedNotified)
		return
	}
	if s.notifierFor(job) != nil {
		s.notifierFor(job).SubtitleReady(storeCtx, job.MediaFileID, transcript.ID, language, transcriptLabel)
	}

	if job.Kind == JobKindTranscribe {
		if streaming {
			s.notifierFor(job).TranslationCompleted(storeCtx, job.SessionID, job.MediaFileID, job.ID, trackKey,
				transcript.ID, language, transcriptLabel)
		}
		return
	}

	if streamTranslated {
		if liveTranslate.err != nil {
			s.finishWithErrorNotify(ctx, job, liveTranslate.err, !liveTranslate.failedNotified)
			return
		}
		translatedLabel := translatedReleaseName(language, job.TargetLanguage)
		s.finishTranslatedTrack(ctx, storeCtx, job, liveTranslate.cues, translatedLabel, trackKey, true)
		return
	}

	// transcribe_translate: run the transcript through the regular translator.
	// Cues already arrive playhead-first from chunk ordering, so the viewer's
	// region translates (and streams) first here too.
	translated, err := s.translator.Translate(ctx, TranslateRequest{
		Cues:           cues,
		SourceLanguage: language,
		TargetLanguage: job.TargetLanguage,
	}, func(batch []SubtitleCue, done, total int) {
		// Translation occupies the 70%..95% band.
		_ = s.repo.UpdateProgress(ctx, job.ID, JobStatusRunning, progressInBand(0.7, 0.25, done, total), "Translating")
		if streaming {
			s.notifierFor(job).TranslationCues(ctx, job.SessionID, job.MediaFileID, job.ID, trackKey,
				toStreamCues(batch), done, total)
		}
	})
	if err != nil {
		s.finishWithError(ctx, job, err)
		return
	}

	storeCtx = context.WithoutCancel(ctx)
	translatedLabel := translatedReleaseName(language, job.TargetLanguage)
	s.finishTranslatedTrack(ctx, storeCtx, job, translated, translatedLabel, trackKey, streaming)
}

type liveTranslateState struct {
	sourceLanguage string
	err            error
	failedNotified bool
	cues           []SubtitleCue
	work           workload // the whole job's, across chunks
}

func (s *Service) translateLiveChunk(
	ctx context.Context,
	job *Job,
	trackKey string,
	chunk []SubtitleCue,
	done, total int,
	state *liveTranslateState,
) {
	_ = s.repo.UpdateProgress(ctx, job.ID, JobStatusRunning,
		progressInBand(0.05, 0.9, done, total), "Transcribing & translating")
	if state.err != nil || len(chunk) == 0 {
		return
	}
	var translatedChunk []SubtitleCue
	err := state.work.add(groupRepeats(chunk))
	if err == nil {
		translatedChunk, err = s.translator.Translate(ctx, TranslateRequest{
			Cues:           chunk,
			SourceLanguage: state.sourceLanguage,
			TargetLanguage: job.TargetLanguage,
		}, func(batch []SubtitleCue, _, _ int) {
			s.notifierFor(job).TranslationCues(ctx, job.SessionID, job.MediaFileID, job.ID, trackKey,
				toStreamCues(batch), done, total)
		})
	}
	if err != nil {
		state.err = err
		if !state.failedNotified {
			_, msg := failureOutcome(ctx, job.Kind, err)
			s.notifierFor(job).TranslationFailed(ctx, job.SessionID, job.MediaFileID, job.ID,
				trackKey, PublicFailureMessage(msg))
			state.failedNotified = true
		}
		return
	}
	state.cues = append(state.cues, translatedChunk...)
}

func (s *Service) finishTranslatedTrack(
	ctx context.Context,
	storeCtx context.Context,
	job *Job,
	cues []SubtitleCue,
	releaseName string,
	trackKey string,
	streaming bool,
) bool {
	sortCuesByStart(cues)
	sub, err := s.store.StoreSubtitle(storeCtx, subtitles.StoreSubtitleRequest{
		Publication: &subtitles.AIJobPublication{JobID: job.ID, Complete: true},
		MediaFileID: job.MediaFileID,
		UserID:      job.RequestedBy,
		Provider:    subtitles.ProviderTranslated,
		Language:    job.TargetLanguage,
		Format:      subtitles.FormatSRT,
		ReleaseName: releaseName,
		Data:        SerializeSRT(cues),
	})
	if err != nil {
		s.finishWithError(ctx, job, fmt.Errorf("store translated subtitle: %w", err))
		return false
	}

	if s.notifierFor(job) != nil {
		if streaming {
			s.notifierFor(job).TranslationCompleted(storeCtx, job.SessionID, job.MediaFileID, job.ID, trackKey,
				sub.ID, job.TargetLanguage, releaseName)
		}
		s.notifierFor(job).SubtitleReady(storeCtx, job.MediaFileID, sub.ID, job.TargetLanguage, releaseName)
	}
	return true
}

func transcribedReleaseName(lang string) string {
	name := aitranslate.LanguageDisplayName(lang)
	if name == "" {
		name = "Audio"
	}
	return fmt.Sprintf("%s (AI transcribed)", name)
}

// Only report the durable outcome. Another server may have won the race
// to cancel a queued job or a job about to publish live subtitles.
func (s *Service) notifyStoppedJob(ctx context.Context, job *Job) {
	notifier := s.notifierFor(job)
	if job.SessionID == "" || notifier == nil {
		return
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	finished, err := s.repo.GetJob(finishCtx, job.ID)
	if err != nil || finished == nil {
		return
	}
	var message string
	switch {
	case finished.Status == JobStatusCancelled:
		message = failureCancelled
	case finished.Status == JobStatusFailed && finished.ErrorMessage == storedAdmissionFailed:
		message = failureGeneric
	default:
		return
	}
	notifier.TranslationFailed(finishCtx, job.SessionID, job.MediaFileID, job.ID, liveTrackKey(job.ID), message)
}

func (s *Service) finishWithError(ctx context.Context, job *Job, err error) {
	s.finishWithErrorNotify(ctx, job, err, true)
}

func (s *Service) finishWithErrorNotify(ctx context.Context, job *Job, err error, notify bool) {
	// Never replace an existing or uncertain publication outcome.
	if errors.Is(err, subtitles.ErrAIJobInactive) || errors.Is(err, subtitles.ErrAIPublicationUncertain) {
		if notify {
			s.notifyStoppedJob(ctx, job)
		}
		return
	}
	// The job keeps a viewer-facing reason; the raw error, which can carry
	// provider responses, goes to the log below.
	status, msg := failureOutcome(ctx, job.Kind, err)
	if dbErr := s.repo.FailJob(context.WithoutCancel(ctx), job.ID, status, msg); dbErr != nil {
		s.logger.WarnContext(ctx, "failed to record subtitle ai job failure", "job", job.ID, "error", dbErr)
	}
	if notify && job.SessionID != "" && s.notifierFor(job) != nil {
		s.notifierFor(job).TranslationFailed(context.WithoutCancel(ctx), job.SessionID, job.MediaFileID, job.ID,
			liveTrackKey(job.ID), PublicFailureMessage(msg))
	}
	if status == JobStatusFailed {
		s.logger.WarnContext(ctx, "subtitle ai job failed", "job", job.ID, "media_file", job.MediaFileID, "error", err)
	}
}

func progressInBand(start, width float64, done, total int) float64 {
	if total <= 0 {
		return start
	}
	return start + width*float64(done)/float64(total)
}

// loadSource resolves the combined player subtitle index to translatable cues,
// mirroring the index space used by the playback subtitle endpoints
// (external → embedded → downloaded). Embedded tracks are extracted to SRT via
// ffmpeg (so any non-bitmap codec works); external/downloaded sources must be a
// text format (SRT/VTT) in this version.
func (s *Service) loadSource(ctx context.Context, job *Job) ([]SubtitleCue, string, error) {
	file, err := s.files.GetByID(ctx, job.MediaFileID)
	if err != nil {
		return nil, "", fmt.Errorf("load media file: %w", err)
	}
	if file == nil {
		return nil, "", fmt.Errorf("media file not found")
	}

	idx := job.SourceIndex
	externalCount := len(file.ExternalSubtitles)

	switch {
	case idx < 0:
		return nil, "", fmt.Errorf("%w: invalid source subtitle index", errSourceMissing)

	case idx < externalCount:
		ext := file.ExternalSubtitles[idx]
		if !isParsableTextFormat(ext.Format) {
			return nil, "", fmt.Errorf("%w: external %s", ErrSourceUnsupported, ext.Format)
		}
		// Translate the corrected timing clients see, so the output inherits it.
		data, err := playback.LoadExternalSubtitle(ctx, s.externalTimings, file.ID, ext)
		if err != nil {
			return nil, "", fmt.Errorf("read external subtitle: %w", err)
		}
		cues, err := ParseCues(data)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %w", errSourceEmpty, err)
		}
		return cues, ext.Language, nil

	case idx < externalCount+len(file.SubtitleTracks):
		embeddedIndex := idx - externalCount
		track := file.SubtitleTracks[embeddedIndex]
		if playback.NeedsBurnIn(track.Codec) {
			return nil, "", fmt.Errorf("%w: bitmap track", ErrSourceUnsupported)
		}
		extract := func(ctx context.Context) ([]byte, error) {
			if s.extractEmbedded != nil {
				return s.extractEmbedded(ctx, file.FilePath, embeddedIndex)
			}
			data, _, err := playback.ExtractSubtitle(ctx, file.FilePath, embeddedIndex, s.ffmpegPath)
			return data, err
		}
		var data []byte
		var sourced bool
		if cached, ok := s.subtitleCache.LookupWebVTT(file.FilePath, embeddedIndex); ok {
			// Native playback already demuxed this track as WebVTT; ParseCues
			// reads it, so the source is not demuxed again.
			data = cached
		} else {
			// A kept copy of the track, or one read through the file's index,
			// saves demuxing the whole source.
			data, sourced, err = s.subtitleCache.ExtractSourcedText(ctx, file.FilePath,
				playback.EmbeddedSubtitleRefFor(file, embeddedIndex), embeddedIndex, "srt", s.ffmpegPath)
		}
		switch {
		case data != nil || sourced || err != nil:
		case s.subtitleCache != nil:
			// ExtractSubtitle writes SRT for ffmpeg's 0:s:N, the cache's key.
			data, err = s.subtitleCache.ExtractText(ctx, file.FilePath, embeddedIndex, "srt", extract)
		default:
			data, err = extract(ctx)
		}
		if err != nil {
			return nil, "", fmt.Errorf("extract embedded subtitle: %w", err)
		}
		cues, err := ParseCues(data)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %w", errSourceEmpty, err)
		}
		return cues, track.Language, nil

	default:
		downloadedIndex := idx - externalCount - len(file.SubtitleTracks)
		list, err := s.lister.ListDownloadedSubtitles(ctx, file.ID)
		if err != nil {
			return nil, "", fmt.Errorf("list downloaded subtitles: %w", err)
		}
		if downloadedIndex < 0 || downloadedIndex >= len(list) {
			return nil, "", fmt.Errorf("%w: source subtitle index out of range", errSourceMissing)
		}
		dl := list[downloadedIndex]
		if !isParsableTextFormat(string(dl.Format)) {
			return nil, "", fmt.Errorf("%w: downloaded %s", ErrSourceUnsupported, dl.Format)
		}
		source, data, err := s.store.GetSubtitleContent(ctx, dl.ID)
		if err != nil {
			return nil, "", fmt.Errorf("fetch source subtitle: %w", err)
		}
		// Translate the corrected timing clients see, so the output inherits it.
		data, err = subtitles.DeliveryBytes(source, data)
		if err != nil {
			return nil, "", err
		}
		cues, err := ParseCues(data)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %w", errSourceEmpty, err)
		}
		return cues, dl.Language, nil
	}
}

func isParsableTextFormat(format string) bool {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "srt", "subrip", "vtt", "webvtt":
		return true
	default:
		return false
	}
}

func normalizeOptionalLanguageCode(value string) string {
	return lang.TranslationTag(value)
}

// normalizeJobTargetLanguage validates req.TargetLanguage for kind. A plain
// transcribe accepts an empty target (no hint) or a valid BCP 47 hint;
// translation kinds require a target and fold prompt-equivalent region/script
// variants onto one canonical key via aitranslate.CanonicalTargetTag.
func normalizeJobTargetLanguage(kind JobKind, raw string) (string, error) {
	if kind == JobKindTranscribe && strings.TrimSpace(raw) == "" {
		return "", nil
	}
	var target string
	if kind == JobKindTranscribe {
		target = lang.TranslationTag(raw)
	} else {
		target = aitranslate.CanonicalTargetTag(raw)
	}
	if target == "" {
		return "", fmt.Errorf("%w: invalid target language %q", ErrInvalidRequest, raw)
	}
	return target, nil
}

func translatedReleaseName(sourceLang, targetLang string) string {
	src := aitranslate.LanguageDisplayName(sourceLang)
	if src == "" {
		src = "Original"
	}
	tgt := aitranslate.LanguageDisplayName(targetLang)
	if tgt == "" {
		tgt = targetLang
	}
	return fmt.Sprintf("%s → %s (AI)", src, tgt)
}

// liveTrackKey is the stable client-side identifier for a job's live track.
func liveTrackKey(jobID int64) string {
	return fmt.Sprintf("ai-%d", jobID)
}

// reorderFromPosition rotates chronological cues so the first cue still visible
// at startSeconds leads, with earlier cues appended after the end. This makes a
// live translation fill the viewer's current region first. Returns the input
// unchanged when there's no useful pivot.
func reorderFromPosition(cues []SubtitleCue, startSeconds float64) []SubtitleCue {
	if startSeconds <= 0 || len(cues) < 2 {
		return cues
	}
	start := time.Duration(startSeconds * float64(time.Second))
	pivot := -1
	for i, c := range cues {
		if c.End >= start {
			pivot = i
			break
		}
	}
	if pivot <= 0 {
		return cues
	}
	out := make([]SubtitleCue, 0, len(cues))
	out = append(out, cues[pivot:]...)
	out = append(out, cues[:pivot]...)
	return out
}

// toStreamCues converts cues to the realtime wire form (absolute seconds).
func toStreamCues(cues []SubtitleCue) []playback.StreamCue {
	out := make([]playback.StreamCue, 0, len(cues))
	for _, c := range cues {
		out = append(out, playback.StreamCue{
			Start: c.Start.Seconds(),
			End:   c.End.Seconds(),
			Text:  cueText(c),
		})
	}
	return out
}

func sortCuesByStart(cues []SubtitleCue) {
	sort.SliceStable(cues, func(i, j int) bool { return cues[i].Start < cues[j].Start })
}

// notifierFor preserves the bridge default while allowing a new request to
// capture viewer-bound live delivery. SubtitleReady still uses that notifier's
// ordinary file broadcast; live delivery is never rebound on deduplication.
func (s *Service) notifierFor(job *Job) Notifier {
	if job.LiveNotifier != nil {
		return job.LiveNotifier
	}
	return s.notifier
}
