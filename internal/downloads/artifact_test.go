package downloads

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func TestParamsHashStableAndDistinct(t *testing.T) {
	params := paramsHashParams{
		format: "transcode", container: "mp4", codecVideo: "h264", codecAudio: "aac", resolution: "1080p",
		audioTrackIndex: -1, targetBitrateKbps: 10000, policy: tonemap.PolicyNone,
	}
	base := paramsHashWithToneMapRevision(params)
	if again := paramsHashWithToneMapRevision(params); again != base {
		t.Fatalf("params hash not stable: %q != %q", base, again)
	}
	for name, change := range map[string]func(*paramsHashParams){
		"format":           func(p *paramsHashParams) { p.format = "remux" },
		"video codec":      func(p *paramsHashParams) { p.codecVideo = "hevc" },
		"resolution":       func(p *paramsHashParams) { p.resolution = "720p" },
		"audio track":      func(p *paramsHashParams) { p.audioTrackIndex = 1 },
		"bitrate":          func(p *paramsHashParams) { p.targetBitrateKbps = 5000 },
		"subtitle burn-in": func(p *paramsHashParams) { p.subtitleBurnIn = true },
	} {
		other := params
		change(&other)
		if paramsHashWithToneMapRevision(other) == base {
			t.Fatalf("%s did not change the artifact hash", name)
		}
	}
}

// TestParamsHashIncludesFrozenToneMapRecipe verifies recipe changes produce distinct artifacts.
func TestParamsHashIncludesFrozenToneMapRecipe(t *testing.T) {
	hashWithRevision := func(policy tonemap.Policy, mode tonemap.Mode, sourceKind tonemap.SourceKind, recipeVersion string, preflightRequired bool, sourceRevision tonemap.SourceRevision) string {
		return paramsHashWithToneMapRevision(paramsHashParams{
			format: "transcode", container: "mp4", codecVideo: "h264", codecAudio: "aac", resolution: "1080p",
			audioTrackIndex: -1, targetBitrateKbps: 10000,
			policy: policy, mode: mode, sourceKind: sourceKind, recipeVersion: recipeVersion,
			preflightRequired: preflightRequired, sourceRevision: sourceRevision,
		})
	}
	base := hashWithRevision(tonemap.PolicyNone, "", "", "", false, tonemap.SourceRevision{})
	toneMapped := hashWithRevision(tonemap.PolicyHardwareThenSoftware, tonemap.ModeHardware, tonemap.SourcePQ, playback.TransformationHDRToSDRToneMapRecipeVersionV3, false, tonemap.SourceRevision{})
	for name, other := range map[string]string{
		"non-tone-mapped": base,
		"source kind":     hashWithRevision(tonemap.PolicyHardwareThenSoftware, tonemap.ModeHardware, tonemap.SourceHLG, playback.TransformationHDRToSDRToneMapRecipeVersionV3, false, tonemap.SourceRevision{}),
		"recipe version":  hashWithRevision(tonemap.PolicyHardwareThenSoftware, tonemap.ModeHardware, tonemap.SourcePQ, "2", false, tonemap.SourceRevision{}),
		"execution mode":  hashWithRevision(tonemap.PolicyHardwareThenSoftware, tonemap.ModeSoftware, tonemap.SourcePQ, playback.TransformationHDRToSDRToneMapRecipeVersionV3, false, tonemap.SourceRevision{}),
	} {
		if other == toneMapped {
			t.Fatalf("%s did not affect tone-map artifact hash", name)
		}
	}
	revision := tonemap.SourceRevision{MediaFileID: 1, FileSize: 10, FileModifiedUnixNano: 100, StreamSignature: "stream"}
	for name, other := range map[string]string{
		"policy only":          hashWithRevision(tonemap.PolicySoftwareOnly, "", "", "", false, tonemap.SourceRevision{}),
		"preflight only":       hashWithRevision(tonemap.PolicyNone, "", "", "", true, tonemap.SourceRevision{}),
		"source revision only": hashWithRevision(tonemap.PolicyNone, "", "", "", false, revision),
	} {
		if other == base {
			t.Fatalf("%s did not enter the tone-map artifact hash", name)
		}
	}
	revisionHash := hashWithRevision(tonemap.PolicyHardwareThenSoftware, tonemap.ModeHardware, tonemap.SourcePQ, playback.TransformationHDRToSDRToneMapRecipeVersionV3, true, revision)
	for name, other := range map[string]string{
		"preflight":       hashWithRevision(tonemap.PolicyHardwareThenSoftware, tonemap.ModeHardware, tonemap.SourcePQ, playback.TransformationHDRToSDRToneMapRecipeVersionV3, false, revision),
		"source revision": hashWithRevision(tonemap.PolicyHardwareThenSoftware, tonemap.ModeHardware, tonemap.SourcePQ, playback.TransformationHDRToSDRToneMapRecipeVersionV3, true, tonemap.SourceRevision{MediaFileID: 1, FileSize: 11, FileModifiedUnixNano: 100, StreamSignature: "stream"}),
	} {
		if other == revisionHash {
			t.Fatalf("%s did not affect tone-map artifact hash", name)
		}
	}
}

func TestValidateArtifactToneMapRevisionRejectsCatalogProbeDrift(t *testing.T) {
	file := hdrDownloadTestFile()
	revision := tonemap.RevisionForFile(file)
	artifact := &Artifact{ToneMapMode: tonemap.ModeSoftware, ToneMapSourceKind: tonemap.SourcePQ, ToneMapSourceRevision: revision.Encode()}
	if err := validateArtifactToneMapRevision(file, artifact); err != nil {
		t.Fatalf("validateArtifactToneMapRevision(original) error = %v", err)
	}

	for _, tt := range []struct {
		name    string
		mutate  func(*models.VideoTrack)
		wantErr bool
	}{
		{name: "reprobed stream", mutate: func(track *models.VideoTrack) { track.BitDepth++ }, wantErr: true},
		// The HDR10+ backfill records the first frame's range without a new
		// probe. A range that changes the source kind voids the frozen recipe;
		// one that confirms the tag leaves it valid.
		{name: "frame range changes the kind", mutate: func(track *models.VideoTrack) { track.FrameColorRange = "pc" }, wantErr: true},
		{name: "frame range keeps the kind", mutate: func(track *models.VideoTrack) { track.FrameColorRange = "tv" }},
	} {
		changed := *file
		changed.VideoTracks = append([]models.VideoTrack(nil), file.VideoTracks...)
		tt.mutate(&changed.VideoTracks[0])
		err := validateArtifactToneMapRevision(&changed, artifact)
		if tt.wantErr && !errors.Is(err, tonemap.ErrSourceRevisionChanged) {
			t.Fatalf("%s: validateArtifactToneMapRevision() = %v, want ErrSourceRevisionChanged", tt.name, err)
		}
		if !tt.wantErr && err != nil {
			t.Fatalf("%s: validateArtifactToneMapRevision() = %v, want nil", tt.name, err)
		}
	}
}

func TestToneMapArtifactExecutionFingerprintRejectsRefreshedPathOrDuration(t *testing.T) {
	manager := &ArtifactManager{}
	file := hdrDownloadTestFile()
	file.FilePath = "/media/original.mkv"
	file.Duration = 3600
	artifact := &Artifact{
		ID: "artifact-1", CodecVideo: "h264", CodecAudio: "aac", ToneMapMode: tonemap.ModeSoftware,
		ToneMapPolicy: tonemap.PolicySoftwareOnly, ToneMapSourceKind: tonemap.SourcePQ,
		ToneMapRecipeVersion:  playback.TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: tonemap.RevisionForFile(file).Encode(),
	}
	original := manager.buildOpts(file, artifact)
	artifact.ParamsHash = downloadprepare.NewRequest(artifact.ID, original).ExecutionFingerprint()
	if !artifactExecutionFingerprintMatches(artifact, original) {
		t.Fatal("frozen execution request did not match its artifact hash")
	}
	changedPath := original
	changedPath.InputPath = "/media/replaced.mkv"
	if artifactExecutionFingerprintMatches(artifact, changedPath) {
		t.Fatal("changed input path reused the frozen artifact hash")
	}
	changedDuration := original
	changedDuration.TotalDuration++
	if artifactExecutionFingerprintMatches(artifact, changedDuration) {
		t.Fatal("changed duration reused the frozen artifact hash")
	}
}

func TestPreparedAudioBoostFreezesSelectedSourceChannelsInExecutionFingerprint(t *testing.T) {
	manager := &ArtifactManager{}
	file := &models.MediaFile{
		ID: 42, FilePath: "/media/movie.mkv", Duration: 3600,
		AudioTracks: []models.AudioTrack{{Channels: 2}, {Channels: 6}},
	}
	artifact := &Artifact{
		ID: "artifact-audio", MediaFileID: file.ID, Format: "transcode",
		Container: "mp4", CodecVideo: "h264", CodecAudio: "aac", AudioTrackIndex: 1,
	}
	artifact.ParamsHash = "legacy-parameter-hash"
	opts := manager.buildOpts(file, artifact)
	if opts.SourceAudioChannels != 6 {
		t.Fatalf("SourceAudioChannels = %d, want selected surround track", opts.SourceAudioChannels)
	}
	if artifactUsesExecutionFingerprint(artifact) {
		t.Fatal("legacy parameter hash was misclassified as a frozen execution fingerprint")
	}

	artifact.AudioRecipeVersion = playback.TransformationAudioToAACRecipeVersionV3
	artifact.ParamsHash = downloadprepare.NewRequest(artifact.ID, opts).ExecutionFingerprint()
	if !artifactUsesExecutionFingerprint(artifact) || !artifactExecutionFingerprintMatches(artifact, opts) {
		t.Fatal("source-sensitive audio recipe was not protected by its execution fingerprint")
	}
	changed := opts
	changed.SourceAudioChannels = 8
	if artifactExecutionFingerprintMatches(artifact, changed) {
		t.Fatal("changed selected source channels reused the frozen audio artifact")
	}
}

func TestPreparedTracksFreezeStreamLayoutInExecutionFingerprint(t *testing.T) {
	manager := &ArtifactManager{}
	file := &models.MediaFile{
		ID: 42, FilePath: "/media/movie.mkv", Duration: 3600, CodecAudio: "ac3",
		AudioTracks:    []models.AudioTrack{{Codec: "ac3", Channels: 6}, {Codec: "aac", Channels: 2, Language: "ja"}},
		SubtitleTracks: []models.SubtitleTrack{{Codec: "subrip", Language: "en"}},
	}
	artifact := &Artifact{
		ID: "artifact-tracks", MediaFileID: file.ID, Format: "transcode",
		Container: "mp4", CodecVideo: "h264", CodecAudio: "aac", AudioTrackIndex: -1,
		TrackRecipeVersion: playback.PreparedTracksRecipeVersion,
	}
	opts := manager.buildOpts(file, artifact)
	if opts.PreparedTracks == nil || len(opts.PreparedTracks.Audio) != 2 || len(opts.PreparedTracks.Subtitles) != 1 {
		t.Fatalf("PreparedTracks = %+v, want every audio track and the text subtitle", opts.PreparedTracks)
	}
	if opts.SourceAudioChannels != 0 {
		t.Fatalf("SourceAudioChannels = %d, want the per-track layout to own downmix facts", opts.SourceAudioChannels)
	}
	artifact.ParamsHash = downloadprepare.NewRequest(artifact.ID, opts).ExecutionFingerprint()
	if !artifactUsesExecutionFingerprint(artifact) || !artifactExecutionFingerprintMatches(artifact, opts) {
		t.Fatal("track recipe was not protected by its execution fingerprint")
	}
	// A rescan that changes the source track list must not reuse the frozen file.
	rescanned := *file
	rescanned.AudioTracks = append(rescanned.AudioTracks, models.AudioTrack{Codec: "aac", Channels: 2})
	if artifactExecutionFingerprintMatches(artifact, manager.buildOpts(&rescanned, artifact)) {
		t.Fatal("changed source tracks reused the frozen multi-track artifact")
	}

	legacy := *artifact
	legacy.TrackRecipeVersion = ""
	if opts := manager.buildOpts(file, &legacy); opts.PreparedTracks != nil {
		t.Fatalf("legacy artifact gained a multi-track layout: %+v", opts.PreparedTracks)
	}
}

// resolveToneMapRefusalCase is one TestResolveToneMapTargetRefusals case.
type resolveToneMapRefusalCase struct {
	name     string
	file     *models.MediaFile
	preparer EncodePreparer
	settings SettingsReader
	canceled bool
	wantErr  func(error) bool
	// unfrozen asserts the returned target is the one passed in.
	unfrozen bool
}

var resolveToneMapTargetRefusalsCases = func() []resolveToneMapRefusalCase {
	policyOff := staticDownloadSettings{
		config.Allow4KTranscodeSettingKey:                 "false",
		config.PlaybackTranscodeHardwareToneMapSettingKey: "false",
		config.PlaybackTranscodeSoftwareToneMapSettingKey: "false",
	}
	softwareOn := staticDownloadSettings{
		config.Allow4KTranscodeSettingKey:                 "true",
		config.PlaybackTranscodeSoftwareToneMapSettingKey: "true",
	}
	hardwarePQ := tonemap.Capability{Mode: tonemap.ModeHardware, Backend: tonemap.BackendQSV, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ}}
	softwarePQ := softwarePQToneMap()[0]
	fourK := hdrDownloadTestFile()
	fourK.VideoTracks[0].Height = 2160
	return []resolveToneMapRefusalCase{
		{name: "settings unavailable", wantErr: func(err error) bool { return errors.Is(err, ErrQualityUnavailable) }},
		{name: "policy disabled", settings: policyOff, wantErr: func(err error) bool { return errors.Is(err, ErrQualityUnavailable) }},
		{name: "4K fails closed when settings are unavailable", file: fourK, wantErr: func(err error) bool {
			return errors.Is(err, ErrQualityUnavailable) && strings.Contains(err.Error(), "settings are unavailable")
		}},
		{name: "settings read failure is a retryable capability failure", settings: failingDownloadSettings{err: context.DeadlineExceeded}, wantErr: func(err error) bool {
			return errors.Is(err, context.DeadlineExceeded) && errors.Is(err, ErrCapabilityUnavailable) && !errors.Is(err, ErrQualityUnavailable)
		}},
		// The 4K restriction applies before dynamic-range handling.
		{name: "4K SDR", file: &models.MediaFile{VideoTracks: []models.VideoTrack{{Height: 2160, VideoRange: "SDR"}}}, settings: policyOff, wantErr: func(err error) bool {
			return errors.Is(err, ErrQualityUnavailable) && strings.Contains(err.Error(), "4K transcoding is disabled")
		}},
		{name: "4K unknown dynamic range", file: &models.MediaFile{VideoTracks: []models.VideoTrack{{Height: 2160}}}, settings: policyOff, wantErr: func(err error) bool {
			return errors.Is(err, ErrQualityUnavailable) && strings.Contains(err.Error(), "4K transcoding is disabled")
		}},
		{name: "cancellation with an empty executor inventory", settings: softwareOn, canceled: true, wantErr: func(err error) bool { return errors.Is(err, context.Canceled) }},
		{
			name:     "saturated executors are capacity, not quality",
			preparer: capacityAwareToneMapPreparer{capabilities: tonemap.Capabilities{hardwarePQ, softwarePQ}, available: map[tonemap.Mode]bool{}},
			settings: staticDownloadSettings{
				config.Allow4KTranscodeSettingKey:                 "true",
				config.PlaybackTranscodeHardwareToneMapSettingKey: "true",
				config.PlaybackTranscodeSoftwareToneMapSettingKey: "true",
			},
			wantErr: func(err error) bool {
				return err != nil && errors.Is(err, ErrCapacityUnavailable) && !errors.Is(err, ErrQualityUnavailable)
			},
			unfrozen: true,
		},
		{
			name: "incompatible permitted mode remains quality unavailable",
			preparer: capacityAwareToneMapPreparer{
				capabilities: tonemap.Capabilities{softwarePQ},
				available:    map[tonemap.Mode]bool{tonemap.ModeSoftware: true},
			},
			settings: staticDownloadSettings{
				config.Allow4KTranscodeSettingKey:                 "true",
				config.PlaybackTranscodeHardwareToneMapSettingKey: "true",
				config.PlaybackTranscodeSoftwareToneMapSettingKey: "false",
			},
			wantErr: func(err error) bool { return errors.Is(err, ErrQualityUnavailable) },
		},
		{
			name: "partial inventory error remains retryable when capacity is unknown",
			preparer: capacityAwareToneMapPreparer{
				capabilities: tonemap.Capabilities{hardwarePQ},
				available:    map[tonemap.Mode]bool{},
				capacityErr:  map[tonemap.Mode]error{tonemap.ModeHardware: context.DeadlineExceeded},
			},
			settings: staticDownloadSettings{
				config.Allow4KTranscodeSettingKey:                 "true",
				config.PlaybackTranscodeHardwareToneMapSettingKey: "true",
			},
			wantErr: func(err error) bool {
				return errors.Is(err, context.DeadlineExceeded) && errors.Is(err, ErrCapabilityUnavailable) && !errors.Is(err, ErrCapacityUnavailable) && !errors.Is(err, ErrQualityUnavailable)
			},
		},
		{
			name: "transient capability error before freezing the recipe", preparer: unavailableToneMapPreparer{}, settings: softwareOn,
			wantErr: func(err error) bool { return errors.Is(err, context.DeadlineExceeded) }, unfrozen: true,
		},
	}
}()

type unavailableToneMapPreparer struct{}

func (unavailableToneMapPreparer) PrepareFile(context.Context, string, playback.TranscodeOpts, string) (PreparedArtifact, error) {
	return PreparedArtifact{}, nil
}

func (unavailableToneMapPreparer) ToneMapCapabilities(context.Context) (tonemap.Capabilities, error) {
	return nil, context.DeadlineExceeded
}

func (unavailableToneMapPreparer) LocalFallbackAllowed(context.Context) bool { return false }

type capacityAwareToneMapPreparer struct {
	capabilities tonemap.Capabilities
	available    map[tonemap.Mode]bool
	capacityErr  map[tonemap.Mode]error
}

func (p capacityAwareToneMapPreparer) PrepareFile(context.Context, string, playback.TranscodeOpts, string) (PreparedArtifact, error) {
	return PreparedArtifact{}, nil
}

func (p capacityAwareToneMapPreparer) ToneMapCapabilities(context.Context) (tonemap.Capabilities, error) {
	return p.capabilities, nil
}

func (p capacityAwareToneMapPreparer) LocalFallbackAllowed(context.Context) bool { return false }

func (p capacityAwareToneMapPreparer) ToneMapModeAvailable(_ context.Context, mode tonemap.Mode, _ tonemap.SourceKind) (bool, error) {
	return p.available[mode], p.capacityErr[mode]
}

func hdrDownloadTestFile() *models.MediaFile {
	return &models.MediaFile{
		HDR: true,
		VideoTracks: []models.VideoTrack{{
			Codec: "hevc", Height: 1080, BitDepth: 10, VideoRange: "HDR10",
			ColorRange: "tv", ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc",
		}},
	}
}

type lifecycleTestPreparer struct {
	deleted       string
	prepared      PreparedArtifact
	resolveErr    error
	resolvedNode  int
	resolvedURL   string
	resolvedGroup string
	stat          downloadprepare.Result
	statError     error
	statIDs       []string
	statStarted   atomic.Int32
	statWait      bool
	deleteErr     error
	deleteStarted chan struct{}
	deleteWait    bool
}

func (p *lifecycleTestPreparer) PrepareFile(context.Context, string, playback.TranscodeOpts, string) (PreparedArtifact, error) {
	return p.prepared, nil
}
func (p *lifecycleTestPreparer) ResolveArtifact(_ context.Context, artifact *Artifact) error {
	if p.resolvedNode != 0 {
		artifact.OriginNodeID = p.resolvedNode
	}
	if p.resolvedURL != "" {
		artifact.OriginNodeURL = p.resolvedURL
		artifact.OriginNodeGroup = p.resolvedGroup
	}
	return p.resolveErr
}
func (p *lifecycleTestPreparer) StatArtifact(ctx context.Context, artifact *Artifact) (downloadprepare.Result, error) {
	if p.statWait {
		p.statStarted.Add(1)
		select {
		case <-ctx.Done():
			return downloadprepare.Result{}, ctx.Err()
		case <-time.After(2 * time.Second):
			return downloadprepare.Result{}, context.DeadlineExceeded
		}
	}
	p.statIDs = append(p.statIDs, artifact.ID)
	return p.stat, p.statError
}
func (p *lifecycleTestPreparer) DeleteArtifact(ctx context.Context, artifact *Artifact) error {
	p.deleted = artifact.OriginArtifactID
	if p.deleteStarted != nil {
		close(p.deleteStarted)
	}
	if p.deleteWait {
		<-ctx.Done()
		return ctx.Err()
	}
	return p.deleteErr
}

type fakeUserRepo struct{ user *models.User }

func (f fakeUserRepo) GetByID(context.Context, int) (*models.User, error) { return f.user, nil }

func ptrBool(value bool) *bool { return &value }

// poolHarness feeds drainPool a fixed queue and holds every job until the
// test releases it, so the test can count how many run at once.
type poolHarness struct {
	limit   atomic.Int64
	mu      sync.Mutex
	queue   []*Artifact
	running map[string]chan struct{}
	started int
	// claimErr, when set, fails the next claim once.
	claimErr error
	// expired, when set, makes every running job claimable again, as a
	// running row is once its lease lapses.
	expired bool
}

func newPoolHarness(jobs, limit int) *poolHarness {
	h := &poolHarness{running: map[string]chan struct{}{}}
	h.limit.Store(int64(limit))
	for i := range jobs {
		h.queue = append(h.queue, &Artifact{ID: fmt.Sprintf("job-%d", i)})
	}
	return h
}

func (h *poolHarness) claim(_ context.Context, running []string) (*Artifact, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.claimErr; err != nil {
		h.claimErr = nil
		return nil, err
	}
	if h.expired {
		for id := range h.running {
			if !slices.Contains(running, id) {
				return &Artifact{ID: id}, nil
			}
		}
	}
	if len(h.queue) == 0 {
		return nil, ErrNoArtifactJob
	}
	a := h.queue[0]
	h.queue = h.queue[1:]
	return a, nil
}

func (h *poolHarness) run(ctx context.Context, a *Artifact) {
	release := make(chan struct{})
	h.mu.Lock()
	h.running[a.ID] = release
	h.started++
	h.mu.Unlock()
	// The test context ends when a failed assertion returns early, so held
	// jobs exit and the failure is reported instead of a synctest deadlock.
	select {
	case <-release:
	case <-ctx.Done():
	}
	h.mu.Lock()
	delete(h.running, a.ID)
	h.mu.Unlock()
}

func (h *poolHarness) enqueue(id string) {
	h.mu.Lock()
	h.queue = append(h.queue, &Artifact{ID: id})
	h.mu.Unlock()
}

func (h *poolHarness) counts() (running, started int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.running), h.started
}

func (h *poolHarness) finishOne() {
	h.mu.Lock()
	for _, release := range h.running {
		close(release)
		break
	}
	h.mu.Unlock()
}

// settle lets the pool's recheck timer fire and every goroutine block again.
func settle() {
	time.Sleep(3 * prepareLimitRecheck) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
	synctest.Wait()
}

func (h *poolHarness) start(t *testing.T) chan error {
	return h.startWithMaintenance(t, 0, nil)
}

func (h *poolHarness) startWithMaintenance(t *testing.T, interval time.Duration, maintain func(context.Context)) chan error {
	done := make(chan error, 1)
	go func() {
		done <- drainPool(t.Context(), func() int { return int(h.limit.Load()) }, prepareLimitRecheck, h.claim, h.run, interval, maintain)
	}()
	synctest.Wait()
	return done
}

func TestDrainPoolAppliesRaisedLimitToRunningQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPoolHarness(6, 1)
		done := h.start(t)
		if running, _ := h.counts(); running != 1 {
			t.Fatalf("running = %d at limit 1, want 1", running)
		}

		h.limit.Store(4)
		settle()
		if running, _ := h.counts(); running != 4 {
			t.Fatalf("running = %d after raising the limit to 4, want 4", running)
		}

		for range 6 {
			h.finishOne()
			settle()
		}
		if err := <-done; err != nil {
			t.Fatalf("drainPool: %v", err)
		}
	})
}

// A job queued after the queue ran empty, while an earlier job still encodes,
// takes a free slot at once instead of waiting for that encode to finish.
func TestDrainPoolClaimsJobQueuedWhileOthersRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPoolHarness(1, 2)
		done := h.start(t)
		if running, _ := h.counts(); running != 1 {
			t.Fatalf("running = %d with one queued job, want 1", running)
		}

		h.enqueue("late")
		settle()
		if running, started := h.counts(); running != 2 || started != 2 {
			t.Fatalf("after queuing a job beside a running one: running = %d, started = %d; want 2, 2", running, started)
		}

		for range 2 {
			h.finishOne()
			settle()
		}
		if err := <-done; err != nil {
			t.Fatalf("drainPool: %v", err)
		}
	})
}

// A failed claim while a job runs, such as a database blip, doesn't stop the
// pool claiming: a job queued after it still starts beside the running one.
func TestDrainPoolRetriesFailedClaimWhileJobsRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPoolHarness(1, 2)
		done := h.start(t)
		h.mu.Lock()
		h.claimErr = errors.New("connection reset")
		h.mu.Unlock()
		settle()

		h.enqueue("late")
		settle()
		if running, started := h.counts(); running != 2 || started != 2 {
			t.Fatalf("after a failed claim: running = %d, started = %d; want 2, 2", running, started)
		}

		for range 2 {
			h.finishOne()
			settle()
		}
		if err := <-done; err != nil {
			t.Fatalf("drainPool: %v", err)
		}
	})
}

// A running job whose lease lapsed, as when its heartbeat failed through a
// database outage, is claimable again. The pool must not claim and start it a
// second time, which would encode the same output path twice.
func TestDrainPoolDoesNotReclaimItsRunningJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPoolHarness(1, 2)
		done := h.start(t)
		h.mu.Lock()
		h.expired = true
		h.mu.Unlock()
		settle()
		if running, started := h.counts(); running != 1 || started != 1 {
			t.Fatalf("after its lease lapsed: running = %d, started = %d; want 1, 1", running, started)
		}

		h.finishOne()
		settle()
		if err := <-done; err != nil {
			t.Fatalf("drainPool: %v", err)
		}
	})
}

// Shutdown while the queue is empty and a job still runs ends the pool and
// its worker; synctest fails the test if either goroutine is left behind.
func TestDrainPoolStopsOnCancelWhileJobsRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPoolHarness(1, 2)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- drainPool(ctx, func() int { return int(h.limit.Load()) }, prepareLimitRecheck, h.claim, h.run, 0, nil)
		}()
		settle()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("drainPool after cancel = %v, want context.Canceled", err)
		}
		if running, _ := h.counts(); running != 0 {
			t.Fatalf("running = %d after drainPool returned, want 0", running)
		}
	})
}

func TestDrainPoolStartsNothingAboveLoweredLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPoolHarness(6, 3)
		done := h.start(t)
		if running, _ := h.counts(); running != 3 {
			t.Fatalf("running = %d at limit 3, want 3", running)
		}

		h.limit.Store(1)
		settle()
		// Two of the three running jobs finish: the pool is still at the new
		// limit, so nothing new may start.
		for range 2 {
			h.finishOne()
			settle()
		}
		if running, started := h.counts(); running != 1 || started != 3 {
			t.Fatalf("after lowering to 1 and two finishing: running = %d, started = %d; want 1, 3", running, started)
		}

		// The last old job finishes: one new job takes its place.
		h.finishOne()
		settle()
		if running, started := h.counts(); running != 1 || started != 4 {
			t.Fatalf("after the pool fell below the limit: running = %d, started = %d; want 1, 4", running, started)
		}

		for range 3 {
			h.finishOne()
			settle()
		}
		if err := <-done; err != nil {
			t.Fatalf("drainPool: %v", err)
		}
	})
}

// Maintenance runs on schedule while encodes occupy the pool (both saturated
// and with an empty queue), never overlaps itself when a maintenance sweep runs
// longer than its interval, and does not take an encode slot.
func TestDrainPoolRunsMaintenanceWhileBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPoolHarness(2, 1)
		var (
			mu        sync.Mutex
			started   int
			inFlight  int
			maxFlight int
			holdCh    chan struct{}
		)
		maintain := func(ctx context.Context) {
			mu.Lock()
			started++
			inFlight++
			if inFlight > maxFlight {
				maxFlight = inFlight
			}
			hold := holdCh
			mu.Unlock()
			if hold != nil {
				select {
				case <-hold:
				case <-ctx.Done():
				}
			}
			mu.Lock()
			inFlight--
			mu.Unlock()
		}

		done := h.startWithMaintenance(t, defaultBusyMaintenanceInterval, maintain)
		// Saturated pool (count == limit): nothing runs before the interval,
		// then maintenance fires once the interval elapses.
		time.Sleep(defaultBusyMaintenanceInterval - prepareLimitRecheck) //nolint:forbidigo // synctest fake clock
		synctest.Wait()
		mu.Lock()
		beforeDue := started
		mu.Unlock()
		if beforeDue != 0 {
			t.Fatalf("maintenance runs before interval = %d, want 0", beforeDue)
		}

		// Hold the first maintenance sweep longer than the interval to verify
		// overlapping sweeps are suppressed.
		hold := make(chan struct{})
		mu.Lock()
		holdCh = hold
		mu.Unlock()
		time.Sleep(2 * defaultBusyMaintenanceInterval) //nolint:forbidigo // synctest fake clock
		synctest.Wait()
		mu.Lock()
		whileHeld, peak := started, maxFlight
		mu.Unlock()
		if whileHeld != 1 || peak != 1 {
			t.Fatalf("while first maintenance held: started = %d, peak concurrent = %d; want 1, 1", whileHeld, peak)
		}
		// Release the first sweep; the next sweep schedules interval after end.
		mu.Lock()
		holdCh = nil
		mu.Unlock()
		close(hold)
		synctest.Wait()

		// Drain to one running job with a free slot and an empty queue: the
		// second maintenance sweep still runs on schedule while that job runs.
		h.finishOne()
		settle()
		h.limit.Store(2)
		settle()
		time.Sleep(defaultBusyMaintenanceInterval + prepareLimitRecheck) //nolint:forbidigo // synctest fake clock
		synctest.Wait()
		mu.Lock()
		afterPartial := started
		mu.Unlock()
		if afterPartial != 2 {
			t.Fatalf("maintenance runs after partial-pool wait = %d, want 2", afterPartial)
		}

		h.finishOne()
		settle()
		if err := <-done; err != nil {
			t.Fatalf("drainPool: %v", err)
		}
	})
}

// When the last running encode ends while maintenance is still in flight, the
// pool waits for maintenance and claims any job it requeued before returning.
func TestDrainPoolClaimsJobRequeuedByInFlightMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPoolHarness(1, 2)
		maintStarted := make(chan struct{}, 1)
		releaseMaint := make(chan struct{})
		maintain := func(ctx context.Context) {
			maintStarted <- struct{}{}
			select {
			case <-releaseMaint:
			case <-ctx.Done():
				return
			}
			h.enqueue("requeued-by-maintenance")
		}

		done := h.startWithMaintenance(t, defaultBusyMaintenanceInterval, maintain)
		time.Sleep(defaultBusyMaintenanceInterval + prepareLimitRecheck) //nolint:forbidigo // synctest fake clock
		synctest.Wait()
		select {
		case <-maintStarted:
		default:
			t.Fatal("maintenance did not start while job was running")
		}

		// End the initial encode while maintenance is still blocked.
		h.finishOne()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("drainPool returned %v while maintenance was still running", err)
		default:
		}

		// Finish maintenance (which requeues a job): the pool must claim it.
		close(releaseMaint)
		synctest.Wait()
		if running, started := h.counts(); running != 1 || started != 2 {
			t.Fatalf("after in-flight maintenance requeued a job: running = %d, started = %d; want 1, 2", running, started)
		}

		h.finishOne()
		settle()
		if err := <-done; err != nil {
			t.Fatalf("drainPool: %v", err)
		}
	})
}

// Shutdown while a maintenance pass is running ends both the pool and the
// maintenance goroutine; synctest fails the test if any goroutine leaks.
func TestDrainPoolStopsOnCancelWhileMaintenanceRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPoolHarness(1, 2)
		ctx, cancel := context.WithCancel(t.Context())
		maintStarted := make(chan struct{}, 1)
		done := make(chan error, 1)
		go func() {
			done <- drainPool(ctx, func() int { return int(h.limit.Load()) }, prepareLimitRecheck, h.claim, h.run,
				defaultBusyMaintenanceInterval, func(mctx context.Context) {
					maintStarted <- struct{}{}
					<-mctx.Done()
				})
		}()
		time.Sleep(defaultBusyMaintenanceInterval + prepareLimitRecheck) //nolint:forbidigo // synctest fake clock
		synctest.Wait()
		select {
		case <-maintStarted:
		default:
			t.Fatal("maintenance did not start")
		}

		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("drainPool after cancel = %v, want context.Canceled", err)
		}
	})
}
