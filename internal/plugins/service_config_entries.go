package plugins

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	publicconfig "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
)

// ErrConfigEntryNotFound reports an entry of a repeatable schema that is not
// there, or not any more.
var ErrConfigEntryNotFound = errors.New("plugin configuration entry not found")

const (
	// maxRepeatedEntries bounds the entries of one repeatable schema. Every
	// start of the plugin hands it all of them.
	maxRepeatedEntries = 50
	entryIDLength      = 12
)

// AddGlobalConfigEntry stores a new entry of a repeatable schema under a key
// it makes and returns, checked like any other save.
func (s *Service) AddGlobalConfigEntry(ctx context.Context, installationID int, schemaKey string, value map[string]any) (string, error) {
	if s.configs == nil {
		return "", errors.New("plugin config store not configured")
	}
	schemaKey = strings.TrimSpace(schemaKey)
	key := publicconfig.EntryKey(schemaKey, strings.ToLower(rand.Text()[:entryIDLength]))
	_, manifest, err := s.currentManifestForConfig(ctx, installationID)
	if err != nil {
		return "", err
	}
	if !globalConfigSchema(manifest, key).GetRepeatable() {
		return "", &ConfigValidationError{Message: fmt.Sprintf("%q is not a setting that can be added several times", schemaKey)}
	}
	configs, err := s.configs.ListGlobalConfigs(ctx, installationID)
	if err != nil {
		return "", fmt.Errorf("load existing plugin config: %w", err)
	}
	entries := 0
	for _, config := range configs {
		if of, _, isEntry := publicconfig.SplitEntryKey(config.Key); isEntry && of == schemaKey {
			entries++
		}
	}
	if entries >= maxRepeatedEntries {
		return "", &ConfigValidationError{Message: fmt.Sprintf("at most %d of these can be added", maxRepeatedEntries)}
	}
	if err := s.saveGlobalConfig(ctx, installationID, key, value, nil, true); err != nil {
		return "", err
	}
	return key, nil
}

// RemoveGlobalConfigEntry deletes an entry of a repeatable schema. A plugin
// that checks the entry before it is saved is asked first, with no values.
func (s *Service) RemoveGlobalConfigEntry(ctx context.Context, installationID int, key string) error {
	if s.configs == nil {
		return errors.New("plugin config store not configured")
	}
	for range maxConfigSaveAttempts {
		_, manifest, err := s.currentManifestForConfig(ctx, installationID)
		if errors.Is(err, ErrInstallationChanged) {
			continue
		}
		if err != nil {
			return err
		}
		schema := globalConfigSchema(manifest, key)
		if !schema.GetRepeatable() {
			return ErrConfigEntryNotFound
		}
		_, updatedAt, err := s.storedGlobalConfigEntry(ctx, installationID, key, true)
		if err != nil {
			return err
		}
		if updatedAt == nil {
			return ErrConfigEntryNotFound
		}
		if schema.GetCheckBeforeSave() {
			if err := s.checkBeforeSave(ctx, installationID, key, map[string]any{}); err != nil {
				return err
			}
		}
		deleted, err := s.configs.DeleteGlobalConfig(ctx, installationID, key, *updatedAt)
		if err != nil {
			return fmt.Errorf("remove plugin config: %w", err)
		}
		if deleted {
			return s.afterGlobalConfigSaved(ctx, installationID)
		}
	}
	return errors.New("remove plugin config: concurrent updates did not settle")
}
