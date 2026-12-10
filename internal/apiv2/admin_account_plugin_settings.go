package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// An account's plugin settings, read and replaced by an administrator. Plugin
// settings belong to the account, not to a profile, so these address the
// account alone and pass its id to the plugin service explicitly. The values
// of settings the plugin marks secret are withheld from the administrator,
// who sees only which of them hold a value and may clear optional ones.

// adminPluginSettings is the administrator's projection of
// *handlers.PluginHandler, asserted on reg.deps.PluginSettings.
type adminPluginSettings interface {
	GetAdminUserPluginSettings(ctx context.Context, userID, installationID int) (handlers.AdminPluginSettingsView, error)
	SetAdminUserPluginSettings(ctx context.Context, userID, installationID int, write handlers.AdminPluginSettingsWrite) error
}

// AdminPluginSettings is getAdminUserPluginSettings's body: the
// getPluginSettings body with secret values withheld, and which secret
// settings hold a value.
type AdminPluginSettings struct {
	PluginSettings
	ConfiguredSecrets []string `json:"configured_secrets" required:"true" doc:"The keys of the plugin's secret settings that hold a non-empty stored value, sorted; empty, never null. Their values are never shown" example:"[\"api_token\"]"`
}

// AdminPluginSettingsOutput is the getAdminUserPluginSettings and
// updateAdminUserPluginSettings response.
type AdminPluginSettingsOutput struct {
	Body AdminPluginSettings
}

// AdminPluginSettingsWrite is the updateAdminUserPluginSettings body: the
// updatePluginSettings body, and the secret settings to clear.
type AdminPluginSettingsWrite struct {
	PluginSettingsWrite
	ClearSecrets []string `json:"clear_secrets,omitempty" maxItems:"200" doc:"Keys of optional secret settings whose stored value to remove. A secret setting values leaves out otherwise keeps its value. A key that is not a secret setting, is also in values, or is required is refused at its entry" example:"[\"api_token\"]"`
}

// AdminPluginSettingsListInput is the listAdminUserPluginSettings request.
type AdminPluginSettingsListInput struct {
	ID ID `path:"id" doc:"The account" example:"7"`
}

// AdminPluginSettingsInput is the getAdminUserPluginSettings request.
type AdminPluginSettingsInput struct {
	ID             ID `path:"id" doc:"The account" example:"7"`
	InstallationID ID `path:"installation_id" doc:"The plugin installation" example:"3"`
}

// AdminPluginSettingsWriteInput is the updateAdminUserPluginSettings request.
type AdminPluginSettingsWriteInput struct {
	ID             ID `path:"id" doc:"The account" example:"7"`
	InstallationID ID `path:"installation_id" doc:"The plugin installation" example:"3"`
	Body           AdminPluginSettingsWrite
}

// adminPluginSettingsTarget resolves the account (a write applies the Owner
// rules) and the installation id. An identifier that names no installation is
// the same 404 as an unknown one, as on getPluginSettings.
func (reg *Registry) adminPluginSettingsTarget(ctx context.Context, rawID, rawInstallation ID, write bool) (adminPluginSettings, int, int, *Problem) {
	svc, ok := reg.deps.PluginSettings.(adminPluginSettings)
	if !ok {
		return nil, 0, 0, unavailable("plugin settings")
	}
	view, p := reg.adminTargetAccount(ctx, rawID, write)
	if p != nil {
		return nil, 0, 0, p
	}
	installation, err := intOfID(rawInstallation)
	if err != nil || installation <= 0 {
		return nil, 0, 0, NewProblem(TypeNotFound, "Plugin installation not found")
	}
	return svc, view.User.ID, installation, nil
}

func registerAdminAccountPluginSettings(reg *Registry) {
	list := adminAccountOperation(http.MethodGet, "/{id}/settings/plugins", "listAdminUserPluginSettings", false)
	list.Summary = "List the plugins that expose settings to an account."
	list.Description = "The enabled plugins with user settings or navigable routes, as listPluginSettings answers. Every account sees the same list; read an account's values with getAdminUserPluginSettings. 404 not_found when the account does not exist."
	Register(reg, list, func(ctx context.Context, in *AdminPluginSettingsListInput) (*PluginSettingsInstallationCollectionOutput, error) {
		if reg.deps.PluginSettings == nil {
			return nil, unavailable("plugin settings")
		}
		if _, p := reg.adminTargetAccount(ctx, in.ID, false); p != nil {
			return nil, p
		}
		views, err := reg.deps.PluginSettings.ListUserPluginSettings(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		items := make([]PluginSettingsInstallation, 0, len(views))
		for _, v := range views {
			items = append(items, pluginSettingsInstallationFromView(v))
		}
		return &PluginSettingsInstallationCollectionOutput{Body: PluginSettingsInstallationCollection{Collection: NewCollection(items)}}, nil
	})

	get := adminAccountOperation(http.MethodGet, "/{id}/settings/plugins/{installation_id}", "getAdminUserPluginSettings", false)
	get.Summary = "Get an account's values for a plugin installation's settings."
	get.Description = "The installation's user settings and the account's stored values, as getPluginSettings answers the account itself, except that it shows only values of settings the plugin declares and does not mark secret: a value whose schema says writeOnly or format password, or that the current schema no longer declares, is left out. configured_secrets lists the secret settings that hold a non-empty value, without their values. 404 not_found when the account does not exist, or the installation is unknown, disabled, built in, or exposes no user settings."
	Register(reg, get, func(ctx context.Context, in *AdminPluginSettingsInput) (*AdminPluginSettingsOutput, error) {
		svc, userID, installation, p := reg.adminPluginSettingsTarget(ctx, in.ID, in.InstallationID, false)
		if p != nil {
			return nil, p
		}
		return adminPluginSettingsOutput(ctx, svc, userID, installation)
	})

	put := adminAccountOperation(http.MethodPut, "/{id}/settings/plugins/{installation_id}", "updateAdminUserPluginSettings", false)
	put.RetrySafety = RetrySafetyNaturalIdempotent
	put.Errors = append(put.Errors, http.StatusConflict)
	put.Summary = "Replace an account's values for a plugin installation's settings."
	put.Description = "Takes the updatePluginSettings body and replaces the account's stored values, as updatePluginSettings checks them against the plugin's schema (every key declared, every required setting left with a value), then answers as getAdminUserPluginSettings. A secret setting values leaves out keeps the value stored at the time of the write; sending its key replaces it, and naming it in clear_secrets removes it. A stored value the current schema no longer declares is kept too. A refused value is 422 validation_failed at body.values.<key> (a required setting left without a value included) or body.clear_secrets[i]. 409 conflict when the settings the plugin declares, or which of them are required or secret, changed between the server's first read of its schema and the check just before storing, as when the plugin is upgraded meanwhile: nothing is stored, and the client reloads the settings and builds the write again from the reloaded values, since the upgrade may now show stored values the first write left out. Other schema changes, such as a new default, and an upgrade that lands after that check are not detected. 404 not_found as getAdminUserPluginSettings." + adminSettingsOwnerRule
	Register(reg, put, func(ctx context.Context, in *AdminPluginSettingsWriteInput) (*AdminPluginSettingsOutput, error) {
		svc, userID, installation, p := reg.adminPluginSettingsTarget(ctx, in.ID, in.InstallationID, true)
		if p != nil {
			return nil, p
		}
		write := handlers.AdminPluginSettingsWrite{Values: NonNilMap(map[string]string(in.Body.Values)), ClearSecrets: in.Body.ClearSecrets}
		if err := svc.SetAdminUserPluginSettings(ctx, userID, installation, write); err != nil {
			return nil, adminPluginSettingsProblem(err)
		}
		return adminPluginSettingsOutput(ctx, svc, userID, installation)
	})
}

// adminPluginSettingsProblem renders a refused write: a refused member is
// 422 validation_failed at body.<member> (body.values.<key>,
// body.clear_secrets[i]); a store failure stays a 500.
func adminPluginSettingsProblem(err error) *Problem {
	var apiErr *handlers.APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest && apiErr.Field != "" {
		return validationProblem(locationBody+"."+apiErr.Field, codeInvalid, apiErr.Message)
	}
	return serviceProblem(err)
}

// adminPluginSettingsOutput reads an installation's settings surface and the
// account's values for it, secrets withheld.
func adminPluginSettingsOutput(ctx context.Context, svc adminPluginSettings, userID, installation int) (*AdminPluginSettingsOutput, error) {
	view, err := svc.GetAdminUserPluginSettings(ctx, userID, installation)
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &AdminPluginSettingsOutput{Body: AdminPluginSettings{
		PluginSettings: PluginSettings{
			Installation: pluginSettingsInstallationFromView(view.Installation),
			Values:       PluginSettingValues(NonNilMap(view.Values)),
		},
		ConfiguredSecrets: NonNil(view.ConfiguredSecrets),
	}}, nil
}
