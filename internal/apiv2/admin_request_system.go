package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
)

// RequestSystemSettingsService is the slice of *portal.Manager the operations
// use.
type RequestSystemSettingsService interface {
	ImportAndChoose(ctx context.Context, owner requestsystem.Owner, shareEmail bool, expected int64) (*portal.Settings, error)
	Settings(ctx context.Context) (*portal.Settings, error)
	Available(ctx context.Context) ([]portal.Available, error)
	Active(ctx context.Context) (*portal.System, error)
	Update(ctx context.Context, active *requestsystem.Owner, shareEmail bool, expected int64) (*portal.Settings, error)
}

// AdminRequestSystemRef names a request system by its plugin, which survives a
// reinstall.
type AdminRequestSystemRef struct {
	PluginID     string `json:"plugin_id" minLength:"1" maxLength:"255" example:"silo.requests.example"`
	CapabilityID string `json:"capability_id" minLength:"1" maxLength:"255" example:"requests"`
}

type AdminRequestSystemOption struct {
	AdminRequestSystemRef
	InstallationID     ID     `json:"installation_id"`
	Name               string `json:"name"`
	Description        string `json:"description"`
	CanImport          bool   `json:"can_import,omitempty" doc:"Setup can import saved connections and compatible rules from an earlier version of Silo"`
	UsesRequesterEmail bool   `json:"uses_requester_email" doc:"The plugin matches people to accounts on another service by email address, once share_requester_email allows it"`
}

type AdminRequestSystem struct {
	Active              NullableObject[AdminRequestSystemRef] `json:"active" doc:"The plugin that runs requests, including Manual requests"`
	ShareRequesterEmail bool                                  `json:"share_requester_email" doc:"The active plugin sees requesters' email addresses, if it asks for them"`
	Ready               bool                                  `json:"ready" doc:"The active plugin can take requests"`
	Problem             string                                `json:"problem,omitempty" doc:"What keeps the active plugin from taking requests"`
	Available           []AdminRequestSystemOption            `json:"available" doc:"Plugins that can run requests, including Manual requests"`
}

type AdminRequestSystemOutput struct {
	ETag string `header:"ETag"`
	Body AdminRequestSystem
}

type AdminRequestSystemInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        struct {
		ImportExisting      bool                                  `json:"import_existing,omitempty" doc:"Import enabled servers, credentials, and compatible rules from an earlier version of Silo when switching to a plugin with no settings yet"`
		Active              NullableObject[AdminRequestSystemRef] `json:"active" doc:"Send null to select Manual requests. Existing requests stay with the plugin that created them."`
		ShareRequesterEmail bool                                  `json:"share_requester_email"`
	}
}

func registerAdminRequestSystem(reg *Registry) {
	op := func(method, id, summary string) Operation {
		o := Operation{Operation: humaOp(method, Prefix+"/admin/request-system", id, "admin", summary), Class: ClassActingAdmin, ServiceBacked: true}
		if method != http.MethodGet {
			o.DemoRestricted, o.Guarded, o.RetrySafety = true, true, RetrySafetyNaturalIdempotent
		}
		return o
	}
	Register(reg, op(http.MethodGet, "getAdminRequestSystem", "Get which request system runs, and the ones that could."), reg.getAdminRequestSystem)
	Register(reg, op(http.MethodPut, "updateAdminRequestSystem", "Choose the request system. A plugin has to answer before it can be chosen."), reg.updateAdminRequestSystem)
}

func (reg *Registry) requestSystemSettings() (RequestSystemSettingsService, *Problem) {
	if reg.deps.RequestSystemSettings == nil {
		return nil, unavailable("request_system")
	}
	return reg.deps.RequestSystemSettings, nil
}

func requestSystemSettingsTag(revision int64) EntityTag {
	return RenderETag("request-system", "server", revision)
}

func (reg *Registry) getAdminRequestSystem(ctx context.Context, _ *struct{}) (*AdminRequestSystemOutput, error) {
	svc, p := reg.requestSystemSettings()
	if p != nil {
		return nil, p
	}
	settings, err := svc.Settings(ctx)
	if err != nil {
		return nil, serviceProblem(err)
	}
	return adminRequestSystemOf(ctx, svc, settings)
}

func adminRequestSystemOf(ctx context.Context, svc RequestSystemSettingsService, settings *portal.Settings) (*AdminRequestSystemOutput, error) {
	available, err := svc.Available(ctx)
	if err != nil {
		return nil, serviceProblem(err)
	}
	body := AdminRequestSystem{ShareRequesterEmail: settings.ShareEmail, Available: []AdminRequestSystemOption{}}
	if settings.Active != nil {
		body.Active.Value = &AdminRequestSystemRef{PluginID: settings.Active.PluginID, CapabilityID: settings.Active.CapabilityID}
		system, err := svc.Active(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		if system != nil {
			body.Ready, body.Problem = system.Ready, system.Problem
		}
	}
	for _, system := range available {
		body.Available = append(body.Available, AdminRequestSystemOption{
			AdminRequestSystemRef: AdminRequestSystemRef{PluginID: system.PluginID, CapabilityID: system.CapabilityID},
			InstallationID:        IDFromInt(int64(system.InstallationID)), Name: system.DisplayName, Description: system.Description,
			UsesRequesterEmail: system.UsesRequesterEmail, CanImport: system.CanImport,
		})
	}
	return &AdminRequestSystemOutput{ETag: requestSystemSettingsTag(settings.Revision).String(), Body: body}, nil
}

func (reg *Registry) updateAdminRequestSystem(ctx context.Context, in *AdminRequestSystemInput) (*AdminRequestSystemOutput, error) {
	svc, p := reg.requestSystemSettings()
	if p != nil {
		return nil, p
	}
	current, err := svc.Settings(ctx)
	if err != nil {
		return nil, serviceProblem(err)
	}
	if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, requestSystemSettingsTag(current.Revision)); p != nil {
		return nil, p
	}
	var active *requestsystem.Owner
	if chosen := in.Body.Active.Value; chosen != nil {
		active = &requestsystem.Owner{PluginID: chosen.PluginID, CapabilityID: chosen.CapabilityID}
	}
	var settings *portal.Settings
	if in.Body.ImportExisting {
		if active == nil || current.Active != nil && *active == *current.Active {
			return nil, NewProblem(TypeValidationFailed, "Choose a plugin to switch to before importing settings.")
		}
		settings, err = svc.ImportAndChoose(ctx, *active, in.Body.ShareRequesterEmail, current.Revision)
	} else {
		settings, err = svc.Update(ctx, active, in.Body.ShareRequesterEmail, current.Revision)
	}
	var problem *portal.ImportProblem
	switch {
	case errors.As(err, &problem):
		return nil, NewProblem(TypeValidationFailed, problem.Error())
	case errors.Is(err, portal.ErrStaleSettings):
		latest, err := svc.Settings(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		return nil, StaleVersionProblem(requestSystemSettingsTag(latest.Revision))
	case errors.Is(err, portal.ErrUnavailable):
		return nil, NewProblem(TypeDependencyUnavailable, "The plugin is not installed, is turned off or did not answer. Nothing was changed.")
	case err != nil:
		return nil, serviceProblem(err)
	}
	return adminRequestSystemOf(ctx, svc, settings)
}
