package subsync

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

type fakeJobs struct {
	mu       sync.Mutex
	jobs     []*Job
	finished map[int64]Outcome
	applied  map[int64]subtitles.Timing
	applyErr error
	// finishErr and progressErr are what Finish and Progress answer, as for
	// a job reaped meanwhile.
	finishErr   error
	progressErr error
	hasJob      bool
	progress    []string
}

func (f *fakeJobs) Heartbeat(context.Context, int64) error { return nil }
func (f *fakeJobs) ResetStaleJobs(context.Context, time.Time, string) (int64, error) {
	return 0, nil
}
func (f *fakeJobs) Create(_ context.Context, sub *subtitles.DownloadedSubtitle, trigger string, by *int) (*Job, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, j := range f.jobs {
		if j.SubtitleID == sub.ID && j.Active() {
			return j, false, nil
		}
	}
	j := &Job{ID: int64(len(f.jobs) + 1), SubtitleID: sub.ID, MediaFileID: sub.MediaFileID, Trigger: trigger,
		RequestedBy: by, BaseRevision: sub.Revision, Status: JobPending}
	f.jobs = append(f.jobs, j)
	return j, true, nil
}
func (f *fakeJobs) CreateExternal(_ context.Context, timing *subtitles.ExternalTiming, trigger string, by *int) (*Job, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, j := range f.jobs {
		if j.ExternalTimingID == timing.ID && j.Active() {
			return j, false, nil
		}
	}
	j := &Job{ID: int64(len(f.jobs) + 1), ExternalTimingID: timing.ID, MediaFileID: timing.MediaFileID, Trigger: trigger,
		RequestedBy: by, BaseRevision: timing.Revision, Status: JobPending}
	f.jobs = append(f.jobs, j)
	return j, true, nil
}
func (f *fakeJobs) Latest(context.Context, int) (*Job, error)           { return nil, nil }
func (f *fakeJobs) LatestExternal(context.Context, int64) (*Job, error) { return nil, nil }
func (f *fakeJobs) LatestForSubtitles(context.Context, []int) (map[int]*Job, error) {
	return nil, nil
}
func (f *fakeJobs) LatestForExternal(context.Context, []int64) (map[int64]*Job, error) {
	return nil, nil
}
func (f *fakeJobs) HasJob(context.Context, int) (bool, error) {
	return f.hasJob, nil
}
func (f *fakeJobs) HasExternalJob(context.Context, int64) (bool, error) {
	return f.hasJob, nil
}
func (f *fakeJobs) MarkRunning(context.Context, int64) error { return nil }
func (f *fakeJobs) Progress(_ context.Context, _ int64, phase string, progress float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.progressErr != nil {
		return f.progressErr
	}
	f.progress = append(f.progress, fmt.Sprintf("%s %.2f", phase, progress))
	return nil
}
func (f *fakeJobs) FinishUnchanged(ctx context.Context, job *Job, o Outcome) error {
	return f.Finish(ctx, job.ID, o)
}
func (f *fakeJobs) Finish(_ context.Context, id int64, o Outcome) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finishErr != nil {
		return f.finishErr
	}
	if f.finished == nil {
		f.finished = map[int64]Outcome{}
	}
	f.finished[id] = o
	return nil
}
func (f *fakeJobs) Apply(_ context.Context, job *Job, timing subtitles.Timing, o Outcome) (int64, error) {
	if f.applyErr != nil {
		return 0, f.applyErr
	}
	if f.applied == nil {
		f.applied = map[int64]subtitles.Timing{}
	}
	f.applied[job.ID] = timing
	_ = f.Finish(context.Background(), job.ID, o)
	return job.BaseRevision + 1, nil
}

type fakeSubtitles struct {
	sub  *subtitles.DownloadedSubtitle
	data []byte
}

func (f *fakeSubtitles) GetDownloadedSubtitle(context.Context, int) (*subtitles.DownloadedSubtitle, error) {
	return f.sub, nil
}
func (f *fakeSubtitles) GetSubtitleContent(context.Context, int) (*subtitles.DownloadedSubtitle, []byte, error) {
	return f.sub, f.data, nil
}

type fakeFiles struct{ file *models.MediaFile }

func (f fakeFiles) GetByID(context.Context, int) (*models.MediaFile, error) { return f.file, nil }

type fakeArtifacts struct {
	rows map[string]mediaartifact.Artifact
}

func (f *fakeArtifacts) Load(_ context.Context, _ int, key mediaartifact.Key) (*mediaartifact.Artifact, error) {
	if a, ok := f.rows[key.ConfigHash]; ok {
		return &a, nil
	}
	return nil, nil
}
func (f *fakeArtifacts) Upsert(_ context.Context, a mediaartifact.Artifact) error {
	if f.rows == nil {
		f.rows = map[string]mediaartifact.Artifact{}
	}
	f.rows[a.ConfigHash] = a
	return nil
}
func (f *fakeArtifacts) RecordFailure(_ context.Context, failure mediaartifact.Failure) error {
	return f.Upsert(context.Background(), mediaartifact.Artifact{Key: failure.Key, Identity: failure.Identity,
		Status: mediaartifact.StatusFailed, LastError: failure.Error, RecordedBy: failure.RecordedBy})
}

type fakeNotifier struct {
	mu      sync.Mutex
	calls   int
	targets []subtitles.SyncTarget
	updates []Update
}

func (f *fakeNotifier) SubtitleSyncUpdated(_ context.Context, update Update) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, update)
}

func (f *fakeNotifier) SubtitleTimingChanged(_ context.Context, target subtitles.SyncTarget) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.targets = append(f.targets, target)
}

type settingsMap map[string]string

func (s settingsMap) Get(_ context.Context, key string) (string, error) { return s[key], nil }

// fixture is a two-hour film whose provider subtitle runs `truth` off.
type fixture struct {
	svc       *Service
	jobs      *fakeJobs
	artifacts *fakeArtifacts
	notifier  *fakeNotifier
	decodes   int
	center    []bool
}

func newFixture(t *testing.T, truth subtitles.Timing, settings settingsMap, layout string) *fixture {
	t.Helper()
	const runtime = 7200
	cues := dialogCues(21, runtime)
	f := &fixture{jobs: &fakeJobs{}, artifacts: &fakeArtifacts{}, notifier: &fakeNotifier{}}
	sub := &subtitles.DownloadedSubtitle{ID: 5, MediaFileID: 9, Language: "en", Format: subtitles.FormatSRT, Revision: 3}
	file := &models.MediaFile{ID: 9, FilePath: "/media/film.mkv", Duration: runtime, FileSize: 1 << 34, FileHash: "abc",
		AudioTracks: []models.AudioTrack{{Language: "eng", Layout: layout, Default: true}}}
	f.svc = &Service{
		jobs: f.jobs, rows: &fakeSubtitles{sub: sub}, content: &fakeSubtitles{sub: sub, data: subtitles.SerializeSRT(cues)},
		files: fakeFiles{file}, artifacts: f.artifacts, settings: settings, notifier: f.notifier, node: "test", now: time.Now,
		inline: true,
	}
	f.svc.sampler = newSampler(settings, nil, nil, func() string { return "ffmpeg" })
	f.svc.sampler.local = func(_ context.Context, req mediasample.Request) (mediasample.Result, error) {
		f.decodes++
		f.center = append(f.center, req.Audio.Speech.CenterChannel)
		w := speechFor(cues, truth, []float64{req.Window.StartSeconds}, req.Window.DurationSeconds, uint64(req.Window.StartSeconds))[0]
		return mediasample.Result{Speech: &w}, nil
	}
	return f
}

func TestExecuteRefusesStoredSubtitleOfAnotherFile(t *testing.T) {
	f := newFixture(t, subtitles.Timing{Scale: 1, OffsetMS: 2000}, settingsMap{SettingExecution: ExecutionLocal}, "stereo")
	sub := f.svc.rows.(*fakeSubtitles).sub
	job, _, err := f.jobs.Create(context.Background(), sub, TriggerManual, nil)
	if err != nil {
		t.Fatal(err)
	}
	sub.MediaFileID++
	f.svc.execute(context.Background(), job)
	outcome := f.jobs.finished[job.ID]
	if outcome.Status != JobFailed || outcome.Error != ErrSubtitleChanged.Error() || len(f.jobs.applied) != 0 || f.decodes != 0 {
		t.Fatalf("outcome %+v applied %v decodes %d", outcome, f.jobs.applied, f.decodes)
	}
}

// A verdict reached about a subtitle another viewer retimed meanwhile is not
// recorded as if it described the new timing.
func TestExecuteUnchangedOutcomeAfterRetimeMeanwhile(t *testing.T) {
	for name, truth := range map[string]subtitles.Timing{
		"synced": {Scale: 1, OffsetMS: 1800},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, truth, settingsMap{SettingExecution: ExecutionLocal}, "stereo")
			sub := f.svc.rows.(*fakeSubtitles).sub
			job, _, err := f.jobs.Create(context.Background(), sub, TriggerManual, nil)
			if err != nil {
				t.Fatal(err)
			}
			decode := f.svc.sampler.local
			f.svc.sampler.local = func(ctx context.Context, req mediasample.Request) (mediasample.Result, error) {
				sub.Revision = job.BaseRevision + 1 // another viewer sets the timing
				return decode(ctx, req)
			}
			f.svc.execute(context.Background(), job)
			outcome := f.jobs.finished[job.ID]
			if outcome.Status != JobFailed || outcome.Failure != FailureSubtitleChanged || len(f.jobs.applied) != 0 {
				t.Fatalf("outcome %+v applied %v", outcome, f.jobs.applied)
			}
		})
	}
}
