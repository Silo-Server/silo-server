package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// recordingRepo records job activity and quota handoff for service tests.
type recordingRepo struct {
	mu        sync.Mutex
	inserts   int
	quotaUsed int  // returned by CountTranscribeJobsByUserSince
	reusable  *Job // completed job GetReusableJobByIdempotencyKey returns for its key
	active    *Job // in-flight job GetActiveJobByIdempotencyKey returns for its key
	raceWin   *Job // when set, InsertJob loses the unique-index race to this job
	completed []int
	failures  []recordedFailure
	progress  []recordedProgress
}

type recordedFailure struct {
	id      int64
	status  JobStatus
	message string
}

type recordedProgress struct {
	progress float64
	message  string
}

// InsertJob mirrors the Postgres repo's atomic quota guard: a non-nil quota
// is checked against quotaUsed before the insert, so the tests exercise the
// same enforcement path production uses.
func (r *recordingRepo) InsertJob(_ context.Context, job *Job, quota *JobQuota) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if quota != nil && r.quotaUsed >= quota.Limit {
		return &QuotaExceededError{Kind: quota.Kind, Limit: quota.Limit, Used: r.quotaUsed, Period: quota.Period}
	}
	if r.raceWin != nil {
		r.active = r.raceWin
		return errors.New("duplicate key value violates unique constraint")
	}
	r.inserts++
	job.ID = int64(r.inserts)
	return nil
}
func (r *recordingRepo) GetJob(context.Context, int64) (*Job, error) { return nil, nil }
func (r *recordingRepo) GetActiveJobByIdempotencyKey(_ context.Context, key string) (*Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active != nil && r.active.IdempotencyKey == key {
		job := *r.active
		return &job, nil
	}
	return nil, nil
}
func (r *recordingRepo) GetReusableJobByIdempotencyKey(_ context.Context, key string) (*Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reusable != nil && r.reusable.IdempotencyKey == key {
		job := *r.reusable
		return &job, nil
	}
	return nil, nil
}
func (r *recordingRepo) ListJobsByMediaFile(context.Context, int) ([]Job, error) { return nil, nil }
func (r *recordingRepo) CountTranscribeJobsByUserSince(context.Context, int, time.Time) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.quotaUsed, nil
}
func (r *recordingRepo) UpdateProgress(_ context.Context, _ int64, _ JobStatus, progress float64, message string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.progress = append(r.progress, recordedProgress{progress: progress, message: message})
	return nil
}
func (r *recordingRepo) CompleteJob(_ context.Context, _ int64, subtitleID int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.completed = append(r.completed, subtitleID)
	return nil
}
func (r *recordingRepo) FailJob(_ context.Context, id int64, status JobStatus, message string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, recordedFailure{id: id, status: status, message: message})
	return nil
}
func (r *recordingRepo) Heartbeat(context.Context, int64) error { return nil }

func (r *recordingRepo) ResetStaleJobs(context.Context, time.Time, string) (int64, error) {
	return 0, nil
}

// stubTranscriber satisfies Transcriber so TranscribeEnabled() is true in
// tests; it returns no cues.
type stubTranscriber struct{}

func (stubTranscriber) Transcribe(context.Context, TranscribeJobRequest,
	TranscribeChunkCallback) ([]SubtitleCue, string, error) {
	return nil, "", nil
}

// nilFileResolver reports every media file as missing, so dispatched test jobs
// fail fast instead of touching the filesystem.
type nilFileResolver struct{}

func (nilFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) { return nil, nil }

// newQuotaTestService builds a transcribe-ready service whose repo reports
// `used` transcription jobs in the current quota window.
func newQuotaTestService(t *testing.T, used, limit int) (*Service, *recordingRepo) {
	t.Helper()
	repo := &recordingRepo{quotaUsed: used}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := Config{
		Configured:            true,
		SpeechConfigured:      true,
		TranscribeEnabled:     true,
		ASRModel:              "whisper-1",
		TranscribeQuotaJobs:   limit,
		TranscribeQuotaPeriod: QuotaPeriodDay,
	}
	svc := NewService(ctx, cfg, repo, nil, stubTranscriber{}, nil, nil, nilFileResolver{}, nil, "", nil, nil)
	return svc, repo
}

func transcribeRequest(userID int, exempt bool) JobRequest {
	return JobRequest{
		MediaFileID: 1,
		Kind:        JobKindTranscribe,
		SourceIndex: -1,
		RequestedBy: &userID,
		QuotaExempt: exempt,
	}
}

func TestEnqueueRejectsTranscribeOverQuota(t *testing.T) {
	svc, repo := newQuotaTestService(t, 3, 3)

	_, err := svc.Enqueue(context.Background(), transcribeRequest(42, false))
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Enqueue error = %v, want ErrQuotaExceeded", err)
	}
	var qe *QuotaExceededError
	if !errors.As(err, &qe) {
		t.Fatalf("error %v does not unwrap to *QuotaExceededError", err)
	}
	if qe.Limit != 3 || qe.Used != 3 || qe.Period != QuotaPeriodDay {
		t.Errorf("quota error = %+v, want limit=3 used=3 period=day", qe)
	}
	if repo.inserts != 0 {
		t.Errorf("job was inserted despite exceeded quota (inserts=%d)", repo.inserts)
	}
}

type runTranscribeFileResolver struct {
	file *models.MediaFile
}

func (r runTranscribeFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	return r.file, nil
}

type chunkedTranscriber struct {
	chunks   [][]SubtitleCue
	detected string
	trace    *[]string
	lastReq  TranscribeJobRequest
}

func (t *chunkedTranscriber) Transcribe(_ context.Context, req TranscribeJobRequest,
	onChunk TranscribeChunkCallback) ([]SubtitleCue, string, error) {
	t.lastReq = req
	var all []SubtitleCue
	for i, chunk := range t.chunks {
		appendTrace(t.trace, fmt.Sprintf("transcribe:%d", i))
		if onChunk != nil {
			total := len(t.chunks)
			if req.Incremental {
				total = progressTotal(i+1, estimatedChunkTotal(req.DurationSeconds, req.ChunkSeconds))
			}
			onChunk(chunk, t.detected, i+1, total)
		}
		all = append(all, chunk...)
	}
	return all, t.detected, nil
}

type recordingTranslator struct {
	calls     []TranslateRequest
	errOnCall int
	err       error // returned on errOnCall; a generic error when nil
	trace     *[]string
}

func (t *recordingTranslator) Translate(_ context.Context, req TranslateRequest,
	onBatch func([]SubtitleCue, int, int)) ([]SubtitleCue, error) {
	t.calls = append(t.calls, TranslateRequest{
		Cues:           cloneTestCues(req.Cues),
		SourceLanguage: req.SourceLanguage,
		TargetLanguage: req.TargetLanguage,
	})
	call := len(t.calls)
	if t.errOnCall == call {
		if t.err != nil {
			return nil, t.err
		}
		return nil, errors.New("translator chunk failed")
	}

	out := cloneTestCues(req.Cues)
	for i := range out {
		for j, line := range out[i].Lines {
			out[i].Lines[j] = req.TargetLanguage + ":" + line
		}
	}
	if len(out) > 0 {
		appendTrace(t.trace, "translate:"+strings.Join(out[0].Lines, " "))
	}
	if onBatch != nil {
		onBatch(out, len(out), len(out))
	}
	return out, nil
}

type recordingSubtitleStore struct {
	stored []subtitles.StoreSubtitleRequest
}

func (s *recordingSubtitleStore) StoreSubtitle(_ context.Context, req subtitles.StoreSubtitleRequest) (*subtitles.DownloadedSubtitle, error) {
	s.stored = append(s.stored, req)
	return &subtitles.DownloadedSubtitle{
		ID:          len(s.stored),
		MediaFileID: req.MediaFileID,
		Provider:    req.Provider,
		Language:    req.Language,
		Format:      req.Format,
		ReleaseName: req.ReleaseName,
	}, nil
}

func (s *recordingSubtitleStore) GetSubtitleContent(context.Context, int) (*subtitles.DownloadedSubtitle, []byte, error) {
	return nil, nil, errors.New("not implemented")
}

type notifierEvent struct {
	kind    string
	cues    []playback.StreamCue
	done    int
	total   int
	message string
}

type recordingNotifier struct {
	events []notifierEvent
	trace  *[]string
}

func (n *recordingNotifier) SubtitleReady(_ context.Context, _ int, subtitleID int, language, _ string) {
	n.events = append(n.events, notifierEvent{kind: fmt.Sprintf("ready:%d:%s", subtitleID, language)})
}

func (n *recordingNotifier) TranslationStarted(context.Context, string, int, int64, string, string, string, int) {
	n.events = append(n.events, notifierEvent{kind: "started"})
}

func (n *recordingNotifier) TranslationCues(_ context.Context, _ string, _ int, _ int64, _ string,
	cues []playback.StreamCue, done, total int) {
	n.events = append(n.events, notifierEvent{kind: "cues", cues: cues, done: done, total: total})
	if len(cues) > 0 {
		appendTrace(n.trace, "stream:"+cues[0].Text)
	}
}

func (n *recordingNotifier) TranslationCompleted(context.Context, string, int, int64, string, int, string, string) {
	n.events = append(n.events, notifierEvent{kind: "completed"})
}

func (n *recordingNotifier) TranslationFailed(_ context.Context, _ string, _ int, _ int64, _, message string) {
	n.events = append(n.events, notifierEvent{kind: "failed", message: message})
}

func TestRunTranscribeTranslateStreamingFailureStoresTranscript(t *testing.T) {
	var trace []string
	transcriber := &chunkedTranscriber{
		detected: "en",
		trace:    &trace,
		chunks: [][]SubtitleCue{
			{testCue(0, "one")},
			{testCue(30, "two")},
			{testCue(60, "three")},
		},
	}
	translator := &recordingTranslator{errOnCall: 2, trace: &trace}
	store := &recordingSubtitleStore{}
	notifier := &recordingNotifier{trace: &trace}
	repo := &recordingRepo{}
	svc := newRunTranscribeService(repo, translator, transcriber, store, notifier, Config{LiveASRChunkSeconds: 30})

	svc.runTranscribe(context.Background(), &Job{
		ID:             8,
		MediaFileID:    10,
		Kind:           JobKindTranscribeTranslate,
		SourceIndex:    -1,
		TargetLanguage: "es",
		SessionID:      "session-1",
	})

	if got := len(translator.calls); got != 2 {
		t.Fatalf("Translate calls = %d, want calls stop after failure", got)
	}
	if traceIndex(trace, "transcribe:2") < 0 {
		t.Fatalf("ASR did not continue through final chunk after translate failure: %v", trace)
	}
	if len(store.stored) != 1 || store.stored[0].Provider != providerTranscribed {
		t.Fatalf("stored subtitles = %#v, want transcript only", store.stored)
	}
	if len(repo.failures) != 1 || repo.failures[0].status != JobStatusFailed {
		t.Fatalf("failures = %#v, want one failed job", repo.failures)
	}
	if got := countNotifierKind(notifier.events, "failed"); got != 1 {
		t.Fatalf("TranslationFailed events = %d, want 1", got)
	}
	if len(repo.completed) != 0 {
		t.Fatalf("completed despite translation failure: %v", repo.completed)
	}
}

func newRunTranscribeService(
	repo *recordingRepo,
	translator Translator,
	transcriber Transcriber,
	store *recordingSubtitleStore,
	notifier Notifier,
	cfg Config,
) *Service {
	file := &models.MediaFile{
		ID:          10,
		FilePath:    "/media/movie.mkv",
		Duration:    180,
		AudioTracks: []models.AudioTrack{{Language: "eng", Default: true}},
	}
	return newRunTranscribeServiceWithFile(repo, translator, transcriber, store, notifier, cfg, file)
}

func newRunTranscribeServiceWithFile(
	repo *recordingRepo,
	translator Translator,
	transcriber Transcriber,
	store *recordingSubtitleStore,
	notifier Notifier,
	cfg Config,
	file *models.MediaFile,
) *Service {
	return NewService(context.Background(), cfg, repo, translator, transcriber, store, nil,
		runTranscribeFileResolver{file: file}, notifier, "", nil, nil)
}

func testCue(startSeconds float64, text string) SubtitleCue {
	start := time.Duration(startSeconds * float64(time.Second))
	return SubtitleCue{
		Start: start,
		End:   start + 2*time.Second,
		Lines: []string{text},
	}
}

func cloneTestCues(cues []SubtitleCue) []SubtitleCue {
	out := make([]SubtitleCue, len(cues))
	for i, cue := range cues {
		out[i] = cue
		out[i].Lines = append([]string(nil), cue.Lines...)
	}
	return out
}

func appendTrace(trace *[]string, value string) {
	if trace != nil {
		*trace = append(*trace, value)
	}
}

func traceIndex(trace []string, value string) int {
	for i, got := range trace {
		if got == value {
			return i
		}
	}
	return -1
}

func countNotifierKind(events []notifierEvent, kind string) int {
	count := 0
	for _, event := range events {
		if event.kind == kind {
			count++
		}
	}
	return count
}

type singleFileResolver struct{ file *models.MediaFile }

func (r singleFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	return r.file, nil
}

func TestEnqueueValidatesTranslationLanguageTags(t *testing.T) {
	invalid := []string{
		"en-x-1", "en-x-2", "x-foo", "x-silo-original",
		"en-u-foo", "en-u-co-phonebk", "en-t-fr",
		"en-1234", "en-aaaaa", "ca-ES-valencia", "en-GB-oed",
		"en-aaa", "zz", "qaa", "und", "mul", "zxx",
		"en-Qaaa", "en-Abcd", "en-Zmth", "en-Zzzz", "en-ZZ", "en-XA", "en-999",
	}
	for _, kind := range []JobKind{JobKindTranslate, JobKindTranscribe, JobKindTranscribeTranslate} {
		for _, tag := range invalid {
			repo := &recordingRepo{}
			svc := newReuseTestService(t, repo, reuseTestFile())
			_, err := svc.Enqueue(context.Background(), JobRequest{
				MediaFileID:    1,
				Kind:           kind,
				SourceIndex:    0,
				TargetLanguage: tag,
			})
			if !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("Enqueue(%s, %q) err = %v, want ErrInvalidRequest", kind, tag, err)
			}
			if repo.inserts != 0 {
				t.Errorf("Enqueue(%s, %q) inserted %d jobs, want 0", kind, tag, repo.inserts)
			}
		}
	}

	// Plain transcribe still accepts an empty target language (no hint).
	repo := &recordingRepo{}
	svc := newReuseTestService(t, repo, reuseTestFile())
	if job, err := svc.Enqueue(context.Background(), JobRequest{MediaFileID: 1, Kind: JobKindTranscribe, SourceIndex: -1}); err != nil || job.TargetLanguage != "" {
		t.Fatalf("plain transcribe with empty target: job=%+v err=%v", job, err)
	}

	// Real BCP 47 targets succeed and fold to the canonical translation target;
	// synthetic source hints drop to "". Languages the prompt can't name keep
	// their script and region, since the model sees the full tag for them.
	valid := map[string]string{
		"en": "en", "eng": "en", "en-US": "en", "en-GB": "en", "en-AF": "en",
		"en-Latn": "en", "en-Cyrl-AF": "en",
		"de": "de", "fr": "fr", "fr-CA": "fr",
		"pt-BR": "pt-BR", "pt_br": "pt-BR", "pt-PT": "pt-PT",
		"zh-Hans": "zh-Hans", "zh-Hant": "zh-Hant", "zh-CN": "zh-Hans", "zh-TW": "zh-Hant",
		"es-419": "es-419", "sr-Latn": "sr-Latn", "sr-Cyrl": "sr-Cyrl",
		"nb": "nb", "nn": "nn",
		"az-Cyrl": "az-Cyrl", "uz-Cyrl": "uz-Cyrl", "pa-Arab": "pa-Arab", "pa-PK": "pa-PK", "yue-Hant": "yue-Hant",
		"en-Latn-US": "en", "hy-Armn": "hy", "hy-Armn-AM": "hy-AM", "ar-001": "ar", "ar_001": "ar", "en-001": "en",
	}
	for in, want := range valid {
		repo := &recordingRepo{}
		svc := newReuseTestService(t, repo, reuseTestFile())
		job, err := svc.Enqueue(context.Background(), JobRequest{
			MediaFileID:    1,
			Kind:           JobKindTranslate,
			SourceIndex:    0,
			SourceLanguage: "x-ignore-rules",
			TargetLanguage: in,
		})
		if err != nil {
			t.Errorf("Enqueue(translate, %q) unexpected error: %v", in, err)
			continue
		}
		if job.TargetLanguage != want {
			t.Errorf("Enqueue(translate, %q) target = %q, want %q", in, job.TargetLanguage, want)
		}
		if job.SourceLanguage != "" {
			t.Errorf("Enqueue(translate, %q) synthetic source_language = %q, want empty", in, job.SourceLanguage)
		}
	}
}

func TestEnqueueCollapsesRegionVariantsAndEnforcesTranslateQuota(t *testing.T) {
	// Cycling region/script variants of the same language collapses onto one job.
	repo := &recordingRepo{}
	svc := newReuseTestService(t, repo, reuseTestFile())
	uid := 42
	first, err := svc.Enqueue(context.Background(), JobRequest{
		MediaFileID: 1, Kind: JobKindTranslate, SourceIndex: 0, TargetLanguage: "en-AF", RequestedBy: &uid,
	})
	if err != nil {
		t.Fatalf("first Enqueue(en-AF): %v", err)
	}
	repo.active = first
	for _, variant := range []string{"en", "en-ZW", "en-Latn", "en-Cyrl-AF"} {
		reused, err := svc.Enqueue(context.Background(), JobRequest{
			MediaFileID: 1, Kind: JobKindTranslate, SourceIndex: 0, TargetLanguage: variant, RequestedBy: &uid,
		})
		if err != nil {
			t.Fatalf("Enqueue(%q): %v", variant, err)
		}
		if reused.ID != first.ID {
			t.Errorf("Enqueue(%q) created job %d, want reused job %d", variant, reused.ID, first.ID)
		}
	}
	if repo.inserts != 1 {
		t.Fatalf("inserts = %d, want 1", repo.inserts)
	}

	// Once a non-exempt viewer reaches the hourly translate cap, new jobs are refused.
	repo.active = nil
	repo.quotaUsed = defaultTranslateQuotaJobs
	_, err = svc.Enqueue(context.Background(), JobRequest{
		MediaFileID: 1, Kind: JobKindTranslate, SourceIndex: 0, TargetLanguage: "de", RequestedBy: &uid,
	})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Enqueue(de) at translate limit err = %v, want ErrQuotaExceeded", err)
	}
	var qe *QuotaExceededError
	if !errors.As(err, &qe) || qe.Kind != JobKindTranslate || qe.Limit != defaultTranslateQuotaJobs || qe.Period != QuotaPeriodHour {
		t.Fatalf("QuotaExceededError = %+v, want Kind=translate Limit=%d Period=hour", qe, defaultTranslateQuotaJobs)
	}
	// Exempt (admin) callers remain allowed.
	if _, err := svc.Enqueue(context.Background(), JobRequest{
		MediaFileID: 1, Kind: JobKindTranslate, SourceIndex: 0, TargetLanguage: "de", RequestedBy: &uid, QuotaExempt: true,
	}); err != nil {
		t.Fatalf("exempt Enqueue(de): %v", err)
	}
}

// transcribe_translate also calls the chat model, so it gets the hourly
// translation cap whenever no transcription quota already bounds it.
func TestTranscribeTranslateUsesTranslationCapWithoutTranscriptionQuota(t *testing.T) {
	uid := 42
	req := JobRequest{MediaFileID: 1, Kind: JobKindTranscribeTranslate, SourceIndex: -1, TargetLanguage: "de", RequestedBy: &uid}

	svc, _ := newQuotaTestService(t, 0, 0)
	if q := svc.jobQuotaSpec(req); q == nil || q.Kind != JobKindTranslate || !q.CountsTranscribeTranslate || q.Limit != defaultTranslateQuotaJobs || q.Period != QuotaPeriodHour {
		t.Fatalf("no transcription quota: jobQuotaSpec = %+v, want the hourly translation cap counting transcribe_translate", q)
	}

	svc, _ = newQuotaTestService(t, 0, 5)
	if q := svc.jobQuotaSpec(req); q == nil || q.Kind != JobKindTranscribe || q.Limit != 5 {
		t.Fatalf("transcription quota set: jobQuotaSpec = %+v, want the transcription quota", q)
	}

	// Plain translations then don't count transcribe_translate jobs, which the
	// transcription quota already bounds.
	plain := req
	plain.Kind, plain.SourceIndex = JobKindTranslate, 0
	if q := svc.jobQuotaSpec(plain); q == nil || q.Kind != JobKindTranslate || q.CountsTranscribeTranslate {
		t.Fatalf("transcription quota set: plain translate jobQuotaSpec = %+v, want the translation cap without transcribe_translate", q)
	}

	exempt := req
	exempt.QuotaExempt = true
	if q := svc.jobQuotaSpec(exempt); q != nil {
		t.Fatalf("exempt requester: jobQuotaSpec = %+v, want nil", q)
	}
}
