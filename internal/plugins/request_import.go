package plugins

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/capability"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

// ErrImportConfigured means importing would replace or mix with existing settings.
var ErrImportConfigured = errors.New("the plugin already has settings")

// ImportRequestConfig checks the proposed settings before locking the installation.
// The caller supplies the original URL and key for each connection and rechecks
// the source and saves its rules in the same transaction as these settings.
func (s *Service) ImportRequestConfig(
	ctx context.Context, target RequestSystem, entries map[string]map[string]any,
	check func(*pluginhost.RequestSystemClient) error, save func(pgx.Tx) error,
) error {
	store, ok := s.configs.(*RuntimeConfigStore)
	if !ok || store == nil || store.cipher == nil || s.host == nil {
		return ErrRequestSystemUnavailable
	}
	id := target.InstallationID
	installation, err := s.installations.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if !installation.Enabled || installation.IsBuiltin() || runtimeOf(installation) != target.runtime {
		return ErrInstallationChanged
	}
	manifest, err := s.ensureLoadedInstallation(ctx, installation)
	if err != nil {
		return err
	}
	matches := func(c *pluginv1.CapabilityDescriptor) bool {
		return c.GetType() == capability.RequestSystem && c.GetId() == target.CapabilityID &&
			c.GetRequestSystem().GetImportFromRouter() == target.ImportFromRouter
	}
	if installation.PluginID != target.PluginID || manifest.GetPluginId() != target.PluginID ||
		target.ImportFromRouter == "" || !slices.ContainsFunc(manifest.GetCapabilities(), matches) {
		return ErrInstallationChanged
	}
	if err := s.checkRequestImport(ctx, installation, manifest, target.CapabilityID, entries, check); err != nil {
		return err
	}

	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := scanInstallation(tx.QueryRow(ctx, `SELECT `+installationColumns+` FROM plugin_installations WHERE id=$1 FOR NO KEY UPDATE`, id))
	if err != nil {
		return err
	}
	if runtimeOf(current) != target.runtime {
		return ErrInstallationChanged
	}
	// Admin saves, plugin writes and provisioning all lock this row first.
	var configured bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM plugin_runtime_configs WHERE plugin_installation_id=$1)`, id).Scan(&configured); err != nil {
		return err
	}
	owned, err := LoadProvisionOwnership(ctx, tx, id)
	if err != nil {
		return err
	}
	if configured || len(owned.ConfigFields) != 0 {
		return ErrImportConfigured
	}
	for key, value := range entries {
		if err := upsertGlobalConfig(ctx, tx, store.cipher, id, key, value); err != nil {
			return err
		}
	}
	if err := save(tx); err != nil {
		return err
	}
	if err := commitConfigUpdate(ctx, tx, id); err != nil {
		return err
	}
	// Lifecycle reconciliation retires the previous runtime. A missed
	// restart is retried on the next poll and cannot undo the import.
	s.OnLifecycleChange(ctx)
	return nil
}

func (s *Service) checkRequestImport(
	ctx context.Context, installation *Installation, manifest *pluginv1.PluginManifest,
	capabilityID string, entries map[string]map[string]any, check func(*pluginhost.RequestSystemClient) error,
) error {
	invalid := &ConfigValidationError{Message: "The imported connections do not match the plugin settings."}
	if len(entries) == 0 {
		return invalid
	}
	counts := make(map[string]int)
	for key, value := range entries {
		schema := globalConfigSchema(manifest, key)
		if !schema.GetCheckBeforeSave() || !slices.Contains(schema.GetDestinationFields(), "url") ||
			!slices.Contains(GlobalConfigSecretFields(manifest, key), "api_key") || ValidateGlobalConfigValue(manifest, key, value) != nil {
			return invalid
		}
		counts[schema.GetKey()]++
		if counts[schema.GetKey()] > maxRepeatedEntries {
			return &ConfigValidationError{Message: "There are too many connections to import."}
		}
	}
	config, err := configEntriesFromValues(entries, installation.ID)
	if err != nil {
		return invalid
	}
	err = s.withStagedPlugin(ctx, installation, manifest, config, func(client pluginClient) error {
		for _, entry := range config {
			staged := stagedCheck{key: entry.GetKey(), beforeSave: true}
			if _, err := runConfigurationCheck(ctx, client, manifest, config, staged); err != nil {
				return err
			}
		}
		if check == nil {
			return nil
		}
		system, err := client.RequestSystem(capabilityID)
		if err != nil {
			return ErrRequestSystemUnavailable
		}
		return check(system)
	})
	if _, failed := errors.AsType[*ConnectionTestError](err); failed {
		// Plugin error details may contain values from the staged configuration.
		return &ConfigValidationError{Message: "Check that each saved connection works and its settings are valid."}
	}
	return err
}
