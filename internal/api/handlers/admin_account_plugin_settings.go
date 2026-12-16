package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/plugins"
)

// An administrator reads and replaces another account's plugin settings
// through the same installation checks and schema validation as the account
// itself, with one difference: an administrator sees only the values of
// settings the plugin declares and does not mark secret
// (plugins.UserConfigKeySets). An administrator manages the account's
// settings, not its credentials for other services, and an admin API key that
// leaks must not hand over every account's credentials. A stored value the
// current schema no longer declares is withheld too: it may be a credential
// under a key the plugin has since renamed. The administrator learns only
// which secret settings hold a value.

// AdminPluginSettingsView is an account's plugin settings as an administrator
// reads them: the declared, non-secret values, and which secret settings
// hold a value.
type AdminPluginSettingsView struct {
	PluginUserSettingsDetailView
	// ConfiguredSecrets are the declared secret settings whose stored value
	// is not empty, sorted. Never their values.
	ConfiguredSecrets []string
}

// AdminPluginSettingsWrite is an administrator's replacement of an account's
// plugin settings.
type AdminPluginSettingsWrite struct {
	// Values replace the stored values. A secret setting Values leaves out
	// keeps its stored value; sending its key replaces it.
	Values map[string]string
	// ClearSecrets names optional secret settings whose stored value is
	// removed. A key here may not also be in Values.
	ClearSecrets []string
}

// Field names of a refused admin plugin settings write: the member at fault,
// with the setting key (values.<key>) or the entry (clear_secrets[i]).
const (
	pluginSettingsFieldValues       = "values"
	pluginSettingsFieldClearSecrets = "clear_secrets"
)

// GetAdminUserPluginSettings is GetUserPluginSettings for an administrator
// reading another account, showing only declared, non-secret values and
// which secret settings are configured.
func (h *PluginHandler) GetAdminUserPluginSettings(ctx context.Context, userID, installationID int) (AdminPluginSettingsView, error) {
	view, manifest, err := h.userPluginSettings(ctx, userID, installationID)
	if err != nil {
		return AdminPluginSettingsView{}, err
	}
	public, secrets := plugins.UserConfigKeySets(manifest)
	configured := configuredSecrets(view.Values, secrets)
	view.Values = visibleUserConfig(view.Values, public)
	return AdminPluginSettingsView{PluginUserSettingsDetailView: view, ConfiguredSecrets: configured}, nil
}

// SetAdminUserPluginSettings is SetUserPluginSettings for an administrator
// replacing another account's values. A secret setting the request leaves
// out keeps its stored value, kept by the store's write rather than read here
// and written back: the administrator was never shown it, so leaving it out
// does not ask to clear it. ClearSecrets clears optional ones.
func (h *PluginHandler) SetAdminUserPluginSettings(ctx context.Context, userID, installationID int, write AdminPluginSettingsWrite) error {
	_, manifest, err := h.loadUserConfigInstallation(ctx, installationID)
	if err != nil {
		return err
	}
	return replaceAdminUserConfig(ctx, h.userConfig, userID, installationID, manifest, write)
}

// userConfigReplacer is the write *plugins.UserConfigStore offers.
type userConfigReplacer interface {
	Replace(ctx context.Context, userID, installationID int, change plugins.UserConfigChange) error
}

// replaceAdminUserConfig validates write's clear_secrets against manifest and
// hands the store the values with every other secret setting kept, and every
// stored value the schema no longer declares: the administrator was never
// shown those either. The store refuses the write when the plugin's schema
// changed since manifest was read, as a 409 the administrator retries: an
// upgrade in between could otherwise turn a key keep left out into one the
// write deletes.
func replaceAdminUserConfig(ctx context.Context, store userConfigReplacer, userID, installationID int, manifest *pluginv1.PluginManifest, write AdminPluginSettingsWrite) error {
	_, secrets := plugins.UserConfigKeySets(manifest)
	required := make(map[string]bool)
	for _, schema := range manifest.GetUserConfigSchema() {
		if schema.GetRequired() {
			required[schema.GetKey()] = true
		}
	}
	cleared := make(map[string]bool, len(write.ClearSecrets))
	for i, key := range write.ClearSecrets {
		field := pluginSettingsFieldClearSecrets + "[" + strconv.Itoa(i) + "]"
		_, sent := write.Values[key]
		switch {
		case !slices.Contains(secrets, key):
			return fieldError(field, key+" is not a secret setting of this plugin; leave it out of values to clear it")
		case sent:
			return fieldError(field, "values also sets "+key+"; send a new value or clear it, not both")
		case required[key]:
			return fieldError(field, key+" is required and cannot be cleared; send a new value instead")
		}
		cleared[key] = true
	}
	var keep []string
	for _, key := range secrets {
		if !cleared[key] {
			keep = append(keep, key)
		}
	}
	err := store.Replace(ctx, userID, installationID, plugins.UserConfigChange{Values: write.Values, Keep: keep, KeepUndeclared: true, CheckSchema: true, Schema: manifest.GetUserConfigSchema()})
	return userConfigWriteError(ctx, installationID, err, true)
}

// userConfigWriteError renders a plugin user config write's error: a schema
// refusal is 400 bad_request on values (values.<key> when keyed), a schema
// that changed during the write is 409 conflict, anything else is a store
// failure, 500.
func userConfigWriteError(ctx context.Context, installationID int, err error, keyed bool) error {
	if err == nil {
		return nil
	}
	var invalid *plugins.UserConfigError
	if errors.As(err, &invalid) {
		field := pluginSettingsFieldValues
		if keyed {
			field += "." + invalid.Key
		}
		return fieldError(field, invalid.Error())
	}
	if errors.Is(err, plugins.ErrUserConfigSchemaChanged) {
		return (&APIError{Status: http.StatusConflict, Code: policyErrorConflict, Message: "The plugin's settings changed while saving; reload them and try again"}).WithCause(err)
	}
	slog.ErrorContext(ctx, "storing plugin user config", "component", "api", "installation_id", installationID, "error", err)
	return (&APIError{Status: http.StatusInternalServerError, Code: policyErrorInternal, Message: "Failed to store plugin settings"}).WithCause(err)
}

// visibleUserConfig keeps the stored values of the public keys only.
func visibleUserConfig(stored map[string]string, public []string) map[string]string {
	visible := make(map[string]string, len(public))
	for _, key := range public {
		if value, ok := stored[key]; ok {
			visible[key] = value
		}
	}
	return visible
}

// configuredSecrets lists, sorted, the secret keys whose stored value is not
// blank.
func configuredSecrets(stored map[string]string, secrets []string) []string {
	configured := []string{}
	for _, key := range secrets {
		if strings.TrimSpace(stored[key]) != "" {
			configured = append(configured, key)
		}
	}
	slices.Sort(configured)
	return configured
}
