package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdkcapability "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/capability"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/uploads"
)

const (
	maxPluginUploadSize      = 256 << 20
	maxPluginUploadChunkSize = 1 << 20
	defaultPluginChunkSize   = 512 << 10
)

type PluginHandler struct {
	repositories  *plugins.RepositoryStore
	installations *plugins.InstallationStore
	configs       *plugins.RuntimeConfigStore
	service       *plugins.Service
	// stopForTest replaces service.Stop in tests that must see whether a
	// refused change stopped the plugin; nil in production.
	stopForTest   func(installationID int) error
	userConfig    *plugins.UserConfigStore
	proxy         *plugins.HTTPProxy
	chainRepo     *metadata.ChainRepository
	imageResolver *metadata.PluginImageResolver
	uploads       *uploads.Manager
	restartStatus *ServerRestartStatusTracker
	// authProvidersChanged rebuilds the sign-in provider registry on every
	// node after an auth binding write; nil when sign-in is not wired.
	authProvidersChanged func(context.Context)
	// groupMappings moves the accounts a sign-in provider's group rules
	// placed to its fallback access group when the provider stops signing
	// people in (auth.ProviderRecheck); nil when sign-in is not wired.
	groupMappings GroupMappingReleaser
	// pluginTasksChanged re-syncs plugin tasks on every API server after a
	// task binding write; nil when no task manager is wired, and then a
	// binding applies at the next restart.
	pluginTasksChanged func(context.Context)
	// seedPlacement resolves a provider's chain placement; nil uses
	// metadata.LookupSeedPlacementChecked. Tests replace it.
	seedPlacement seedPlacementLookup
}

// SetAuthProvidersChanged registers the callback an auth binding write runs
// so sign-in providers change without a restart.
func (h *PluginHandler) SetAuthProvidersChanged(fn func(context.Context)) {
	if h != nil {
		h.authProvidersChanged = fn
	}
}

// GroupMappingReleaser empties a sign-in provider's access-group tiers
// (auth.ProviderRecheck).
type GroupMappingReleaser interface {
	ReleaseGroupMapping(ctx context.Context, installationID int) error
	GroupMappingInUse(ctx context.Context, installationID int) (bool, error)
}

// SetGroupMappingRelease registers the release a sign-in provider's
// group-mapped accounts get when the provider is disabled or removed.
func (h *PluginHandler) SetGroupMappingRelease(releaser GroupMappingReleaser) {
	if h != nil {
		h.groupMappings = releaser
	}
}

// releaseProviderGroups empties the provider's access-group tiers once a
// change that stops it signing people in has committed, so no tier outlives
// the provider that granted it. The change stands if this fails; the error
// asks the administrator to turn the rules off by hand.
func (h *PluginHandler) releaseProviderGroups(ctx context.Context, id int) error {
	if h == nil || h.groupMappings == nil {
		return nil
	}
	if err := h.groupMappings.ReleaseGroupMapping(ctx, id); err != nil {
		return fmt.Errorf("the change was saved, but moving the accounts the provider's group rules placed failed; turn the rules off to retry: %w", err)
	}
	return nil
}

func (h *PluginHandler) notifyAuthProvidersChanged(ctx context.Context) {
	if h != nil && h.authProvidersChanged != nil {
		h.authProvidersChanged(ctx)
	}
}

// SetPluginTasksChanged registers the callback a task binding write runs so
// the binding applies without a restart.
func (h *PluginHandler) SetPluginTasksChanged(fn func(context.Context)) {
	if h != nil {
		h.pluginTasksChanged = fn
	}
}

// applyTaskBinding applies a stored task binding and reports whether a
// restart is still needed for it to take effect.
func (h *PluginHandler) applyTaskBinding(ctx context.Context) (restartRequired bool) {
	if h.pluginTasksChanged == nil {
		h.restartStatus.MarkRequired("plugin_task_binding")
		return true
	}
	h.pluginTasksChanged(ctx)
	return false
}

func NewPluginHandler(
	repositories *plugins.RepositoryStore,
	installations *plugins.InstallationStore,
	configs *plugins.RuntimeConfigStore,
	service *plugins.Service,
	userConfig *plugins.UserConfigStore,
	proxy *plugins.HTTPProxy,
	chainRepo *metadata.ChainRepository,
	imageResolver *metadata.PluginImageResolver,
	restartStatus *ServerRestartStatusTracker,
) *PluginHandler {
	return &PluginHandler{
		repositories:  repositories,
		installations: installations,
		configs:       configs,
		service:       service,
		userConfig:    userConfig,
		proxy:         proxy,
		chainRepo:     chainRepo,
		imageResolver: imageResolver,
		restartStatus: restartStatus,
		uploads: uploads.NewManager(uploads.ManagerOptions{
			MaxSize:      maxPluginUploadSize,
			MaxChunkSize: maxPluginUploadChunkSize,
		}),
	}
}

type PluginCatalogEntryView struct {
	RepositoryID       int                      `json:"repository_id"`
	PluginID           string                   `json:"plugin_id"`
	Version            string                   `json:"version"`
	ArchiveURL         string                   `json:"archive_url"`
	SourceKind         string                   `json:"source_kind"`
	RepositoryName     string                   `json:"repository_name"`
	RepoURL            string                   `json:"repo_url,omitempty"`
	Presentation       *PluginPresentationView  `json:"presentation,omitempty"`
	Capabilities       []PluginCapabilityView   `json:"capabilities"`
	GlobalConfigSchema []PluginConfigSchemaView `json:"global_config_schema"`
	UserConfigSchema   []PluginConfigSchemaView `json:"user_config_schema"`
	Routes             []PluginRouteView        `json:"routes"`
	Assets             []PluginAssetView        `json:"assets"`
	Metadata           map[string]any           `json:"metadata,omitempty"`
}

type PluginInstallationView struct {
	ID                 int                      `json:"id"`
	RepositoryID       *int                     `json:"repository_id,omitempty"`
	PluginID           string                   `json:"plugin_id"`
	Version            string                   `json:"version"`
	InstallPath        string                   `json:"install_path"`
	Enabled            bool                     `json:"enabled"`
	Kind               string                   `json:"kind"`
	UpdatePolicy       string                   `json:"update_policy"`
	AvailableVersion   *string                  `json:"available_version,omitempty"`
	SourceKind         string                   `json:"source_kind"`
	RepositoryName     string                   `json:"repository_name,omitempty"`
	RepoURL            string                   `json:"repo_url,omitempty"`
	Presentation       *PluginPresentationView  `json:"presentation,omitempty"`
	UpdatesPaused      bool                     `json:"updates_paused"`
	Capabilities       []PluginCapabilityView   `json:"capabilities"`
	GlobalConfigSchema []PluginConfigSchemaView `json:"global_config_schema"`
	UserConfigSchema   []PluginConfigSchemaView `json:"user_config_schema"`
	Routes             []PluginRouteView        `json:"routes"`
	Assets             []PluginAssetView        `json:"assets"`
	Metadata           map[string]any           `json:"metadata,omitempty"`
	GlobalConfigs      []PluginConfigValueView  `json:"global_configs"`
	AuthBindings       []PluginAuthBindingView  `json:"auth_bindings"`
	TaskBindings       []PluginTaskBindingView  `json:"task_bindings"`
	CreatedAt          time.Time                `json:"created_at"`
	UpdatedAt          time.Time                `json:"updated_at"`
	// Runtime is the process state the v2 contract exposes as `runtime`. The
	// frozen v1 bridge does not carry it.
	Runtime *PluginRuntimeView `json:"-"`
	// UpdateFailure is the last refused automatic update, exposed by v2 as
	// `update_failure`. The frozen v1 bridge does not carry it.
	UpdateFailure *plugins.UpdateFailure `json:"-"`
	// Signature is the release signature check recorded at install, exposed
	// by v2 as `signature`. The frozen v1 bridge does not carry it.
	Signature plugins.Signature `json:"-"`
	// ConnectionCheckSupported reports whether the config test endpoint has
	// a check to run for this plugin, exposed by v2 as
	// `connection_check_supported`. The frozen v1 bridge does not carry it.
	ConnectionCheckSupported bool                       `json:"-"`
	ProvisionOwnership       plugins.ProvisionOwnership `json:"-"`
}

// PluginRuntimeView is one installation's process state. Resident marks a
// plugin the supervisor keeps running (network access providers); State is
// the supervisor's machine for those and running, stopped, or failed (the
// last launch on this host failed, LastError says why) for lazily started
// plugins.
type PluginRuntimeView struct {
	Resident      bool
	State         string
	RestartCount  int
	LastError     string
	LastStartedAt *time.Time
	NextRestartAt *time.Time
}

type PluginPresentationView struct {
	DisplayName         string `json:"display_name"`
	Summary             string `json:"summary"`
	DescriptionMarkdown string `json:"description_markdown"`
	SetupMarkdown       string `json:"setup_markdown"`
	HomepageURL         string `json:"homepage_url"`
	SourceURL           string `json:"source_url"`
	SupportURL          string `json:"support_url"`
	ChangelogURL        string `json:"changelog_url"`
	PublisherName       string `json:"publisher_name"`
	PublisherURL        string `json:"publisher_url"`
	LicenseSPDX         string `json:"license_spdx"`
}

type PluginConfigSchemaView = plugins.ConfigSchemaView

type PluginCapabilityView struct {
	Type          string                   `json:"type"`
	ID            string                   `json:"id"`
	DisplayName   string                   `json:"display_name"`
	Description   string                   `json:"description"`
	Subscriptions []string                 `json:"subscriptions,omitempty"`
	ConfigSchema  []PluginConfigSchemaView `json:"config_schema,omitempty"`
	Metadata      map[string]any           `json:"metadata,omitempty"`
	// AuthModes are an auth_provider.v1 capability's sign-in modes. The v2
	// admin view derives the binding's sign-in URLs from them; the frozen
	// v1 projection does not carry them.
	AuthModes []string `json:"-"`
	// RequestRouter is a request_router.v1 capability's descriptor, nil when
	// the manifest declares none. The v2 admin view reads which connection
	// fields the plugin can do without from it; the frozen v1 projection does
	// not carry it.
	RequestRouter *pluginv1.RequestRouterDescriptor `json:"-"`
	// ScheduledTask is a scheduled_task.v1 capability's descriptor, nil when
	// the manifest declares none. The v2 admin view reports its default
	// schedule; the frozen v1 projection does not carry it.
	ScheduledTask *pluginv1.ScheduledTaskDescriptor `json:"-"`
}

type PluginRouteView struct {
	ID              string `json:"id"`
	Method          string `json:"method"`
	Path            string `json:"path"`
	Access          string `json:"access"`
	Navigable       bool   `json:"navigable"`
	NavigationLabel string `json:"navigation_label"`
	NavigationKind  string `json:"navigation_kind"`
	StaticAsset     bool   `json:"static_asset"`
}

type PluginAssetView struct {
	Path        string `json:"path"`
	ContentType string `json:"content_type"`
	Integrity   string `json:"integrity"`
}

type PluginConfigValueView struct {
	Key               string         `json:"key"`
	Value             map[string]any `json:"value"`
	ConfiguredSecrets []string       `json:"configured_secrets,omitempty"`
}

type PluginAuthBindingView struct {
	CallbackMode  string    `json:"-"`
	CapabilityID  string    `json:"capability_id"`
	Enabled       bool      `json:"enabled"`
	DisplayOrder  int       `json:"display_order"`
	AutoProvision bool      `json:"auto_provision"`
	DefaultLogin  bool      `json:"default_login"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type PluginTaskBindingView struct {
	CapabilityID string         `json:"capability_id"`
	Enabled      bool           `json:"enabled"`
	Trigger      map[string]any `json:"trigger"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

type PluginUserSettingsView struct {
	ID               int                      `json:"id"`
	PluginID         string                   `json:"plugin_id"`
	Version          string                   `json:"version"`
	UserConfigSchema []PluginConfigSchemaView `json:"user_config_schema"`
	Routes           []PluginRouteView        `json:"routes"`
	Assets           []PluginAssetView        `json:"assets"`
	// Category is the manifest's optional slash-delimited grouping path
	// (e.g. "Tools/Utilities") used to group plugin entries in the
	// user-facing Apps navigation. Empty (omitted) when the manifest
	// declares no category. Additive-only per v1 API rules.
	Category string `json:"category,omitempty"`
}

// ListAdminPluginCatalog fetches every enabled repository index and returns
// the discoverable catalog, one entry per plugin ID. Both listeners read this
// one projection. The fetch is a live remote read and records last_fetched_at
// on each repository it reaches.
func (h *PluginHandler) ListAdminPluginCatalog(ctx context.Context) ([]PluginCatalogEntryView, error) {
	if h == nil || h.service == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Plugin service not configured")
	}
	entries, err := h.service.FetchCatalog(ctx)
	if err != nil {
		return nil, err
	}
	response := make([]PluginCatalogEntryView, 0, len(entries))
	for _, entry := range entries {
		response = append(response, pluginCatalogEntryView(entry))
	}
	return response, nil
}

func pluginCatalogEntryView(entry plugins.CatalogEntry) PluginCatalogEntryView {
	presentation := toPluginPresentationJSON(entry.Manifest.GetPresentation())
	repoURL := entry.RepoURL
	if repoURL == "" && presentation != nil {
		repoURL = presentation.SourceURL
	}
	return PluginCatalogEntryView{
		RepositoryID:       entry.RepositoryID,
		PluginID:           entry.Manifest.GetPluginId(),
		Version:            entry.Manifest.GetVersion(),
		ArchiveURL:         entry.ArchiveURL,
		SourceKind:         entry.SourceKind,
		RepositoryName:     entry.RepositoryDisplayName,
		RepoURL:            repoURL,
		Presentation:       presentation,
		Capabilities:       capabilitiesToJSON(entry.Manifest.GetCapabilities()),
		GlobalConfigSchema: configSchemasToJSON(entry.Manifest.GetGlobalConfigSchema()),
		UserConfigSchema:   configSchemasToJSON(entry.Manifest.GetUserConfigSchema()),
		Routes:             routesToJSON(entry.Manifest.GetHttpRoutes()),
		Assets:             assetsToJSON(entry.Manifest.GetAssets()),
		Metadata:           structToMap(entry.Manifest.GetMetadata()),
	}
}

// ListAdminPluginInstallations returns every manageable installation with its
// manifest surface, redacted global configuration and bindings. The reserved
// builtin row is excluded. Both listeners read this one projection, so the
// secret redaction in configValuesToJSON applies to each.
func (h *PluginHandler) ListAdminPluginInstallations(ctx context.Context) ([]PluginInstallationView, error) {
	if h == nil || h.installations == nil || h.repositories == nil || h.configs == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Plugin stores not configured")
	}
	installations, err := h.installations.List(ctx)
	if err != nil {
		return nil, err
	}
	return h.buildInstallationResponses(ctx, installations)
}

// installUploadedPlugin installs the upload in file. A zip archive is
// installed from path, which names the same file, because the archive
// installer reads by path; a bare binary is read from file itself, so the
// binary that gets executed is the one that was uploaded.
func (h *PluginHandler) installUploadedPlugin(ctx context.Context, file *os.File, path string) (*plugins.InstallResult, error) {
	zipUpload, err := isZipUploadFile(file)
	if err != nil {
		return nil, err
	}
	if zipUpload {
		return h.service.InstallLocal(ctx, plugins.InstallArchiveRequest{
			ArchivePath: path,
		})
	}

	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("read uploaded plugin binary: %w", err)
	}
	return h.service.InstallBinaryUpload(ctx, io.NewSectionReader(file, 0, info.Size()))
}

// syncMetadataProviders appends any metadata_provider.v1 capabilities from the
// given installation to all existing library chains.
func (h *PluginHandler) syncMetadataProviders(ctx context.Context, installation *plugins.Installation) {
	if h.chainRepo == nil {
		return
	}

	caps, err := h.installations.ListCapabilities(ctx, installation.ID)
	if err != nil {
		slog.ErrorContext(ctx, "listing capabilities for metadata provider sync", "component", "api",
			"installation_id", installation.ID, "error", err)
		return
	}

	for _, cap := range caps {
		if cap.Type != "metadata_provider.v1" {
			continue
		}
		if err := h.chainRepo.AppendProviderToAllChains(ctx, installation.ID, cap.ID, func(level string) metadata.SeedPlacement {
			return metadata.LookupSeedPlacement(ctx, h.chainRepo.Pool(), installation.ID, cap.ID, level)
		}); err != nil {
			slog.WarnContext(ctx, "failed to append provider to library chains", "component", "api",
				"installation_id", installation.ID,
				"capability_id", cap.ID,
				"error", err)
		}
	}
}

// addMetadataProvidersToChains is the restore's provider-chain sync: unlike
// an admin upload's best-effort syncMetadataProviders, a placement lookup
// that fails appends nothing and is returned, so the restore keeps its
// follow-up and retries instead of saving a fallback placement.
func (h *PluginHandler) addMetadataProvidersToChains(ctx context.Context, installation *plugins.Installation) error {
	if h.chainRepo == nil {
		return nil
	}

	caps, err := h.installations.ListCapabilities(ctx, installation.ID)
	if err != nil {
		return fmt.Errorf("listing capabilities for metadata provider sync: %w", err)
	}

	lookup := h.seedPlacement
	if lookup == nil {
		lookup = metadata.LookupSeedPlacementChecked
	}
	var errs []error
	for _, cap := range caps {
		if cap.Type != "metadata_provider.v1" {
			continue
		}
		if err := h.chainRepo.AppendProviderToAllChainsChecked(ctx, installation.ID, cap.ID, func(level string) (metadata.SeedPlacement, error) {
			return lookup(ctx, h.chainRepo.Pool(), installation.ID, cap.ID, level)
		}); err != nil {
			errs = append(errs, fmt.Errorf("appending provider %s to library chains: %w", cap.ID, err))
		}
	}
	return errors.Join(errs...)
}

func isZipUpload(data []byte) bool {
	if len(data) < 4 {
		return false
	}

	return bytes.Equal(data[:4], []byte("PK\x03\x04")) ||
		bytes.Equal(data[:4], []byte("PK\x05\x06")) ||
		bytes.Equal(data[:4], []byte("PK\x07\x08"))
}

func isZipUploadFile(file io.ReaderAt) (bool, error) {
	var header [4]byte
	n, err := file.ReadAt(header[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read uploaded plugin header: %w", err)
	}
	return isZipUpload(header[:n]), nil
}

func uploadErrorResponse(err error) (int, string) {
	var maxBytesErr *http.MaxBytesError
	switch {
	case errors.As(err, &maxBytesErr), errors.Is(err, uploads.ErrTooLarge):
		return http.StatusRequestEntityTooLarge, "Upload exceeds the maximum allowed size"
	case errors.Is(err, uploads.ErrNotFound):
		return http.StatusNotFound, "Upload session not found"
	case errors.Is(err, uploads.ErrExpired):
		return http.StatusGone, "Upload session expired"
	case errors.Is(err, uploads.ErrIncomplete):
		return http.StatusConflict, "Upload session is incomplete"
	case errors.Is(err, uploads.ErrAlreadyCompleted):
		return http.StatusConflict, "Upload session is already complete"
	case errors.Is(err, uploads.ErrChunkBusy):
		return http.StatusConflict, "This chunk is already being uploaded"
	case errors.Is(err, uploads.ErrInvalidChunk), errors.Is(err, uploads.ErrInvalidRequest):
		return http.StatusBadRequest, err.Error()
	default:
		return http.StatusInternalServerError, "Failed to process upload"
	}
}

// ErrPluginBuiltinInstallation reports a mutation aimed at the reserved
// builtin-host row, which no plugin-management route may modify (409).
var ErrPluginBuiltinInstallation = errors.New("builtin installation cannot be modified")

// PluginConfigInput is one global configuration entry write or probe.
type PluginConfigInput struct {
	Key          string
	Value        map[string]any
	ClearSecrets []string
}

// PluginConnectionCheckResult is the outcome of a configuration probe. A
// false Success carries the plugin's or validator's message; it is a
// completed check, not a transport failure.
type PluginConnectionCheckResult struct {
	Success bool
	Message string
	// Options are the choices the plugin offers for the entry's
	// dynamic_options fields, and FieldErrors what to change in it. Both are
	// keyed by field.
	Options     map[string][]plugins.ConfigOption
	FieldErrors map[string]string
}

// PluginAuthBindingInput is the whole-row auth binding assignment.
type PluginAuthBindingInput struct {
	CallbackMode  string
	CapabilityID  string
	Enabled       bool
	DisplayOrder  int
	AutoProvision bool
	DefaultLogin  bool
}

// PluginTaskBindingInput is the whole-row task binding assignment.
type PluginTaskBindingInput struct {
	Enabled bool
	Trigger map[string]any
}

// pluginMutationTarget resolves an installation for a mutation: unknown
// rows are ErrInstallationNotFound and the reserved builtin row is refused.
func (h *PluginHandler) pluginMutationTarget(ctx context.Context, id int) error {
	if h == nil || h.installations == nil {
		return apiError(http.StatusServiceUnavailable, "unavailable", "Plugin stores not configured")
	}
	installation, err := h.installations.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if installation.IsBuiltin() {
		return ErrPluginBuiltinInstallation
	}
	return nil
}

// SetAdminPluginConfig validates and persists one global configuration
// entry, then stops the running plugin so it rebinds on next use. Both
// listeners call this seam. Errors: *plugins.ConfigValidationError,
// *plugins.ConnectionTestError when the plugin refuses the entry,
// plugins.ErrInstallationNotFound, ErrPluginBuiltinInstallation.
func (h *PluginHandler) SetAdminPluginConfig(ctx context.Context, id int, in PluginConfigInput) error {
	if h == nil || h.service == nil {
		return apiError(http.StatusServiceUnavailable, "unavailable", "Plugin service not configured")
	}
	if strings.TrimSpace(in.Key) == "" {
		return &plugins.ConfigValidationError{Message: "config key is required"}
	}
	if err := h.pluginMutationTarget(ctx, id); err != nil {
		return err
	}
	return h.service.SetGlobalConfigWithClears(ctx, id, in.Key, in.Value, in.ClearSecrets)
}

// AddAdminPluginConfigEntry adds an entry of a repeatable schema and returns
// its key. Errors as SetAdminPluginConfig.
func (h *PluginHandler) AddAdminPluginConfigEntry(ctx context.Context, id int, schemaKey string, value map[string]any) (string, error) {
	if h == nil || h.service == nil {
		return "", apiError(http.StatusServiceUnavailable, "unavailable", "Plugin service not configured")
	}
	if err := h.pluginMutationTarget(ctx, id); err != nil {
		return "", err
	}
	return h.service.AddGlobalConfigEntry(ctx, id, schemaKey, value)
}

// RemoveAdminPluginConfigEntry removes such an entry. Errors as
// SetAdminPluginConfig, and plugins.ErrConfigEntryNotFound.
func (h *PluginHandler) RemoveAdminPluginConfigEntry(ctx context.Context, id int, key string) error {
	if h == nil || h.service == nil {
		return apiError(http.StatusServiceUnavailable, "unavailable", "Plugin service not configured")
	}
	if err := h.pluginMutationTarget(ctx, id); err != nil {
		return err
	}
	return h.service.RemoveGlobalConfigEntry(ctx, id, key)
}

// TestAdminPluginConfig probes one prospective configuration by starting a
// temporary plugin instance and running its connection check. Errors:
// plugins.ErrInstallationNotFound, ErrPluginBuiltinInstallation; a failed
// probe is a Success=false result, not an error.
func (h *PluginHandler) TestAdminPluginConfig(ctx context.Context, id int, in PluginConfigInput) (PluginConnectionCheckResult, error) {
	if h == nil || h.service == nil {
		return PluginConnectionCheckResult{}, apiError(http.StatusServiceUnavailable, "unavailable", "Plugin service not configured")
	}
	if strings.TrimSpace(in.Key) == "" {
		return PluginConnectionCheckResult{}, &plugins.ConfigValidationError{Message: "config key is required"}
	}
	if err := h.pluginMutationTarget(ctx, id); err != nil {
		return PluginConnectionCheckResult{}, err
	}
	options, err := h.service.TestGlobalConfigWithClears(ctx, id, in.Key, in.Value, in.ClearSecrets)
	var connectionErr *plugins.ConnectionTestError
	switch {
	case err == nil:
		return PluginConnectionCheckResult{Success: true, Message: "Connection successful.", Options: options}, nil
	case errors.As(err, &connectionErr):
		return PluginConnectionCheckResult{Success: false, Message: connectionErr.Error(), Options: connectionErr.Options, FieldErrors: connectionErr.Fields}, nil
	default:
		return PluginConnectionCheckResult{}, err
	}
}

// SetAdminPluginAuthBinding replaces one auth binding row; the sign-in
// providers rebuild on every node without a restart. Errors:
// plugins.ErrInstallationNotFound, ErrPluginBuiltinInstallation,
// plugins.ErrAuthProviderAlreadyEnabled.
func (h *PluginHandler) SetAdminPluginAuthBinding(ctx context.Context, id int, in PluginAuthBindingInput) error {
	if h == nil || h.configs == nil {
		return apiError(http.StatusServiceUnavailable, "unavailable", "Plugin stores not configured")
	}
	if err := h.pluginMutationTarget(ctx, id); err != nil {
		return err
	}
	if err := h.configs.UpsertAuthBinding(ctx, plugins.AuthBinding{InstallationID: id, CapabilityID: in.CapabilityID, Enabled: in.Enabled, DisplayOrder: in.DisplayOrder, AutoProvision: in.AutoProvision, DefaultLogin: in.DefaultLogin, CallbackMode: in.CallbackMode}); err != nil {
		return err
	}
	h.notifyAuthProvidersChanged(ctx)
	if !in.Enabled {
		return h.releaseProviderGroups(ctx, id)
	}
	return nil
}

// TestAdminPluginAuthConnection runs the auth plugin's connection test on
// staged configuration. Errors: plugins.ErrInstallationNotFound,
// ErrPluginBuiltinInstallation, plugins.ErrInstallationDisabled,
// plugins.ErrAuthConnectionTestUnsupported, *plugins.ConfigValidationError.
func (h *PluginHandler) TestAdminPluginAuthConnection(ctx context.Context, id int, capabilityID string, staged []plugins.StagedConfig) (plugins.AuthConnectionTestResult, error) {
	if h == nil || h.service == nil {
		return plugins.AuthConnectionTestResult{}, apiError(http.StatusServiceUnavailable, "unavailable", "Plugin service not configured")
	}
	if err := h.pluginMutationTarget(ctx, id); err != nil {
		return plugins.AuthConnectionTestResult{}, err
	}
	result, err := h.service.TestAuthProviderConnection(ctx, id, capabilityID, staged)
	if err != nil || h.configs == nil || auth.ProviderModeForAuthModes(result.AuthModes) != auth.ProviderModeOAuth {
		return result, err
	}
	binding, err := h.configs.GetAuthBinding(ctx, id, result.CapabilityID)
	if err != nil && !errors.Is(err, plugins.ErrAuthBindingNotFound) {
		// The probe already ran. Return its verdict without guessing a callback URL.
		slog.WarnContext(ctx, "could not read callback mode after plugin connection test", "installation_id", id)
		return result, nil
	}
	result.CallbackMode = plugins.AuthCallbackInstallation
	if binding != nil && binding.CallbackMode != "" {
		result.CallbackMode = binding.CallbackMode
	}
	return result, nil
}

// SetAdminPluginTaskBinding replaces one task binding row and applies it to
// the task manager of every API server, reporting whether a restart is still
// needed instead. Errors as SetAdminPluginAuthBinding.
func (h *PluginHandler) SetAdminPluginTaskBinding(ctx context.Context, id int, capabilityID string, in PluginTaskBindingInput) (restartRequired bool, err error) {
	if h == nil || h.configs == nil {
		return false, apiError(http.StatusServiceUnavailable, "unavailable", "Plugin stores not configured")
	}
	if err := h.pluginMutationTarget(ctx, id); err != nil {
		return false, err
	}
	if err := h.configs.UpsertTaskBinding(ctx, plugins.TaskBinding{InstallationID: id, CapabilityID: capabilityID, Enabled: in.Enabled, Trigger: in.Trigger}); err != nil {
		return false, err
	}
	return h.applyTaskBinding(ctx), nil
}

// manifestHasUserNavigableRoute returns true if the manifest declares any
// navigable HTTP route with navigation_kind="user". Such plugins should
// appear in the user-facing plugin list (and therefore in the user sidebar)
// even if they expose no user_config_schema.
func manifestHasUserNavigableRoute(manifest *pluginv1.PluginManifest) bool {
	for _, r := range manifest.GetHttpRoutes() {
		if r.GetNavigable() && r.GetNavigationKind() == "user" {
			return true
		}
	}
	return false
}

// ListUserPluginSettings lists the enabled, non-builtin installations that
// expose user settings or a user-navigable route. v1 GET /settings/plugins
// and v2 listPluginSettings both answer from it; the slice is never nil.
func (h *PluginHandler) ListUserPluginSettings(ctx context.Context) ([]PluginUserSettingsView, error) {
	installations, err := h.installations.ListEnabled(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "listing enabled plugin installations", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list plugin settings")
	}

	views := make([]PluginUserSettingsView, 0, len(installations))
	for _, installation := range installations {
		// The reserved builtin row has no manifest on disk; without this skip
		// the whole user-scoped settings list would 500.
		if installation.IsBuiltin() {
			continue
		}
		manifest, err := plugins.LoadManifestFile(plugins.InstalledManifestPath(installation.InstallPath))
		if errors.Is(err, plugins.ErrInvalidPluginIdentity) || errors.Is(err, plugins.ErrNonCanonicalPluginRoute) {
			// A row admitted before these checks never loads. It has
			// no settings to offer and must not hide the other plugins.
			slog.WarnContext(ctx, "skipping plugin with an invalid identity or route", "component", "api", "installation_id", installation.ID, "error", err)
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			// Its files are missing, for example because a damaged stored
			// archive couldn't restore them. It has no settings to read and
			// must not hide the other plugins either.
			slog.WarnContext(ctx, "skipping plugin with no installed manifest", "component", "api", "installation_id", installation.ID, "error", err)
			continue
		}
		if err != nil {
			slog.ErrorContext(ctx, "loading plugin manifest", "component", "api", "installation_id", installation.ID, "error", err)
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load plugin settings")
		}
		if len(manifest.GetUserConfigSchema()) == 0 && !manifestHasUserNavigableRoute(manifest) {
			continue
		}
		views = append(views, toUserPluginSettingsSummary(installation, manifest))
	}
	return views, nil
}

// PluginUserSettingsDetailView is one installation's user settings surface
// plus the account's stored values for it.
type PluginUserSettingsDetailView struct {
	Installation PluginUserSettingsView `json:"installation"`
	Values       map[string]string      `json:"values"`
}

// GetUserPluginSettings answers the installation's user settings surface and
// the account's values. v1 GET /settings/plugins/{installation_id} and v2
// getPluginSettings both answer from it; an installation that is unknown,
// disabled, builtin, or without user settings is a 404.
func (h *PluginHandler) GetUserPluginSettings(ctx context.Context, userID, installationID int) (PluginUserSettingsDetailView, error) {
	view, _, err := h.userPluginSettings(ctx, userID, installationID)
	return view, err
}

// userPluginSettings is GetUserPluginSettings plus the manifest the surface
// was read from.
func (h *PluginHandler) userPluginSettings(ctx context.Context, userID, installationID int) (PluginUserSettingsDetailView, *pluginv1.PluginManifest, error) {
	installation, manifest, err := h.loadUserConfigInstallation(ctx, installationID)
	if err != nil {
		return PluginUserSettingsDetailView{}, nil, err
	}

	values, err := h.userConfig.Get(ctx, userID, installationID)
	if err != nil {
		slog.ErrorContext(ctx, "loading plugin user config", "component", "api", "installation_id", installationID, "error", err)
		return PluginUserSettingsDetailView{}, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load plugin settings")
	}

	return PluginUserSettingsDetailView{
		Installation: toUserPluginSettingsSummary(installation, manifest),
		Values:       values,
	}, manifest, nil
}

// SetUserPluginSettings replaces the account's values for the installation
// after the same installation checks the read performs. v1 PUT
// /settings/plugins/{installation_id} and v2 updatePluginSettings both go
// through it; a value the plugin's schema rejects is a 400 naming values,
// and a failure to store is a 500.
func (h *PluginHandler) SetUserPluginSettings(ctx context.Context, userID, installationID int, values map[string]string) error {
	if _, _, err := h.loadUserConfigInstallation(ctx, installationID); err != nil {
		return err
	}
	err := h.userConfig.Set(ctx, userID, installationID, values)
	return userConfigWriteError(ctx, installationID, err, false)
}

// loadUserConfigInstallation resolves an installation that exposes user
// settings. Every refusal is a *APIError the caller renders.
func (h *PluginHandler) loadUserConfigInstallation(
	ctx context.Context,
	installationID int,
) (*plugins.Installation, *pluginv1.PluginManifest, error) {
	installation, err := h.installations.GetByID(ctx, installationID)
	if err != nil {
		if errors.Is(err, plugins.ErrInstallationNotFound) {
			return nil, nil, &APIError{Status: http.StatusNotFound, Code: policyErrorNotFound, Message: "Plugin installation not found", cause: err}
		}
		slog.ErrorContext(ctx, "loading plugin installation", "component", "api", "installation_id", installationID, "error", err)
		return nil, nil, &APIError{Status: http.StatusInternalServerError, Code: policyErrorInternal, Message: "Failed to load plugin installation", cause: err}
	}
	if !installation.Enabled || installation.IsBuiltin() {
		return nil, nil, &APIError{Status: http.StatusNotFound, Code: policyErrorNotFound, Message: "Plugin installation not found", cause: plugins.ErrInstallationNotFound}
	}

	manifest, err := h.loadInstallationManifest(ctx, installation)
	if err != nil {
		slog.ErrorContext(ctx, "loading plugin manifest", "component", "api", "installation_id", installationID, "error", err)
		return nil, nil, &APIError{Status: http.StatusInternalServerError, Code: policyErrorInternal, Message: "Failed to load plugin settings", cause: err}
	}
	if len(manifest.GetUserConfigSchema()) == 0 && !manifestHasUserNavigableRoute(manifest) {
		return nil, nil, &APIError{Status: http.StatusNotFound, Code: policyErrorNotFound, Message: "Plugin installation does not expose user settings", cause: plugins.ErrInstallationNotFound}
	}

	return installation, manifest, nil
}

func (h *PluginHandler) buildInstallationResponses(
	ctx context.Context,
	installations []*plugins.Installation,
) ([]PluginInstallationView, error) {
	repositories, err := h.repositories.List(ctx)
	if err != nil {
		return nil, err
	}
	repositoriesByID := make(map[int]*plugins.Repository, len(repositories))
	for _, repository := range repositories {
		if repository != nil {
			repositoriesByID[repository.ID] = repository
		}
	}

	authBindings, err := h.configs.ListAuthBindings(ctx)
	if err != nil {
		return nil, err
	}
	taskBindings, err := h.configs.ListTaskBindings(ctx)
	if err != nil {
		return nil, err
	}
	ownership, err := h.installations.ListProvisionOwnership(ctx)
	if err != nil {
		return nil, err
	}
	response := make([]PluginInstallationView, 0, len(installations))
	for _, installation := range installations {
		// The reserved builtin row is not a manageable plugin: old web builds
		// would render a phantom entry with uninstall/upgrade buttons that
		// error, and the chain editor does not need it in this list.
		if installation.IsBuiltin() {
			continue
		}
		item, err := h.buildInstallationResponseWithBindings(
			ctx,
			installation,
			nil,
			authBindings,
			taskBindings,
			repositoriesByID,
			ownership[installation.ID],
		)
		if errors.Is(err, plugins.ErrInstallationChanged) {
			// A peer replaced this release during the list. Reload this item
			// with its current ownership and bindings before rendering it.
			current, readErr := h.installations.GetByID(ctx, installation.ID)
			if errors.Is(readErr, plugins.ErrInstallationNotFound) {
				continue
			}
			if readErr != nil {
				return nil, readErr
			}
			item, err = h.buildInstallationResponse(ctx, current, nil)
			if errors.Is(err, plugins.ErrInstallationChanged) {
				continue // Still changing. Serve the rest of the inventory.
			}
		}
		if err != nil {
			return nil, err
		}
		response = append(response, item)
	}
	return response, nil
}

func (h *PluginHandler) buildInstallationResponse(
	ctx context.Context,
	installation *plugins.Installation,
	manifest *pluginv1.PluginManifest,
) (PluginInstallationView, error) {
	repositoriesByID := make(map[int]*plugins.Repository, 1)
	if installation.RepositoryID != nil {
		repository, err := h.repositories.GetByID(ctx, *installation.RepositoryID)
		if err != nil && !errors.Is(err, plugins.ErrRepositoryNotFound) {
			return PluginInstallationView{}, err
		}
		if repository != nil {
			repositoriesByID[repository.ID] = repository
		}
	}

	authBindings, err := h.configs.ListAuthBindings(ctx)
	if err != nil {
		return PluginInstallationView{}, err
	}
	taskBindings, err := h.configs.ListTaskBindings(ctx)
	if err != nil {
		return PluginInstallationView{}, err
	}
	ownership, err := h.installations.GetProvisionOwnership(ctx, installation.ID)
	if err != nil {
		return PluginInstallationView{}, err
	}
	return h.buildInstallationResponseWithBindings(
		ctx,
		installation,
		manifest,
		authBindings,
		taskBindings,
		repositoriesByID,
		ownership,
	)
}

// installationSource reports where an installation came from and whether its
// update checks are paused. Silo checks a repository only while it is enabled
// and refuses installs from a disabled one, so a recorded update can't be
// applied until the repository is enabled again.
func installationSource(repository *plugins.Repository) (sourceKind, repositoryName string, updatesPaused bool) {
	if repository == nil {
		return plugins.RepositorySourceExternal, "", false
	}
	return repository.SourceKind, repository.DisplayName, !repository.Enabled
}

func (h *PluginHandler) buildInstallationResponseWithBindings(
	ctx context.Context,
	installation *plugins.Installation,
	manifest *pluginv1.PluginManifest,
	authBindings []*plugins.AuthBinding,
	taskBindings []*plugins.TaskBinding,
	repositoriesByID map[int]*plugins.Repository,
	ownership plugins.ProvisionOwnership,
) (PluginInstallationView, error) {
	var unreadableArchive string
	if manifest == nil {
		var err error
		manifest, err = h.loadInstallationManifest(ctx, installation)
		// A row admitted before the identity check, or one whose stored
		// archive is damaged, never loads. List it without its manifest so
		// one broken plugin doesn't fail the whole list and the admin can
		// still turn it off or uninstall it.
		// An archive whose own manifest has an invalid identity matches both
		// sentinels, so check the archive first; a row with an invalid identity
		// fails before its archive is read and matches only the second.
		switch {
		case errors.Is(err, plugins.ErrArchiveUnreadable):
			// The message can quote the archive's own contents; mask any
			// credential assignment before it is logged or returned.
			unreadableArchive = logredact.SanitizeText(err.Error())
			slog.WarnContext(ctx, "listing plugin without its manifest", "component", "api", "installation_id", installation.ID, "plugin_id", installation.PluginID, "error", unreadableArchive)
		case err == nil, errors.Is(err, plugins.ErrArchiveNotFound), errors.Is(err, plugins.ErrInvalidPluginIdentity):
		default:
			return PluginInstallationView{}, err
		}
	}

	capabilities, err := h.loadInstallationCapabilities(ctx, installation, manifest)
	if err != nil {
		return PluginInstallationView{}, err
	}
	configs, err := h.configs.ListGlobalConfigs(ctx, installation.ID)
	if err != nil {
		return PluginInstallationView{}, err
	}

	var (
		globalConfigSchema []PluginConfigSchemaView
		userConfigSchema   []PluginConfigSchemaView
		routes             []PluginRouteView
		assets             []PluginAssetView
		metadata           map[string]any
	)
	var repository *plugins.Repository
	if installation.RepositoryID != nil {
		repository = repositoriesByID[*installation.RepositoryID]
	}
	sourceKind, repositoryName, updatesPaused := installationSource(repository)
	if manifest != nil {
		globalConfigSchema = configSchemasToJSON(manifest.GetGlobalConfigSchema())
		userConfigSchema = configSchemasToJSON(manifest.GetUserConfigSchema())
		routes = routesToJSON(manifest.GetHttpRoutes())
		assets = assetsToJSON(manifest.GetAssets())
		metadata = structToMap(manifest.GetMetadata())
	}
	presentation := toPluginPresentationJSON(manifest.GetPresentation())
	repoURL := ""
	if presentation != nil {
		repoURL = presentation.SourceURL
	}
	var runtime *PluginRuntimeView
	if h.service != nil {
		state := h.service.RuntimeStateOf(installation)
		runtime = &PluginRuntimeView{Resident: state.Resident, State: string(state.State), RestartCount: state.RestartCount, LastError: state.LastError, LastStartedAt: state.LastStartedAt, NextRestartAt: state.NextRestartAt}
		// Before the supervisor arms (boot) the capability says what will be
		// resident. Once armed, its entries are the truth: an enabled
		// installation it deliberately does not own (a duplicate provider
		// slug) is not resident, so the page must not offer a restart that
		// would be a no-op.
		if !state.Resident && !h.service.ResidentsArmed() {
			for _, capability := range capabilities {
				if plugins.IsResidentCapabilityType(capability.Type) {
					runtime.Resident = true
				}
			}
		}
		// A plugin that isn't running can't start from an archive that won't
		// load, so show it as failed and say why.
		if unreadableArchive != "" && state.State == plugins.ResidentStopped {
			runtime.State = string(plugins.ResidentFailed)
			runtime.LastError = unreadableArchive
		}
	}

	return PluginInstallationView{
		ID:                 installation.ID,
		RepositoryID:       installation.RepositoryID,
		PluginID:           installation.PluginID,
		Version:            installation.Version,
		InstallPath:        installation.InstallPath,
		Enabled:            installation.Enabled,
		Kind:               installation.Kind,
		UpdatePolicy:       installation.UpdatePolicy,
		AvailableVersion:   installation.AvailableVersion,
		SourceKind:         sourceKind,
		RepositoryName:     repositoryName,
		RepoURL:            repoURL,
		Presentation:       presentation,
		UpdatesPaused:      updatesPaused,
		Capabilities:       capabilities,
		GlobalConfigSchema: globalConfigSchema,
		UserConfigSchema:   userConfigSchema,
		Routes:             routes,
		Assets:             assets,
		Metadata:           metadata,
		GlobalConfigs:      configValuesToJSON(configs, manifest),
		AuthBindings:       authBindingsForInstallation(installation.ID, authBindings),
		TaskBindings:       taskBindingsForInstallation(installation.ID, taskBindings),
		CreatedAt:          installation.CreatedAt,
		UpdatedAt:          installation.UpdatedAt,
		Runtime:            runtime,
		UpdateFailure:      installation.UpdateFailure,
		Signature:          installation.Signature,

		ConnectionCheckSupported: plugins.SupportsConnectionCheck(manifest),
		ProvisionOwnership:       ownership,
	}, nil
}

func toPluginPresentationJSON(presentation *pluginv1.PluginPresentation) *PluginPresentationView {
	if presentation == nil {
		return nil
	}
	return &PluginPresentationView{
		DisplayName:         presentation.GetDisplayName(),
		Summary:             presentation.GetSummary(),
		DescriptionMarkdown: presentation.GetDescriptionMarkdown(),
		SetupMarkdown:       presentation.GetSetupMarkdown(),
		HomepageURL:         presentation.GetHomepageUrl(),
		SourceURL:           presentation.GetSourceUrl(),
		SupportURL:          presentation.GetSupportUrl(),
		ChangelogURL:        presentation.GetChangelogUrl(),
		PublisherName:       presentation.GetPublisherName(),
		PublisherURL:        presentation.GetPublisherUrl(),
		LicenseSPDX:         presentation.GetLicenseSpdx(),
	}
}

func toUserPluginSettingsSummary(
	installation *plugins.Installation,
	manifest *pluginv1.PluginManifest,
) PluginUserSettingsView {
	return PluginUserSettingsView{
		ID:               installation.ID,
		PluginID:         installation.PluginID,
		Version:          installation.Version,
		UserConfigSchema: configSchemasToJSON(manifest.GetUserConfigSchema()),
		Routes:           routesToJSON(manifest.GetHttpRoutes()),
		Assets:           assetsToJSON(manifest.GetAssets()),
		Category:         manifest.GetCategory(),
	}
}

func configSchemasToJSON(schemas []*pluginv1.ConfigSchema) []PluginConfigSchemaView {
	return plugins.ConfigSchemaViews(schemas)
}

func capabilitiesToJSON(descriptors []*pluginv1.CapabilityDescriptor) []PluginCapabilityView {
	response := make([]PluginCapabilityView, 0, len(descriptors))
	for _, descriptor := range descriptors {
		if descriptor == nil {
			continue
		}
		response = append(response, PluginCapabilityView{
			Type:          descriptor.GetType(),
			ID:            descriptor.GetId(),
			DisplayName:   descriptor.GetDisplayName(),
			Description:   descriptor.GetDescription(),
			Subscriptions: append([]string(nil), descriptor.GetSubscriptions()...),
			ConfigSchema:  configSchemasToJSON(descriptor.GetConfigSchema()),
			Metadata:      structToMap(descriptor.GetMetadata()),
			AuthModes:     append([]string(nil), descriptor.GetAuthModes()...),
			RequestRouter: descriptor.GetRequestRouter(),
			ScheduledTask: descriptor.GetScheduledTask(),
		})
	}
	return response
}

func routesToJSON(routes []*pluginv1.HttpRouteDescriptor) []PluginRouteView {
	response := make([]PluginRouteView, 0, len(routes))
	for _, route := range routes {
		if route == nil {
			continue
		}
		response = append(response, PluginRouteView{
			ID:              route.GetId(),
			Method:          route.GetMethod(),
			Path:            route.GetPath(),
			Access:          route.GetAccess(),
			Navigable:       route.GetNavigable(),
			NavigationLabel: route.GetNavigationLabel(),
			NavigationKind:  route.GetNavigationKind(),
			StaticAsset:     route.GetStaticAsset(),
		})
	}
	return response
}

func assetsToJSON(assets []*pluginv1.PackagedAsset) []PluginAssetView {
	response := make([]PluginAssetView, 0, len(assets))
	for _, asset := range assets {
		if asset == nil {
			continue
		}
		response = append(response, PluginAssetView{
			Path:        asset.GetPath(),
			ContentType: asset.GetContentType(),
			Integrity:   asset.GetIntegrity(),
		})
	}
	return response
}

func configValuesToJSON(
	configs []*plugins.RuntimeConfig,
	manifest *pluginv1.PluginManifest,
) []PluginConfigValueView {
	response := make([]PluginConfigValueView, 0, len(configs))
	for _, config := range configs {
		if config == nil {
			continue
		}
		value := make(map[string]any)
		configuredSecrets := make([]string, 0)
		if manifest == nil || !plugins.HasGlobalConfigSchema(manifest, config.Key) {
			// Without a manifest there is no trustworthy sensitivity schema.
			// A row can also outlive a renamed/removed schema after an upgrade;
			// fail closed rather than returning a potentially secret object.
		} else {
			publicFields, secretFields := plugins.GlobalConfigFieldSets(manifest, config.Key)
			for _, field := range publicFields {
				if saved, ok := config.Value[field]; ok {
					value[field] = saved
				}
			}
			for _, field := range secretFields {
				if saved, ok := config.Value[field]; ok && pluginSecretConfigured(saved) {
					configuredSecrets = append(configuredSecrets, field)
				}
			}
		}
		response = append(response, PluginConfigValueView{
			Key:               config.Key,
			Value:             value,
			ConfiguredSecrets: configuredSecrets,
		})
	}
	return response
}

func pluginSecretConfigured(value any) bool {
	if value == nil {
		return false
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text) != ""
	}
	return true
}

func authBindingsForInstallation(installationID int, bindings []*plugins.AuthBinding) []PluginAuthBindingView {
	response := make([]PluginAuthBindingView, 0)
	for _, binding := range bindings {
		if binding == nil || binding.InstallationID != installationID {
			continue
		}
		response = append(response, PluginAuthBindingView{
			CapabilityID:  binding.CapabilityID,
			Enabled:       binding.Enabled,
			DisplayOrder:  binding.DisplayOrder,
			AutoProvision: binding.AutoProvision,
			DefaultLogin:  binding.DefaultLogin,
			CallbackMode:  binding.CallbackMode,
			CreatedAt:     binding.CreatedAt,
			UpdatedAt:     binding.UpdatedAt,
		})
	}
	return response
}

func taskBindingsForInstallation(installationID int, bindings []*plugins.TaskBinding) []PluginTaskBindingView {
	response := make([]PluginTaskBindingView, 0)
	for _, binding := range bindings {
		if binding == nil || binding.InstallationID != installationID {
			continue
		}
		response = append(response, PluginTaskBindingView{
			CapabilityID: binding.CapabilityID,
			Enabled:      binding.Enabled,
			Trigger:      binding.Trigger,
			CreatedAt:    binding.CreatedAt,
			UpdatedAt:    binding.UpdatedAt,
		})
	}
	return response
}

func (h *PluginHandler) loadInstallationManifest(
	ctx context.Context,
	installation *plugins.Installation,
) (*pluginv1.PluginManifest, error) {
	if installation == nil {
		return nil, errors.New("plugin installation is required")
	}
	if h.service != nil {
		return h.service.ReadInstalledManifest(ctx, installation)
	}
	manifest, err := loadPluginManifest(installation)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		return nil, plugins.ErrArchiveNotFound
	}
	return manifest, err
}

func (h *PluginHandler) loadInstallationCapabilities(
	ctx context.Context,
	installation *plugins.Installation,
	manifest *pluginv1.PluginManifest,
) ([]PluginCapabilityView, error) {
	if manifest != nil {
		views := capabilitiesToJSON(manifest.GetCapabilities())
		return views, h.useStoredRequestRouters(ctx, installation, views)
	}

	records, err := h.installations.ListCapabilities(ctx, installation.ID)
	if err != nil {
		return nil, err
	}

	response := make([]PluginCapabilityView, 0, len(records))
	for _, record := range records {
		descriptor, err := plugins.DecodeCapability(record)
		if err != nil {
			return nil, err
		}
		response = append(response, capabilitiesToJSON([]*pluginv1.CapabilityDescriptor{descriptor})...)
	}
	return response, nil
}

// useStoredRequestRouters gives each request_router.v1 capability the
// descriptor stored when the plugin was installed, which is what the requests
// service reads. The installed manifest can declare flags that a host built on
// an older SDK dropped when it stored the capability, and the admin form must
// not offer a server setup that routing then refuses.
func (h *PluginHandler) useStoredRequestRouters(ctx context.Context, installation *plugins.Installation, views []PluginCapabilityView) error {
	if !slices.ContainsFunc(views, func(v PluginCapabilityView) bool { return v.Type == sdkcapability.RequestRouter }) {
		return nil
	}
	records, err := h.installations.ListCapabilities(ctx, installation.ID)
	if err != nil {
		return err
	}
	return applyStoredRequestRouters(views, records)
}

// applyStoredRequestRouters sets each request_router.v1 view's descriptor to
// the stored record's with the same ID, or none when no record has one.
func applyStoredRequestRouters(views []PluginCapabilityView, records []*plugins.Capability) error {
	stored := map[string]*pluginv1.RequestRouterDescriptor{}
	for _, record := range records {
		if record == nil || record.Type != sdkcapability.RequestRouter {
			continue
		}
		descriptor, err := plugins.DecodeCapability(record)
		if err != nil {
			return err
		}
		stored[record.ID] = descriptor.GetRequestRouter()
	}
	for i := range views {
		if views[i].Type == sdkcapability.RequestRouter {
			views[i].RequestRouter = stored[views[i].ID]
		}
	}
	return nil
}

func loadPluginManifest(installation *plugins.Installation) (*pluginv1.PluginManifest, error) {
	return plugins.LoadManifestFile(plugins.InstalledManifestPath(installation.InstallPath))
}

func structToMap(value interface{ AsMap() map[string]any }) map[string]any {
	if value == nil {
		return nil
	}
	return value.AsMap()
}
