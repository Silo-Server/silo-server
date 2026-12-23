package downloads

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/workmetrics"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/downloadstorage"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

const (
	artifactLease       = 2 * time.Minute
	artifactHeartbeat   = 40 * time.Second
	artifactMaxAttempts = 3
	toneMapPlanTimeout  = 5 * time.Second
	// Used only when remote nodes are the sole eligible executor. In that case
	// degrading around a cold probe would falsely reject the first request.
	remoteOnlyToneMapPlanTimeout = 5 * time.Minute
)

// PreparedArtifact describes either a local prepared file or an opaque artifact
// retained by a transcode node.
type PreparedArtifact struct {
	OutputPath       string
	OriginNodeID     int
	OriginNodeURL    string
	OriginNodeGroup  string
	OriginArtifactID string
	FileSize         int64
}

func (a PreparedArtifact) Remote() bool {
	return a.OriginNodeID > 0 && a.OriginNodeURL != "" && a.OriginArtifactID != ""
}

// EncodePreparer produces a single finalized artifact. The default
// implementation calls playback.PrepareFile and returns a local path; pooled
// implementations may return an opaque remote locator instead.
type EncodePreparer interface {
	PrepareFile(ctx context.Context, artifactID string, opts playback.TranscodeOpts, outputPath string) (PreparedArtifact, error)
}

type playbackPreparer struct{}

// PrepareFile produces one finalized local download artifact.
func (playbackPreparer) PrepareFile(ctx context.Context, _ string, opts playback.TranscodeOpts, outputPath string) (PreparedArtifact, error) {
	observer := prepareObserverFrom(ctx)
	observer.prepareWorker(nil, "")
	opts.PrepareProgressSink = observer
	var err error
	opts, err = playback.ResolveToneMapExecutor(ctx, opts)
	if err != nil {
		return PreparedArtifact{}, err
	}
	if err := playback.PrepareFile(ctx, opts, outputPath); err != nil {
		return PreparedArtifact{}, err
	}
	stat, err := os.Stat(outputPath)
	if err != nil {
		return PreparedArtifact{}, fmt.Errorf("stat prepared artifact: %w", err)
	}
	return PreparedArtifact{OutputPath: outputPath, FileSize: stat.Size()}, nil
}

// NewPlaybackPreparer returns the production EncodePreparer (ffmpeg-backed).
func NewPlaybackPreparer() EncodePreparer { return playbackPreparer{} }

// remoteArtifactLifecycle is implemented by the pooled preparer so recovery
// and quota cleanup can manage node-local artifacts without filesystem access.
type remoteArtifactLifecycle interface {
	ResolveArtifact(ctx context.Context, artifact *Artifact) error
	StatArtifact(ctx context.Context, artifact *Artifact) (downloadprepare.Result, error)
	DeleteArtifact(ctx context.Context, artifact *Artifact) error
}

// ArtifactNotifier publishes an event when a linked download changes state.
type ArtifactNotifier func(ctx context.Context, d *Download)

// ArtifactManager owns the durable encode queue: it ensures/deduplicates encode
// jobs, drains them through a bounded worker pool with leased heartbeats, and
// recovers stranded jobs on startup.
type ArtifactManager struct {
	repo      *ArtifactRepository
	downloads *Repository
	fileRepo  FileResolver
	preparer  EncodePreparer
	owner     string
	liveCfg   func() *config.Config
	// nodeKeys signs requests to transcode nodes; see SetNodeKeys.
	nodeKeys             nodeauth.Keyring
	settings             SettingsReader
	notify               ArtifactNotifier
	remoteRecoveryBudget time.Duration
	remoteCleanupBudget  time.Duration

	mu             sync.Mutex
	kick           func()
	prepNotify     PreparationNotifier
	ffmpegLogs     playback.FFmpegLogSink
	lastDiskSweep  time.Time
	lastStaleSweep time.Time
	// Storage maintenance state (see storage_maintenance.go).
	storageNodes  StorageNodes
	storageNotify func(context.Context)
	serverProber  *downloadstorage.Prober
	// serverDir guards calls on the server's directory, listings and removals,
	// one at a time and time-limited, so a hung mount cannot stall maintenance.
	serverDir downloadstorage.DirGuard
	// readyFiles guards the ready-file check of that directory the same way,
	// apart from serverDir so that a check never makes a removal fail as busy.
	readyFiles         downloadstorage.DirGuard
	lastStorageSweep   time.Time
	lastReconcile      time.Time
	lastServerSampleAt time.Time
	// storageFull marks nodes over their budget or the disk ceiling with
	// nothing left to free; refreshStorageFull replaces it on every pass.
	storageFull map[int]bool
	// localAttempts cancels the attempts this replica runs, by artifact id.
	localAttempts map[string]*localAttempt
}

// toneMapCapabilityProvider exposes the pooled executor inventory and local
// fallback policy needed before an artifact recipe can be frozen.
type toneMapCapabilityProvider interface {
	ToneMapCapabilities(context.Context) (tonemap.ProbeResult, error)
	LocalFallbackAllowed(context.Context) bool
}

// toneMapCapacityProvider optionally narrows pooled capability inventory to
// executors with reservable capacity before an artifact recipe is frozen.
type toneMapCapacityProvider interface {
	ToneMapModeAvailable(context.Context, tonemap.Mode, tonemap.SourceKind) (bool, error)
}

type toneMapCapabilityTimeoutProvider interface {
	ToneMapCapabilityTimeout() time.Duration
}

func toneMapPlanningTimeout(provider toneMapCapabilityProvider, localFallbackAllowed bool) time.Duration {
	if localFallbackAllowed {
		return toneMapPlanTimeout
	}
	if budgeted, ok := provider.(toneMapCapabilityTimeoutProvider); ok {
		if timeout := budgeted.ToneMapCapabilityTimeout(); timeout > 0 {
			return timeout
		}
	}
	return remoteOnlyToneMapPlanTimeout
}

// maintenanceInterval spaces the disk-presence and stale-row sweeps: both are
// O(cache size) (stats / extra queries) and their failure modes self-heal, so
// running them on every 30s task tick is steady-state waste that grows with
// the artifact cache. The first run after startup always executes.
const maintenanceInterval = time.Hour

// maintenanceDue reports whether the sweep guarded by last is due, advancing
// the stamp when it is.
func (m *ArtifactManager) maintenanceDue(last *time.Time) bool {
	return m.maintenanceDueEvery(last, maintenanceInterval)
}

// NewArtifactManager constructs an ArtifactManager. liveCfg reads the current
// config (artifact dir, worker-pool size, byte budget, ffmpeg/hwaccel); owner is
// this node's id for lease ownership; notify (optional) publishes ready/failed.
func NewArtifactManager(
	repo *ArtifactRepository,
	downloadRepo *Repository,
	fileRepo FileResolver,
	preparer EncodePreparer,
	owner string,
	liveCfg func() *config.Config,
	notify ArtifactNotifier,
) *ArtifactManager {
	if preparer == nil {
		preparer = playbackPreparer{}
	}
	if owner == "" {
		owner = "node"
	}
	m := &ArtifactManager{
		repo: repo, downloads: downloadRepo, fileRepo: fileRepo, preparer: preparer,
		owner: owner, liveCfg: liveCfg, notify: notify,
		serverProber: downloadstorage.NewProber(0),
		storageFull:  make(map[int]bool),
	}
	if gated, ok := preparer.(storageGatedPreparer); ok {
		gated.SetStorageGate(m.NodeStorageFull)
	}
	return m
}

// SetSettingsReader supplies live admin settings used when a prepared
// artifact recipe is first frozen. Existing queued artifacts retain their
// stored recipe when settings later change.
func (m *ArtifactManager) SetSettingsReader(settings SettingsReader) {
	if m != nil {
		m.settings = settings
		if preparer, ok := m.preparer.(interface{ SetSettingsReader(SettingsReader) }); ok {
			preparer.SetSettingsReader(settings)
		}
	}
}

// ReportRemoteArtifactMissing fences a proxy-observed 404 against the signed
// database-row and node locator, then atomically requeues the artifact and its
// linked downloads (or retires it when no download can use it). Stale tokens
// are harmless: the exact-locator transition only applies while the complete
// locator still owns the ready row.
func (m *ArtifactManager) ReportRemoteArtifactMissing(ctx context.Context, artifactID, originNodeURL, originArtifactID string) error {
	if m == nil || m.repo == nil || strings.TrimSpace(artifactID) == "" ||
		strings.TrimSpace(originNodeURL) == "" || !downloadprepare.ValidArtifactID(originArtifactID) {
		return errors.New("remote artifact locator unavailable for missing report")
	}
	artifact, err := m.repo.GetByID(ctx, artifactID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if !artifactReady(artifact) || artifact.OriginNodeURL != originNodeURL || artifact.OriginArtifactID != originArtifactID {
		return nil
	}
	_, err = m.requeueRemoteArtifactExactNow(ctx, artifact, "proxy observed remote output missing")
	return err
}

// SetKick wires a low-latency drain trigger (e.g. taskmanager RunTask) invoked
// when a new job is enqueued.
func (m *ArtifactManager) SetKick(kick func()) {
	m.mu.Lock()
	m.kick = kick
	m.mu.Unlock()
}

// Ready returns a ready artifact for serving and bumps its LRU timestamp.
// Returns ErrDownloadNotActive when the artifact is not yet ready.
func (m *ArtifactManager) Ready(ctx context.Context, id string) (*Artifact, error) {
	a, err := m.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if a.Status == ArtifactExpired {
		return nil, fmt.Errorf("artifact is expired: %w", errors.Join(ErrDownloadNotActive, ErrPreparedFileExpired))
	}
	if !artifactReady(a) {
		return nil, fmt.Errorf("artifact is %s: %w", a.Status, ErrDownloadNotActive)
	}
	if lifecycle, ok := m.preparer.(remoteArtifactLifecycle); ok && a.OriginArtifactID != "" {
		if err := m.resolveRemoteArtifact(ctx, lifecycle, a); err != nil {
			if !errors.Is(err, ErrArtifactOriginRemoved) {
				return nil, err
			}
			if m.requeueRemoteArtifact(ctx, a, "origin node removed") == artifactRequeued {
				return nil, fmt.Errorf("artifact origin was removed and preparation was requeued: %w", ErrDownloadNotActive)
			}
			return nil, fmt.Errorf("artifact origin was removed: %w", errors.Join(ErrDownloadNotActive, err))
		}
	}
	// Touching only a still-ready row fences serving against expiry: once the
	// touch commits, expiry skips a file used this recently, and if expiry
	// committed first, the old locator is not handed out.
	touched, err := m.repo.TouchReady(ctx, id)
	if err != nil {
		return nil, err
	}
	if !touched {
		if current, err := m.repo.GetByID(ctx, id); err == nil && current.Status == ArtifactExpired {
			return nil, fmt.Errorf("artifact expired while being served: %w", errors.Join(ErrDownloadNotActive, ErrPreparedFileExpired))
		}
		return nil, fmt.Errorf("artifact changed while being served: %w", ErrDownloadNotActive)
	}
	return a, nil
}

func (m *ArtifactManager) downloadConfig() config.DownloadConfig {
	if m.liveCfg != nil {
		if c := m.liveCfg(); c != nil {
			return c.Download
		}
	}
	return config.DownloadConfig{}
}

// artifactDir resolves the effective output directory for prepared artifacts,
// defaulting under the transcode dir when download.artifact_dir is unset so
// encodes never write relative to the process working directory.
func (m *ArtifactManager) artifactDir() string {
	var artifactDir, transcodeDir string
	if m.liveCfg != nil {
		if c := m.liveCfg(); c != nil {
			artifactDir = c.Download.ArtifactDir
			transcodeDir = c.Playback.TranscodeDir
		}
	}
	return config.EffectiveDownloadArtifactDir(artifactDir, transcodeDir)
}

// Ensure deduplicates and (when new) enqueues an encode job for file in the
// given format, returning the current artifact row. The deterministic
// output_path keeps a reclaimed job idempotent.
func (m *ArtifactManager) Ensure(ctx context.Context, file *models.MediaFile, format string, target playback.PrepareTarget) (*Artifact, error) {
	var err error
	target, err = m.resolveToneMapTarget(ctx, file, target)
	if err != nil {
		return nil, err
	}
	return m.ensureResolved(ctx, file, format, target)
}

// ensureResolved persists a target whose executor policy and capability recipe
// were already frozen. Keeping discovery separate lets quota-serialized callers
// avoid holding a database lock across remote probes.
func (m *ArtifactManager) ensureResolved(ctx context.Context, file *models.MediaFile, format string, target playback.PrepareTarget) (*Artifact, error) {
	a, err := m.newArtifact(file, format, target)
	if err != nil {
		return nil, err
	}
	row, created, err := m.repo.EnsureQueued(ctx, a)
	if err != nil {
		return nil, err
	}
	if artifactReady(row) {
		// Refreshing last_used_at keeps missing-output recovery from retiring
		// the row while the caller links its download. If recovery retired or
		// requeued it after EnsureQueued read it, re-ensure so the download
		// links to a live job.
		touched, err := m.repo.TouchReady(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		if touched {
			return row, nil
		}
		if row, created, err = m.repo.EnsureQueued(ctx, a); err != nil {
			return nil, err
		}
	}
	// A terminally-failed dedup row would otherwise strand every new download
	// linked to it in 'preparing' forever (no drain is triggered for an existing
	// row). Requeue it for a fresh attempt so the new download can resolve — or
	// fail cleanly via reconciliation once the encode is exhausted again. An
	// expired row is the same recipe whose bytes were cleaned up: prepare it
	// again.
	if row.Status == ArtifactFailed || row.Status == ArtifactExpired {
		switch err := m.repo.Requeue(ctx, row.ID); {
		case errors.Is(err, ErrNotFound):
			// Another request requeued the row first, or it was swept. Link
			// to whatever it is now, or create a fresh job when it is gone;
			// requeuing again could reset a job already running or ready.
			if row, _, err = m.repo.EnsureQueued(ctx, a); err != nil {
				return nil, err
			}
		case err != nil:
			return nil, err
		default:
			row.Status = queuedArtifactStatus(row.ToneMapMode, row.AudioRecipeVersion, row.TrackRecipeVersion)
		}
		m.notifyPreparationChanged(ctx, row.ID)
		m.triggerDrain()
		return row, nil
	}
	if created {
		m.notifyPreparationChanged(ctx, row.ID)
		m.triggerDrain()
	}
	return row, nil
}

// newArtifact builds the queue row a prepared file for target would use,
// keyed so equal requests share one job.
func (m *ArtifactManager) newArtifact(file *models.MediaFile, format string, target playback.PrepareTarget) (*Artifact, error) {
	if target.ToneMapPolicy == "" {
		target.ToneMapPolicy = tonemap.PolicyNone
	}
	hash := paramsHashWithToneMapRevision(paramsHashParams{
		format: format, container: target.Container, codecVideo: target.CodecVideo, codecAudio: target.CodecAudio, resolution: target.Resolution,
		audioTrackIndex: target.AudioTrackIndex, targetBitrateKbps: target.TargetBitrateKbps,
		policy: target.ToneMapPolicy, mode: target.ToneMapMode, sourceKind: target.ToneMapSourceKind,
		recipeVersion: target.ToneMapRecipeVersion, preflightRequired: target.ToneMapPreflightRequired, sourceRevision: target.ToneMapSourceRevision,
	})
	id, err := idgen.NextID()
	if err != nil {
		return nil, err
	}
	a := &Artifact{
		ID:                         id,
		MediaFileID:                file.ID,
		Format:                     format,
		ParamsHash:                 hash,
		Container:                  target.Container,
		CodecVideo:                 target.CodecVideo,
		CodecAudio:                 target.CodecAudio,
		Resolution:                 target.Resolution,
		AudioTrackIndex:            target.AudioTrackIndex,
		TargetBitrateKbps:          target.TargetBitrateKbps,
		ToneMapPolicy:              target.ToneMapPolicy,
		ToneMapMode:                target.ToneMapMode,
		ToneMapSourceKind:          target.ToneMapSourceKind,
		ToneMapRecipeVersion:       target.ToneMapRecipeVersion,
		ToneMapPreflightRequired:   target.ToneMapPreflightRequired,
		ToneMapSourceRevision:      target.ToneMapSourceRevision.Encode(),
		ToneMapDVConfigPresent:     target.ToneMapDVConfigPresent,
		ToneMapDVBLCompatIDPresent: target.ToneMapDVBLCompatIDPresent,
		ToneMapDVBLPresent:         target.ToneMapDVBLPresent,
		ToneMapDVRPUPresent:        target.ToneMapDVRPUPresent,
		OutputPath:                 artifactOutputPath(m.artifactDir(), file.ID, format, hash, id),
		MaxAttempts:                artifactMaxAttempts,
	}
	if playback.PreparedTracksAvailable(file) {
		a.TrackRecipeVersion = playback.PreparedTracksRecipeVersion
	}
	request := downloadprepare.NewRequest(a.ID, m.buildOpts(file, a))
	if request.StereoDownmixBoostRequested() {
		a.AudioRecipeVersion = request.AudioRecipeVersion
	}
	if artifactUsesExecutionFingerprint(a) {
		a.ParamsHash = request.ExecutionFingerprint()
		a.OutputPath = artifactOutputPath(m.artifactDir(), file.ID, format, a.ParamsHash, a.ID)
	}
	return a, nil
}

// readyArtifact reports whether the prepared file for target already exists,
// without queueing a job when it does not.
func (m *ArtifactManager) readyArtifact(ctx context.Context, file *models.MediaFile, format string, target playback.PrepareTarget) bool {
	a, err := m.newArtifact(file, format, target)
	if err != nil {
		return false
	}
	row, err := m.repo.GetByKey(ctx, a.MediaFileID, a.Format, a.ParamsHash)
	return err == nil && artifactReady(row)
}

// resolveToneMapTarget freezes a safe, enabled, and currently validated
// executor recipe for HDR video artifacts; source-preserving targets pass through.
func (m *ArtifactManager) resolveToneMapTarget(ctx context.Context, file *models.MediaFile, target playback.PrepareTarget) (playback.PrepareTarget, error) {
	if strings.EqualFold(target.CodecVideo, "copy") || file == nil || file.IsAudioOnly() {
		return target, nil
	}
	metadata := tonemap.MetadataForFile(file)
	is4K := is4KDownloadSource(file)
	if !is4K && (metadata.DynamicRange == "" || metadata.DynamicRange == playback.DynamicRangeSDRV3) {
		return target, nil
	}
	if m.settings == nil {
		return target, fmt.Errorf("transcode settings are unavailable: %w", ErrQualityUnavailable)
	}
	settings, err := m.settings.GetAll(ctx)
	if err != nil {
		return target, fmt.Errorf("load tone-map settings: %w", errors.Join(ErrCapabilityUnavailable, err))
	}
	enabled := func(key string) bool { return config.AdminSettingEnabled(key, settings[key]) }
	if is4K && !enabled(config.Allow4KTranscodeSettingKey) {
		return target, fmt.Errorf("4K transcoding is disabled: %w", ErrQualityUnavailable)
	}
	if metadata.DynamicRange == "" || metadata.DynamicRange == playback.DynamicRangeSDRV3 {
		return target, nil
	}
	policy := tonemap.NewPolicy(
		enabled(config.PlaybackTranscodeHardwareToneMapSettingKey),
		enabled(config.PlaybackTranscodeSoftwareToneMapSettingKey),
	)
	if policy == tonemap.PolicyNone {
		return target, fmt.Errorf("tone mapping is disabled: %w", ErrQualityUnavailable)
	}
	resolution := tonemap.ResolveSource(metadata)
	kind := resolution.Kind
	if kind == "" {
		return target, fmt.Errorf("HDR source is not safe to tone-map: %w", ErrQualityUnavailable)
	}
	provider, pooled := m.preparer.(toneMapCapabilityProvider)
	localFallbackAllowed := !pooled || provider.LocalFallbackAllowed(ctx)
	probeCtx, cancelProbe := context.WithTimeout(ctx, toneMapPlanningTimeout(provider, localFallbackAllowed))
	defer cancelProbe()
	type capabilityResult struct {
		probe tonemap.ProbeResult
		err   error
		local bool
	}
	results := make(chan capabilityResult, 2)
	resultCount := 0
	if localFallbackAllowed {
		resultCount++
		go func() {
			local, probeErr := m.localToneMapCapabilities(probeCtx)
			results <- capabilityResult{probe: local, err: probeErr, local: true}
		}()
	}
	if pooled {
		resultCount++
		go func() {
			remote, probeErr := provider.ToneMapCapabilities(probeCtx)
			results <- capabilityResult{probe: remote, err: probeErr}
		}()
	}
	var capabilities tonemap.ProbeResult
	var localCapabilities, remoteCapabilities tonemap.Capabilities
	var capabilityErr error
	for range resultCount {
		result := <-results
		capabilities.Merge(result.probe)
		if result.local {
			localCapabilities = result.probe.Capabilities
		} else {
			remoteCapabilities = result.probe.Capabilities
		}
		capabilityErr = errors.Join(capabilityErr, result.err)
	}
	capabilityErr = errors.Join(capabilityErr, probeCtx.Err())
	var mode tonemap.Mode
	capacityProvider, capacityAware := m.preparer.(toneMapCapacityProvider)
	if capacityAware {
		for _, candidate := range []tonemap.Mode{tonemap.ModeHardware, tonemap.ModeSoftware} {
			if !policy.Allows(candidate) {
				continue
			}
			remoteAvailable, capacityErr := capacityProvider.ToneMapModeAvailable(probeCtx, candidate, kind)
			capabilityErr = errors.Join(capabilityErr, capacityErr)
			if localCapabilities.Supports(candidate, kind) || remoteAvailable {
				mode = candidate
				break
			}
		}
	} else {
		mode = capabilities.PreferredMode(policy, kind)
	}
	if mode == "" {
		if capabilities.ProbePending(policy, kind) {
			capabilityErr = errors.Join(capabilityErr, context.DeadlineExceeded)
		}
		if capabilityErr != nil {
			return target, fmt.Errorf("tone-map capability probe unavailable: %w", errors.Join(ErrCapabilityUnavailable, capabilityErr))
		}
		if capacityAware && remoteCapabilities.SupportsPolicy(policy, kind) {
			return target, fmt.Errorf("compatible tone-map executors are at capacity: %w", ErrCapacityUnavailable)
		}
		return target, fmt.Errorf("no enabled validated tone-map executor is available: %w", ErrQualityUnavailable)
	}
	target.ToneMapPolicy = policy
	target.ToneMapMode = mode
	target.ToneMapSourceKind = kind
	target.ToneMapRecipeVersion = playback.TransformationHDRToSDRToneMapRecipeVersionV3
	target.ToneMapPreflightRequired = resolution.PreflightRequired
	target.ToneMapSourceRevision = tonemap.RevisionForFile(file)
	target.ToneMapDVConfigPresent = metadata.DVConfigPresent
	target.ToneMapDVBLCompatIDPresent = metadata.DVBLCompatIDPresent
	target.ToneMapDVBLPresent = metadata.DVBLPresent
	target.ToneMapDVRPUPresent = metadata.DVRPUPresent
	return target, nil
}

func preparedTargetRequiresToneMap(file *models.MediaFile, target playback.PrepareTarget) bool {
	if strings.EqualFold(target.CodecVideo, "copy") || file == nil || file.IsAudioOnly() {
		return false
	}
	dynamicRange := tonemap.MetadataForFile(file).DynamicRange
	return dynamicRange != "" && dynamicRange != playback.DynamicRangeSDRV3
}

// localToneMapCapabilities probes the live FFmpeg and hardware configuration
// used by the API host's artifact worker.
func (m *ArtifactManager) localToneMapCapabilities(ctx context.Context) (tonemap.ProbeResult, error) {
	if m == nil || m.liveCfg == nil {
		return tonemap.ProbeResult{}, nil
	}
	cfg := m.liveCfg()
	if cfg == nil {
		return tonemap.ProbeResult{}, nil
	}
	backend := playback.ResolveHWAccelWithFFmpegContext(ctx, cfg.Playback.HWAccel, cfg.Playback.FFmpegPath, cfg.Playback.HWDevice)
	if err := ctx.Err(); err != nil {
		return tonemap.ProbeResult{}, err
	}
	return tonemap.ProbeAvailable(ctx, playback.ResolveFFmpegPath(cfg.Playback.FFmpegPath), backend, playback.ToneMapProbeDevice(cfg.Playback.HWDevice, backend))
}

// is4KDownloadSource applies the download transcode gate to either probed track
// height or the legacy file-level resolution label.
func is4KDownloadSource(file *models.MediaFile) bool {
	if file == nil {
		return false
	}
	if len(file.VideoTracks) > 0 && file.VideoTracks[0].Height >= 2160 {
		return true
	}
	resolution := strings.ToLower(strings.TrimSpace(file.Resolution))
	return strings.Contains(resolution, "2160") || strings.Contains(resolution, "4k")
}

func (m *ArtifactManager) triggerDrain() {
	m.mu.Lock()
	kick := m.kick
	m.mu.Unlock()
	if kick != nil {
		// Ensure is called on request goroutines and the kick runs the encode
		// task to completion (the task manager serializes concurrent runs), so
		// it must never execute inline: a POST /downloads would otherwise block
		// on the entire queue drain, ffmpeg encodes included.
		go kick()
	}
}

// HasWork reports whether RunOnce or Cleanup has anything to do: a preparation
// or a waiting download to move along, a remote copy to delete, or periodic
// storage maintenance, the most frequent of the timed sweeps.
func (m *ArtifactManager) HasWork(ctx context.Context) (bool, error) {
	m.mu.Lock()
	due := m.lastStorageSweep.IsZero() || time.Since(m.lastStorageSweep) >= storageMaintenanceInterval
	m.mu.Unlock()
	if due {
		return true, nil
	}
	return m.repo.HasQueuedWork(ctx)
}

// RunOnce repairs queue state and drains pending work before probing ready
// remote artifacts. Network health checks therefore never block newly queued
// downloads at startup; any artifacts requeued by the bounded probe pass are
// drained in the second pass.
func (m *ArtifactManager) RunOnce(ctx context.Context) error {
	m.recoverQueueState(ctx)
	// Placement reads which locations are full; know that before the first
	// job is claimed, not only after this run's maintenance pass.
	m.refreshStorageFull(ctx)
	if err := m.drain(ctx); err != nil {
		return err
	}
	m.recoverReadyArtifacts(ctx)
	return m.drain(ctx)
}

func (m *ArtifactManager) recoverQueueState(ctx context.Context) {
	reclaimed, err := m.repo.ReclaimExpiredLeases(ctx)
	if err != nil {
		slog.WarnContext(ctx, "download artifact lease reclaim failed", "component", "downloads", "error", err)
	} else {
		workmetrics.Recovered("downloads", int64(len(reclaimed)))
	}
	// Announce reclaimed jobs only after reconciliation below: a job reclaimed
	// to failed stays on the admin preparation list, and listeners must read
	// its requesters as failed, not as still preparing.
	changed := make(map[string]struct{}, len(reclaimed))
	for _, rc := range reclaimed {
		changed[rc.ID] = struct{}{}
	}
	m.repairQueue(ctx, changed)
}

// repairQueue settles downloads and jobs whose states no longer match, then
// announces every job it changed along with those already in changed.
func (m *ArtifactManager) repairQueue(ctx context.Context, changed map[string]struct{}) {
	// Reconcile downloads stranded in 'preparing' against their artifact's
	// terminal state: this closes the non-transactional window between an
	// artifact's MarkReady and its MarkLinkedDownloadsReady, and fails the links
	// of any artifact that reached 'failed' (including the rows recoverQueueState
	// just reclaimed to failed) so a download can never sit 'preparing' forever.
	readyFlipped, failedFlipped, err := m.downloads.ReconcileLinkedDownloads(ctx)
	if err != nil {
		slog.WarnContext(ctx, "reconciling linked downloads failed", "component", "downloads", "error", err)
	} else {
		for _, d := range readyFlipped {
			m.publish(ctx, d)
		}
		for _, d := range failedFlipped {
			m.publish(ctx, d)
			changed[d.ArtifactID] = struct{}{}
		}
	}
	// Retire jobs no download needs before anything claims them. A create
	// that links one meanwhile is repaired by the requeue below.
	if retired, err := m.repo.RetireStaleAbandonedPreparations(ctx); err != nil {
		slog.WarnContext(ctx, "retiring preparations no download needs failed", "component", "downloads", "error", err)
	} else {
		m.announceRetired(ctx, retired)
	}
	// A replica that predates expiry links new downloads to an expired row
	// as if it were queued. Requeue those so they are prepared.
	if requeued, err := m.repo.RequeueExpiredWithWaiters(ctx); err != nil {
		slog.WarnContext(ctx, "requeuing expired artifacts with waiting downloads failed", "component", "downloads", "error", err)
	} else {
		for _, id := range requeued {
			changed[id] = struct{}{}
		}
	}
	for id := range changed {
		m.notifyPreparationChanged(ctx, id)
	}
}

// recoverReadyArtifacts checks local paths directly and groups remote probes
// by origin. Origins run concurrently, but each origin is short-circuited after
// its first transient failure so one blackholed node costs one bounded timeout,
// never one timeout per artifact.
func (m *ArtifactManager) recoverReadyArtifacts(ctx context.Context) {
	if !m.maintenanceDue(&m.lastDiskSweep) {
		return
	}
	ready, err := m.repo.ListReady(ctx)
	if err != nil {
		slog.WarnContext(ctx, "download artifact ready scan failed", "component", "downloads", "error", err)
		return
	}
	remoteGroups := make(map[string][]*Artifact)
	dirStalled := false
	for _, a := range ready {
		if a.OriginArtifactID != "" {
			key := fmt.Sprintf("%d\x00%s", a.OriginNodeID, a.OriginNodeURL)
			remoteGroups[key] = append(remoteGroups[key], a)
			continue
		}
		if a.OutputPath != "" && !dirStalled {
			if statErr := m.readyFiles.Stat(ctx, storageDirTimeout, a.OutputPath); statErr != nil {
				// Only a definite miss is recoverable. A transient error (EACCES,
				// EIO, a stale mount) must not retire a row whose file still
				// exists: cleanup walks rows, so that file would never be removed.
				if !errors.Is(statErr, os.ErrNotExist) {
					slog.WarnContext(ctx, "checking download artifact output failed", "component", "downloads", "artifact_id", a.ID, "path", a.OutputPath, "error", statErr)
					// The files after this one would probably fail the same way.
					dirStalled = ctx.Err() != nil || errors.Is(statErr, downloadstorage.ErrDirBusy) || errors.Is(statErr, downloadstorage.ErrDirTimeout)
					continue
				}
				switch linked, result, err := m.repo.RecoverMissing(ctx, a.ID, missingArtifactRetireGrace); {
				case err != nil:
					slog.WarnContext(ctx, "recovering missing download artifact failed", "component", "downloads", "artifact_id", a.ID, "error", err)
				case result == artifactRetired:
					m.recordMissing(ctx, a)
					slog.InfoContext(ctx, "download artifact output missing and unused, retired", "component", "downloads", "artifact_id", a.ID, "path", a.OutputPath)
				case result == artifactRequeued:
					m.recordMissing(ctx, a)
					for _, download := range linked {
						m.publish(ctx, download)
					}
					m.notifyPreparationChanged(ctx, a.ID)
					slog.WarnContext(ctx, "download artifact output missing, re-queued", "component", "downloads", "artifact_id", a.ID, "path", a.OutputPath)
				}
			}
		}
	}
	if len(remoteGroups) == 0 {
		return
	}
	lifecycle, ok := m.preparer.(remoteArtifactLifecycle)
	if !ok {
		slog.WarnContext(ctx, "remote download artifacts cannot be checked", "component", "downloads")
		return
	}
	budget := m.remoteRecoveryBudget
	if budget <= 0 {
		budget = defaultRemoteRecoveryBudget
	}
	recoveryCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	const maxConcurrentOriginProbes = 4
	sem := make(chan struct{}, maxConcurrentOriginProbes)
	var wg sync.WaitGroup
	for _, artifacts := range remoteGroups {
		artifacts := artifacts
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-recoveryCtx.Done():
				return
			}
			m.probeRemoteArtifactGroup(recoveryCtx, lifecycle, artifacts)
		}()
	}
	wg.Wait()
}

func (m *ArtifactManager) probeRemoteArtifactGroup(ctx context.Context, lifecycle remoteArtifactLifecycle, artifacts []*Artifact) {
	for _, a := range artifacts {
		if err := m.resolveRemoteArtifact(ctx, lifecycle, a); err != nil {
			if errors.Is(err, ErrArtifactOriginRemoved) {
				m.requeueRemoteArtifact(ctx, a, "origin node removed")
				continue
			}
			if errors.Is(err, ErrDownloadNotActive) {
				// The row changed concurrently; the origin itself is still healthy.
				continue
			}
			slog.WarnContext(ctx, "remote download artifact resolution failed; skipping remaining origin batch", "component", "downloads", "artifact_id", a.ID, "error", err)
			return
		}
		result, err := lifecycle.StatArtifact(ctx, a)
		switch {
		case errors.Is(err, ErrArtifactOriginRemoved):
			m.requeueRemoteArtifact(ctx, a, "origin node removed")
		case errors.Is(err, downloadprepare.ErrArtifactNotFound):
			m.requeueRemoteArtifact(ctx, a, "remote output missing")
		case err != nil:
			// One node-level failure suppresses the rest of this origin's batch.
			slog.WarnContext(ctx, "remote download artifact check failed; skipping remaining origin batch", "component", "downloads", "artifact_id", a.ID, "node", a.OriginNodeURL, "error", err)
			return
		case result.FileSize != a.FileSize || (artifactUsesExecutionFingerprint(a) && result.ExecutionFingerprint != a.ParamsHash):
			m.requeueWrongSizedRemoteArtifact(ctx, lifecycle, a)
		}
	}
}

// requeueWrongSizedRemoteArtifact commits the durable fence before deleting
// bytes, but delays replacement work until the known-invalid locator has been
// quarantined. If deletion fails, the transaction's orphan row retains the
// exact locator for the regular retrying cleanup pass.
func (m *ArtifactManager) requeueWrongSizedRemoteArtifact(ctx context.Context, lifecycle remoteArtifactLifecycle, a *Artifact) {
	result, err := m.requeueRemoteArtifactWithFence(ctx, a, "remote output size mismatch", false, false)
	if err != nil {
		slog.WarnContext(ctx, "re-queue remote artifact failed", "component", "downloads", "artifact_id", a.ID, "error", err)
		return
	}
	if result == artifactUnchanged {
		return
	}
	if err := lifecycle.DeleteArtifact(ctx, a); err != nil {
		slog.WarnContext(ctx, "deleting rejected remote artifact failed", "component", "downloads", "artifact_id", a.ID, "node", a.OriginNodeURL, "error", err)
	}
	if result == artifactRequeued {
		m.triggerDrain()
	}
}

func (m *ArtifactManager) resolveRemoteArtifact(ctx context.Context, lifecycle remoteArtifactLifecycle, artifact *Artifact) error {
	oldURL, oldGroup := artifact.OriginNodeURL, artifact.OriginNodeGroup
	if err := lifecycle.ResolveArtifact(ctx, artifact); err != nil {
		return err
	}
	if artifact.OriginNodeURL == oldURL && artifact.OriginNodeGroup == oldGroup {
		return nil
	}
	applied, err := m.repo.RefreshRemoteLocator(ctx, artifact)
	if err != nil {
		return err
	}
	if !applied {
		return fmt.Errorf("remote artifact changed while refreshing its origin: %w", ErrDownloadNotActive)
	}
	return nil
}

func (m *ArtifactManager) requeueRemoteArtifact(ctx context.Context, a *Artifact, reason string) artifactRecovery {
	result, err := m.requeueRemoteArtifactNow(ctx, a, reason)
	if err != nil {
		slog.WarnContext(ctx, "re-queue remote artifact failed", "component", "downloads", "artifact_id", a.ID, "error", err)
		return artifactUnchanged
	}
	return result
}

// requeueRemoteArtifactNow synchronously fences a stale remote locator, resets
// every linked download, and schedules the abandoned node-local file for
// cleanup. An artifact no active download can use is retired instead of
// rebuilt. Request paths use the returned error so a failed state transition is
// never disguised as an ordinary missing catalog item.
func (m *ArtifactManager) requeueRemoteArtifactNow(ctx context.Context, a *Artifact, reason string) (artifactRecovery, error) {
	return m.requeueRemoteArtifactWithFence(ctx, a, reason, false, true)
}

func (m *ArtifactManager) requeueRemoteArtifactExactNow(ctx context.Context, a *Artifact, reason string) (artifactRecovery, error) {
	return m.requeueRemoteArtifactWithFence(ctx, a, reason, true, true)
}

func (m *ArtifactManager) requeueRemoteArtifactWithFence(ctx context.Context, a *Artifact, reason string, exactURL, triggerDrain bool) (artifactRecovery, error) {
	if m == nil || m.repo == nil || a == nil || a.ID == "" || a.OriginNodeID <= 0 || a.OriginArtifactID == "" {
		return artifactUnchanged, errors.New("remote artifact locator unavailable for requeue")
	}
	var linked []*Download
	var result artifactRecovery
	var err error
	if exactURL {
		linked, result, err = m.repo.RequeueRemoteExactLocator(ctx, a)
	} else {
		linked, result, err = m.repo.RequeueRemote(ctx, a)
	}
	if err != nil {
		return artifactUnchanged, err
	}
	if result != artifactUnchanged {
		m.recordMissing(ctx, a)
	}
	switch result {
	case artifactRetired:
		slog.InfoContext(ctx, "unused remote download artifact retired", "component", "downloads", "artifact_id", a.ID, "node", a.OriginNodeURL, "reason", reason)
	case artifactRequeued:
		for _, download := range linked {
			m.publish(ctx, download)
		}
		m.notifyPreparationChanged(ctx, a.ID)
		slog.WarnContext(ctx, "remote download artifact re-queued", "component", "downloads", "artifact_id", a.ID, "node", a.OriginNodeURL, "reason", reason)
		if triggerDrain {
			m.triggerDrain()
		}
	}
	return result, nil
}

// drain claims and encodes jobs through a bounded worker pool until the queue is
// empty or the context is canceled, with queue recovery and storage maintenance
// running beside it.
func (m *ArtifactManager) drain(ctx context.Context) error {
	return repeatDuring(ctx, busyMaintenanceInterval, m.maintainWhileBusy, func() error {
		return drainPool(ctx, m.prepareLimit, prepareLimitRecheck,
			func(ctx context.Context, running []string) (*Artifact, error) {
				m.failExhaustedJobs(ctx, running)
				job, err := m.repo.ClaimNext(ctx, m.owner, artifactLease, running)
				if err == nil {
					m.notifyPreparationChanged(ctx, job.ID)
				}
				return job, err
			},
			m.encodeOne)
	})
}

// busyMaintenanceInterval is the preparation task's own interval, which the
// task manager turns away while a pass is running.
const busyMaintenanceInterval = 30 * time.Second

// maintainWhileBusy does what RunOnce and Cleanup do around a drain, which can
// last as long as the queue has work. Each sweep keeps its own interval. The
// hourly hygiene sweep is left to Cleanup: nothing waits for it, and it removes
// a failed job without checking that a new request has not queued it again.
// Expired leases are left to the claim, which takes such a job once a slot is
// free: after a database outage the encode may still be running, here or on
// another replica, and its next heartbeat renews the lease.
func (m *ArtifactManager) maintainWhileBusy(ctx context.Context) {
	m.repairQueue(ctx, map[string]struct{}{})
	m.refreshStorageFull(ctx)
	m.recoverReadyArtifacts(ctx)
	m.cleanupRemoteOrphans(ctx)
	m.maintainStorage(ctx, false, "")
}

// repeatDuring runs work and, until it returns, calls repeat each time interval
// has passed since the last call ended. It returns once a call in progress has
// ended too.
func repeatDuring(ctx context.Context, interval time.Duration, repeat func(context.Context), work func() error) error {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-time.After(interval):
				repeat(ctx)
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	})
	defer wg.Wait()
	defer close(done)
	return work()
}

// failExhaustedJobs fails jobs whose worker stopped during their last allowed
// attempt, with the downloads waiting on them. recoverQueueState does the same,
// but only between passes, and a pass lasts as long as the queue has work.
func (m *ArtifactManager) failExhaustedJobs(ctx context.Context, running []string) {
	ids, linked, err := m.repo.FailExhaustedLeases(ctx, running)
	if err != nil {
		slog.WarnContext(ctx, "failing download artifact jobs out of attempts failed", "component", "downloads", "error", err)
		return
	}
	workmetrics.Recovered("downloads", int64(len(ids)))
	for _, d := range linked {
		m.publish(ctx, d)
	}
	for _, id := range ids {
		m.notifyPreparationChanged(ctx, id)
	}
}

// prepareLimitRecheck bounds how long a full pool waits before it reads the
// live download.max_concurrent_prepares again.
const prepareLimitRecheck = 2 * time.Second

// prepareLimit is this replica's current preparation worker count.
func (m *ArtifactManager) prepareLimit() int {
	if n := m.downloadConfig().MaxConcurrentPrepares; n > 0 {
		return n
	}
	return 2
}

// drainPool claims jobs and runs each on its own goroutine until claim reports
// ErrNoArtifactJob or fails with no job running. It reads limit() before
// every claim, so a changed setting applies to the running queue: a raised
// limit claims more jobs at once, and a lowered one starts nothing until the
// running count falls below it. Running jobs are never stopped. A full pool
// re-reads the limit when a job finishes and at least every recheck. An empty
// queue with jobs still running claims again on the same schedule, so a job
// queued meanwhile takes a free slot without waiting for those jobs to end.
// Nothing else would start it: while this run drains, the task manager turns
// away the kick that job's create sends.
//
// claim receives the IDs this pool is running and must not return one of
// them: a running job whose lease lapsed (its heartbeat kept failing through a
// database outage) is claimable again while it has attempts left, and a second
// run of it would encode the same output path beside the first.
func drainPool(ctx context.Context, limit func() int, recheck time.Duration,
	claim func(ctx context.Context, running []string) (*Artifact, error), run func(context.Context, *Artifact)) error {
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		active = map[string]struct{}{}
	)
	defer wg.Wait()
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(active)
	}
	runningIDs := func() []string {
		mu.Lock()
		defer mu.Unlock()
		ids := make([]string, 0, len(active))
		for id := range active {
			ids = append(ids, id)
		}
		return ids
	}
	freed := make(chan struct{}, 1)
	ticker := time.NewTicker(recheck)
	defer ticker.Stop()
	// wake blocks until a job finishes, the recheck elapses, or ctx ends.
	wake := func() error {
		select {
		case <-freed:
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}
	for {
		// Wait for a free slot BEFORE claiming. A claimed job is leased but only
		// heartbeated once encodeOne runs; claiming first and then waiting for a
		// slot would leave the job leased-but-unattended, so its lease could lapse
		// while it waits — letting another node steal it and encode the same
		// output path concurrently. Waiting first closes that window.
		for count() >= limit() {
			if err := wake(); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		job, err := claim(ctx, runningIDs())
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr // pgx honors ctx, so a canceled claim fails too
			}
			if count() == 0 {
				if errors.Is(err, ErrNoArtifactJob) {
					return nil
				}
				return err
			}
			// Jobs still run, so this run stays alive for them anyway: a
			// failed claim (a database blip) is retried on the same schedule
			// rather than ending claims until they finish.
			if !errors.Is(err, ErrNoArtifactJob) {
				slog.WarnContext(ctx, "claiming a download artifact job failed; retrying", "component", "downloads", "error", err)
			}
			if err := wake(); err != nil {
				return err
			}
			continue
		}
		mu.Lock()
		active[job.ID] = struct{}{}
		mu.Unlock()
		wg.Add(1)
		go func(a *Artifact) {
			defer wg.Done()
			defer func() {
				mu.Lock()
				delete(active, a.ID)
				mu.Unlock()
				select {
				case freed <- struct{}{}:
				default:
				}
			}()
			run(ctx, a)
		}(job)
	}
}

// encodeOne runs one claimed job to completion, extending its lease via a
// heartbeat, and links/notifies the dependent download rows on the outcome.
func (m *ArtifactManager) encodeOne(ctx context.Context, a *Artifact) {
	ctx, observation := workmetrics.Start(ctx, "downloads", a.CreatedAt)
	defer workmetrics.Profile(ctx)()
	defer observation.Finish("unknown")
	hbCtx, cancelHB := context.WithCancel(ctx)
	defer cancelHB()
	// heartbeatLoop cancels hbCtx if the lease is lost; PrepareFile runs on hbCtx
	// so that cancellation aborts ffmpeg, ensuring we never keep writing the
	// output path after another worker has taken the job. An administrator
	// pause or cancel on this replica cancels it at once.
	defer m.trackLocalAttempt(a.ID, cancelHB)()
	go m.heartbeatLoop(hbCtx, cancelHB, a.ID)

	file, err := m.fileRepo.GetByID(ctx, a.MediaFileID)
	if err != nil || file == nil {
		m.failJob(ctx, a, "source media file unavailable")
		return
	}
	if err := validateArtifactToneMapRevision(file, a); err != nil {
		// Surface the exact failure in the job reason so a decode failure is
		// never misreported as a source revision change.
		reason := fmt.Sprintf("tone-map source revision validation failed: %v", err)
		if errors.Is(err, tonemap.ErrSourceRevisionChanged) {
			reason = "tone-map source revision changed"
		}
		m.failJob(ctx, a, reason)
		return
	}

	opts := m.buildOpts(file, a)
	if !artifactExecutionFingerprintMatches(a, opts) {
		m.failJob(ctx, a, "frozen execution recipe no longer matches source metadata")
		return
	}
	// Each lease attempt owns a distinct node-local object. A worker that loses
	// the readiness fence can therefore queue its object for deletion without
	// racing the replacement worker's output on the same node.
	remoteAttemptID := a.ID + "-" + uuid.NewString()
	observer := m.newAttemptObserver(a.ID)
	go observer.run(hbCtx)
	var prepared PreparedArtifact
	if _, gated := m.preparer.(storageGatedPreparer); !gated && m.NodeStorageFull(0) {
		// A preparer without placement only writes here.
		err = ErrStorageFull
	} else {
		prepared, err = m.preparer.PrepareFile(withPrepareObserver(hbCtx, observer), remoteAttemptID, opts, a.OutputPath)
	}
	if err != nil {
		if prepared.Remote() {
			m.enqueueRemoteCleanup(ctx, a.ID, prepared, true)
		}
		switch {
		case ctx.Err() != nil:
			// Parent shutting down: leave the job 'running'; its lease expires and
			// recovery (here or on another node) reclaims it.
			return
		case hbCtx.Err() != nil:
			// We lost the lease mid-encode: another worker now owns the job, it
			// was failed as out of attempts, or an administrator paused or
			// canceled it.
			slog.WarnContext(ctx, "download artifact encode aborted; lease lost or job stopped", "component", "downloads", "artifact_id", a.ID)
			return
		case errors.Is(err, ErrStorageFull):
			// Not a failure of the job: it waits, uncounted, for clean-up or
			// an administrator to free space.
			if _, err := m.repo.DeferJob(ctx, a.ID, m.owner, "Waiting for space: prepared-file storage is full where this job can be prepared", storageFullRetryDelay); err != nil {
				slog.WarnContext(ctx, "deferring download artifact job failed", "component", "downloads", "artifact_id", a.ID, "error", err)
			}
			m.notifyPreparationChanged(ctx, a.ID)
			return
		default:
			slog.WarnContext(ctx, "download artifact encode failed", "component", "downloads", "artifact_id", a.ID, "error", err)
			m.failJob(ctx, a, err.Error())
			return
		}
	}

	remoteFieldsPresent := prepared.OriginNodeID != 0 || prepared.OriginNodeURL != "" || prepared.OriginNodeGroup != "" || prepared.OriginArtifactID != ""
	if !artifactExecutionFingerprintMatches(a, opts) {
		m.cleanupRejectedPrepared(ctx, a.ID, prepared)
		m.failJob(ctx, a, "frozen execution recipe changed before commit")
		return
	}
	if prepared.FileSize <= 0 || (remoteFieldsPresent && !prepared.Remote()) || (!prepared.Remote() && prepared.OutputPath == "") {
		msg := "prepared artifact returned an invalid storage locator"
		slog.WarnContext(ctx, "prepared artifact returned an invalid storage locator", "component", "downloads", "artifact_id", a.ID)
		if prepared.Remote() {
			m.enqueueRemoteCleanup(ctx, a.ID, prepared, true)
		}
		m.failJob(ctx, a, msg)
		return
	}
	size := prepared.FileSize
	// Fenced on lease ownership: if we lost the lease between encode and commit,
	// applied is false and the current owner is responsible for flipping links —
	// do not flip them here or we would race/duplicate that owner's work.
	outputPath := prepared.OutputPath
	if prepared.Remote() {
		// Keep the deterministic API-local fallback path in the row so a later
		// remote-missing requeue can safely fall back to integrated preparation.
		outputPath = a.OutputPath
	}
	// The fingerprint check above tied these bytes to file's current probe;
	// freeze the audio inventory it describes with the ready transition.
	applied, err := m.repo.MarkReady(ctx, a.ID, m.owner, outputPath, prepared.OriginNodeID, prepared.OriginNodeURL, prepared.OriginNodeGroup, prepared.OriginArtifactID, size, preparedAudioTracks(file, a))
	if err != nil {
		slog.ErrorContext(ctx, "marking artifact ready failed", "component", "downloads", "artifact_id", a.ID, "error", err)
		m.cleanupRejectedPrepared(ctx, a.ID, prepared)
		return
	}
	if !applied {
		slog.WarnContext(ctx, "download artifact ready skipped; lease lost", "component", "downloads", "artifact_id", a.ID)
		m.enqueueRemoteCleanup(ctx, a.ID, prepared, true)
		m.removeCanceledLocalOutput(ctx, a.ID, prepared)
		return
	}
	observation.Finish("success")
	m.notifyPreparationChanged(ctx, a.ID)
	flipped, err := m.downloads.MarkLinkedDownloadsReady(ctx, a.ID, size)
	if err != nil {
		slog.ErrorContext(ctx, "flipping linked downloads ready failed", "component", "downloads", "artifact_id", a.ID, "error", err)
		return
	}
	for _, d := range flipped {
		m.publish(ctx, d)
	}
	// A new ready file, and the downloads now waiting on it, appear in the
	// storage views.
	m.notifyStorageChanged(ctx)
}

func artifactExecutionFingerprintMatches(a *Artifact, opts playback.TranscodeOpts) bool {
	if !artifactUsesExecutionFingerprint(a) {
		return true
	}
	fingerprint := downloadprepare.NewRequest(a.ID, opts).ExecutionFingerprint()
	return fingerprint != "" && fingerprint == a.ParamsHash
}

func (m *ArtifactManager) cleanupRejectedPrepared(ctx context.Context, artifactID string, prepared PreparedArtifact) {
	if !prepared.Remote() {
		return
	}
	// Exec can report a transport error after PostgreSQL committed. Re-read the
	// row before classifying this attempt as abandoned so cleanup never deletes
	// the locator that actually won the readiness fence.
	current, err := m.repo.GetByID(ctx, artifactID)
	if err == nil {
		if artifactReady(current) &&
			current.OriginNodeID == prepared.OriginNodeID &&
			current.OriginArtifactID == prepared.OriginArtifactID {
			return
		}
	}
	// A successful reread (or a definitively missing row) proves this locator
	// lost. Other database errors leave MarkReady's outcome indeterminate, so a
	// failed queue write must not fall back to deleting potentially-owned bytes.
	safeImmediateDelete := err == nil || errors.Is(err, ErrNotFound)
	m.enqueueRemoteCleanup(ctx, artifactID, prepared, safeImmediateDelete)
}

func (m *ArtifactManager) enqueueRemoteCleanup(ctx context.Context, artifactID string, prepared PreparedArtifact, safeImmediateDelete bool) bool {
	if !prepared.Remote() {
		return true
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := m.repo.EnqueueRemoteOrphan(cleanupCtx, artifactID, prepared.OriginNodeID, prepared.OriginNodeURL, prepared.OriginArtifactID); err != nil {
		slog.WarnContext(ctx, "persisting abandoned remote artifact failed", "component", "downloads", "artifact_id", prepared.OriginArtifactID, "node", prepared.OriginNodeURL, "error", err)
		// A unique attempt ID permits best-effort immediate deletion when the
		// caller knows the readiness write did not commit. An indeterminate write
		// must retain the bytes if the verification queue is unavailable.
		if safeImmediateDelete {
			lifecycle, ok := m.preparer.(remoteArtifactLifecycle)
			if !ok {
				return false
			}
			artifact := &Artifact{OriginNodeID: prepared.OriginNodeID, OriginNodeURL: prepared.OriginNodeURL, OriginNodeGroup: prepared.OriginNodeGroup, OriginArtifactID: prepared.OriginArtifactID}
			if deleteErr := lifecycle.DeleteArtifact(cleanupCtx, artifact); deleteErr == nil {
				return true
			}
		}
		return false
	}
	return true
}

func validateArtifactToneMapRevision(file *models.MediaFile, artifact *Artifact) error {
	if artifact == nil || artifact.ToneMapMode == "" {
		return nil
	}
	frozen, err := tonemap.DecodeSourceRevision(artifact.ToneMapSourceRevision)
	if err != nil {
		return err
	}
	if frozen != tonemap.RevisionForFile(file) {
		return fmt.Errorf("%w: tone-map source revision changed", tonemap.ErrSourceRevisionChanged)
	}
	// The HDR10+ backfill records the first frame's range without a new
	// probe, so the revision stays the same while the source kind can change.
	if kind := tonemap.ResolveSource(tonemap.MetadataForFile(file)).Kind; kind != artifact.ToneMapSourceKind {
		return fmt.Errorf("%w: tone-map source kind changed from %q to %q", tonemap.ErrSourceRevisionChanged, artifact.ToneMapSourceKind, kind)
	}
	return nil
}

func (m *ArtifactManager) failJob(ctx context.Context, a *Artifact, msg string) {
	terminal, applied, err := m.repo.MarkFailedOrRetry(ctx, a.ID, m.owner, msg, backoffFor(a.Attempts))
	if err != nil {
		slog.ErrorContext(ctx, "marking artifact failed/retry errored", "component", "downloads", "artifact_id", a.ID, "error", err)
		return
	}
	if !applied {
		// Lease lost; the current owner is responsible for the job's outcome.
		return
	}
	workmetrics.FinishContext(ctx, "error")
	if terminal {
		// The failed job stays on the admin preparation list with its
		// requesters' statuses, so announce it only once those rows say failed.
		m.failLinkedDownloads(ctx, a.ID, msg)
		m.notifyPreparationChanged(ctx, a.ID)
	} else {
		m.notifyPreparationChanged(ctx, a.ID)
		m.triggerDrain()
	}
}

func (m *ArtifactManager) failLinkedDownloads(ctx context.Context, artifactID, msg string) {
	flipped, err := m.downloads.MarkLinkedDownloadsFailed(ctx, artifactID, msg)
	if err != nil {
		slog.ErrorContext(ctx, "flipping linked downloads failed errored", "component", "downloads", "artifact_id", artifactID, "error", err)
		return
	}
	for _, d := range flipped {
		m.publish(ctx, d)
	}
}

func (m *ArtifactManager) publish(ctx context.Context, d *Download) {
	if m.notify != nil {
		m.notify(ctx, d)
	}
}

// heartbeatLoop extends the job's lease until ctx is done. If the lease is lost
// (another worker stole or failed it, or the row is gone) it calls cancel to abort the
// encode so two workers never write the same output path. A transient DB error
// is retried on the next tick rather than aborting a healthy encode.
func (m *ArtifactManager) heartbeatLoop(ctx context.Context, cancel context.CancelFunc, id string) {
	ticker := time.NewTicker(artifactHeartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ok, err := m.repo.Heartbeat(ctx, id, m.owner, artifactLease)
			switch {
			case err != nil && ctx.Err() != nil:
				return // encode finished or shutting down
			case err != nil:
				slog.WarnContext(ctx, "download artifact heartbeat errored", "component", "downloads", "artifact_id", id, "error", err)
			case !ok:
				slog.WarnContext(ctx, "download artifact lease lost; aborting encode", "component", "downloads", "artifact_id", id)
				cancel()
				return
			}
		}
	}
}

// buildOpts reconstructs the frozen encode options for an artifact job.
func (m *ArtifactManager) buildOpts(file *models.MediaFile, a *Artifact) playback.TranscodeOpts {
	cfg := config.Config{}
	if m.liveCfg != nil {
		if c := m.liveCfg(); c != nil {
			cfg = *c
		}
	}
	sourceVideoCodec, sourceVideoProfile, sourceVideoBitDepth := playback.SourceVideoTranscodeFacts(file)
	sourceVideoWidth, sourceVideoHeight := playback.SourceVideoDimensions(file)
	toneMapPolicy := a.ToneMapPolicy
	if a.ToneMapMode == "" {
		toneMapPolicy = ""
	}
	sourceRevision, err := tonemap.DecodeSourceRevision(a.ToneMapSourceRevision)
	if err != nil {
		slog.Warn("download artifact tone-map source revision is invalid", "component", "downloads", "artifact_id", a.ID, "source_revision_length", len(a.ToneMapSourceRevision))
		sourceRevision = tonemap.SourceRevision{MediaFileID: -1}
	}
	// The multi-track layout carries each encoded track's channel count, so
	// the single-track downmix recipe fields stay unset.
	var preparedTracks *playback.PreparedTracks
	sourceAudioChannels := preparedSourceAudioChannels(file, a.AudioTrackIndex, a.CodecAudio)
	if a.TrackRecipeVersion != "" {
		preparedTracks = playback.PlanPreparedTracks(file, a.CodecAudio, a.AudioTrackIndex)
		sourceAudioChannels = 0
	}
	m.mu.Lock()
	ffmpegLogs := m.ffmpegLogs
	m.mu.Unlock()
	return playback.TranscodeOpts{
		InputPath:                  file.FilePath,
		MediaFileID:                file.ID,
		SessionID:                  playback.DownloadPrepareLogSessionID(a.ID),
		SourceVideoCodec:           sourceVideoCodec,
		SourceVideoProfile:         sourceVideoProfile,
		SourceVideoBitDepth:        sourceVideoBitDepth,
		SourceVideoProgressive:     playback.SourceVideoProgressive(file),
		SourceVideoWidth:           sourceVideoWidth,
		SourceVideoHeight:          sourceVideoHeight,
		SoftwareVideoDecode:        playback.RequiresSoftwareVideoDecode(sourceVideoCodec, sourceVideoProfile, sourceVideoBitDepth),
		TargetCodecVideo:           a.CodecVideo,
		TargetCodecAudio:           a.CodecAudio,
		TargetResolution:           playback.DownloadScaleResolution(file, a.Resolution),
		TargetBitrateKbps:          a.TargetBitrateKbps,
		ToneMapPolicy:              toneMapPolicy,
		ToneMapMode:                a.ToneMapMode,
		ToneMapSourceKind:          a.ToneMapSourceKind,
		ToneMapRecipeVersion:       a.ToneMapRecipeVersion,
		ToneMapPreflightRequired:   a.ToneMapPreflightRequired,
		ToneMapSourceRevision:      sourceRevision,
		ToneMapDVConfigPresent:     a.ToneMapDVConfigPresent,
		ToneMapDVBLCompatIDPresent: a.ToneMapDVBLCompatIDPresent,
		ToneMapDVBLPresent:         a.ToneMapDVBLPresent,
		ToneMapDVRPUPresent:        a.ToneMapDVRPUPresent,
		AudioTrackIndex:            a.AudioTrackIndex,
		SourceAudioChannels:        sourceAudioChannels,
		AudioOnly:                  file.IsAudioOnly(),
		SubtitleTrackIndex:         -1,
		PreparedTracks:             preparedTracks,
		FFmpegPath:                 cfg.Playback.FFmpegPath,
		HWAccel:                    cfg.Playback.HWAccel,
		HWDevice:                   cfg.Playback.HWDevice,
		TotalDuration:              float64(file.Duration),
		SourceFrameRate:            playback.FileFrameRate(file),
		NodeType:                   "integrated",
		ExecutionMode:              "download_prepare",
		FFmpegLogSink:              ffmpegLogs,
	}
}

func preparedSourceAudioChannels(file *models.MediaFile, audioTrackIndex int, targetAudioCodec string) int {
	if file == nil || len(file.AudioTracks) == 0 {
		return 0
	}
	if audioTrackIndex < 0 {
		audioTrackIndex = 0
	}
	if audioTrackIndex >= len(file.AudioTracks) {
		return 0
	}
	channels := file.AudioTracks[audioTrackIndex].Channels
	if !playback.IsAudioToAACStereoDownmixV3(channels, targetAudioCodec, 0) {
		return 0
	}
	return channels
}

// Hygiene retention windows. These remove only rows nothing can serve again:
// terminally-failed jobs (linked downloads already flipped to failed by
// reconciliation) and ephemeral web rows past their convenience-record
// lifetime. Prepared files themselves are a cache governed by
// download.artifact_cache_hours and each location's budget; see
// storage_maintenance.go.
const (
	failedArtifactRetention     = 24 * time.Hour
	ephemeralDownloadRetention  = 7 * 24 * time.Hour
	defaultRemoteRecoveryBudget = 15 * time.Second
	defaultRemoteCleanupBudget  = 15 * time.Second
)

// Cleanup deletes the bytes of abandoned node attempts, runs the hourly
// hygiene sweep, and then storage maintenance: cached files past their cache
// period expire, and each location's budget and disk ceiling are enforced.
// Only files no in-flight download needs are ever removed.
func (m *ArtifactManager) Cleanup(ctx context.Context) error {
	m.cleanupRemoteOrphans(ctx)
	m.sweepStale(ctx)
	m.maintainStorage(ctx, false, "")
	return nil
}

// CleanupLocation runs storage maintenance now for one location ("" for all)
// and returns the bytes it freed. An administrator uses it after lowering a
// budget or to see freed space without waiting for the next pass. A key that
// names no location is ErrStorageLocationNotFound.
func (m *ArtifactManager) CleanupLocation(ctx context.Context, location string) (int64, error) {
	if location != "" {
		nodeID, ok := ParseLocationKey(location)
		if !ok {
			return 0, ErrStorageLocationNotFound
		}
		if nodeID > 0 {
			if _, err := m.storageNode(ctx, nodeID); err != nil {
				return 0, err
			}
		}
	}
	return m.maintainStorage(ctx, true, location), nil
}
func (m *ArtifactManager) cleanupRemoteOrphans(ctx context.Context) {
	lifecycle, ok := m.preparer.(remoteArtifactLifecycle)
	if !ok {
		return
	}
	budget := m.remoteCleanupBudget
	if budget <= 0 {
		budget = defaultRemoteCleanupBudget
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	orphans, err := m.repo.ListRemoteOrphansDue(cleanupCtx, 100)
	if err != nil {
		slog.WarnContext(ctx, "listing abandoned remote artifacts failed", "component", "downloads", "error", err)
		return
	}
	groups := make(map[string][]RemoteArtifactOrphan)
	for _, orphan := range orphans {
		key := fmt.Sprintf("%d\x00%s", orphan.OriginNodeID, orphan.OriginNodeURL)
		groups[key] = append(groups[key], orphan)
	}
	const maxConcurrentOriginDeletes = 4
	sem := make(chan struct{}, maxConcurrentOriginDeletes)
	var wg sync.WaitGroup
	for _, group := range groups {
		group := group
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-cleanupCtx.Done():
				return
			}
			for _, orphan := range group {
				owned, claimed, err := m.repo.PrepareRemoteOrphanCleanup(cleanupCtx, orphan)
				if err != nil {
					slog.WarnContext(ctx, "claiming abandoned remote artifact cleanup failed; skipping remaining origin batch", "component", "downloads", "artifact_id", orphan.OriginArtifactID, "error", err)
					return
				}
				if !claimed || owned {
					continue
				}
				artifact := &Artifact{
					OriginNodeID: orphan.OriginNodeID, OriginNodeURL: orphan.OriginNodeURL,
					OriginArtifactID: orphan.OriginArtifactID,
				}
				if err := lifecycle.DeleteArtifact(cleanupCtx, artifact); err != nil {
					slog.WarnContext(ctx, "abandoned remote artifact cleanup failed; skipping remaining origin batch", "component", "downloads", "artifact_id", orphan.OriginArtifactID, "node", orphan.OriginNodeURL, "error", err)
					return
				}
				if err := m.repo.DeleteRemoteOrphan(cleanupCtx, orphan.ID); err != nil {
					slog.WarnContext(ctx, "clearing abandoned remote artifact cleanup row failed", "component", "downloads", "artifact_id", orphan.OriginArtifactID, "error", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// sweepStale is the age-based hygiene pass: cold terminally-failed artifacts
// (with their leftover .part files), expired rows no download references any
// more, expired ephemeral download rows, revoked rows their device never
// confirmed, and old clean-up history. Best-effort; every step logs and
// continues.
func (m *ArtifactManager) sweepStale(ctx context.Context) {
	if !m.maintenanceDue(&m.lastStaleSweep) {
		return
	}
	now := time.Now()
	if failed, err := m.repo.ListFailedBefore(ctx, now.Add(-failedArtifactRetention)); err != nil {
		slog.WarnContext(ctx, "failed-artifact sweep list failed", "component", "downloads", "error", err)
	} else {
		for _, a := range failed {
			m.removeArtifact(ctx, a, "failed")
		}
	}
	if n, err := m.repo.DeleteUnreferencedExpired(ctx); err != nil {
		slog.WarnContext(ctx, "expired-artifact sweep failed", "component", "downloads", "error", err)
	} else if n > 0 {
		slog.InfoContext(ctx, "deleted expired prepared-file records no download references", "component", "downloads", "rows", n)
	}
	if _, err := m.repo.PruneStorageEvents(ctx, now.Add(-storageEventRetention)); err != nil {
		slog.WarnContext(ctx, "storage history prune failed", "component", "downloads", "error", err)
	}
	if _, err := m.repo.PruneServerStorageSamples(ctx, now.Add(-serverSampleRetention)); err != nil {
		slog.WarnContext(ctx, "storage sample prune failed", "component", "downloads", "error", err)
	}
	if m.downloads != nil {
		if n, err := m.downloads.PruneEphemeralOlderThan(ctx, now.Add(-ephemeralDownloadRetention)); err != nil {
			slog.WarnContext(ctx, "ephemeral download prune failed", "component", "downloads", "error", err)
		} else if n > 0 {
			slog.InfoContext(ctx, "pruned expired ephemeral downloads", "component", "downloads", "rows", n)
		}
		if n, err := m.downloads.PruneRevokedOlderThan(ctx, now.Add(-revokedDownloadRetention)); err != nil {
			slog.WarnContext(ctx, "revoked download prune failed", "component", "downloads", "error", err)
		} else if n > 0 {
			slog.InfoContext(ctx, "pruned revoked downloads their devices never confirmed", "component", "downloads", "rows", n)
		}
	}
}

// removeArtifact deletes an artifact's output file, its .part leftover, and
// its row. Used by the hygiene sweep for rows nothing can serve again.
func (m *ArtifactManager) removeArtifact(ctx context.Context, a *Artifact, reason string) {
	if !m.deleteArtifactBytes(ctx, a) {
		return
	}
	if err := m.repo.DeleteArtifact(ctx, a.ID); err != nil {
		slog.WarnContext(ctx, "deleting swept artifact row failed", "component", "downloads", "artifact_id", a.ID, "error", err)
		return
	}
	slog.InfoContext(ctx, "swept stale download artifact", "component", "downloads", "artifact_id", a.ID, "reason", reason, "bytes", a.FileSize)
}

func (m *ArtifactManager) deleteArtifactBytes(ctx context.Context, a *Artifact) bool {
	if a.OriginArtifactID != "" {
		lifecycle, ok := m.preparer.(remoteArtifactLifecycle)
		if !ok {
			slog.WarnContext(ctx, "remote artifact cleanup unavailable", "component", "downloads", "artifact_id", a.ID)
			return false
		}
		if err := lifecycle.DeleteArtifact(ctx, a); err != nil {
			slog.WarnContext(ctx, "removing remote artifact failed", "component", "downloads", "artifact_id", a.ID, "node", a.OriginNodeURL, "error", err)
			return false
		}
		return true
	}
	if a.OutputPath == "" {
		return true
	}
	if err := os.Remove(a.OutputPath); err != nil && !os.IsNotExist(err) {
		slog.WarnContext(ctx, "removing artifact file failed", "component", "downloads", "artifact_id", a.ID, "error", err)
		return false
	}
	if err := os.Remove(a.OutputPath + ".part"); err != nil && !os.IsNotExist(err) {
		slog.WarnContext(ctx, "removing artifact partial failed", "component", "downloads", "artifact_id", a.ID, "error", err)
		return false
	}
	return true
}

// backoffFor returns the retry delay for the next attempt after a failure.
func backoffFor(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	d := time.Duration(attempts) * 30 * time.Second
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}
