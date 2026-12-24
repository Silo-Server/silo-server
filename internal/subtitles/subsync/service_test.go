package subsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// runDubbed syncs a subtitle against a file of two untagged audio tracks:
// stream 0 a dub the subtitle does not follow, stream 1 the original it does.
// Reading a stream fails with its error in streamErrs. It returns the outcome
// and the streams decoded, in order. Its tests can take over a second each:
// aligning a two-hour film against a stream is the work under test.
func runDubbed(t *testing.T, f *fixture, dubDefault bool, streamErrs map[int]error) (Outcome, []int) {
	t.Helper()
	f.svc.files.(fakeFiles).file.AudioTracks = []models.AudioTrack{
		{Codec: "ac3", Layout: "stereo", Default: dubDefault},
		{Codec: "ac3", Layout: "stereo", Default: !dubDefault},
	}
	dub, original := dialogCues(77, 7200), f.svc.sampler.local
	var streams []int
	f.svc.sampler.local = func(ctx context.Context, req mediasample.Request) (mediasample.Result, error) {
		stream := req.Audio.Speech.AudioStream
		if !slices.Contains(streams, stream) {
			streams = append(streams, stream)
		}
		if err := streamErrs[stream]; err != nil {
			return mediasample.Result{}, err
		}
		if stream == 1 {
			return original(ctx, req)
		}
		w := speechFor(dub, subtitles.Timing{Scale: 1}, []float64{req.Window.StartSeconds}, req.Window.DurationSeconds, uint64(req.Window.StartSeconds)+1)[0]
		return mediasample.Result{Speech: &w}, nil
	}
	job, _, err := f.jobs.Create(context.Background(), f.svc.rows.(*fakeSubtitles).sub, TriggerManual, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.execute(context.Background(), job)
	return f.jobs.finished[job.ID], streams
}

// A subtitle that does not follow the planned stream syncs against the file's
// other stream; one that does costs no second decode.
func TestExecuteTriesOtherStreamsOnlyWhenThePlannedOneMisses(t *testing.T) {
	truth := subtitles.Timing{Scale: 1, OffsetMS: 2400}
	for _, tc := range []struct {
		name       string
		dubDefault bool
		streams    []int
	}{
		{"default is a dub", true, []int{0, 1}},
		{"default is the original", false, []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, truth, settingsMap{SettingExecution: ExecutionLocal}, "stereo")
			outcome, streams := runDubbed(t, f, tc.dubDefault, nil)
			if outcome.Status != string(StatusSynced) || !slices.Equal(streams, tc.streams) {
				t.Fatalf("outcome %+v from streams %v, want synced from %v", outcome, streams, tc.streams)
			}
			assertTiming(t, f.jobs.applied[1], truth, 7200)
		})
	}
}

// A fallback stream that could not be read fails the job, which would
// otherwise end no_match on audio nobody heard. One the file itself can't
// decode is skipped, and no_match stands.
func TestExecuteFailsWhenAFallbackStreamWasNotHeard(t *testing.T) {
	for _, tc := range []struct {
		name            string
		err             error
		status, failure string
	}{
		{"storage error", errors.New("load speech artifact: connection refused"), JobFailed, FailureError},
		{"undecodable track", errUndecodable, string(StatusNoMatch), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, subtitles.Timing{Scale: 1, OffsetMS: 2400}, settingsMap{SettingExecution: ExecutionLocal}, "stereo")
			outcome, _ := runDubbed(t, f, true, map[int]error{1: tc.err})
			if outcome.Status != tc.status || outcome.Failure != tc.failure || len(f.jobs.applied) != 0 {
				t.Fatalf("outcome %+v applied %v, want status %s failure %q", outcome, f.jobs.applied, tc.status, tc.failure)
			}
		})
	}
}

// errUndecodable is ffmpeg failing on a track whose data is corrupt, a cause
// the file itself has.
var errUndecodable = &mediasample.Error{Reason: mediasample.ReasonExit, Attempts: []mediasample.AttemptError{{
	Reason: mediasample.ReasonExit, Err: errors.New("exit status 69"), StderrTail: "Error submitting packet to decoder: Invalid data found when processing input"}}}

// A planned stream the file itself can't decode hands over to the other
// stream, and the job ends no_audio only when neither can be read. A planned
// stream nobody could decode now fails the job at once.
func TestExecuteWhenThePlannedStreamCannotBeRead(t *testing.T) {
	truth := subtitles.Timing{Scale: 1, OffsetMS: 2400}
	timeout := &mediasample.Error{Reason: mediasample.ReasonTimeout, Attempts: []mediasample.AttemptError{{
		Reason: mediasample.ReasonTimeout, Err: errors.New("timed out")}}}
	for _, tc := range []struct {
		name            string
		dubDefault      bool
		errs            map[int]error
		status, failure string
		streams         []int
	}{
		{"other stream matches", true, map[int]error{0: errUndecodable}, string(StatusSynced), "", []int{0, 1}},
		{"other stream does not match", false, map[int]error{1: errUndecodable}, string(StatusNoMatch), "", []int{1, 0}},
		{"no stream decodes", true, map[int]error{0: errUndecodable, 1: errUndecodable}, JobFailed, FailureNoAudio, []int{0, 1}},
		{"other stream unavailable", true, map[int]error{0: errUndecodable, 1: timeout}, JobFailed, FailureUnavailable, []int{0, 1}},
		{"planned stream unavailable", true, map[int]error{0: timeout}, JobFailed, FailureUnavailable, []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, truth, settingsMap{SettingExecution: ExecutionLocal}, "stereo")
			outcome, streams := runDubbed(t, f, tc.dubDefault, tc.errs)
			if outcome.Status != tc.status || outcome.Failure != tc.failure || !slices.Equal(streams, tc.streams) {
				t.Fatalf("outcome %+v from streams %v, want status %s failure %q from %v", outcome, streams, tc.status, tc.failure, tc.streams)
			}
			if tc.status == string(StatusSynced) {
				assertTiming(t, f.jobs.applied[1], truth, 7200)
			} else if len(f.jobs.applied) != 0 {
				t.Fatalf("applied %v", f.jobs.applied)
			}
		})
	}
}

// The planned English track is a commentary and the original sits behind
// dubs: the default track comes first, then the other main tracks, and neither
// audio description nor an undecodable track takes one of the three tries.
func TestFallbackAudioStreamsTryTheMainTracksFirst(t *testing.T) {
	tracks := []models.AudioTrack{
		{Codec: "aac", Language: "eng", Title: "Commentary by the director"},
		{Codec: "aac", Language: "ita"},
		{Codec: "unknown", Language: "deu"},
		{Codec: "aac", Language: "eng", Title: "Audio Description"},
		{Codec: "aac", Language: "spa"},
		{Codec: "aac", Language: "fra", Default: true},
		{Codec: "aac", Language: "jpn"},
	}
	planned := audioStreamFor(tracks, "en")
	if got, want := fallbackAudioStreams(tracks, "en", planned), []int{5, 1, 4}; planned != 0 || !slices.Equal(got, want) {
		t.Fatalf("planned %d, fallback streams %v; want 0 then %v", planned, got, want)
	}
}
