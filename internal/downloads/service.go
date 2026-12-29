package downloads

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// FileResolver looks up media files by various keys.
type FileResolver interface {
	GetByID(ctx context.Context, id int) (*models.MediaFile, error)
	GetByContentID(ctx context.Context, contentID string) ([]*models.MediaFile, error)
	GetByEpisodeID(ctx context.Context, episodeID string) ([]*models.MediaFile, error)
	ListByEpisodeIDs(ctx context.Context, episodeIDs []string) (map[string][]*models.MediaFile, error)
}

// ItemResolver looks up media items.
type ItemResolver interface {
	GetByID(ctx context.Context, contentID string) (*models.MediaItem, error)
}

// EpisodeResolver lists episodes for a series or one of its seasons.
type EpisodeResolver interface {
	ListBySeries(ctx context.Context, seriesID string) ([]*models.Episode, error)
	ListBySeason(ctx context.Context, seriesID string, seasonNumber int) ([]*models.Episode, error)
	ListSeasons(ctx context.Context, seriesID string) ([]catalog.SeasonSummary, error)
}

// UserResolver looks up users.
type UserResolver interface {
	GetByID(ctx context.Context, id int) (*models.User, error)
}

// ItemAccessChecker checks library/content-rating access.
type ItemAccessChecker interface {
	EnsureAccessible(ctx context.Context, contentID string, filter catalog.AccessFilter) error
	// EnsureAccessibleIDs is the batch form: the IDs the filter admits map to true.
	EnsureAccessibleIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) (map[string]bool, error)
}

// SettingsReader loads all server settings as a flat map.
type SettingsReader interface {
	GetAll(ctx context.Context) (map[string]string, error)
}

// ProgressStores resolves the per-user store holding watch progress.
type ProgressStores interface {
	ForUser(ctx context.Context, userID int) (userstore.UserStore, error)
}

const configCacheTTL = 30 * time.Second

// Capability describes what download functionality is available to a user,
// for client feature detection (GET /downloads/capability).
type Capability struct {
	Enabled              bool
	DownloadAllowed      bool
	QualityPresets       []string
	QualityOptions       []QualityOption
	TranscodeEnabled     bool
	TranscodeUserAllowed bool
	// SeasonDownload reports whether per-season series downloads are available;
	// SeriesMonitoring reports whether auto-download subscriptions are available
	// (and MonitoringModes the modes a client may request).
	SeasonDownload   bool
	SeriesMonitoring bool
	MonitoringModes  []string
}

// FileTarget is an already-authorized source or prepared artifact that may be
// served locally or delegated to a trusted proxy node. Callers must obtain it
// from the request-scoped resolver methods below; a path alone is never an
// authorization grant.
type FileTarget struct {
	Path        string
	DownloadID  string
	MediaFileID int
	// EpisodeID is the episode the download names, which can be a later one
	// than a combined file links to. Empty means the file's own.
	EpisodeID                    string
	ArtifactID                   string
	OriginNodeID                 int
	OriginNodeURL                string
	OriginNodeGroup              string
	OriginArtifactID             string
	ExpectedArtifactSize         int64
	ExpectedExecutionFingerprint string
	// ProxyEligible is true when a proxy can read the path directly or relay the
	// opaque artifact from its owning transcode node.
	ProxyEligible bool
}

// Service orchestrates download permission checks, quota enforcement, quality
// policy, file resolution, and file serving for both ephemeral/account-level
// rows (DeviceID == "") and managed device-library entries (DeviceID set).
type Service struct {
	repo          *Repository
	policy        DownloadQualityResolver
	actionDecider ActionDecider
	bandwidth     *BandwidthManager
	limiter       *QuantityLimiter
	fileRepo      FileResolver
	itemRepo      ItemResolver
	episodeRepo   EpisodeResolver
	userRepo      UserResolver
	groupProvider access.GroupPolicyProvider
	itemAccess    ItemAccessChecker
	settings      SettingsReader

	// Offline-manifest dependencies (Phase 2); nil until SetOfflineDeps wires them.
	manifest         *ManifestBuilder
	markerPopulation MarkerPopulationService
	subtitleSource   SubtitleSource
	artworkSource    ManifestSource
	httpClient       *http.Client
	artworkStore     blobstore.Store
	artworkSigner    *artworkurl.Signer
	artworkRepair    ArtworkRepairer
	subtitleCache    *playback.SubtitleCache
	externalTimings  subtitles.ExternalTimingLookup

	// Prepare-to-file pipeline (Phase 3); nil until SetArtifactManager wires it.
	artifacts *ArtifactManager

	// Series-monitoring subscriptions (auto-download); nil until SetSubscriptions
	// wires the repo, in which case the subscription endpoints report unavailable.
	subRepo *SubscriptionRepository
	// progressStores lets delete_watched monitors skip finished episodes; nil
	// until SetProgressStores wires it, in which case no episode is skipped.
	progressStores ProgressStores

	cfgMu       sync.RWMutex
	cfg         config.DownloadConfig
	cfgLoadedAt time.Time
}

// SetSubtitleCache shares the streaming subtitle cache with embedded subtitle
// sidecars. Nil disables caching.
func (s *Service) SetSubtitleCache(cache *playback.SubtitleCache) { s.subtitleCache = cache }

// SetExternalTimings applies sidecar timing corrections to offline sidecar
// subtitles and their manifest revisions. Nil serves sidecars as they are on
// disk.
func (s *Service) SetExternalTimings(timings subtitles.ExternalTimingLookup) {
	s.externalTimings = timings
	if s.manifest != nil {
		s.manifest.externalTimings = timings
	}
}

// SetOfflineDeps wires the offline-manifest dependencies (catalog detail for
// manifest + artwork, subtitle assets, and an HTTP client for streaming
// artwork bytes). When unset, the manifest/artwork/subtitle endpoints report
// unavailable.
func (s *Service) SetOfflineDeps(detail ManifestSource, subs SubtitleSource, client *http.Client) {
	s.artworkSource = detail
	s.subtitleSource = subs
	// The artifact lookup reads s.artifacts at call time so the wiring order of
	// SetOfflineDeps and SetArtifactManager doesn't matter.
	s.manifest = NewManifestBuilder(detail, subs, s.fileRepo, func(ctx context.Context, id string) (*Artifact, error) {
		if s.artifacts == nil {
			return nil, ErrFormatUnavailable
		}
		return s.artifacts.repo.GetByID(ctx, id)
	})
	s.manifest.MarkerPopulation = s.markerPopulation
	s.manifest.externalTimings = s.externalTimings
	// A nil client leaves artwork fetches on artworkClient and its timeout.
	s.httpClient = client
}

// ArtworkRepairer queues regeneration of cached artwork missing from the store.
type ArtworkRepairer interface {
	EnqueueArtworkRepair(ctx context.Context, keys []string, priority int) (int, error)
}

// SetArtworkStore lets artwork for offline downloads be read from local
// artwork storage. That storage resolves images to signed routes on this
// server, which the service reads from the store instead of over HTTP. A
// missing revisioned image is queued on repair, as the signed route does; a
// nil repair skips that.
func (s *Service) SetArtworkStore(store blobstore.Store, signer *artworkurl.Signer, repair ArtworkRepairer) {
	s.artworkStore = store
	s.artworkSigner = signer
	s.artworkRepair = repair
}

func (s *Service) SetMarkerPopulation(population MarkerPopulationService) {
	s.markerPopulation = population
	if s.manifest != nil {
		s.manifest.MarkerPopulation = population
	}
}

// SetArtifactManager wires the prepare-to-file pipeline. When unset, remux/
// transcode requests report unavailable (only `original` is servable).
func (s *Service) SetArtifactManager(m *ArtifactManager) {
	s.artifacts = m
}

// SetSubscriptions wires the series-monitoring (download subscription) repo.
// When unset, the subscription endpoints report unavailable.
func (s *Service) SetSubscriptions(subRepo *SubscriptionRepository) {
	s.subRepo = subRepo
}

// SetProgressStores wires the per-user watch-progress stores that
// delete_watched monitors read to skip episodes the profile has finished.
func (s *Service) SetProgressStores(stores ProgressStores) {
	s.progressStores = stores
}

// SetGroupPolicyProvider wires access-group policy composition into download
// checks. Nil keeps legacy user-row behavior.
func (s *Service) SetGroupPolicyProvider(provider access.GroupPolicyProvider) {
	s.groupProvider = provider
}

// Config returns the current (live, cache-refreshed) download config. Used by
// the artifact worker to read non-restart settings.
func (s *Service) Config(ctx context.Context) config.DownloadConfig {
	return s.loadConfig(ctx)
}

// NewService creates a new download service with the given dependencies.
func NewService(
	repo *Repository,
	bandwidth *BandwidthManager,
	limiter *QuantityLimiter,
	fileRepo FileResolver,
	itemRepo ItemResolver,
	episodeRepo EpisodeResolver,
	userRepo UserResolver,
	itemAccess ItemAccessChecker,
	settings SettingsReader,
	initialCfg *config.DownloadConfig,
) *Service {
	s := &Service{
		repo:        repo,
		bandwidth:   bandwidth,
		limiter:     limiter,
		fileRepo:    fileRepo,
		itemRepo:    itemRepo,
		episodeRepo: episodeRepo,
		userRepo:    userRepo,
		itemAccess:  itemAccess,
		settings:    settings,
	}
	if initialCfg != nil {
		s.cfg = *initialCfg
		s.cfgLoadedAt = time.Now()
	}
	return s
}

// loadConfig returns the current download config, refreshing from DB if stale.
func (s *Service) loadConfig(ctx context.Context) config.DownloadConfig {
	s.cfgMu.RLock()
	if time.Since(s.cfgLoadedAt) < configCacheTTL {
		cfg := s.cfg
		s.cfgMu.RUnlock()
		return cfg
	}
	s.cfgMu.RUnlock()

	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()

	// Double-check after acquiring write lock.
	if time.Since(s.cfgLoadedAt) < configCacheTTL {
		return s.cfg
	}

	if s.settings == nil {
		return s.cfg
	}

	allSettings, err := s.settings.GetAll(ctx)
	if err != nil {
		slog.WarnContext(ctx, "failed to reload download config from DB, using cached", "component", "downloads", "error", err)
		return s.cfg
	}

	newFullCfg, err := config.LoadFromDB(allSettings)
	if err != nil {
		slog.WarnContext(ctx, "failed to parse download config from DB, using cached", "component", "downloads", "error", err)
		return s.cfg
	}

	oldCfg := s.cfg
	s.cfg = newFullCfg.Download
	s.cfgLoadedAt = time.Now()

	// Update bandwidth manager if limits changed.
	if s.bandwidth != nil && (oldCfg.ServerBandwidthBPS != s.cfg.ServerBandwidthBPS || oldCfg.UserBandwidthBPS != s.cfg.UserBandwidthBPS) {
		s.bandwidth.Reload(s.cfg.ServerBandwidthBPS, s.cfg.UserBandwidthBPS)
		slog.InfoContext(ctx, "download bandwidth config reloaded", "component", "downloads", "server_bps", s.cfg.ServerBandwidthBPS, "user_bps", s.cfg.UserBandwidthBPS)
	}

	// Update quantity limiter if limits changed.
	if s.limiter != nil && (oldCfg.MaxConcurrentPerUser != s.cfg.MaxConcurrentPerUser || oldCfg.MaxPerPeriod != s.cfg.MaxPerPeriod || oldCfg.PeriodDuration != s.cfg.PeriodDuration) {
		s.limiter.Reload(s.cfg.MaxConcurrentPerUser, s.cfg.MaxPerPeriod, s.cfg.PeriodDuration)
		slog.InfoContext(ctx, "download quantity limits reloaded", "component", "downloads", "max_concurrent", s.cfg.MaxConcurrentPerUser, "max_per_period", s.cfg.MaxPerPeriod, "period", s.cfg.PeriodDuration)
	}

	return s.cfg
}

// enabledConfig returns the current download config, or ErrFeatureDisabled when
// downloads are turned off server-wide.
func (s *Service) enabledConfig(ctx context.Context) (config.DownloadConfig, error) {
	cfg := s.loadConfig(ctx)
	if !cfg.Enabled {
		return cfg, ErrFeatureDisabled
	}
	return cfg, nil
}

// Capability reports the download capability for a user (feature detection).
func (s *Service) Capability(ctx context.Context, userID int) (Capability, error) {
	cfg := s.loadConfig(ctx)
	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return Capability{}, fmt.Errorf("loading user: %w", err)
	}
	policyUser, err := s.effectiveDownloadUser(ctx, user)
	if err != nil {
		return Capability{}, fmt.Errorf("loading access group policy: %w", err)
	}
	c := Capability{
		Enabled:              cfg.Enabled,
		DownloadAllowed:      policyUser.Policy.DownloadAllowed,
		QualityPresets:       []string{},
		TranscodeEnabled:     cfg.TranscodeEnabled,
		TranscodeUserAllowed: policyUser.Policy.DownloadTranscodeAllowed,
	}
	policyCeiling := ""
	if s.actionDecider != nil {
		c.QualityPresets, policyCeiling = s.policyPresetsFor(ctx, policyUser, cfg, s.artifacts != nil)
	} else {
		c.QualityPresets = s.policy.PresetsFor(policyUser, cfg, s.artifacts != nil)
	}
	c.QualityOptions = qualityOptionsFor(c.QualityPresets, cfg, policyUser, policyCeiling)
	if len(c.QualityPresets) > 0 {
		// Per-season download is always available when downloads are enabled;
		// auto-download monitoring additionally requires the subscription repo.
		c.SeasonDownload = true
		if s.subRepo != nil {
			c.SeriesMonitoring = true
			c.MonitoringModes = []string{SubModeAll, SubModeFuture, SubModeLatestSeason, SubModeSpecificSeasons}
		}
	}
	return c, nil
}

func (s *Service) effectiveDownloadUser(ctx context.Context, user *models.User) (*PolicyUser, error) {
	if user == nil {
		return nil, nil
	}
	effective, err := access.EffectivePolicyForUser(ctx, user, s.groupProvider)
	if err != nil {
		return nil, err
	}
	return &PolicyUser{ID: user.ID, Policy: effective}, nil
}

// CreateRequest holds the parameters for creating a download. A non-empty
// DeviceID makes it a managed device-library entry; empty is ephemeral/web.
type CreateRequest struct {
	// VersionFromHistory picks the default version from the profile's watch
	// history (see versionPreference) when no FileID is named. Native
	// requests set it; the frozen v1 bridge keeps the highest-resolution
	// default, so a repeated v1 series request never swaps downloaded files.
	VersionFromHistory bool
	// ExpectedRevision is native optimistic creation/replacement authority: zero
	// requires an absent managed entry; positive values identify the chosen row.
	// Nil preserves the frozen bridge behavior.
	StrictIdentity     bool
	ExpectedRevision   *int
	ExpectedDownloadID string
	// Native batch pages retain a client batch identity. Existing managed rows
	// are preserved unless a revision is explicitly supplied for that episode.
	BatchID         string
	ExpectedEntries map[string]ManagedCreateExpectation
	ContentID       string
	EpisodeID       string
	FileID          int
	Quality         string // "" defaults to original
	ProfileID       string // managed identity (X-Profile-Id via viewer access)
	DeviceID        string // "" => ephemeral; set => managed device entry
	DeviceName      string
	DevicePlatform  string
	// Caps describes the requesting device's decode capability; used to decide
	// whether original can be delivered directly or needs a compatibility artifact.
	Caps playback.ClientCapabilities
	// BulkQuality lets a managed season/series batch request a bitrate preset,
	// resolved per episode. Native requests set it; the frozen v1 bridge keeps
	// batches original-only.
	BulkQuality bool
	// VersionTemplateFileID names an episode file of the series whose version
	// every episode of a season/series batch follows (see templatePreference).
	// Only native requests set it; the v1 bridge's FileID stays ignored on
	// batches.
	VersionTemplateFileID int
}

// Create creates a download for a single item (movie or episode). When the
// source is served as-is — `original`, or a bitrate preset the source already
// fits — it registers an idempotent managed entry or queues an ephemeral row;
// otherwise it prepares a remux or transcode artifact before the row becomes
// ready.
func (s *Service) Create(ctx context.Context, userID int, req CreateRequest, filter catalog.AccessFilter) (*Download, error) {
	cfg, user, err := s.downloadConfigForUser(ctx, userID, req.DeviceID)
	if err != nil {
		return nil, err
	}
	file, err := s.resolveFile(ctx, userID, req, filter)
	if err != nil {
		return nil, err
	}
	if req.StrictIdentity && file.ContentID != req.ContentID {
		return nil, catalog.ErrItemNotFound
	}
	if err := s.itemAccess.EnsureAccessible(ctx, file.ContentID, filter); err != nil {
		return nil, err
	}

	decision, err := s.policy.Resolve(ctx, req.Quality, user, cfg, file, req.Caps, s.artifacts != nil, req.DeviceID)
	if err != nil {
		return nil, err
	}
	item := req.singleItem(file)
	if decision.RequiresArtifact {
		d, err := s.createArtifactDownload(ctx, userID, req, file, decision)
		if err != nil {
			return nil, err
		}
		s.forgetMonitorDeletes(ctx, userID, req, file.ContentID, item.episodeID)
		return d, nil
	}

	if req.DeviceID != "" {
		rows, err := s.ensureManaged(ctx, userID, req, []managedItem{item}, decision, "")
		if err != nil {
			return nil, err
		}
		s.forgetMonitorDeletes(ctx, userID, req, file.ContentID, item.episodeID)
		return rows[0], nil
	}

	var d *Download
	err = s.repo.WithUserQuotaLock(ctx, userID, func(ctx context.Context) error {
		if err := s.limiter.Check(ctx, userID, 1); err != nil {
			return err
		}
		id, err := idgen.NextID()
		if err != nil {
			return fmt.Errorf("generating download ID: %w", err)
		}
		now := time.Now()
		d = &Download{
			ID:               id,
			UserID:           userID,
			MediaFileID:      file.ID,
			ContentID:        file.ContentID,
			EpisodeID:        item.episodeID,
			Kind:             KindQueued,
			Status:           StatusQueued,
			Format:           FormatOriginal,
			Quality:          decision.RequestedQuality,
			EffectiveQuality: decision.EffectiveQuality,
			Revision:         1,
			FileSize:         file.FileSize,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		return s.repo.Create(ctx, d)
	})
	if err != nil {
		return nil, err
	}
	return d, nil
}

// createArtifactDownload ensures a prepared (remux/transcode) artifact for file
// and creates the linked download row — ready when the artifact already exists,
// otherwise preparing until the encode worker completes it. Handles both managed
// (idempotent per device) and ephemeral rows.
func (s *Service) createArtifactDownload(ctx context.Context, userID int, req CreateRequest, file *models.MediaFile, decision QualityDecision) (*Download, error) {
	item := req.singleItem(file)
	managed := req.DeviceID != ""
	if managed && req.ProfileID == "" {
		return nil, ErrProfileRequired
	}

	// Resolve any existing managed entry first: replacing one updates it in
	// place instead of creating a download.
	var existing *Download
	if managed {
		ex, err := s.repo.GetManagedEntry(ctx, userID, req.ProfileID, req.DeviceID, file.ContentID, item.episodeID)
		switch {
		case err == nil:
			existing = ex
		case !errors.Is(err, ErrNotFound):
			return nil, err
		}
	}
	if managed {
		if err := checkManagedCreateRevision(existing, req.ExpectedRevision, req.ExpectedDownloadID); err != nil {
			return nil, err
		}
	}
	if existing != nil {
		// Capability discovery can probe remote nodes, so it runs before the
		// quota lock.
		target, err := s.artifacts.resolveToneMapTarget(ctx, file, decision.PrepareTarget)
		if err != nil {
			return nil, err
		}
		var d *Download
		err = s.repo.WithUserQuotaLock(ctx, userID, func(ctx context.Context) error {
			// Another request may have replaced the entry while this one
			// waited. Check the guard against the entry as it is now, before
			// anything is counted or an encode is queued.
			current, err := s.repo.GetManagedEntry(ctx, userID, req.ProfileID, req.DeviceID, file.ContentID, item.episodeID)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if err := checkManagedCreateRevision(current, req.ExpectedRevision, req.ExpectedDownloadID); err != nil {
				return err
			}
			if current == nil {
				return ErrNotFound
			}
			// A replacement whose prepared file is not ready leaves the entry
			// preparing, whatever its status is now, so it takes a concurrent
			// slot and the entry is left out of the active count, as on a
			// season page. It creates no download, so the period quota does
			// not apply.
			if !s.artifacts.readyArtifact(ctx, file, decision.DeliveryFormat, target) {
				if err := s.limiter.CheckCounts(ctx, userID, 1, 0, current.ID); err != nil {
					return err
				}
			}
			artifact, err := s.artifacts.ensureResolved(ctx, file, decision.DeliveryFormat, target)
			if err != nil {
				return err
			}
			status, size := artifactRowStatus(artifact, file)
			replacement := buildManagedDownload(userID, req.ProfileID, req.DeviceID, item, decision, "", status, size, artifact.ID)
			d, err = s.reuseOrReplaceManaged(ctx, current, replacement, req.ExpectedRevision, req.ExpectedDownloadID)
			return err
		})
		if err != nil {
			return nil, err
		}
		return s.confirmArtifactLink(ctx, d), nil
	}

	resolvedTarget := decision.PrepareTarget
	toneMapPreResolved := preparedTargetRequiresToneMap(file, resolvedTarget)
	if toneMapPreResolved {
		// A quick, non-authoritative period check avoids expensive capability
		// work for requests that are already over quota. Whether the entry
		// takes a concurrent slot depends on the resolved target, so that is
		// checked under the advisory lock below.
		if err := s.limiter.CheckCounts(ctx, userID, 0, 1); err != nil {
			return nil, err
		}
		var err error
		resolvedTarget, err = s.artifacts.resolveToneMapTarget(ctx, file, resolvedTarget)
		if err != nil {
			return nil, err
		}
	}

	// New row: the quota lock serializes check + insert across concurrent
	// creates so they cannot all observe free quota before any row exists.
	// Capability discovery is complete, but the lock still spans artifact row
	// creation so a rejected request cannot leave an encode job behind.
	var d *Download
	err := s.repo.WithUserQuotaLock(ctx, userID, func(ctx context.Context) error {
		// The new entry takes a concurrent slot only when it starts
		// preparing; one whose prepared file is already ready registers
		// ready and counts only toward the period quota.
		activating := 1
		if s.artifacts.readyArtifact(ctx, file, decision.DeliveryFormat, resolvedTarget) {
			activating = 0
		}
		if err := s.limiter.CheckCounts(ctx, userID, activating, 1); err != nil {
			return err
		}
		var artifact *Artifact
		var err error
		if toneMapPreResolved {
			artifact, err = s.artifacts.ensureResolved(ctx, file, decision.DeliveryFormat, resolvedTarget)
		} else {
			artifact, err = s.artifacts.Ensure(ctx, file, decision.DeliveryFormat, resolvedTarget)
		}
		if err != nil {
			return err
		}
		status, size := artifactRowStatus(artifact, file)

		if managed {
			if err := s.repo.EnsureDevice(ctx, userID, req.ProfileID, req.DeviceID, req.DeviceName, req.DevicePlatform); err != nil {
				return err
			}
		}

		id, err := idgen.NextID()
		if err != nil {
			return fmt.Errorf("generating download ID: %w", err)
		}
		now := time.Now()
		d = &Download{
			ID:                id,
			UserID:            userID,
			MediaFileID:       file.ID,
			ContentID:         file.ContentID,
			EpisodeID:         item.episodeID,
			Kind:              KindQueued,
			Status:            status,
			Format:            decision.DeliveryFormat,
			Quality:           decision.RequestedQuality,
			EffectiveQuality:  decision.EffectiveQuality,
			TargetBitrateKbps: decision.TargetBitrateKbps,
			Revision:          1,
			ArtifactID:        artifact.ID,
			FileSize:          size,
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		if managed {
			d.ProfileID = req.ProfileID
			d.DeviceID = req.DeviceID
		}
		if err := s.repo.Create(ctx, d); err != nil {
			if managed && !errors.Is(err, errFileNotRegistrable) {
				if existing, gerr := s.repo.GetManagedEntry(ctx, userID, req.ProfileID, req.DeviceID, file.ContentID, item.episodeID); gerr == nil {
					replacement := buildManagedDownload(userID, req.ProfileID, req.DeviceID, item, decision, "", status, size, artifact.ID)
					row, rerr := s.reuseOrReplaceManaged(ctx, existing, replacement, req.ExpectedRevision, req.ExpectedDownloadID)
					if rerr != nil {
						return rerr
					}
					d = row
					return nil
				}
			}
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Ensure read the artifact before this row existed. Recovery may have
	// requeued it since; return the reconciled row.
	return s.confirmArtifactLink(ctx, d), nil
}

// confirmArtifactLink reconciles a committed create with missing-output
// recovery. The create has already succeeded, so a failed check is logged
// and the caller's row returned: reporting an error would invite a retry
// that duplicates the download or conflicts on its revision.
func (s *Service) confirmArtifactLink(ctx context.Context, d *Download) *Download {
	confirmed, requeued, err := s.repo.ConfirmArtifactLink(ctx, d)
	if err != nil {
		slog.WarnContext(ctx, "confirming download artifact link failed", "component", "downloads", "download_id", d.ID, "artifact_id", d.ArtifactID, "error", err)
		confirmed = d
	}
	if requeued {
		s.artifacts.triggerDrain()
	}
	// A new download joining a job still being prepared changes that job's
	// requester list; the job itself emits nothing when it is only reused.
	s.notifyPreparationRequesters(ctx, confirmed)
	return confirmed
}

// notifyPreparationRequesters tells admin listeners that the downloads waiting
// on d's preparation job changed. Rows linked to a ready artifact are not in
// the preparation list, so they need no event.
func (s *Service) notifyPreparationRequesters(ctx context.Context, d *Download) {
	if s.artifacts == nil || d == nil || d.ArtifactID == "" {
		return
	}
	if d.Status != StatusPreparing && d.Status != StatusFailed {
		return
	}
	s.artifacts.notifyPreparationChanged(ctx, d.ArtifactID)
}

// artifactRowStatus maps an ensured artifact to the download row status and
// recorded size: ready artifacts serve immediately, anything else is preparing.
func artifactRowStatus(artifact *Artifact, file *models.MediaFile) (string, int64) {
	if artifactReady(artifact) {
		return StatusReady, artifact.FileSize
	}
	return StatusPreparing, file.FileSize
}

// CreateSeries creates download records for every episode in a series. Managed
// (req.DeviceID set) registers one idempotent managed entry per episode;
// ephemeral queues them as before. Returns the rows and a shared batch ID.
func (s *Service) CreateSeries(ctx context.Context, userID int, req CreateRequest, filter catalog.AccessFilter) ([]*Download, string, []SkippedDownload, error) {
	return s.createSeriesScoped(ctx, userID, req, filter, func(ctx context.Context) ([]*models.Episode, error) {
		return s.episodeRepo.ListBySeries(ctx, req.ContentID)
	})
}

// CreateSeason creates download records for every episode in a single season of
// a series. It shares CreateSeries' managed/ephemeral behavior, shared batch ID,
// and original-only restriction; only the episode set differs. seasonNumber 0
// is the Specials season (the handler routes here whenever one is supplied).
func (s *Service) CreateSeason(ctx context.Context, userID int, req CreateRequest, seasonNumber int, filter catalog.AccessFilter) ([]*Download, string, []SkippedDownload, error) {
	return s.createSeriesScoped(ctx, userID, req, filter, func(ctx context.Context) ([]*models.Episode, error) {
		return s.episodeRepo.ListBySeason(ctx, req.ContentID, seasonNumber)
	})
}

// createSeriesScoped is the shared body of CreateSeries/CreateSeason: it runs the
// permission/quality/access checks, resolves the episode set via listEpisodes,
// picks the best file per episode, and registers managed entries (device set) or
// queues ephemeral rows under one shared batch ID. Series/season downloads are
// original-only.
func (s *Service) createSeriesScoped(ctx context.Context, userID int, req CreateRequest, filter catalog.AccessFilter, listEpisodes func(context.Context) ([]*models.Episode, error)) ([]*Download, string, []SkippedDownload, error) {
	cfg, user, err := s.downloadConfigForUser(ctx, userID, req.DeviceID)
	if err != nil {
		return nil, "", nil, err
	}
	quality, err := bulkQuality(req)
	if err != nil {
		return nil, "", nil, err
	}
	decision := originalDecision()

	item, err := s.itemRepo.GetByID(ctx, req.ContentID)
	if err != nil {
		return nil, "", nil, fmt.Errorf("loading series: %w", err)
	}
	if item.Type != "series" {
		return nil, "", nil, ErrNotSeries
	}
	if err := s.itemAccess.EnsureAccessible(ctx, req.ContentID, filter); err != nil {
		return nil, "", nil, err
	}
	var template *models.MediaFile
	if req.VersionTemplateFileID > 0 {
		template, err = s.resolveFile(ctx, userID, CreateRequest{FileID: req.VersionTemplateFileID}, filter)
		if err != nil {
			return nil, "", nil, err
		}
		// The template must be a file of this series in a library the viewer
		// can open. The quality ceiling is left out: a preset can still bring
		// a larger version under it.
		libraries := filter
		libraries.MaxPlaybackQuality = ""
		if template.ContentID != req.ContentID || template.EpisodeID == "" || !catalog.FileAllowedByAccess(template, libraries) {
			return nil, "", nil, catalog.ErrItemNotFound
		}
	}

	episodes, err := listEpisodes(ctx)
	if err != nil {
		return nil, "", nil, fmt.Errorf("listing episodes: %w", err)
	}

	items, skipped, err := s.episodeItemsWithSkipped(ctx, userID, req.historyProfile(), req.ContentID, episodes, template, filter)
	if err != nil {
		return nil, "", nil, err
	}
	decisions := uniformDecisions(decision, len(items))
	if quality != QualityOriginal {
		var unavailable []SkippedDownload
		items, decisions, unavailable, err = s.resolveItemDecisions(ctx, quality, user, cfg, req.Caps, req.DeviceID, items, false)
		if err != nil {
			return nil, "", nil, err
		}
		skipped = append(skipped, unavailable...)
	}
	if len(items) == 0 {
		if req.BatchID != "" {
			return []*Download{}, req.BatchID, skipped, nil
		}
		return nil, "", skipped, ErrNoDownloadableEpisodes
	}

	batchID := req.BatchID
	if batchID == "" {
		batchID, err = idgen.NextID()
		if err != nil {
			return nil, "", nil, fmt.Errorf("generating batch ID: %w", err)
		}
	}

	if req.DeviceID != "" {
		rows, err := s.ensureManagedDecisions(ctx, userID, req, items, decisions, batchID)
		if err != nil {
			return nil, "", nil, err
		}
		episodeIDs := make([]string, len(items))
		for i, it := range items {
			episodeIDs[i] = it.episodeID
		}
		s.forgetMonitorDeletes(ctx, userID, req, req.ContentID, episodeIDs...)
		return rows, batchID, skipped, nil
	}

	now := time.Now()
	dls := make([]*Download, 0, len(items))
	for _, it := range items {
		id, err := idgen.NextID()
		if err != nil {
			return nil, "", nil, fmt.Errorf("generating download ID: %w", err)
		}
		dls = append(dls, &Download{
			ID:               id,
			UserID:           userID,
			MediaFileID:      it.file.ID,
			ContentID:        it.contentID,
			EpisodeID:        it.episodeID,
			BatchID:          batchID,
			Kind:             KindQueued,
			Status:           StatusQueued,
			Format:           decision.DeliveryFormat,
			Quality:          decision.RequestedQuality,
			EffectiveQuality: decision.EffectiveQuality,
			Revision:         1,
			FileSize:         it.file.FileSize,
			CreatedAt:        now,
			UpdatedAt:        now,
		})
	}
	if err := s.repo.WithUserQuotaLock(ctx, userID, func(ctx context.Context) error {
		if err := s.limiter.Check(ctx, userID, len(dls)); err != nil {
			return err
		}
		return s.repo.CreateBatch(ctx, dls)
	}); err != nil {
		return nil, "", nil, err
	}
	return dls, batchID, skipped, nil
}

// episodeItems resolves the profile's preferred downloadable file per episode
// (see versionPreference) into managedItems, skipping episodes that have no
// file. It batches the file lookup into one query (not one per episode) and
// preserves episode order. Shared by series/season downloads and subscription
// backfill so file selection stays identical.
func (s *Service) episodeItems(ctx context.Context, userID int, profileID, seriesID string, episodes []*models.Episode, filter catalog.AccessFilter) ([]managedItem, error) {
	items, _, err := s.episodeItemsWithSkipped(ctx, userID, profileID, seriesID, episodes, nil, filter)
	return items, err
}

// episodeItemsWithSkipped picks a file per episode: the version closest to
// template when one is set, otherwise the profile's watch-history preference.
func (s *Service) episodeItemsWithSkipped(ctx context.Context, userID int, profileID, seriesID string, episodes []*models.Episode, template *models.MediaFile, filter catalog.AccessFilter) ([]managedItem, []SkippedDownload, error) {
	if len(episodes) == 0 {
		return nil, nil, nil
	}
	episodeIDs := make([]string, len(episodes))
	for i, ep := range episodes {
		episodeIDs[i] = ep.ContentID
	}
	filesByEpisode, err := s.fileRepo.ListByEpisodeIDs(ctx, episodeIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving files for %d episodes: %w", len(episodes), err)
	}
	var pref versionPreference
	if template != nil {
		pref = templatePreference(template)
	} else {
		for _, files := range filesByEpisode {
			if len(files) > 1 {
				pref = s.loadVersionPreference(ctx, userID, profileID, seriesID, episodeIDs)
				break
			}
		}
	}
	items := make([]managedItem, 0, len(episodes))
	skipped := make([]SkippedDownload, 0)
	queued := make(map[int]bool, len(episodes))
	for _, ep := range episodes {
		files := filesByEpisode[ep.ContentID]
		if len(files) == 0 {
			skipped = append(skipped, SkippedDownload{EpisodeID: ep.ContentID, Reason: "no_file"})
			continue
		}
		file := pref.pick(ep.ContentID, allowedCandidates(files, filter))
		episodeID := ep.ContentID
		// A multi-episode file serves each episode it spans; download it once,
		// keyed on its first episode, so a later page of the same batch finds
		// the entry an earlier page registered.
		if file != nil && file.MultiEpisodeEnd > file.MultiEpisodeStart {
			if queued[file.ID] {
				continue
			}
			queued[file.ID] = true
			episodeID = file.EpisodeID
		}
		items = append(items, managedItem{file: file, contentID: seriesID, episodeID: episodeID})
	}
	return items, skipped, nil
}

// managedItem pairs a resolved file with the (content, episode) identity its
// managed entry is keyed on.
type managedItem struct {
	file      *models.MediaFile
	contentID string
	episodeID string
}

// A single download follows the episode the client chose, even when the
// selected file starts at an earlier episode. Batch pages still count the
// file once under its first episode.
func (r CreateRequest) singleItem(file *models.MediaFile) managedItem {
	episodeID := file.EpisodeID
	if r.StrictIdentity && r.EpisodeID != "" {
		episodeID = r.EpisodeID
	}
	return managedItem{file: file, contentID: file.ContentID, episodeID: episodeID}
}

// forgetMonitorDeletes clears the device's monitor exclusions for episodes of
// seriesID it just downloaded explicitly (see Repository.DeleteManaged). It is
// best-effort: the download already exists, and a leftover exclusion matters
// only if the row later disappears without a delete, for example when a file
// upgrade removes it by cascade.
func (s *Service) forgetMonitorDeletes(ctx context.Context, userID int, req CreateRequest, seriesID string, episodeIDs ...string) {
	if req.DeviceID == "" || len(episodeIDs) == 0 || episodeIDs[0] == "" {
		return // ephemeral rows and movies have no monitor
	}
	if err := s.repo.ClearMonitorExclusions(ctx, userID, req.ProfileID, req.DeviceID, seriesID, episodeIDs); err != nil {
		slog.WarnContext(ctx, "download monitor exclusions not cleared", "component", "downloads", "series_id", seriesID, "error", err)
	}
}

// ensureManaged idempotently registers managed entries for the given items,
// preserving input order. New entries consume quota; existing entries are reused
// when the target is unchanged, revived when terminal, or replaced when the file
// or quality target changed. The device is upserted into user_devices so the
// composite FK holds. Original entries are created ready-to-serve.
func (s *Service) ensureManaged(ctx context.Context, userID int, req CreateRequest, items []managedItem, decision QualityDecision, batchID string) ([]*Download, error) {
	return s.ensureManagedDecisions(ctx, userID, req, items, uniformDecisions(decision, len(items)), batchID)
}

// ensureManagedDecisions is ensureManaged with one resolved decision per item.
// An item whose decision needs a prepared file links to its artifact and
// starts preparing until the artifact is ready. New items' artifacts are
// ensured inside the quota lock, after the limiter check, so a batch the
// limiter refuses queues no encode job.
func (s *Service) ensureManagedDecisions(ctx context.Context, userID int, req CreateRequest, items []managedItem, decisions []QualityDecision, batchID string) ([]*Download, error) {
	if req.ProfileID == "" {
		return nil, ErrProfileRequired
	}
	if err := s.repo.EnsureDevice(ctx, userID, req.ProfileID, req.DeviceID, req.DeviceName, req.DevicePlatform); err != nil {
		return nil, err
	}

	keys := make([]ManagedEntryKey, len(items))
	for i, it := range items {
		keys[i] = ManagedEntryKey{ContentID: it.contentID, EpisodeID: it.episodeID}
	}
	existing, err := s.repo.GetManagedEntriesByKeys(ctx, userID, req.ProfileID, req.DeviceID, keys)
	if err != nil {
		return nil, err
	}
	results := make([]*Download, len(items))
	var newIdx []int
	type replacement struct {
		i          int
		existing   *Download
		expected   *int
		expectedID string
	}
	// Replacing an entry with a prepared file can add an active download, so
	// those replacements run under the quota lock with the new entries.
	var prepared []replacement
	replace := func(ctx context.Context, r replacement) error {
		// A stale guard is refused before an encode is queued for it.
		if err := checkManagedCreateRevision(r.existing, r.expected, r.expectedID); err != nil {
			return err
		}
		status, size, artifactID, err := s.managedRowSource(ctx, items[r.i], decisions[r.i])
		if err != nil {
			return err
		}
		d := buildManagedDownload(userID, req.ProfileID, req.DeviceID, items[r.i], decisions[r.i], batchID, status, size, artifactID)
		row, err := s.reuseOrReplaceManaged(ctx, r.existing, d, r.expected, r.expectedID)
		if err != nil {
			return err
		}
		results[r.i] = row
		return nil
	}
	for i, it := range items {
		if ex, ok := existing[keys[i]]; ok {
			expected := req.ExpectedRevision
			expectedID := req.ExpectedDownloadID
			if req.ExpectedEntries != nil {
				entry, provided := req.ExpectedEntries[it.episodeID]
				if !provided {
					results[i] = ex
					continue
				}
				expected = new(entry.Revision)
				expectedID = entry.ID
			}
			r := replacement{i: i, existing: ex, expected: expected, expectedID: expectedID}
			if decisions[i].RequiresArtifact {
				prepared = append(prepared, r)
				continue
			}
			if err := replace(ctx, r); err != nil {
				return nil, err
			}
			results[i] = s.confirmIfLinked(ctx, results[i])
			continue
		}
		expected := req.ExpectedRevision
		expectedID := req.ExpectedDownloadID
		if entry, ok := req.ExpectedEntries[it.episodeID]; ok {
			expected = new(entry.Revision)
			expectedID = entry.ID
		}
		if err := checkManagedCreateRevision(nil, expected, expectedID); err != nil {
			return nil, err
		}
		newIdx = append(newIdx, i)
	}
	if len(newIdx) == 0 && len(prepared) == 0 {
		return results, nil
	}
	var inserted []*Download
	if err := s.repo.WithUserQuotaLock(ctx, userID, func(ctx context.Context) error {
		// Only entries that start preparing count as active. Original
		// entries, and prepared ones whose file is already ready, register
		// ready and the app queues their transfers, so a season larger than
		// the concurrent cap still registers.
		activating := 0
		for _, i := range newIdx {
			d := decisions[i]
			if d.RequiresArtifact && !s.artifacts.readyArtifact(ctx, items[i].file, d.DeliveryFormat, d.PrepareTarget) {
				activating++
			}
		}
		// Another request may have replaced an entry while this one waited.
		// Check each guard against the entry as it is now, before anything
		// is counted or an encode is queued, and replace that row.
		preparedKeys := make([]ManagedEntryKey, len(prepared))
		for k, r := range prepared {
			preparedKeys[k] = keys[r.i]
		}
		current, err := s.repo.GetManagedEntriesByKeys(ctx, userID, req.ProfileID, req.DeviceID, preparedKeys)
		if err != nil {
			return err
		}
		for k, r := range prepared {
			cur := current[keys[r.i]]
			if err := checkManagedCreateRevision(cur, r.expected, r.expectedID); err != nil {
				return err
			}
			if cur == nil {
				return ErrNotFound
			}
			prepared[k].existing = cur
		}
		// A replacement whose prepared file is not ready leaves its entry
		// preparing, whatever the entry's status is now. Count it as activating
		// and leave the entry out of the active count, so a conversion that
		// finishes meanwhile, which takes no lock, cannot hide its slot. A
		// replacement to a ready file registers ready and takes no slot.
		var startsPreparing []string
		for _, r := range prepared {
			d := decisions[r.i]
			if !s.artifacts.readyArtifact(ctx, items[r.i].file, d.DeliveryFormat, d.PrepareTarget) {
				activating++
				startsPreparing = append(startsPreparing, r.existing.ID)
			}
		}
		// A replacement updates its entry in place: it can become active but
		// creates no download, so only new entries count toward the period.
		if err := s.limiter.CheckCounts(ctx, userID, activating, len(newIdx), startsPreparing...); err != nil {
			return err
		}
		for _, r := range prepared {
			if err := replace(ctx, r); err != nil {
				return err
			}
		}
		if len(newIdx) == 0 {
			return nil
		}
		toInsert := make([]*Download, 0, len(newIdx))
		for _, i := range newIdx {
			status, size, artifactID, err := s.managedRowSource(ctx, items[i], decisions[i])
			if err != nil {
				return err
			}
			d, err := buildManagedEntry(userID, req.ProfileID, req.DeviceID, items[i], decisions[i], batchID, status, size, artifactID)
			if err != nil {
				return err
			}
			toInsert = append(toInsert, d)
		}
		// One request registers its entries together: a file that left its
		// title since it was resolved fails the request without registering
		// the others, as a file deleted meanwhile failed the insert.
		rows, err := s.repo.CreateManagedEntriesAllOrNothing(ctx, toInsert)
		if err != nil {
			return err
		}
		inserted = rows
		return nil
	}); err != nil {
		return nil, err
	}
	for _, r := range prepared {
		results[r.i] = s.confirmIfLinked(ctx, results[r.i])
	}
	byKey := make(map[ManagedEntryKey]*Download, len(inserted))
	for _, d := range inserted {
		byKey[ManagedEntryKey{ContentID: d.ContentID, EpisodeID: d.EpisodeID}] = d
	}
	for _, i := range newIdx {
		if row, ok := byKey[keys[i]]; ok {
			results[i] = s.confirmIfLinked(ctx, row)
			continue
		}
		// A concurrent create won this identity between the fetch and the
		// batch insert (ON CONFLICT skipped it); return the winning row. With
		// no winner, the insert wrote nothing because a file of the request
		// went missing or left its title.
		row, err := s.repo.GetManagedEntry(ctx, userID, req.ProfileID, req.DeviceID, items[i].contentID, items[i].episodeID)
		if errors.Is(err, ErrNotFound) {
			return nil, errFileNotRegistrable
		}
		if err != nil {
			return nil, err
		}
		_, explicitEpisodeRevision := req.ExpectedEntries[items[i].episodeID]
		if req.ExpectedRevision != nil || explicitEpisodeRevision {
			return nil, ErrStatusConflict
		}
		results[i] = row
	}
	return results, nil
}

// buildManagedEntry constructs a new managed entry with a fresh ID, linked to
// artifactID when the decision prepared one.
func buildManagedEntry(userID int, profileID, deviceID string, it managedItem, decision QualityDecision, batchID, status string, fileSize int64, artifactID string) (*Download, error) {
	id, err := idgen.NextID()
	if err != nil {
		return nil, fmt.Errorf("generating download ID: %w", err)
	}
	d := buildManagedDownload(userID, profileID, deviceID, it, decision, batchID, status, fileSize, artifactID)
	d.ID = id
	d.CreatedAt = time.Now()
	d.UpdatedAt = d.CreatedAt
	d.Revision = 1
	return d, nil
}

func buildManagedDownload(userID int, profileID, deviceID string, it managedItem, decision QualityDecision, batchID, status string, fileSize int64, artifactID string) *Download {
	now := time.Now()
	return &Download{
		UserID:            userID,
		ProfileID:         profileID,
		DeviceID:          deviceID,
		MediaFileID:       it.file.ID,
		ContentID:         it.contentID,
		EpisodeID:         it.episodeID,
		BatchID:           batchID,
		Kind:              KindQueued,
		Status:            status,
		Format:            decision.DeliveryFormat,
		Quality:           decision.RequestedQuality,
		EffectiveQuality:  decision.EffectiveQuality,
		TargetBitrateKbps: decision.TargetBitrateKbps,
		Revision:          1,
		ArtifactID:        artifactID,
		FileSize:          fileSize,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
}

func checkManagedCreateRevision(existing *Download, expected *int, expectedID string) error {
	if expected == nil {
		return nil
	}
	if existing == nil {
		if *expected == 0 {
			return nil
		}
		return ErrStatusConflict
	}
	if existing.Revision != *expected || existing.ID != expectedID {
		return ErrStatusConflict
	}
	return nil
}

func (s *Service) reuseOrReplaceManaged(ctx context.Context, existing, replacement *Download, expected *int, expectedID string) (*Download, error) {
	if err := checkManagedCreateRevision(existing, expected, expectedID); err != nil {
		return nil, err
	}
	if sameManagedTarget(existing, replacement) && reusableManagedStatus(existing.Status) {
		if replacement.BatchID != "" && existing.BatchID != replacement.BatchID {
			row, err := s.repo.UpdateManagedBatch(ctx, existing, replacement.BatchID)
			if err == nil && expected != nil && (row.ID != existing.ID || row.Revision != existing.Revision || !sameManagedTarget(row, replacement)) {
				return nil, ErrStatusConflict
			}
			return row, err
		}
		return existing, nil
	}
	row, err := s.repo.ReplaceManagedEntry(ctx, existing, replacement)
	if err == nil && row.ArtifactID != existing.ArtifactID {
		// A new quality leaves the old job without this download.
		s.artifacts.stopAbandonedPreparations(ctx, existing)
	}
	// The shared CAS returns a concurrent winner after losing the update. Native
	// creation must not report that winner as successful replacement of our target.
	if err == nil && expected != nil && (row.ID != existing.ID || row.Revision != existing.Revision+1 || !sameManagedTarget(row, replacement)) {
		return nil, ErrStatusConflict
	}
	return row, err
}

func reusableManagedStatus(status string) bool {
	switch status {
	case StatusCancelled, StatusFailed, StatusRevoked:
		return false
	default:
		return true
	}
}

func sameManagedTarget(a, b *Download) bool {
	return a.MediaFileID == b.MediaFileID &&
		a.Format == b.Format &&
		a.Quality == b.Quality &&
		a.EffectiveQuality == b.EffectiveQuality &&
		a.TargetBitrateKbps == b.TargetBitrateKbps &&
		a.ArtifactID == b.ArtifactID &&
		a.FileSize == b.FileSize
}

// List returns the calling device's managed entries, or the user's
// ephemeral/account-level rows when no device header is present, leaving out
// the account-level rows whose item the requesting profile may not open.
func (s *Service) List(ctx context.Context, userID int, profileID, deviceID string, filter catalog.AccessFilter) ([]*Download, error) {
	if deviceID != "" {
		if profileID == "" {
			return nil, ErrProfileRequired
		}
		return s.repo.ListManaged(ctx, userID, profileID, deviceID)
	}
	rows, err := s.repo.ListEphemeral(ctx, userID)
	if err != nil {
		return nil, err
	}
	return s.accessibleRows(ctx, rows, filter)
}

// CheckDownloadAllowed reports whether userID may download originals now,
// before any file is chosen: ErrFeatureDisabled or ErrDownloadNotAllowed when
// not. It is the check ResolveDirectFile starts with, for surfaces that
// advertise or hand out downloads without serving one themselves.
func (s *Service) CheckDownloadAllowed(ctx context.Context, userID int) error {
	_, _, err := s.downloadConfigForUser(ctx, userID, "")
	return err
}

// ServeDirect validates permissions and serves a file directly for browser
// download. No persistent download record is created.
func (s *Service) ServeDirect(ctx context.Context, w http.ResponseWriter, r *http.Request, userID, fileID int, format string, filter catalog.AccessFilter) error {
	target, err := s.ResolveDirectFile(ctx, userID, fileID, format, filter)
	if err != nil {
		return err
	}
	return s.sendHeld(ctx, w, r, directTransferKey(ctx, userID, target.MediaFileID), func(w http.ResponseWriter) error {
		notifyServeAuthorized(ctx, *target)
		return s.serveLocalFile(ctx, w, r, target.Path, s.AttachmentName(ctx, target), userID)
	})
}

// CheckDirectTransfer reports whether the account's download limits would
// admit a direct download of fileID by the client ctx names, without starting
// it.
func (s *Service) CheckDirectTransfer(ctx context.Context, userID, fileID int) error {
	if s.limiter == nil {
		return nil
	}
	return s.limiter.CheckTransfer(ctx, directTransferKey(ctx, userID, fileID))
}

// ResolveDirectFile authorizes a browser-style original download without
// writing response bytes. It is used by the API before minting a proxy token.
func (s *Service) ResolveDirectFile(ctx context.Context, userID, fileID int, format string, filter catalog.AccessFilter) (*FileTarget, error) {
	cfg, user, err := s.downloadConfigForUser(ctx, userID, "")
	if err != nil {
		return nil, err
	}
	if format != "" && format != FormatOriginal {
		return nil, ErrFormatUnavailable
	}
	file, err := s.fileRepo.GetByID(ctx, fileID)
	if err != nil {
		return nil, translateFileLookupError(err)
	}
	if file == nil || file.MissingSince != nil {
		return nil, catalog.ErrItemNotFound
	}
	if err := s.itemAccess.EnsureAccessible(ctx, file.ContentID, filter); err != nil {
		return nil, err
	}
	if !catalog.FileAllowedByAccess(file, filter) {
		return nil, catalog.ErrItemNotFound
	}
	// The original goes out unchanged, so the policy's download quality
	// ceiling, which a custom override can narrow, must admit its resolution,
	// as for a managed original. This route offers no other quality, so an
	// over-ceiling original is a policy refusal.
	if err := s.policy.ensureServedQualityAllowed(ctx, user, cfg, s.artifacts != nil, file, ""); err != nil {
		if errors.Is(err, ErrQualityUnavailable) {
			return nil, fmt.Errorf("original is above the download quality ceiling: %w", ErrDownloadNotAllowed)
		}
		return nil, err
	}
	return &FileTarget{Path: file.FilePath, MediaFileID: file.ID, ProxyEligible: s.proxyDeliveryAllowed(cfg)}, nil
}

// ServeFile serves a download's file. Managed entries (device header present)
// authorize on (user, profile, device); ephemeral rows authorize on the
// account and keep the queued→downloading→completed lifecycle. Both re-check
// the requesting profile's content access before serving. The ephemeral path
// never serves a managed row, and vice versa.
func (s *Service) ServeFile(ctx context.Context, w http.ResponseWriter, r *http.Request, userID int, profileID, deviceID, downloadID string, filter catalog.AccessFilter) error {
	if deviceID != "" {
		target, err := s.ResolveManagedFile(ctx, userID, profileID, deviceID, downloadID, filter)
		if err != nil {
			return err
		}
		key := TransferKey{UserID: userID, ProfileID: profileID, ClientKey: deviceID, MediaFileID: target.MediaFileID, DownloadID: downloadID}
		return s.sendHeld(ctx, w, r, key, func(w http.ResponseWriter) error {
			notifyServeAuthorized(ctx, *target)
			return s.serveFileTarget(ctx, w, r, target, userID)
		})
	}

	// Re-check policy — admin may have disabled downloads or revoked permission.
	if _, _, err := s.downloadConfigForUser(ctx, userID, deviceID); err != nil {
		return err
	}

	dl, err := s.repo.GetByID(ctx, downloadID)
	if err != nil {
		return err
	}
	if dl.UserID != userID || dl.IsManaged() {
		return ErrNotFound // don't reveal existence; ephemeral path never serves managed rows
	}
	// Account-level rows are shared by every profile on the account, so the
	// requesting profile's content scope (library and maturity) must admit
	// the item before any status change or bytes.
	if err := s.itemAccess.EnsureAccessible(ctx, dl.ContentID, filter); err != nil {
		return err
	}
	if dl.Status == StatusCancelled || dl.Status == StatusFailed {
		return fmt.Errorf("download is %s: %w", dl.Status, ErrDownloadNotActive)
	}

	if dl.Status == StatusPreparing {
		return fmt.Errorf("download is preparing: %w", ErrDownloadNotActive)
	}
	key := directTransferKey(ctx, userID, dl.MediaFileID)
	key.DownloadID = dl.ID
	return s.sendHeld(ctx, w, r, key, func(w http.ResponseWriter) error {
		return s.serveAccountDownload(ctx, w, r, dl, userID, filter)
	})
}

// serveAccountDownload serves an authorized account-level row and moves it
// through queued, downloading and completed.
func (s *Service) serveAccountDownload(ctx context.Context, w http.ResponseWriter, r *http.Request, dl *Download, userID int, filter catalog.AccessFilter) error {
	// A HEAD probe sends no bytes, so it leaves the row alone: it neither
	// starts a transfer nor renews or fails one.
	probe := r.Method == http.MethodHead
	// Atomically transition queued → downloading for original rows. Artifact
	// (remux/transcode) rows are already ready by the time bytes are served.
	if dl.Format == FormatOriginal && dl.Status == StatusQueued && !probe {
		if err := s.repo.TransitionStatus(ctx, dl.ID, StatusQueued, StatusDownloading, 0, nil); err != nil {
			if errors.Is(err, ErrStatusConflict) {
				return fmt.Errorf("download already in progress: %w", ErrDownloadNotActive)
			}
			slog.WarnContext(ctx, "failed to transition download to downloading", "component", "downloads", "download_id", dl.ID, "error", err)
		}
	}
	if dl.Format == FormatOriginal && dl.Status == StatusDownloading && !probe {
		if err := s.continueTransfer(ctx, dl.ID); err != nil {
			return err
		}
	}

	stopRenewing := func() {}
	if !probe {
		stopRenewing = s.renewTransferLease(ctx, dl)
	}
	response := &observedDownloadResponse{ResponseWriter: w}
	err := s.serveDownloadBytes(ctx, response, r, dl, userID, filter)
	stopRenewing()
	if err != nil {
		if dl.Format == FormatOriginal && !probe {
			failureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			updateErr := s.repo.TransitionStatus(failureCtx, dl.ID, StatusDownloading, StatusFailed, 0, nil)
			cancel()
			if updateErr != nil && !errors.Is(updateErr, ErrStatusConflict) {
				slog.ErrorContext(ctx, "failed to mark download as failed", "component", "downloads", "download_id", dl.ID, "error", updateErr)
			}
		}
		return err
	}
	// A HEAD, a partial range or a bodyless answer (304, 416) proves nothing
	// was downloaded; the row stays as it is until a response delivers the
	// whole file.
	if !response.deliveredWholeFile(r) {
		return nil
	}

	// The client may hang up as soon as it has the last byte; the file was
	// still delivered, so the row is finalized after the request ends.
	completionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	now := time.Now()
	if err := s.repo.UpdateStatus(completionCtx, dl.ID, StatusCompleted, dl.FileSize, &now); err != nil {
		slog.ErrorContext(ctx, "failed to mark download as completed", "component", "downloads", "download_id", dl.ID, "error", err)
	}
	return nil
}

// continueTransfer admits another request for an account-level row that is
// already transferring only while its lease holds. Renewing the lease is the
// check, so two requests racing on a lapsed row both see it lapse. A transfer
// whose lease lapsed died with the process serving it; like a transfer that
// stops in-process, it fails and isn't served again, and the client starts a
// new download, which the concurrent limit admits.
func (s *Service) continueTransfer(ctx context.Context, id string) error {
	live, err := s.repo.RenewTransferLease(ctx, id)
	if err != nil || live {
		return err
	}
	if _, err := s.repo.FailLapsedTransfer(ctx, id); err != nil {
		return err
	}
	return fmt.Errorf("download transfer is no longer active: %w", ErrDownloadNotActive)
}

// renewTransferLease keeps an account-level original row servable while this
// process serves its bytes (see transferLease), and returns the function that
// stops renewing. A transfer that dies with the process stops renewing with it,
// so its row lapses on every node without a startup reset.
func (s *Service) renewTransferLease(ctx context.Context, dl *Download) (stop func()) {
	if dl.Format != FormatOriginal {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(transferLeaseRenewal)
		defer ticker.Stop()
		for {
			if _, err := s.repo.RenewTransferLease(ctx, dl.ID); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "failed to renew download transfer lease", "component", "downloads", "download_id", dl.ID, "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// ResolveManagedFile authorizes a managed entry on (user, profile, device),
// re-checks current policy and content access, and returns the source/artifact
// path for trusted proxy delegation.
func (s *Service) ResolveManagedFile(ctx context.Context, userID int, profileID, deviceID, downloadID string, filter catalog.AccessFilter) (*FileTarget, error) {
	cfg, _, err := s.downloadConfigForUser(ctx, userID, deviceID)
	if err != nil {
		return nil, err
	}
	if profileID == "" {
		return nil, ErrProfileRequired
	}
	dl, err := s.repo.GetManagedByID(ctx, downloadID, userID, profileID, deviceID)
	if err != nil {
		return nil, err
	}
	if dl.Status == StatusRevoked {
		return nil, fmt.Errorf("download is revoked: %w", ErrDownloadNotActive)
	}
	// A download id alone never authorizes access: re-check the requesting
	// profile's content/library scope before serving any bytes.
	if err := s.itemAccess.EnsureAccessible(ctx, dl.ContentID, filter); err != nil {
		return nil, err
	}
	proxyEligible := s.proxyDeliveryAllowed(cfg)
	target, err := s.resolveDownloadBytesTarget(ctx, dl, filter, proxyEligible, proxyEligible)
	if err != nil {
		return nil, err
	}
	// Only a request that will be served counts as seeing the device.
	s.recordFileRequestAddress(ctx, dl)
	return target, nil
}

// recordFileRequestAddress records where an authorized file request came
// from as the entry's last_client_ip. Every delivery path authorizes here on
// the API server, including the one that redirects the bytes to a node, so the
// address is the device's as the trusted proxies resolve it, never a node's.
// It writes only when staleLastClientIP says so: range requests from the
// same address cost no write. A failed write never fails the transfer.
func (s *Service) recordFileRequestAddress(ctx context.Context, dl *Download) {
	ip := clientAddress(ctx)
	if !staleLastClientIP(dl, ip, time.Now()) {
		return
	}
	if err := s.repo.RecordLastClientIP(ctx, dl.ID, ip); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "failed to record a download's client address", "component", "downloads", "download_id", dl.ID, "error", err)
	}
}

// PatchStatus lets a client confirm a managed entry's local state
// (downloading/completed), authorized on (user, profile, device).
func (s *Service) PatchStatus(ctx context.Context, userID int, profileID, deviceID, downloadID, status string) error {
	if deviceID == "" || profileID == "" {
		return ErrProfileRequired
	}
	switch status {
	case StatusDownloading, StatusCompleted:
	default:
		return ErrInvalidStatus
	}
	var completedAt *time.Time
	if status == StatusCompleted {
		now := time.Now()
		completedAt = &now
	}
	return s.repo.UpdateManagedStatus(ctx, downloadID, userID, profileID, deviceID, status, completedAt)
}

// Delete removes a managed entry (authorized on user, profile, device) or
// cancels/deletes an ephemeral row the requesting profile may open. Each path
// is scoped to its own row mode so neither can touch the other's rows.
func (s *Service) Delete(ctx context.Context, userID int, profileID, deviceID, downloadID string, filter catalog.AccessFilter) error {
	if deviceID != "" {
		if profileID == "" {
			return ErrProfileRequired
		}
		// Read first only to tell admin listeners which preparation lost a
		// requester; DeleteManaged remains the authorization and the write.
		before, _ := s.repo.GetByID(ctx, downloadID)
		if err := s.repo.DeleteManaged(ctx, downloadID, userID, profileID, deviceID); err != nil {
			return err
		}
		s.notifyPreparationRequesters(ctx, before)
		s.artifacts.stopAbandonedPreparations(ctx, before)
		return nil
	}

	dl, err := s.repo.GetByID(ctx, downloadID)
	if err != nil {
		return err
	}
	if dl.UserID != userID || dl.IsManaged() {
		return ErrNotFound
	}
	// Account-level rows are shared by every profile on the account, so only
	// a profile whose content scope admits the item may cancel or remove one.
	// A refusal answers as a missing row does.
	if err := s.itemAccess.EnsureAccessible(ctx, dl.ContentID, filter); err != nil {
		if errors.Is(err, catalog.ErrItemNotFound) {
			return ErrNotFound
		}
		return err
	}
	switch dl.Status {
	case StatusQueued, StatusDownloading:
		err = s.repo.CancelByID(ctx, downloadID, userID)
	default:
		err = s.repo.Delete(ctx, downloadID, userID)
	}
	if err == nil {
		s.notifyPreparationRequesters(ctx, dl)
		s.artifacts.stopAbandonedPreparations(ctx, dl)
	}
	return err
}

// bulkQuality validates a season/series request's quality. Only a native
// managed batch may ask for a bitrate preset; ephemeral and v1 batches stay
// original-only.
func bulkQuality(req CreateRequest) (string, error) {
	quality := normalizeQuality(req.Quality)
	if !ValidQuality(quality) {
		return "", ErrInvalidQuality
	}
	if quality != QualityOriginal && (!req.BulkQuality || req.DeviceID == "") {
		return "", ErrBulkQualityUnavailable
	}
	return quality, nil
}

func originalDecision() QualityDecision {
	return QualityDecision{
		RequestedQuality: QualityOriginal,
		EffectiveQuality: QualityOriginal,
		DeliveryFormat:   FormatOriginal,
	}
}

// translateFileLookupError maps a media-file lookup failure onto the catalog
// not-found sentinel the API problem mappers understand. The file repository
// reports a missing row as scanner.ErrFileNotFound; wrapping it opaquely made
// every request for an unknown file_id answer 500 instead of 404.
func translateFileLookupError(err error) error {
	if errors.Is(err, scanner.ErrFileNotFound) {
		return catalog.ErrItemNotFound
	}
	return fmt.Errorf("loading media file: %w", err)
}

// resolveFile returns the requested file, or the profile's preferred version
// of the movie or episode when the request names none (see versionPreference).
func (s *Service) resolveFile(ctx context.Context, userID int, req CreateRequest, filter catalog.AccessFilter) (*models.MediaFile, error) {
	// For an explicit episode and file, match against the same serving
	// files as automatic selection, including combined episodes.
	if req.FileID > 0 && (!req.StrictIdentity || req.EpisodeID == "") {
		file, err := s.fileRepo.GetByID(ctx, req.FileID)
		if err != nil {
			return nil, translateFileLookupError(err)
		}
		if file == nil || file.MissingSince != nil {
			return nil, catalog.ErrItemNotFound
		}
		return file, nil
	}

	var files []*models.MediaFile
	var err error
	itemID, seriesID := req.ContentID, ""
	if req.EpisodeID != "" {
		itemID, seriesID = req.EpisodeID, req.ContentID
		files, err = s.fileRepo.GetByEpisodeID(ctx, req.EpisodeID)
	} else {
		files, err = s.fileRepo.GetByContentID(ctx, req.ContentID)
	}
	if err != nil {
		return nil, fmt.Errorf("resolving files: %w", err)
	}
	if req.FileID > 0 {
		for _, file := range files {
			if file.ID == req.FileID && file.MissingSince == nil {
				return file, nil
			}
		}
		return nil, catalog.ErrItemNotFound
	}
	if len(files) == 0 {
		return nil, catalog.ErrItemNotFound
	}
	files = allowedCandidates(files, filter)
	if len(files) == 1 {
		return files[0], nil
	}
	return s.loadVersionPreference(ctx, userID, req.historyProfile(), seriesID, []string{itemID}).pick(itemID, files), nil
}

// historyProfile is the profile whose watch history picks a default version,
// or "" for the highest-resolution default.
func (r CreateRequest) historyProfile() string {
	if !r.VersionFromHistory {
		return ""
	}
	return r.ProfileID
}

// serveDownloadBytes serves the bytes for a download row: the prepared artifact
// for remux/transcode rows (which must be ready), or the source media file for
// original rows. Both paths mirror playback's per-file authorization
// (catalog.FileAllowedByAccess): library scope and the profile's max playback
// quality can change after a row was registered.
func (s *Service) serveDownloadBytes(ctx context.Context, w http.ResponseWriter, r *http.Request, dl *Download, userID int, filter catalog.AccessFilter) error {
	target, err := s.resolveDownloadBytesTarget(ctx, dl, filter, false, false)
	if err != nil {
		return err
	}
	notifyServeAuthorized(ctx, *target)
	return s.serveFileTarget(ctx, w, r, target, userID)
}

func (s *Service) resolveDownloadBytesTarget(ctx context.Context, dl *Download, filter catalog.AccessFilter, sourceProxyEligible, preparedProxyEligible bool) (*FileTarget, error) {
	file, err := s.fileRepo.GetByID(ctx, dl.MediaFileID)
	if err != nil {
		return nil, translateFileLookupError(err)
	}
	if file == nil {
		return nil, catalog.ErrItemNotFound
	}
	if dl.Format != FormatOriginal && dl.ArtifactID != "" {
		if s.artifacts == nil {
			return nil, ErrFormatUnavailable
		}
		artifact, err := s.artifacts.Ready(ctx, dl.ArtifactID)
		if err != nil {
			return nil, err
		}
		// An artifact is prepared from one file row. A download the scanner
		// parked on a retitle's stand-in still names the artifact of the row
		// it left, which now belongs to another title, so it is not served.
		if artifact.MediaFileID != dl.MediaFileID {
			return nil, catalog.ErrItemNotFound
		}
		// The quality ceiling applies to what is actually served — the prepared
		// artifact's resolution, not the source's (a 720p transcode of a 4K
		// source must stay downloadable under a 1080p ceiling).
		served := *file
		if artifact.Resolution != "" {
			served.Resolution = artifact.Resolution
		}
		if !catalog.FileAllowedByAccess(&served, filter) {
			return nil, catalog.ErrItemNotFound
		}
		expectedFingerprint := ""
		if artifactUsesExecutionFingerprint(artifact) {
			expectedFingerprint = artifact.ParamsHash
		}
		return &FileTarget{
			Path:                         artifact.OutputPath,
			DownloadID:                   dl.ID,
			MediaFileID:                  file.ID,
			EpisodeID:                    dl.EpisodeID,
			ArtifactID:                   artifact.ID,
			OriginNodeID:                 artifact.OriginNodeID,
			OriginNodeURL:                artifact.OriginNodeURL,
			OriginNodeGroup:              artifact.OriginNodeGroup,
			OriginArtifactID:             artifact.OriginArtifactID,
			ExpectedArtifactSize:         artifact.FileSize,
			ExpectedExecutionFingerprint: expectedFingerprint,
			ProxyEligible:                preparedProxyEligible,
		}, nil
	}
	if file.MissingSince != nil {
		return nil, catalog.ErrItemNotFound
	}
	if !catalog.FileAllowedByAccess(file, filter) {
		return nil, catalog.ErrItemNotFound
	}
	return &FileTarget{Path: file.FilePath, DownloadID: dl.ID, MediaFileID: file.ID, EpisodeID: dl.EpisodeID, ProxyEligible: sourceProxyEligible}, nil
}

// proxyDeliveryAllowed reports whether a download may go through a proxy. An
// uncapped one always may. A capped one may only when the caps are a shared
// budget that every proxy leases its bytes from (self/proxy/download-budget,
// which needs Redis); without one each proxy would pace by its own copy of
// the caps, so capped transfers stay on this server, which enforces them.
func (s *Service) proxyDeliveryAllowed(cfg config.DownloadConfig) bool {
	if cfg.ServerBandwidthBPS <= 0 && cfg.UserBandwidthBPS <= 0 {
		return true
	}
	return s.bandwidth.Shared()
}

// serveLocalFile serves the file at path, saved as name (the file's own name
// when name is empty).
func (s *Service) serveLocalFile(ctx context.Context, w http.ResponseWriter, r *http.Request, path, name string, userID int) error {
	f, err := fspath.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return catalog.ErrItemNotFound
		}
		return fmt.Errorf("opening file: %w", err)
	}
	defer func() { _ = f.Close() }()

	stat, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat file: %w", err)
	}

	etag, err := serveEntityTag(ctx, f, stat)
	if err != nil {
		// A file whose tag cannot be computed is still served: only the
		// validator is lost. The structured log never carries the media path.
		cause := err
		if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
			cause = pathErr.Err
		}
		slog.WarnContext(ctx, "download entity tag failed", "component", "downloads", "error", cause)
		etag = ""
	}

	if name == "" {
		name = path
	}
	w.Header().Set("Content-Disposition", attachmentDisposition(name))
	w.Header().Set("Content-Type", playback.MimeFromExtension(path))
	if etag != "" {
		w.Header().Set("ETag", etag)
	}

	var reader io.ReadSeeker = f
	if s.bandwidth != nil {
		reader = s.bandwidth.ThrottledReader(ctx, f, userID)
	}

	observed := &observedDownloadReader{ReadSeeker: reader}
	response := &observedDownloadResponse{ResponseWriter: w}
	http.ServeContent(response, r, stat.Name(), stat.ModTime(), observed)
	if transferErr := errors.Join(observed.readError(), response.err); transferErr != nil {
		return fmt.Errorf("%w: serving download: %w", ErrResponseCommitted, transferErr)
	}
	if r.Method != http.MethodHead && (response.status == http.StatusOK || response.status == http.StatusPartialContent) && response.expected >= 0 && response.written < response.expected {
		return fmt.Errorf("%w: serving download: %w", ErrResponseCommitted, io.ErrUnexpectedEOF)
	}
	return nil
}

// ServeContent does not return its copy error. Retain it so an interrupted
// transfer cannot be reported as completed or have a JSON error appended.
type observedDownloadReader struct {
	io.ReadSeeker
	mu  sync.Mutex
	err error
}

func (r *observedDownloadReader) Read(p []byte) (int, error) {
	n, err := r.ReadSeeker.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.mu.Lock()
		r.err = err
		r.mu.Unlock()
	}
	return n, err
}

func (r *observedDownloadReader) readError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Retain write failures and the declared byte count: ServeContent hides both
// copy failures and an early EOF. HEAD and non-body responses do not require
// the file's Content-Length to be written.
type observedDownloadResponse struct {
	http.ResponseWriter
	status   int
	expected int64
	written  int64
	err      error
}

func (w *observedDownloadResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *observedDownloadResponse) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.expected = -1
	if length, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64); err == nil {
		w.expected = length
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *observedDownloadResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.err = err
	}
	return n, err
}

// deliveredWholeFile reports whether a GET's response carried the entire file:
// a complete 200 body, or a 206 whose single range spans every byte.
func (w *observedDownloadResponse) deliveredWholeFile(r *http.Request) bool {
	if r.Method != http.MethodGet || w.err != nil {
		return false
	}
	switch w.status {
	case http.StatusOK:
		return w.expected < 0 || w.written == w.expected
	case http.StatusPartialContent:
		var first, last, size int64
		if _, err := fmt.Sscanf(w.Header().Get("Content-Range"), "bytes %d-%d/%d", &first, &last, &size); err != nil {
			return false
		}
		return first == 0 && last == size-1 && w.written == size
	}
	return false
}

// attachmentDisposition names the saved file in the header form proxy nodes
// use. A non-ASCII name goes out in the RFC 2231 filename* form rather than
// as raw UTF-8 in filename, which clients may misread.
func attachmentDisposition(path string) string {
	return mime.FormatMediaType("attachment", map[string]string{"filename": sanitizeFilename(fspath.Display(filepath.Base(path)))})
}

func (s *Service) serveFileTarget(ctx context.Context, w http.ResponseWriter, r *http.Request, target *FileTarget, userID int) error {
	if target == nil {
		return catalog.ErrItemNotFound
	}
	if target.OriginArtifactID == "" {
		return s.serveLocalFile(ctx, w, r, target.Path, s.AttachmentName(ctx, target), userID)
	}
	var keys nodeauth.Keyring
	if s.artifacts != nil {
		keys = s.artifacts.nodeKeys
	}
	if keys == nil {
		return errors.New("remote artifact credentials unavailable")
	}
	client := downloadprepare.HTTPPreparer{}
	resp, err := client.Open(ctx, target.OriginNodeURL, keys, target.OriginArtifactID, r.Method, r.Header)
	if err != nil {
		if transcodeproxy.NodeUnsignable(err) {
			// The node that holds the artifact has no key, or is no longer
			// registered at its URL: it is unavailable, not this server.
			transcodeproxy.WarnNodeUnsignable(ctx, "downloads", target.OriginNodeURL, err)
			return fmt.Errorf("%w: %w", ErrAssetUnavailable, err)
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if transcodeproxy.NodeRefusedRelay(resp.StatusCode) {
		// The client authenticated with this server; the node refused this
		// server's signature.
		transcodeproxy.WarnNodeRefusedRelay(ctx, "downloads", target.OriginNodeURL, resp.StatusCode, keys)
		return fmt.Errorf("%w: remote artifact node refused the relay", ErrAssetUnavailable)
	}
	if resp.StatusCode == http.StatusNotFound {
		artifact := &Artifact{
			ID:               target.ArtifactID,
			OriginNodeID:     target.OriginNodeID,
			OriginNodeURL:    target.OriginNodeURL,
			OriginNodeGroup:  target.OriginNodeGroup,
			OriginArtifactID: target.OriginArtifactID,
		}
		if _, err := s.artifacts.requeueRemoteArtifactExactNow(ctx, artifact, "remote output missing"); err != nil {
			return err
		}
		return fmt.Errorf("remote artifact was missing and preparation was requeued: %w", ErrDownloadNotActive)
	}
	if !downloadprepare.RelayStatusAllowed(resp.StatusCode) {
		return fmt.Errorf("remote artifact node returned %d", resp.StatusCode)
	}
	if target.ExpectedExecutionFingerprint != "" {
		attestation, attestationErr := downloadprepare.ResultFromHeaders(resp.Header)
		if attestationErr != nil || attestation.ExecutionFingerprint != target.ExpectedExecutionFingerprint || attestation.FileSize != target.ExpectedArtifactSize {
			artifact := &Artifact{ID: target.ArtifactID, OriginNodeID: target.OriginNodeID, OriginNodeURL: target.OriginNodeURL, OriginNodeGroup: target.OriginNodeGroup, OriginArtifactID: target.OriginArtifactID}
			if _, err := s.artifacts.requeueRemoteArtifactExactNow(ctx, artifact, "remote output attestation mismatch"); err != nil {
				return err
			}
			return fmt.Errorf("remote artifact attestation mismatch: %w", ErrDownloadNotActive)
		}
	}
	// Preserve an origin-provided disposition, but supply the same sanitized
	// attachment filename as local delivery when the node omits one.
	if strings.TrimSpace(target.Path) != "" {
		w.Header().Set("Content-Disposition", attachmentDisposition(s.AttachmentName(ctx, target)))
	}
	downloadprepare.CopyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return nil
	}
	var reader io.Reader = resp.Body
	if s.bandwidth != nil {
		reader = s.bandwidth.ThrottledStreamReader(ctx, reader, userID)
	}
	if _, err := io.Copy(w, reader); err != nil {
		// Headers and a partial body are already committed, so returning an error
		// normally makes an API handler append JSON to the media response. Return a
		// committed-response sentinel so lifecycle state records the failed transfer
		// while the handler leaves the partial media response untouched.
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "remote download artifact relay interrupted", "component", "downloads", "artifact_id", target.OriginArtifactID, "error", err)
		}
		return fmt.Errorf("%w: relaying remote artifact: %w", ErrResponseCommitted, err)
	}
	return nil
}

func sanitizeFilename(name string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', '"', '<', '>', '|', '?', '*', ':':
			return '_'
		}
		return r
	}, name)
}
