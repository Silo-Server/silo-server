package apiv2

import (
	publicconfig "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"

	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// AdminPluginConfigurationService is the slice of *handlers.PluginHandler the
// installation mutations use: configuration write and probe, auth binding
// and task binding assignment. Every method refuses the reserved builtin row
// and reports an unknown installation as plugins.ErrInstallationNotFound.
type AdminPluginConfigurationService interface {
	SetAdminPluginConfig(context.Context, int, handlers.PluginConfigInput) error
	TestAdminPluginConfig(context.Context, int, handlers.PluginConfigInput) (handlers.PluginConnectionCheckResult, error)
	AddAdminPluginConfigEntry(ctx context.Context, id int, schemaKey string, value map[string]any) (key string, err error)
	RemoveAdminPluginConfigEntry(ctx context.Context, id int, key string) error
	SetAdminPluginAuthBinding(context.Context, int, handlers.PluginAuthBindingInput) error
	SetAdminPluginTaskBinding(context.Context, int, string, handlers.PluginTaskBindingInput) (restartRequired bool, err error)
}

// AdminPluginConfigWrite is one global configuration entry as the operator
// submits it, merged over the stored entry: an omitted field keeps its stored
// value. A declared non-secret top-level field sent as null or a blank string
// is removed, so the plugin's default applies; undeclared fields are never
// cleared that way. Manifest-declared secret fields left blank keep their
// stored value; a secret is removed only when named in clear_secrets. A
// connection test keeps a stored secret only while the rest of the entry is
// unchanged and no secret in it is entered.
type AdminPluginConfigWrite struct {
	Key          string          `json:"key" minLength:"1" maxLength:"256" doc:"The manifest global_config_schema key, with /<id> behind it for an entry of a repeatable one. Check an entry that is not saved yet under any unused id, such as server/new"`
	Value        PluginJSONValue `json:"value" doc:"The entry's fields, merged over the stored entry. A declared non-secret top-level field sent as null or a blank string is removed so the plugin default applies; blank secret fields preserve the stored secret. A connection test reuses a stored secret only while the rest of the entry is unchanged and no secret in it is entered (a secret object or list sent in it counts as entered); otherwise it also leaves out stored top-level fields the schema does not declare"`
	ClearSecrets []string        `json:"clear_secrets,omitempty" maxItems:"64" doc:"Secret fields to remove; each must be a manifest-declared secret of this key"`
}
type AdminPluginConfigInput struct {
	ID      ID `path:"id" pattern:"^[1-9][0-9]*$"`
	RawBody []byte
	Body    AdminPluginConfigWrite
}

// AdminPluginConfigEntryInput adds an entry of a repeatable schema.
type AdminPluginConfigEntryInput struct {
	ID      ID `path:"id" pattern:"^[1-9][0-9]*$"`
	RawBody []byte
	Body    struct {
		SchemaKey string          `json:"schema_key" minLength:"1" maxLength:"64" doc:"The key of a repeatable global_config_schema" example:"server"`
		Value     PluginJSONValue `json:"value" doc:"The entry's fields"`
	}
}
type AdminPluginConfigEntryOutput struct {
	Body struct {
		Key string `json:"key" doc:"The new entry's key, which never changes" example:"server/k3v9x2m4q7ab"`
	}
}
type AdminPluginConfigEntryRemoveInput struct {
	ID        ID     `path:"id" pattern:"^[1-9][0-9]*$"`
	SchemaKey string `path:"schema_key" minLength:"1" maxLength:"64"`
	EntryID   string `path:"entry_id" minLength:"1" maxLength:"32"`
}
type AdminPluginConnectionCheck struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	// Options and FieldErrors only name fields the entry's admin_form declares.
	Options     map[string][]AdminFormOption `json:"options,omitempty" doc:"The plugin's choices for the entry's dynamic_options fields, by field key. A failed check may carry them too."`
	FieldErrors map[string]string            `json:"field_errors,omitempty" doc:"What to change in the entry, by field key."`
}
type AdminPluginConnectionCheckOutput struct{ Body AdminPluginConnectionCheck }

// AdminPluginAuthBindingWrite is the whole-row auth binding assignment.
type AdminPluginAuthBindingWrite struct {
	CapabilityID  string `json:"capability_id" minLength:"1" maxLength:"256"`
	Enabled       bool   `json:"enabled"`
	DisplayOrder  int    `json:"display_order" minimum:"0" maximum:"100000"`
	AutoProvision *bool  `json:"auto_provision,omitempty" doc:"Create an account for a person who passes the provider's rules on first sign-in; omitted means true"`
	DefaultLogin  bool   `json:"default_login"`
	CallbackMode  string `json:"callback_mode,omitempty" enum:"installation,stable" doc:"OAuth only. Omit to preserve the stored mode or to use installation for a new binding"`
}
type AdminPluginAuthBindingInput struct {
	ID      ID `path:"id" pattern:"^[1-9][0-9]*$"`
	RawBody []byte
	Body    AdminPluginAuthBindingWrite
}
type AdminPluginAuthBindingOutput struct {
	RestartRequired string `header:"X-Silo-Restart-Required" doc:"Always false: sign-in providers rebuild on every node when a binding changes"`
}

// AdminPluginTaskBindingWrite is the whole-row task binding assignment.
type AdminPluginTaskBindingWrite struct {
	Enabled bool            `json:"enabled"`
	Trigger PluginJSONValue `json:"trigger,omitempty" doc:"The task's schedule as a task trigger (type interval, daily, weekly or startup with that type's fields). The task runs it unless the task has a saved schedule (a task-page edit, or a schedule an earlier server release saved from the binding trigger); an empty or unrunnable trigger leaves the manifest default_trigger, else one run at server start. Omitted stores an empty object"`
}
type AdminPluginTaskBindingInput struct {
	ID           ID     `path:"id" pattern:"^[1-9][0-9]*$"`
	CapabilityID string `path:"capability_id" minLength:"1" maxLength:"256"`
	RawBody      []byte
	Body         AdminPluginTaskBindingWrite
}
type AdminPluginTaskBindingResult struct {
	RestartRequired bool `json:"restart_required" doc:"False when the binding applies without a restart: this server attempts a plugin task sync before answering and retries a failed one, and every other API server applies it at its next successful sync. True only on a server with no task scheduler, where it applies at the next start"`
}
type AdminPluginTaskBindingOutput struct{ Body AdminPluginTaskBindingResult }

// authBindingRestartRequired is the fixed X-Silo-Restart-Required value of an
// auth binding write: the sign-in provider registry rebuilds on every node,
// so no restart is needed. The header stays in the contract.
const authBindingRestartRequired = "false"

func adminPluginInstallationID(id ID) (int, *Problem) {
	n, p := id.positive("path.id")
	if p != nil {
		return 0, NewProblem(TypeValidationFailed, "Invalid plugin installation ID.")
	}
	return n, nil
}

// adminPluginMutationProblem maps the seam's typed errors. Validation detail
// from the plugin's own schema is the operator's feedback and is kept.
func adminPluginMutationProblem(err error) error {
	if errors.Is(err, plugins.ErrManagedByEnvironment) {
		location := locationBody
		if locked, ok := errors.AsType[*plugins.ManagedByEnvironmentError](err); ok && locked.Field != "" {
			location += "." + locked.Field
		}
		return validationProblem(location, codeManagedByEnvironment, "Set by the environment. Change it there and restart the affected service.")
	}
	// A package the install or update refused (download, checksum, platform,
	// API version, identity) is the admin's to act on, so say why. An
	// unreachable catalog or download host may answer a retry.
	if packageErr, rejected := plugins.AsPackageError(err); rejected {
		if packageErr.Transient {
			return NewProblem(TypeDependencyUnavailable, packageErr.Message).WithRetryAfter(30)
		}
		return NewProblem(TypeValidationFailed, packageErr.Message).
			WithErrors(ProblemError{Location: locationBody, Code: codeInvalid, Detail: packageErr.Message})
	}
	if refused, ok := errors.AsType[*plugins.ConnectionTestError](err); ok {
		return adminPluginRefusedConfigProblem(refused)
	}
	var validation *plugins.ConfigValidationError
	switch {
	case errors.Is(err, plugins.ErrInstallationNotFound):
		return NewProblem(TypeNotFound, "Plugin installation not found.")
	case errors.Is(err, plugins.ErrConfigEntryNotFound):
		return NewProblem(TypeNotFound, "This entry is not there any more.")
	case errors.Is(err, plugins.ErrInstallationChanged):
		return NewProblem(TypeConflict, "Another install or update replaced this plugin while its package downloaded, so Silo didn't install it. Check the installed version and try again.")
	case errors.Is(err, plugins.ErrPluginAlreadyInstalled):
		return NewProblem(TypeConflict, "Another install of this plugin finished first, so Silo didn't install it again. Check the installed version and try again.")
	case errors.Is(err, handlers.ErrPluginBuiltinInstallation):
		return NewProblem(TypeConflict, "Built-in host providers cannot be modified.")
	case errors.Is(err, plugins.ErrAuthBindingIneligible):
		return NewProblem(TypeConflict, "An enabled sign-in binding is incompatible with this plugin release. Disable or update the binding before enabling the plugin or replacing the release.")
	case errors.Is(err, plugins.ErrInstallationBusy):
		return NewProblem(TypeDependencyUnavailable, "This plugin's sign-in accounts are being changed right now, so it was not uninstalled. Try again in a moment.").WithRetryAfter(1)
	case errors.Is(err, auth.ErrSignInProviderRequired):
		return NewProblem(TypeSignInProviderRequired, "Password sign-in is off, and this is the last sign-in provider people can use. Turn password sign-in back on first. Break-glass administrators can sign in with a password either way.")
	case errors.Is(err, plugins.ErrAuthProviderAlreadyEnabled):
		return NewProblem(TypeProviderAlreadyEnabled, "Another sign-in provider is already enabled. Turn it off first: a server has one external sign-in provider.")
	case errors.As(err, &validation):
		return validationProblem(locationBody, codeInvalid, validation.Error())
	}
	return serviceProblem(err)
}

func adminPluginConnectionCheckOf(result handlers.PluginConnectionCheckResult) AdminPluginConnectionCheck {
	out := AdminPluginConnectionCheck{Success: result.Success, Message: result.Message, FieldErrors: result.FieldErrors}
	if len(result.Options) > 0 {
		out.Options = make(map[string][]AdminFormOption, len(result.Options))
	}
	for field, options := range result.Options {
		choices := make([]AdminFormOption, 0, len(options))
		for _, option := range options {
			choices = append(choices, AdminFormOption{Value: option.Value, Label: option.Label})
		}
		out.Options[field] = choices
	}
	return out
}

// adminPluginRefusedConfigProblem reports an entry its plugin refused before
// it was saved, at the fields to change when the plugin named them.
func adminPluginRefusedConfigProblem(refused *plugins.ConnectionTestError) error {
	if len(refused.Fields) == 0 {
		return NewProblem(TypeValidationFailed, refused.Message).
			WithErrors(ProblemError{Location: locationBody + ".value", Code: codeInvalid, Detail: refused.Message})
	}
	details := make([]ProblemError, 0, len(refused.Fields))
	for _, field := range slices.Sorted(maps.Keys(refused.Fields)) {
		details = append(details, ProblemError{Location: locationBody + ".value." + field, Code: codeInvalid, Detail: refused.Fields[field]})
	}
	return NewProblem(TypeValidationFailed, refused.Message).WithErrors(details...)
}

func registerAdminPluginConfiguration(reg *Registry) {
	op := func(method, path, id, summary string, safety RetrySafety) Operation {
		o := Operation{Operation: humaOp(method, Prefix+"/admin/plugins/installations/{id}/"+path, id, "admin-plugins", summary), Class: ClassActingAdmin, DemoRestricted: isMutatingMethod(method), ServiceBacked: true, RetrySafety: safety}
		o.Errors = []int{http.StatusNotFound, http.StatusConflict}
		return o
	}
	write := op("PUT", "config", "updateAdminPluginInstallationConfig", "Replace one global configuration entry after validating it against the plugin manifest, then stop the running plugin so it rebinds. Omitted fields keep their stored values. A declared non-secret top-level field sent as null or a blank string is removed from the stored entry, so the plugin default applies; undeclared fields are kept. Blank secret fields keep stored secrets; clear_secrets removes them, and so does changing one of the entry's destination_fields without sending the secret again. An entry with check_before_save is first checked by a temporary plugin instance, which contacts the plugin's provider; when the plugin refuses it, the result is 422 with an error for each field to change and nothing is stored. Repeating the same request converges on one stored entry.", RetrySafetyNaturalIdempotent)
	write.DefaultStatus = http.StatusNoContent
	Register(reg, write, func(ctx context.Context, in *AdminPluginConfigInput) (*struct{}, error) {
		if reg.deps.AdminPluginConfiguration == nil {
			return nil, unavailable("plugin configuration")
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		id, p := adminPluginInstallationID(in.ID)
		if p != nil {
			return nil, p
		}
		if strings.TrimSpace(in.Body.Key) == "" {
			return nil, validationProblem(locationBody+".key", codeInvalid, "A configuration key is required.")
		}
		if err := reg.deps.AdminPluginConfiguration.SetAdminPluginConfig(ctx, id, handlers.PluginConfigInput{Key: in.Body.Key, Value: map[string]any(in.Body.Value), ClearSecrets: in.Body.ClearSecrets}); err != nil {
			return nil, adminPluginMutationProblem(err)
		}
		return nil, nil
	})
	probe := op("POST", "config/test", "testAdminPluginInstallationConfig", "Probe one prospective configuration by starting a temporary plugin instance and running its connection check; nothing is stored. The check calls the plugin's provider and is bounded by a server timeout; never automatically retry an uncertain result. A failed check is a 200 result with success false.", RetrySafetyNonRetryable)
	Register(reg, probe, func(ctx context.Context, in *AdminPluginConfigInput) (*AdminPluginConnectionCheckOutput, error) {
		if reg.deps.AdminPluginConfiguration == nil {
			return nil, unavailable("plugin configuration")
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		id, p := adminPluginInstallationID(in.ID)
		if p != nil {
			return nil, p
		}
		if strings.TrimSpace(in.Body.Key) == "" {
			return nil, validationProblem(locationBody+".key", codeInvalid, "A configuration key is required.")
		}
		result, err := reg.deps.AdminPluginConfiguration.TestAdminPluginConfig(ctx, id, handlers.PluginConfigInput{Key: in.Body.Key, Value: map[string]any(in.Body.Value), ClearSecrets: in.Body.ClearSecrets})
		if err != nil {
			return nil, adminPluginMutationProblem(err)
		}
		return &AdminPluginConnectionCheckOutput{Body: adminPluginConnectionCheckOf(result)}, nil
	})
	add := op("POST", "config/entries", "addAdminPluginConfigEntry", "Add an entry of a repeatable global configuration schema, then stop the running plugin so it rebinds. An entry with check_before_save is first checked as in updateAdminPluginInstallationConfig, which also edits it later.", RetrySafetyNonRetryable)
	add.DefaultStatus = http.StatusCreated
	Register(reg, add, reg.addAdminPluginConfigEntry)
	remove := op("DELETE", "config/entries/{schema_key}/{entry_id}", "removeAdminPluginConfigEntry", "Remove an entry of a repeatable global configuration schema, then stop the running plugin so it rebinds. With check_before_save the plugin is asked first, and a refusal is 422.", RetrySafetyNaturalIdempotent)
	remove.DefaultStatus = http.StatusNoContent
	Register(reg, remove, reg.removeAdminPluginConfigEntry)
	auth := op("PUT", "auth-binding", "updateAdminPluginAuthBinding", "Replace the auth provider binding for one capability. Sign-in providers rebuild on every node without a restart. Enabling a binding while another one is enabled is 409 provider_already_enabled. Turning off the last OIDC or LDAP binding people can sign in with while auth.local_password_login is off is 409 sign_in_provider_required. The whole row is assigned, so repeating the request converges on one stored binding.", RetrySafetyNaturalIdempotent)
	auth.DefaultStatus = http.StatusNoContent
	Register(reg, auth, func(ctx context.Context, in *AdminPluginAuthBindingInput) (*AdminPluginAuthBindingOutput, error) {
		if reg.deps.AdminPluginConfiguration == nil {
			return nil, unavailable("plugin configuration")
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		id, p := adminPluginInstallationID(in.ID)
		if p != nil {
			return nil, p
		}
		if strings.TrimSpace(in.Body.CapabilityID) == "" {
			return nil, validationProblem(locationBody+".capability_id", codeInvalid, "A capability ID is required.")
		}
		b := in.Body
		autoProvision := b.AutoProvision == nil || *b.AutoProvision
		if err := reg.deps.AdminPluginConfiguration.SetAdminPluginAuthBinding(ctx, id, handlers.PluginAuthBindingInput{CapabilityID: b.CapabilityID, Enabled: b.Enabled, DisplayOrder: b.DisplayOrder, AutoProvision: autoProvision, DefaultLogin: b.DefaultLogin, CallbackMode: b.CallbackMode}); err != nil {
			return nil, adminPluginMutationProblem(err)
		}
		return &AdminPluginAuthBindingOutput{RestartRequired: authBindingRestartRequired}, nil
	})
	task := op("PUT", "task-bindings/{capability_id}", "updateAdminPluginTaskBinding", "Replace the scheduled task binding for one capability and apply it on every API server: a disabled binding removes the task and cancels a run in progress, an enabled one registers it while its installation is enabled, and a changed trigger becomes its default schedule. The whole row is assigned, so repeating the request converges on one stored binding.", RetrySafetyNaturalIdempotent)
	Register(reg, task, func(ctx context.Context, in *AdminPluginTaskBindingInput) (*AdminPluginTaskBindingOutput, error) {
		if reg.deps.AdminPluginConfiguration == nil {
			return nil, unavailable("plugin configuration")
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		id, p := adminPluginInstallationID(in.ID)
		if p != nil {
			return nil, p
		}
		if strings.TrimSpace(in.CapabilityID) == "" {
			return nil, validationProblem("path.capability_id", codeInvalid, "A capability ID is required.")
		}
		restartRequired, err := reg.deps.AdminPluginConfiguration.SetAdminPluginTaskBinding(ctx, id, in.CapabilityID, handlers.PluginTaskBindingInput{Enabled: in.Body.Enabled, Trigger: map[string]any(in.Body.Trigger)})
		if err != nil {
			return nil, adminPluginMutationProblem(err)
		}
		return &AdminPluginTaskBindingOutput{Body: AdminPluginTaskBindingResult{RestartRequired: restartRequired}}, nil
	})
}

func (reg *Registry) addAdminPluginConfigEntry(ctx context.Context, in *AdminPluginConfigEntryInput) (*AdminPluginConfigEntryOutput, error) {
	if reg.deps.AdminPluginConfiguration == nil {
		return nil, unavailable("plugin configuration")
	}
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	id, p := adminPluginInstallationID(in.ID)
	if p != nil {
		return nil, p
	}
	key, err := reg.deps.AdminPluginConfiguration.AddAdminPluginConfigEntry(ctx, id, in.Body.SchemaKey, map[string]any(in.Body.Value))
	if err != nil {
		return nil, adminPluginMutationProblem(err)
	}
	out := new(AdminPluginConfigEntryOutput)
	out.Body.Key = key
	return out, nil
}

func (reg *Registry) removeAdminPluginConfigEntry(ctx context.Context, in *AdminPluginConfigEntryRemoveInput) (*struct{}, error) {
	if reg.deps.AdminPluginConfiguration == nil {
		return nil, unavailable("plugin configuration")
	}
	id, p := adminPluginInstallationID(in.ID)
	if p != nil {
		return nil, p
	}
	if err := reg.deps.AdminPluginConfiguration.RemoveAdminPluginConfigEntry(ctx, id, publicconfig.EntryKey(in.SchemaKey, in.EntryID)); err != nil {
		return nil, adminPluginMutationProblem(err)
	}
	return nil, nil
}
