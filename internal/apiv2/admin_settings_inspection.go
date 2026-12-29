package apiv2

import (
	"context"
	"errors"
	"slices"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/config"
)

type AdminSettingsInspectionService interface {
	InspectAdminSettings(context.Context, bool) (map[string]string, error)
	InspectAdminSensitiveSettings(context.Context) (handlers.AdminSensitiveSettingsStatus, error)
}

// AdminSettingValues contains the extensible server settings registry's string
// values. Sensitive and machine-managed keys are excluded by the service.
type AdminSettingValues map[string]string

func (AdminSettingValues) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeObject, AdditionalProperties: &huma.Schema{Type: huma.TypeString}, Extensions: map[string]any{extExtensionBag: "admin-setting-values"}}
}

type AdminSettingValuesOutput struct {
	ETag string `header:"ETag"`
	Body AdminSettingValues
}
type AdminRestartKeys struct {
	Keys     []string `json:"keys"`
	Prefixes []string `json:"prefixes"`
}
type AdminRestartKeysOutput struct{ Body AdminRestartKeys }
type AdminRedisPeersOutput struct {
	Body struct {
		Servers bool `json:"servers" doc:"Another API server reported in the last two minutes."`
		Proxies bool `json:"proxies" doc:"A proxy passed a health check in the last two minutes."`
	}
}
type AdminProfileMetadataLanguages struct {
	Languages []string `json:"languages" doc:"BCP 47 tags, sorted, that at least one profile chose as its metadata language or as a per-language exception. Profiles that follow the library or each title's original language add none."`
}
type AdminProfileMetadataLanguagesOutput struct{ Body AdminProfileMetadataLanguages }
type AdminSensitiveStatus struct {
	Configured   []string `json:"configured"`
	ManagedByEnv []string `json:"managed_by_env"`
	// ManagedByEnvVars names, for each key in ManagedByEnv, the environment
	// variable that sets it on the server that answered.
	ManagedByEnvVars map[string]string `json:"managed_by_env_vars" doc:"The environment variable that sets each key in managed_by_env, keyed by setting key."`
}
type AdminSensitiveStatusOutput struct{ Body AdminSensitiveStatus }

func registerAdminSettingsInspection(reg *Registry) {
	op := func(path, id, summary string, backed bool) Operation {
		return Operation{Operation: humaOp("GET", Prefix+"/admin/settings"+path, id, "admin-settings", summary), Class: ClassActingAdmin, ServiceBacked: backed}
	}
	Register(reg, op("", "getAdminStoredSettings", "Read stored administrator settings with secrets excluded.", true), func(ctx context.Context, _ *struct{}) (*AdminSettingValuesOutput, error) {
		return reg.inspectAdminSettings(ctx, false)
	})
	Register(reg, op("/effective", "getAdminEffectiveSettings", "Read active administrator settings including runtime defaults, with secrets excluded.", true), func(ctx context.Context, _ *struct{}) (*AdminSettingValuesOutput, error) {
		return reg.inspectAdminSettings(ctx, true)
	})
	Register(reg, op("/restart-keys", "getAdminRestartKeys", "Read the compiled keys and prefixes requiring a restart.", false), func(context.Context, *struct{}) (*AdminRestartKeysOutput, error) {
		return &AdminRestartKeysOutput{Body: AdminRestartKeys{Keys: NonNil(config.RestartRequiredKeys()), Prefixes: NonNil(config.RestartRequiredPrefixes())}}, nil
	})
	Register(reg, op("/redis-peers", "getAdminRedisPeers", "Check for other servers and proxies before changing Redis settings.", true), func(ctx context.Context, _ *struct{}) (*AdminRedisPeersOutput, error) {
		if reg.deps.RedisPeers == nil {
			return nil, unavailable("Redis peers")
		}
		servers, proxies, err := reg.deps.RedisPeers(ctx)
		if err != nil {
			return nil, unavailable("Redis peers")
		}
		out := new(AdminRedisPeersOutput)
		out.Body.Servers, out.Body.Proxies = servers, proxies
		return out, nil
	})
	Register(reg, op("/profile-metadata-languages", "getAdminProfileMetadataLanguages", "Read the metadata languages the server's profiles use, to suggest values for metadata.saved_languages.", true), reg.adminProfileMetadataLanguages)
	Register(reg, op("/sensitive-status", "getAdminSensitiveSettingsStatus", "Read configured secret key names without returning secret values.", true), reg.inspectAdminSensitiveSettings)
}
func (reg *Registry) adminProfileMetadataLanguages(ctx context.Context, _ *struct{}) (*AdminProfileMetadataLanguagesOutput, error) {
	if reg.deps.ProfileMetadataLanguages == nil {
		return nil, unavailable("profile languages")
	}
	languages, err := reg.deps.ProfileMetadataLanguages(ctx)
	if err != nil {
		return nil, serviceProblem(err)
	}
	languages = slices.DeleteFunc(languages, func(tag string) bool { return tag == access.OriginalMetadataLanguage })
	slices.Sort(languages)
	return &AdminProfileMetadataLanguagesOutput{Body: AdminProfileMetadataLanguages{Languages: NonNil(languages)}}, nil
}
func adminSettingsInspectionProblem(err error) error {
	if problem, ok := errors.AsType[*Problem](err); ok {
		return problem
	}

	if errors.Is(err, handlers.ErrAdminSettingsUnavailable) {
		return unavailable("administrator settings")
	}
	return serviceProblem(err)
}
func (reg *Registry) inspectAdminSettings(ctx context.Context, effective bool) (*AdminSettingValuesOutput, error) {
	if reg.deps.AdminSettingsInspection == nil {
		return nil, unavailable("administrator settings")
	}
	if reg.deps.AdminSettingsWrite != nil {
		snapshot, err := reg.deps.AdminSettingsWrite.InspectAdminSettingsSnapshot(ctx)
		if err != nil {
			return nil, adminSettingsInspectionProblem(err)
		}
		tag, err := reg.adminSettingsSnapshotTag(ctx, snapshot)
		if err != nil {
			return nil, adminSettingsInspectionProblem(err)
		}
		values := snapshot.VisibleStored
		if effective {
			values = snapshot.VisibleEffective
		}
		return &AdminSettingValuesOutput{ETag: tag.String(), Body: AdminSettingValues(NonNilMap(values))}, nil
	}
	values, err := reg.deps.AdminSettingsInspection.InspectAdminSettings(ctx, effective)
	if err != nil {
		return nil, adminSettingsInspectionProblem(err)
	}
	return &AdminSettingValuesOutput{Body: AdminSettingValues(NonNilMap(values))}, nil
}
func (reg *Registry) inspectAdminSensitiveSettings(ctx context.Context, _ *struct{}) (*AdminSensitiveStatusOutput, error) {
	if reg.deps.AdminSettingsInspection == nil {
		return nil, unavailable("administrator settings")
	}
	status, err := reg.deps.AdminSettingsInspection.InspectAdminSensitiveSettings(ctx)
	if err != nil {
		return nil, adminSettingsInspectionProblem(err)
	}
	return &AdminSensitiveStatusOutput{Body: AdminSensitiveStatus{Configured: NonNil(status.Configured), ManagedByEnv: NonNil(status.ManagedByEnv), ManagedByEnvVars: NonNilMap(status.ManagedByEnvVars)}}, nil
}
