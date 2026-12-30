package plugins

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/Silo-Server/silo-server/internal/logredact"
)

// compareVersions orders two plugin versions, returning -1 if a < b, 0 if
// a == b, and 1 if a > b. Versions are Semantic Versioning strings with an
// optional leading "v": a pre-release sorts below its release and build
// metadata is ignored. Manifests are not validated, so a version that is not
// valid semver sorts below every valid one, which lets a catalog release
// replace a hand-installed build with a free-form version. Two invalid
// versions compare dot segment by dot segment (see compareVersionSegments).
func compareVersions(a, b string) int {
	semA, semB := semverString(a), semverString(b)
	validA, validB := semver.IsValid(semA), semver.IsValid(semB)
	switch {
	case validA && validB:
		return semver.Compare(semA, semB)
	case validA:
		return 1
	case validB:
		return -1
	}
	return compareVersionSegments(a, b)
}

// semverString adds the "v" prefix golang.org/x/mod/semver requires.
func semverString(version string) string {
	if strings.HasPrefix(version, "v") {
		return version
	}
	return "v" + version
}

// compareVersionSegments orders two versions dot segment by dot segment. A
// missing segment sorts first, then integers by value, then other text
// lexicographically. Ranking the kinds before comparing keeps the order
// transitive, which the catalog sort needs.
func compareVersionSegments(a, b string) int {
	partsA := strings.Split(a, ".")
	partsB := strings.Split(b, ".")

	for i := 0; i < max(len(partsA), len(partsB)); i++ {
		var segA, segB string
		if i < len(partsA) {
			segA = partsA[i]
		}
		if i < len(partsB) {
			segB = partsB[i]
		}
		if c := compareVersionSegment(segA, segB); c != 0 {
			return c
		}
	}
	return 0
}

func compareVersionSegment(a, b string) int {
	rankA, numA := versionSegmentRank(a)
	rankB, numB := versionSegmentRank(b)
	if c := cmp.Compare(rankA, rankB); c != 0 {
		return c
	}
	if rankA == segmentNumeric {
		return cmp.Compare(numA, numB)
	}
	return strings.Compare(a, b)
}

const (
	segmentMissing = iota
	segmentNumeric
	segmentText
)

func versionSegmentRank(segment string) (rank, value int) {
	if segment == "" {
		return segmentMissing, 0
	}
	if n, err := strconv.Atoi(segment); err == nil {
		return segmentNumeric, n
	}
	return segmentText, 0
}

const pluginIDTMDB = "silo.tmdb"

var defaultPluginIDs = []string{pluginIDTMDB, "silo.tvdb", "silo.theintrodb"}

type autoUpdateRepositoryStore interface {
	List(ctx context.Context) ([]*Repository, error)
	Create(ctx context.Context, input CreateRepositoryInput) (*Repository, error)
}

type managedRepositoryReconciler interface {
	ReconcileManaged(ctx context.Context) (ManagedRepositoryReconcileResult, error)
}

type autoUpdateInstallationStore interface {
	List(ctx context.Context) ([]*Installation, error)
	GetByID(ctx context.Context, id int) (*Installation, error)
	Update(ctx context.Context, id int, input UpdateInstallationInput) error
	Delete(ctx context.Context, id int) error
}

type autoUpdateCatalog interface {
	fetchSnapshot(ctx context.Context) (catalogSnapshot, error)
	ResolveInstall(ctx context.Context, req InstallCatalogRequest) (*ResolvedCatalogInstall, error)
}

type autoUpdateInstaller interface {
	InstallRemote(ctx context.Context, req InstallArchiveRequest) (*InstallResult, error)
	InstallBinary(ctx context.Context, req InstallBinaryRequest) (*InstallResult, error)
	PrepareCatalogReplacement(ctx context.Context, existing *Installation, target *ResolvedCatalogInstall) (*PreparedReplacement, error)
}

type AutoUpdateOptions struct {
	SeedDefaultRepository bool
	AutoInstallDefaults   bool
	RequiredOnly          bool // Provision missing required plugins without checking installed versions.
}

type AutoUpdateSummary struct {
	RepositoriesSeeded      int      `json:"repositories_seeded"`
	CatalogEntries          int      `json:"catalog_entries"`
	InstalledPlugins        int      `json:"installed_plugins"`
	DefaultPluginsInstalled int      `json:"default_plugins_installed"`
	UpdatesApplied          int      `json:"updates_applied"`
	UpdatesAvailable        int      `json:"updates_available"`
	FailedOperations        int      `json:"failed_operations"`
	Failures                []string `json:"failures,omitempty"`
}

// AutoUpdateService reconciles managed plugin repositories, auto-installs
// default plugins, and auto-updates installed plugins at server startup.
type AutoUpdateService struct {
	repositories  autoUpdateRepositoryStore
	installations autoUpdateInstallationStore
	catalog       autoUpdateCatalog
	installer     autoUpdateInstaller

	logger *slog.Logger

	// onChange is fired after a run mutates any plugin_installations row so
	// that peers sharing the same store (notably plugins.Service and its
	// installation cache) can invalidate their memoized state. It is optional:
	// when nil, no notification is sent. Pass plugins.Service.OnLifecycleChange
	// here to keep that service's installation cache consistent with the
	// version-specific InstallPath/Version this service writes.
	onChange func(context.Context)

	// requiredPlugins lists more plugins to install like the defaults, for as
	// long as it keeps returning them. Optional; see SetRequiredPlugins.
	requiredPlugins func(context.Context) ([]string, error)
}

// NewAutoUpdateService creates a new AutoUpdateService. onChange is optional and
// nil-safe: when non-nil it is invoked once after any run that mutates an
// installation row (auto-update applied, default plugin installed, or an
// available version recorded) so peers can invalidate cached installation state.
func NewAutoUpdateService(
	repositories autoUpdateRepositoryStore,
	installations autoUpdateInstallationStore,
	catalog autoUpdateCatalog,
	installer autoUpdateInstaller,

	logger *slog.Logger,
	onChange func(context.Context),
) *AutoUpdateService {
	if logger == nil {
		logger = slog.Default()
	}
	return &AutoUpdateService{
		repositories:  repositories,
		installations: installations,
		catalog:       catalog,
		installer:     installer,
		logger:        logger,
		onChange:      onChange,
	}
}

// SetRequiredPlugins adds a source of plugin IDs that startup installs from the
// Silo repository the same way it installs the default plugins. Unlike the
// defaults, the list can change: a plugin that is only needed to carry over
// existing data drops off it once that has happened. Call it before Run.
func (s *AutoUpdateService) SetRequiredPlugins(required func(context.Context) ([]string, error)) {
	s.requiredPlugins = required
}

// Check runs a plugin update pass. It can be used by startup, scheduled tasks,
// and manual admin actions. Each per-plugin failure is logged and recorded in
// the summary; only failures that stop the whole pass are returned.
func (s *AutoUpdateService) Check(ctx context.Context, opts AutoUpdateOptions) (AutoUpdateSummary, error) {
	var summary AutoUpdateSummary
	if store, ok := s.installations.(*InstallationStore); ok {
		err := checkPluginRestoreHold(ctx, store.pool)
		if errors.Is(err, errProvisionRestoreHeld) {
			return summary, nil
		}
		if err != nil {
			return summary, fmt.Errorf("read plugin restore hold: %w", err)
		}
	}

	var toInstall []string
	if opts.RequiredOnly {
		// Quiet sandboxes generally have no provider connections. Skip the
		// catalog fetch entirely unless a provider still needs provisioning.
		if s.requiredPlugins == nil {
			return summary, nil
		}
		required, err := s.requiredPlugins(ctx)
		if err != nil || len(required) == 0 {
			return summary, err
		}
		toInstall = required
	}
	if opts.SeedDefaultRepository {
		seeded, err := s.ensureManagedRepositoryRows(ctx)
		if err != nil {
			return summary, err
		}
		summary.RepositoriesSeeded += seeded
	}

	snapshot, err := s.catalog.fetchSnapshot(ctx)
	if err != nil {
		return summary, err
	}
	entries := snapshot.entries
	summary.CatalogEntries = len(entries)

	installed, err := s.installations.List(ctx)
	if err != nil {
		return summary, err
	}
	summary.InstalledPlugins = len(installed)

	installedPluginIDs := make(map[string]struct{}, len(installed))
	for _, inst := range installed {
		if inst == nil {
			continue
		}
		installedPluginIDs[inst.PluginID] = struct{}{}
	}

	var ownership map[int]ProvisionOwnership
	if store, ok := s.installations.(*InstallationStore); ok {
		ownership, err = store.ListProvisionOwnership(ctx)
		if err != nil {
			return summary, fmt.Errorf("read plugin update ownership: %w", err)
		}
	}
	latestByRepositoryPlugin := latestCatalogEntriesByRepository(entries)
	clearedNotice := false
	if opts.RequiredOnly {
		installed = nil
	}
	for _, existing := range installed {
		if existing == nil {
			continue
		}
		if ownership[existing.ID].VersionPin != "" {
			continue
		}

		if existing.RepositoryID == nil {
			// An uploaded plugin, or one whose repository was deleted, has no
			// automatic update left to fail, so drop any refusal it kept.
			s.recordUpdateFailure(ctx, existing, CatalogEntry{}, autoUpdateOutcomeNone, nil, &summary)
			continue
		}
		// The reserved builtin row must never be matched against catalog
		// entries: a catalog plugin named after it could otherwise rewrite its
		// version/install_path and convert it into a launchable plugin.
		// update_policy='manual' on the row and the reserved-plugin-id install
		// rejection are the other layers.
		if existing.IsBuiltin() {
			continue
		}
		// Clear a notice for a withdrawn release, and one that isn't newer
		// than the installed release: applying that is refused, and a stale
		// check recorded it before writes were fenced on the package (#4518).
		if version := existing.AvailableVersion; version != nil && *version != "" &&
			(snapshot.withdrawn(*existing.RepositoryID, existing.PluginID, *version) || compareVersions(*version, existing.Version) <= 0) {
			err := s.installations.Update(ctx, existing.ID, UpdateInstallationInput{
				automatic:          true,
				AvailableVersion:   new(""),
				ifAvailableVersion: version,
				IfVersion:          &existing.Version,
				IfInstallPath:      &existing.InstallPath,
			})
			switch {
			case err == nil:
				clearedNotice = true
			case isVersionManaged(err), errors.Is(err, ErrInstallationChanged), errors.Is(err, ErrInstallationNotFound), errors.Is(err, errProvisionRestoreHeld):
			default:
				summary.recordFailuref("clear stale update notice for %s: %v", existing.PluginID, err)
			}
		}
		entry, ok := latestByRepositoryPlugin[repositoryPluginKey{
			RepositoryID: *existing.RepositoryID,
			PluginID:     existing.PluginID,
		}]
		if !ok {
			continue
		}
		outcome, err := s.handleExistingPlugin(ctx, existing, entry)
		s.recordUpdateFailure(ctx, existing, entry, outcome, err, &summary)
		if err != nil {
			summary.recordFailuref("process plugin update %s: %v", existing.PluginID, err)
			continue
		}
		switch outcome {
		case autoUpdateOutcomeUpdated:
			summary.UpdatesApplied++
		case autoUpdateOutcomeNotified:
			summary.UpdatesAvailable++
		}
	}

	if !opts.RequiredOnly {
		toInstall = s.pluginsToAutoInstall(ctx, opts, &summary)
	}
	if len(toInstall) > 0 {
		s.installMissing(ctx, entries, installedPluginIDs, toInstall, opts.RequiredOnly, &summary)
	}

	// Any of these outcomes wrote to a plugin_installations row: installing a
	// default plugin creates one, an applied auto-update rewrites the version-
	// specific InstallPath/Version (and deletes the old install dir), and a
	// notify records available_version. Fire onChange once per run so peers such
	// as plugins.Service invalidate their installation cache; otherwise stale
	// rows (old InstallPath/Version) would make later plugin RPCs fail against a
	// re-extracted, newer archive.
	if clearedNotice || summary.DefaultPluginsInstalled > 0 || summary.UpdatesApplied > 0 || summary.UpdatesAvailable > 0 {
		s.notifyChanged(ctx)
	}

	for _, failure := range summary.Failures {
		s.logger.WarnContext(ctx, "plugin auto-update operation failed", "error", failure)
	}

	return summary, nil
}

// installMissing skips installed and declaratively managed plugins.
func (s *AutoUpdateService) installMissing(ctx context.Context, entries []CatalogEntry, installedPluginIDs map[string]struct{}, toInstall []string, requiredOnly bool, summary *AutoUpdateSummary) {
	declared := map[string]struct{}{}
	if store, ok := s.installations.(*InstallationStore); ok {
		var err error
		declared, err = store.declaredPluginIDs(ctx)
		if err != nil {
			summary.recordFailuref("read declared plugins before auto-installing defaults: %v", err)
			return
		}
	}
	latestOfficial := latestCatalogEntriesForSource(entries, RepositorySourceSilo)
	for _, pluginID := range toInstall {
		if _, installed := installedPluginIDs[pluginID]; installed {
			continue
		}
		if _, managed := declared[pluginID]; managed {
			continue
		}
		entry, ok := latestOfficial[pluginID]
		if !ok {
			continue
		}
		installedDefault, err := s.handleNewPlugin(ctx, pluginID, entry, requiredOnly)
		if err != nil {
			summary.recordFailuref("auto-install default plugin %s: %v", pluginID, err)
		} else if installedDefault {
			summary.DefaultPluginsInstalled++
		}
	}
}

// notifyChanged fires the optional onChange hook. It is nil-safe and
// best-effort: OnLifecycleChange already recovers hook panics internally, so a
// direct call cannot fail the update pass.
func (s *AutoUpdateService) notifyChanged(ctx context.Context) {
	if s.onChange == nil {
		return
	}
	s.onChange(ctx)
}

// RunRequired retries missing providers locally. Claiming the shared plugin
// update task here would prevent a normal peer from checking installed versions.
func (s *AutoUpdateService) RunRequired(ctx context.Context) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if _, err := s.Check(ctx, AutoUpdateOptions{RequiredOnly: true, SeedDefaultRepository: true}); err != nil {
			s.logger.WarnContext(ctx, "required plugin provisioning failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Run reconciles managed repositories, fetches the catalog, auto-installs
// default plugins that are not yet installed, and processes updates for
// installed plugins according to their update policy. All errors are logged
// rather than returned so that startup is never blocked.
func (s *AutoUpdateService) Run(ctx context.Context) error {
	if _, err := s.Check(ctx, AutoUpdateOptions{
		SeedDefaultRepository: true,
		AutoInstallDefaults:   true,
	}); err != nil {
		s.logger.WarnContext(ctx, "failed to run plugin auto-update", "error", err)
	}
	return nil
}

// ensureManagedRepositoryRows reconciles built-in repositories. The fallback
// preserves the legacy fake-store contract used by isolated unit tests.
func (s *AutoUpdateService) ensureManagedRepositoryRows(ctx context.Context) (int, error) {
	if reconciler, ok := s.repositories.(managedRepositoryReconciler); ok {
		result, err := reconciler.ReconcileManaged(ctx)
		if err != nil {
			return 0, err
		}
		if result.RepositoriesCreated > 0 {
			s.logger.InfoContext(ctx, "reconciled managed plugin repositories",
				"repositories_created", result.RepositoriesCreated,
			)
		}
		return result.RepositoriesCreated, nil
	}

	repos, err := s.repositories.List(ctx)
	if err != nil {
		return 0, err
	}
	if len(repos) > 0 {
		return 0, nil
	}

	enabled := true
	_, err = s.repositories.Create(ctx, CreateRepositoryInput{
		URL:         DefaultRepositoryURL,
		DisplayName: DefaultRepositoryName,
		Enabled:     &enabled,
	})
	if err != nil {
		return 0, err
	}

	s.logger.InfoContext(ctx, "seeded default plugin repository",
		"url", DefaultRepositoryURL,
		"name", DefaultRepositoryName,
	)
	return 1, nil
}

// pluginsToAutoInstall returns the default plugins, when opts asks for them,
// followed by the required ones. Required plugins are installed on every
// check, not only at startup, so a catalog that was unreachable at boot does
// not leave them missing until the next restart. A failure to list the
// required plugins is recorded and leaves just the defaults.
func (s *AutoUpdateService) pluginsToAutoInstall(ctx context.Context, opts AutoUpdateOptions, summary *AutoUpdateSummary) []string {
	var pluginIDs []string
	if opts.AutoInstallDefaults {
		pluginIDs = slices.Clone(defaultPluginIDs)
	}
	if s.requiredPlugins == nil {
		return pluginIDs
	}
	required, err := s.requiredPlugins(ctx)
	if err != nil {
		summary.recordFailuref("list required plugins: %v", err)
		return pluginIDs
	}
	for _, pluginID := range required {
		if !slices.Contains(pluginIDs, pluginID) {
			pluginIDs = append(pluginIDs, pluginID)
		}
	}
	return pluginIDs
}

// handleNewPlugin installs a default or required plugin from its catalog entry.
func (s *AutoUpdateService) handleNewPlugin(ctx context.Context, pluginID string, entry CatalogEntry, requiredOnly bool) (bool, error) {
	version := entry.Manifest.GetVersion()
	repoID := entry.RepositoryID
	target, err := s.catalog.ResolveInstall(ctx, InstallCatalogRequest{
		RepositoryID: repoID,
		PluginID:     pluginID,
		Version:      version,
	})
	if err == nil && requiredOnly {
		// A peer may have completed migration and the admin removed the
		// provider while we fetched the catalog or resolved the package.
		required, checkErr := s.requiredPlugins(ctx)
		if checkErr != nil || !slices.Contains(required, pluginID) {
			return false, checkErr
		}
	}
	if err == nil {
		s.logger.InfoContext(ctx, "auto-installing plugin",
			"plugin_id", pluginID,
			"version", version,
		)
		_, err = s.installResolvedCatalogTarget(ctx, target)
	}
	if errors.Is(err, errProvisionRestoreHeld) {
		return false, nil
	}
	if errors.Is(err, ErrPluginAlreadyInstalled) {
		// Another server or an admin installed it first.
		s.logger.InfoContext(ctx, "plugin already installed; skipping auto-install", "plugin_id", pluginID)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// handleExistingPlugin checks for version updates and applies the installation's
// update policy.
func (s *AutoUpdateService) versionPinned(ctx context.Context, installationID int) (bool, error) {
	store, ok := s.installations.(*InstallationStore)
	if !ok {
		return false, nil
	}
	ownership, err := store.GetProvisionOwnership(ctx, installationID)
	return ownership.VersionPin != "", err
}

func isVersionManaged(err error) bool {
	managed, ok := errors.AsType[*ManagedByEnvironmentError](err)
	return ok && managed.Field == managedVersionField
}

func (s *AutoUpdateService) handleExistingPlugin(ctx context.Context, existing *Installation, entry CatalogEntry) (autoUpdateOutcome, error) {
	catalogVersion := entry.Manifest.GetVersion()
	if compareVersions(catalogVersion, existing.Version) <= 0 {
		return autoUpdateOutcomeNone, nil
	}

	switch existing.UpdatePolicy {
	case "auto":
		err := s.autoUpdatePlugin(ctx, existing, entry)
		if isVersionManaged(err) || errors.Is(err, errProvisionRestoreHeld) {
			return autoUpdateOutcomeNone, nil
		}
		if err != nil {
			if pinned, _ := s.versionPinned(ctx, existing.ID); pinned {
				return autoUpdateOutcomeNone, nil
			}
		}
		if errors.Is(err, ErrInstallationChanged) {
			// Another install or update replaced the plugin while this one
			// downloaded; it is skipped, not refused, and the next pass
			// compares the catalog against what is installed now.
			s.logger.InfoContext(ctx, "skipped plugin auto-update: the plugin was replaced while it downloaded",
				"plugin_id", existing.PluginID,
				"from_version", existing.Version,
				"to_version", entry.Manifest.GetVersion(),
			)
			return autoUpdateOutcomeNone, nil
		}
		return autoUpdateOutcomeUpdated, err
	case "notify":
		err := s.notifyPluginUpdate(ctx, existing, entry)
		// A dropped stale offer recorded nothing, so it is no update found. So
		// is an offer for a plugin uninstalled since the check listed it (#5237).
		if isVersionManaged(err) || errors.Is(err, errProvisionRestoreHeld) || errors.Is(err, ErrInstallationChanged) || errors.Is(err, ErrInstallationNotFound) {
			return autoUpdateOutcomeNone, nil
		}
		return autoUpdateOutcomeNotified, err
	default:
		// "off" or any unrecognized policy: do nothing.
		return autoUpdateOutcomeNone, nil
	}
}

// autoUpdatePlugin replaces the plugin in-place so the installation ID and
// dependent configuration rows remain stable. The new package is downloaded
// and checked first. A successful pass reconciles the running release.
func (s *AutoUpdateService) autoUpdatePlugin(ctx context.Context, existing *Installation, entry CatalogEntry) error {
	pluginID := existing.PluginID
	oldVersion := existing.Version
	newVersion := entry.Manifest.GetVersion()

	target, err := s.catalog.ResolveInstall(ctx, InstallCatalogRequest{
		RepositoryID: entry.RepositoryID,
		PluginID:     pluginID,
		Version:      newVersion,
	})
	var prepared *PreparedReplacement
	if err == nil {
		prepared, err = s.installer.PrepareCatalogReplacement(ctx, existing, target.forAutomaticInstall())
	}
	if err != nil {
		return fmt.Errorf("install updated plugin %s from %s to %s: %w", pluginID, oldVersion, newVersion, err)
	}
	defer prepared.Close()

	if err := checkUnchanged(ctx, s.installations.GetByID, existing); err != nil {
		return fmt.Errorf("install updated plugin %s from %s to %s: %w", pluginID, oldVersion, newVersion, err)
	}
	if pinned, err := s.versionPinned(ctx, existing.ID); err != nil {
		return err
	} else if pinned {
		return &ManagedByEnvironmentError{Field: managedVersionField}
	}

	if _, err := prepared.Apply(ctx); err != nil {
		return fmt.Errorf("install updated plugin %s from %s to %s: %w", pluginID, oldVersion, newVersion, err)
	}

	s.logger.InfoContext(ctx, "auto-updated plugin",
		"plugin_id", pluginID,
		"old_version", oldVersion,
		"new_version", newVersion,
	)
	return nil
}

// notifyPluginUpdate records the available version on the installation so the
// user can be informed through the UI.
func (s *AutoUpdateService) notifyPluginUpdate(ctx context.Context, existing *Installation, entry CatalogEntry) error {
	newVersion := entry.Manifest.GetVersion()

	// The offer was decided against existing's release. Another install that
	// landed meanwhile, possibly of a newer release, makes it stale (#4518).
	err := s.installations.Update(ctx, existing.ID, UpdateInstallationInput{
		automatic:        true,
		AvailableVersion: &newVersion,
		IfInstallPath:    &existing.InstallPath,
	})
	if errors.Is(err, ErrInstallationChanged) {
		s.logger.InfoContext(ctx, "dropped stale plugin update offer: the plugin was replaced meanwhile",
			"plugin_id", existing.PluginID, "available_version", newVersion)
		return err
	}
	if errors.Is(err, ErrInstallationNotFound) {
		s.logger.InfoContext(ctx, "dropped plugin update offer: the plugin was uninstalled meanwhile",
			"plugin_id", existing.PluginID, "available_version", newVersion)
		return err
	}
	if err != nil {
		return fmt.Errorf("record available version for plugin %s: %w", existing.PluginID, err)
	}

	s.logger.InfoContext(ctx, "update available for plugin",
		"plugin_id", existing.PluginID,
		"installed_version", existing.Version,
		"available_version", newVersion,
	)
	return nil
}

// updateFailureGenericReason is shown for a refused automatic update whose
// error was not written for the admin; the server log has the detail.
const updateFailureGenericReason = "Silo couldn't install it. The server log has the details."

// maxUpdateFailureReasonRunes bounds the stored reason shown in web admin.
const maxUpdateFailureReasonRunes = 500

// recordUpdateFailure keeps the installation's refused-update record in step
// with this pass: a failed automatic update records the version and an
// admin-facing reason, and a pass that handled the plugin without failing
// clears an earlier record. A plugin missing from this pass's catalog (its
// repository may be unreachable for now) keeps its record. A write failure
// is counted in the summary and does not stop the pass; a plugin uninstalled
// since the pass listed it has nothing left to record.
func (s *AutoUpdateService) recordUpdateFailure(
	ctx context.Context,
	existing *Installation,
	entry CatalogEntry,
	outcome autoUpdateOutcome,
	updateErr error,
	summary *AutoUpdateSummary,
) {
	input := UpdateInstallationInput{automatic: true}
	switch {
	case updateErr != nil && outcome == autoUpdateOutcomeUpdated:
		input.UpdateFailure = &UpdateFailure{
			Version:  entry.Manifest.GetVersion(),
			Reason:   updateFailureReason(updateErr),
			FailedAt: time.Now().UTC(),
		}
		input.IfVersion = &existing.Version
	case updateErr == nil && existing.UpdateFailure != nil:
		// Guarded too: once another install replaced the package this pass
		// read, the record (if any) is about updating that install and is not
		// this pass's to clear.
		input.ClearUpdateFailure = true
		input.IfInstallPath = &existing.InstallPath
	default:
		return
	}
	err := s.installations.Update(ctx, existing.ID, input)
	if err != nil && !errors.Is(err, ErrInstallationNotFound) && !errors.Is(err, ErrInstallationChanged) && !isVersionManaged(err) && !errors.Is(err, errProvisionRestoreHeld) {
		summary.recordFailuref("record update result for plugin %s: %v", existing.PluginID, err)
	}
}

// updateFailureReason is the admin-facing reason for a refused update: a
// PackageError's message, which names no URL or checksum, or a generic line.
func updateFailureReason(err error) string {
	packageErr, ok := AsPackageError(err)
	if !ok || strings.TrimSpace(packageErr.Message) == "" {
		return updateFailureGenericReason
	}
	reason := logredact.SanitizeText(packageErr.Message)
	if runes := []rune(reason); len(runes) > maxUpdateFailureReasonRunes {
		reason = string(runes[:maxUpdateFailureReasonRunes-1]) + "…"
	}
	return reason
}

type repositoryPluginKey struct {
	RepositoryID int
	PluginID     string
}

func latestCatalogEntriesByRepository(entries []CatalogEntry) map[repositoryPluginKey]CatalogEntry {
	latest := make(map[repositoryPluginKey]CatalogEntry, len(entries))
	for _, entry := range entries {
		if entry.Manifest == nil {
			continue
		}
		pluginID := entry.Manifest.GetPluginId()
		key := repositoryPluginKey{RepositoryID: entry.RepositoryID, PluginID: pluginID}
		if existing, ok := latest[key]; ok {
			if compareVersions(entry.Manifest.GetVersion(), existing.Manifest.GetVersion()) <= 0 {
				continue
			}
		}
		latest[key] = entry
	}
	return latest
}

func latestCatalogEntriesForSource(entries []CatalogEntry, sourceKind string) map[string]CatalogEntry {
	latest := make(map[string]CatalogEntry, len(entries))
	for _, entry := range entries {
		if entry.Manifest == nil || entry.SourceKind != sourceKind {
			continue
		}
		pluginID := entry.Manifest.GetPluginId()
		if existing, ok := latest[pluginID]; ok && compareVersions(entry.Manifest.GetVersion(), existing.Manifest.GetVersion()) <= 0 {
			continue
		}
		latest[pluginID] = entry
	}
	return latest
}

func (s *AutoUpdateService) installResolvedCatalogTarget(ctx context.Context, target *ResolvedCatalogInstall) (*InstallResult, error) {
	if target == nil {
		return nil, fmt.Errorf("catalog install target is required")
	}

	automaticTarget := target.forAutomaticInstall()
	if target.LegacyArchive {
		return s.installer.InstallRemote(ctx, automaticTarget.ArchiveRequest())
	}

	return s.installer.InstallBinary(ctx, automaticTarget.BinaryRequest())
}

type autoUpdateOutcome int

const (
	autoUpdateOutcomeNone autoUpdateOutcome = iota
	autoUpdateOutcomeUpdated
	autoUpdateOutcomeNotified
)

// recordFailuref masks credential assignments and URL userinfo before storing
// the message: failures reach the server log, the task's result data, and the
// task error shown to admins, and their text can carry repository or plugin
// diagnostics.
func (s *AutoUpdateSummary) recordFailuref(format string, args ...any) {
	s.FailedOperations++
	s.Failures = append(s.Failures, logredact.SanitizeText(fmt.Sprintf(format, args...)))
}
