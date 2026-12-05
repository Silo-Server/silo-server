package plugins

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type userConfigSchemaResolver interface {
	UserConfigSchema(ctx context.Context, installationID int) ([]*pluginv1.ConfigSchema, error)
}

type UserConfigStore struct {
	provider userstore.UserStoreProvider
	schemas  userConfigSchemaResolver
}

func NewUserConfigStore(provider userstore.UserStoreProvider, schemas userConfigSchemaResolver) *UserConfigStore {
	return &UserConfigStore{
		provider: provider,
		schemas:  schemas,
	}
}

func (s *UserConfigStore) Get(ctx context.Context, userID, installationID int) (map[string]string, error) {
	store, err := s.provider.ForUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("load user store: %w", err)
	}
	return listUserConfig(ctx, store, installationID)
}

// UserConfigError is a write the plugin's user_config_schema refuses, for one
// key. Any other error from Set or Replace is a failure to read or store.
type UserConfigError struct {
	Key    string
	Reason string
}

func (e *UserConfigError) Error() string {
	return fmt.Sprintf("plugin user config key %q %s", e.Key, e.Reason)
}

// ErrUserConfigSchemaChanged refuses a Replace whose caller decided what to
// keep from a schema the installation no longer has: a plugin upgrade landed
// in between. The caller reloads the schema and tries again.
var ErrUserConfigSchemaChanged = errors.New("plugin user config schema changed")

// UserConfigChange replaces an account's values for one installation.
type UserConfigChange struct {
	// Values are the values to store. Every stored key Values leaves out is
	// removed, except those Keep names.
	Values map[string]string
	// Keep names keys Values leaves out that keep their stored value. The
	// write leaves those rows alone rather than writing back a value read
	// earlier, so a change made to one meanwhile is not overwritten.
	Keep []string
	// KeepUndeclared keeps every stored key the schema no longer declares,
	// for a writer that was never shown those values: one may be a
	// credential under a key the plugin has since renamed.
	KeepUndeclared bool
	// CheckSchema makes Replace refuse with ErrUserConfigSchemaChanged
	// unless the installation's current schema declares the same keys as
	// Schema, the user_config_schema the caller decided Keep from, with the
	// same required and secret flags. An upgrade in between then cannot turn
	// a key the caller meant to keep into one the write deletes. The check
	// runs before the write's transaction, so an upgrade after it is not
	// detected. An empty
	// Schema is compared too: it keeps nothing a later schema declares.
	CheckSchema bool
	Schema      []*pluginv1.ConfigSchema
}

// Set replaces the account's values for the installation with values.
func (s *UserConfigStore) Set(ctx context.Context, userID, installationID int, values map[string]string) error {
	return s.Replace(ctx, userID, installationID, UserConfigChange{Values: values})
}

// Replace applies change after validating it against the installation's
// user_config_schema: every key in Values must be declared, and every
// required key must end up with a non-empty value, sent or kept. A refusal is
// a *UserConfigError. The read of the stored values, the required check on
// kept keys and the writes run in one transaction when the store offers one,
// which both backends do.
func (s *UserConfigStore) Replace(ctx context.Context, userID, installationID int, change UserConfigChange) error {
	store, err := s.provider.ForUser(ctx, userID)
	if err != nil {
		return fmt.Errorf("load user store: %w", err)
	}

	schemas, allowed, required, err := s.schemaKeys(ctx, installationID)
	if err != nil {
		return err
	}
	if change.CheckSchema && !sameUserConfigKeys(change.Schema, schemas) {
		return ErrUserConfigSchemaChanged
	}

	for _, key := range slices.Sorted(maps.Keys(change.Values)) {
		if _, ok := allowed[key]; !ok {
			return &UserConfigError{Key: key, Reason: "is not declared in schema"}
		}
	}
	keep := make(map[string]bool, len(change.Keep))
	for _, key := range change.Keep {
		if _, sent := change.Values[key]; !sent {
			keep[key] = true
		}
	}
	requiredKeys := slices.Sorted(maps.Keys(required))
	for _, key := range requiredKeys {
		if !keep[key] && strings.TrimSpace(change.Values[key]) == "" {
			return &UserConfigError{Key: key, Reason: "is required"}
		}
	}

	write := func(rows userConfigRows) error {
		stored, err := listUserConfig(ctx, rows, installationID)
		if err != nil {
			return err
		}
		for _, key := range requiredKeys {
			if keep[key] && strings.TrimSpace(stored[key]) == "" {
				return &UserConfigError{Key: key, Reason: "is required"}
			}
		}
		for key := range stored {
			if _, sent := change.Values[key]; sent || keep[key] {
				continue
			}
			if _, declared := allowed[key]; change.KeepUndeclared && !declared {
				continue
			}
			if err := rows.DeleteSetting(ctx, namespacedUserConfigKey(installationID, key)); err != nil {
				return fmt.Errorf("delete plugin user config key %q: %w", key, err)
			}
		}
		for key, value := range change.Values {
			if err := rows.SetSetting(ctx, namespacedUserConfigKey(installationID, key), value); err != nil {
				return fmt.Errorf("persist plugin user config key %q: %w", key, err)
			}
		}
		return nil
	}
	if transactioner, ok := store.(userstore.PreferenceSettingsTransactioner); ok {
		return transactioner.WithPreferenceSettingsTransaction(ctx, func(tx userstore.PreferenceSettingsWriter) error {
			return write(tx)
		})
	}
	return write(store)
}

// userConfigRows is the part of a user store, or of its settings
// transaction, that holds plugin user config.
type userConfigRows interface {
	ListSettings(ctx context.Context) ([]userstore.SettingEntry, error)
	SetSetting(ctx context.Context, key, value string) error
	DeleteSetting(ctx context.Context, key string) error
}

// listUserConfig reads the account's stored values for the installation.
func listUserConfig(ctx context.Context, rows userConfigRows, installationID int) (map[string]string, error) {
	entries, err := rows.ListSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("list user settings: %w", err)
	}

	prefix := userConfigPrefix(installationID)
	values := map[string]string{}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Key, prefix) {
			continue
		}
		values[strings.TrimPrefix(entry.Key, prefix)] = entry.Value
	}
	return values, nil
}

func (s *UserConfigStore) schemaKeys(
	ctx context.Context,
	installationID int,
) ([]*pluginv1.ConfigSchema, map[string]struct{}, map[string]struct{}, error) {
	if s.schemas == nil {
		return nil, nil, nil, errors.New("plugin user config schema resolver is required")
	}

	schemas, err := s.schemas.UserConfigSchema(ctx, installationID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("load plugin user config schema for installation %d: %w", installationID, err)
	}

	allowed := make(map[string]struct{}, len(schemas))
	required := make(map[string]struct{})
	for _, schema := range schemas {
		if schema == nil || schema.GetKey() == "" {
			continue
		}
		allowed[schema.GetKey()] = struct{}{}
		if schema.GetRequired() {
			required[schema.GetKey()] = struct{}{}
		}
	}
	return schemas, allowed, required, nil
}

// sameUserConfigKeys reports whether two user_config_schema reads declare the
// same keys, each with the same required and secret flags.
func sameUserConfigKeys(a, b []*pluginv1.ConfigSchema) bool {
	type flags struct{ secret, required bool }
	shape := func(schemas []*pluginv1.ConfigSchema) map[string]flags {
		public, secret := UserConfigKeySets(&pluginv1.PluginManifest{UserConfigSchema: schemas})
		keys := make(map[string]flags, len(public)+len(secret))
		for _, key := range public {
			keys[key] = flags{}
		}
		for _, key := range secret {
			keys[key] = flags{secret: true}
		}
		for _, schema := range schemas {
			if f, ok := keys[schema.GetKey()]; ok && schema.GetRequired() {
				f.required = true
				keys[schema.GetKey()] = f
			}
		}
		return keys
	}
	return maps.Equal(shape(a), shape(b))
}

func userConfigPrefix(installationID int) string {
	return "plugin." + strconv.Itoa(installationID) + "."
}

func namespacedUserConfigKey(installationID int, key string) string {
	return userConfigPrefix(installationID) + key
}
