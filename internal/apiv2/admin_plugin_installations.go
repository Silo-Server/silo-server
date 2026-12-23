package apiv2

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	sdkcapability "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/capability"
	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// AdminPluginInventoryService is the slice of *handlers.PluginHandler the
// catalog and installation reads use. Both listeners share the projection,
// so global configuration reaches v2 through the same secret redaction.
type AdminPluginInventoryService interface {
	ListAdminPluginCatalog(context.Context) ([]handlers.PluginCatalogEntryView, error)
	ListAdminPluginInstallations(context.Context) ([]handlers.PluginInstallationView, error)
}

// PluginJSONValue is a plugin-defined JSON object the contract does not
// shape: manifest metadata, a redacted configuration value, or a task
// trigger. The extension-bag marker is what lets the spec lint accept it.
type PluginJSONValue map[string]any

func (PluginJSONValue) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeObject, AdditionalProperties: true, Extensions: map[string]any{extExtensionBag: "plugin-json-value"}}
}

// PluginConfigSchemaValue is a plugin's configuration JSON Schema document as
// the plugin wrote it; the server validates values against it and does not
// interpret it here.
type PluginConfigSchemaValue json.RawMessage

func (v PluginConfigSchemaValue) MarshalJSON() ([]byte, error) {
	if len(v) == 0 {
		return []byte("null"), nil
	}
	return json.RawMessage(v).MarshalJSON()
}
func (v *PluginConfigSchemaValue) UnmarshalJSON(data []byte) error {
	*v = append((*v)[:0], data...)
	return nil
}
func (PluginConfigSchemaValue) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{Description: "Plugin-defined JSON Schema document; null when the plugin gives none.", Extensions: map[string]any{extExtensionBag: "plugin-config-json-schema"}}
}

type AdminPluginPresentation struct {
	DisplayName         string `json:"display_name"`
	Summary             string `json:"summary"`
	DescriptionMarkdown string `json:"description_markdown"`
	SetupMarkdown       string `json:"setup_markdown"`
	HomepageURL         string `json:"homepage_url" format:"uri-reference"`
	SourceURL           string `json:"source_url" format:"uri-reference"`
	SupportURL          string `json:"support_url" format:"uri-reference"`
	ChangelogURL        string `json:"changelog_url" format:"uri-reference"`
	PublisherName       string `json:"publisher_name"`
	PublisherURL        string `json:"publisher_url" format:"uri-reference"`
	LicenseSPDX         string `json:"license_spdx"`
}
type AdminFormOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}
type AdminFormCondition struct {
	Field  string   `json:"field"`
	Equals []string `json:"equals"`
}
type AdminPluginFormValidation struct {
	HasMin    bool    `json:"has_min"`
	Min       float64 `json:"min"`
	HasMax    bool    `json:"has_max"`
	Max       float64 `json:"max"`
	Pattern   string  `json:"pattern,omitempty"`
	MinLength int32   `json:"min_length"`
	MaxLength int32   `json:"max_length"`
}
type AdminPluginFormField struct {
	Key                 string                     `json:"key"`
	Label               string                     `json:"label"`
	Description         string                     `json:"description,omitempty"`
	Control             string                     `json:"control"`
	Placeholder         string                     `json:"placeholder,omitempty"`
	Required            bool                       `json:"required"`
	Secret              bool                       `json:"secret"`
	Multiline           bool                       `json:"multiline"`
	DefaultValue        PluginConfigSchemaValue    `json:"default_value,omitempty"`
	Options             []AdminFormOption          `json:"options"`
	Rows                int32                      `json:"rows"`
	DynamicOptions      bool                       `json:"dynamic_options"`
	ShowWhen            []AdminFormCondition       `json:"show_when"`
	Validation          *AdminPluginFormValidation `json:"validation,omitempty"`
	ExclusiveGroupField string                     `json:"exclusive_group_field,omitempty"`
}
type AdminPluginFormSection struct {
	Key              string               `json:"key"`
	Title            string               `json:"title"`
	Description      string               `json:"description,omitempty"`
	Collapsible      bool                 `json:"collapsible"`
	CollapsedDefault bool                 `json:"collapsed_default"`
	FieldKeys        []string             `json:"field_keys"`
	ShowWhen         []AdminFormCondition `json:"show_when"`
}
type AdminPluginForm struct {
	Fields      []AdminPluginFormField   `json:"fields"`
	SubmitLabel string                   `json:"submit_label,omitempty"`
	Sections    []AdminPluginFormSection `json:"sections"`
}
type AdminPluginConfigSchema struct {
	Key               string           `json:"key"`
	Title             string           `json:"title"`
	Description       string           `json:"description"`
	JSONSchema        string           `json:"json_schema"`
	Required          bool             `json:"required"`
	AdminForm         *AdminPluginForm `json:"admin_form,omitempty"`
	CheckBeforeSave   bool             `json:"check_before_save,omitempty" doc:"On a global configuration entry: saving runs the plugin's check first and stores nothing when it fails."`
	DestinationFields []string         `json:"destination_fields,omitempty" doc:"On a global configuration entry: the fields that decide where its secrets are sent. A stored secret has to be entered again when one changes."`
	Repeatable        bool             `json:"repeatable,omitempty" doc:"On a global configuration entry: there can be any number of these. Add one with addAdminPluginConfigEntry. global_configs lists each under its own key, this key with /<id> behind it."`
	NameField         string           `json:"name_field,omitempty" doc:"On a repeatable entry: the field that names it in a list."`
}
type AdminPluginCapability struct {
	EnvManaged    []string                  `json:"env_managed,omitempty" doc:"On an installed sign-in capability: the binding fields owned by the deployment. May appear before a binding exists."`
	Type          string                    `json:"type"`
	ID            string                    `json:"id"`
	DisplayName   string                    `json:"display_name"`
	Description   string                    `json:"description"`
	Subscriptions []string                  `json:"subscriptions"`
	ConfigSchema  []AdminPluginConfigSchema `json:"config_schema"`
	Metadata      PluginJSONValue           `json:"metadata"`
	// SignInMode, CallbackURL and PostLogoutRedirectURL describe an
	// auth_provider.v1 capability whether or not a binding row exists yet,
	// so the admin page can show a fresh installation's registration URLs.
	SignInMode            string                    `json:"sign_in_mode,omitempty" enum:"oauth,credentials,network" doc:"How an auth_provider.v1 capability signs people in: oauth (a provider button and browser handshake, such as OIDC), credentials (a username and password form, such as LDAP) or network (a network access plugin, such as Tailscale, that signs in the owner of the device a request came from; one network binding may be on beside the one oauth or credentials binding). Omitted for other capability types" example:"oauth"`
	CallbackURL           *string                   `json:"callback_url,omitempty" format:"uri-reference" doc:"On an installation's OAuth sign-in capability: the redirect URI to register at the provider, the v2 callback on the public URL (server.public_url). Empty while no public URL is configured; omitted for other capabilities and in the catalog" example:"https://silo.example.test/api/v2/auth/oauth/3/callback"`
	PostLogoutRedirectURL *string                   `json:"post_logout_redirect_url,omitempty" format:"uri-reference" doc:"On an installation's OAuth sign-in capability: the post-logout redirect URI to register at the provider for provider logout, the login page on the public URL. Empty while no public URL is configured; omitted for other capabilities and in the catalog" example:"https://silo.example.test/login"`
	RequestRouter         *AdminPluginRequestRouter `json:"request_router,omitempty" doc:"On a request_router.v1 capability: which request server fields its plugin can do without. Omitted for other capability types"`
	DefaultSchedule       *AdminTaskTrigger         `json:"default_schedule,omitempty" doc:"On a scheduled_task.v1 capability: the schedule its manifest declares, which the task runs unless it has a saved schedule or its binding sets a trigger the server can run. Omitted when the manifest declares none the server can run; without a saved schedule or runnable binding trigger, the task then runs once at server start"`
}

// AdminPluginRequestRouter says which request server fields a
// request_router.v1 plugin can do without, from its manifest. Both are false
// for a plugin that declares neither, including every plugin built before
// the flags existed.
type AdminPluginRequestRouter struct {
	APIKeyOptional  bool `json:"api_key_optional" doc:"The plugin works without an API key: a request server for it can be saved and tested without one, and gets requests without one"`
	BaseURLOptional bool `json:"base_url_optional" doc:"The plugin works without a base URL: a request server for it can be saved and tested without one"`
}
type AdminPluginConfigValue struct {
	Key               string          `json:"key"`
	Value             PluginJSONValue `json:"value" doc:"Public fields only; manifest-declared secrets are redacted"`
	ConfiguredSecrets []string        `json:"configured_secrets" doc:"Secret fields that hold a value on the server"`
}
type AdminPluginAuthBinding struct {
	CallbackPending bool     `json:"callback_pending,omitzero" doc:"True when an enabled OAuth binding is waiting for the public URL"`
	CallbackMode    string   `json:"callback_mode,omitempty" enum:"installation,stable" doc:"Redirect URI mode for OAuth sign-in"`
	EnvManaged      []string `json:"env_managed,omitempty" doc:"Binding fields owned by the deployment."`
	CapabilityID    string   `json:"capability_id"`
	Enabled         bool     `json:"enabled"`
	DisplayOrder    int      `json:"display_order"`
	AutoProvision   bool     `json:"auto_provision"`
	DefaultLogin    bool     `json:"default_login"`
	// CallbackURL and PostLogoutRedirectURL are what the administrator
	// registers at an OAuth provider for this binding.
	CallbackURL           string  `json:"callback_url" format:"uri-reference" doc:"Redirect URI to register at the OAuth (OIDC) provider for this installation: the v2 callback on the public URL (server.public_url). Empty for a password (LDAP) provider and while no public URL is configured" example:"https://silo.example.test/api/v2/auth/oauth/3/callback"`
	PostLogoutRedirectURL string  `json:"post_logout_redirect_url" format:"uri-reference" doc:"Post-logout redirect URI to register at the OAuth (OIDC) provider when provider logout is on: the login page on the public URL. Empty for a password (LDAP) provider and while no public URL is configured" example:"https://silo.example.test/login"`
	CreatedAt             Instant `json:"created_at"`
	UpdatedAt             Instant `json:"updated_at"`
}
type AdminPluginTaskBinding struct {
	CapabilityID string          `json:"capability_id"`
	Enabled      bool            `json:"enabled"`
	Trigger      PluginJSONValue `json:"trigger"`
	CreatedAt    Instant         `json:"created_at"`
	UpdatedAt    Instant         `json:"updated_at"`
}

// AdminPluginCatalogEntry is one discoverable plugin version.
type AdminPluginCatalogEntry struct {
	RepositoryID       ID                        `json:"repository_id"`
	PluginID           string                    `json:"plugin_id"`
	Version            string                    `json:"version"`
	ArchiveURL         string                    `json:"archive_url" format:"uri-reference"`
	SourceKind         string                    `json:"source_kind" enum:"silo,approved_community,external"`
	RepositoryName     string                    `json:"repository_name"`
	RepoURL            string                    `json:"repo_url,omitempty" doc:"Source repository the catalog lists for the plugin; not validated as a URI"`
	Presentation       *AdminPluginPresentation  `json:"presentation,omitempty"`
	Capabilities       []AdminPluginCapability   `json:"capabilities"`
	GlobalConfigSchema []AdminPluginConfigSchema `json:"global_config_schema"`
	UserConfigSchema   []AdminPluginConfigSchema `json:"user_config_schema"`
	Routes             []PluginRoute             `json:"routes"`
	Assets             []PluginAsset             `json:"assets"`
	Metadata           PluginJSONValue           `json:"metadata"`
}

// AdminPluginRuntime is one installation's process state. A resident plugin
// (one declaring a capability the server keeps running, such as a network
// access provider) is supervised: started at boot, restarted after a crash
// with exponential backoff, and parked as failed after repeated failures
// until an administrator restarts or reconfigures it. Other plugins start on
// first use and report running, stopped, or failed when their last launch on
// this server failed or this server can't restore their files from a stored
// archive that won't read (with last_error); a later successful launch, an
// administrator restart, an update or a configuration change clears a launch
// failure.
type AdminPluginRuntime struct {
	Resident      bool     `json:"resident" doc:"True when the server supervises this plugin's process"`
	State         string   `json:"state" enum:"stopped,starting,running,backoff,failed" doc:"Process state; starting and backoff occur only for resident plugins, failed also marks a non-resident plugin whose last launch failed, or whose files can't be restored from its stored archive, on the answering server"`
	RestartCount  int      `json:"restart_count" doc:"Automatic restarts since the plugin last ran stably or was restarted by an administrator"`
	LastError     string   `json:"last_error,omitempty" doc:"Why the process last stopped or failed to start"`
	LastStartedAt *Instant `json:"last_started_at,omitempty"`
	NextRestartAt *Instant `json:"next_restart_at,omitempty" doc:"Scheduled automatic restart while in backoff"`
}

// AdminPluginUpdateFailure is the last automatic update Silo refused to
// install. It is cleared when the installed version changes or a later
// update check no longer fails.
type AdminPluginUpdateFailure struct {
	Version  string  `json:"version" doc:"The version Silo tried and failed to install"`
	Reason   string  `json:"reason" doc:"Why the update was refused, written for the administrator; it names no URL or checksum"`
	FailedAt Instant `json:"failed_at"`
}

// AdminPluginSignature is the release signature check Silo ran when it
// installed the package. It is recorded once at install and not re-run.
type AdminPluginSignature struct {
	State      string   `json:"state" enum:"unknown,verified,unsigned,invalid" doc:"verified: the release's Sigstore bundle proved it was built from source_repo at the version's tag. unsigned: there was nothing to check, as for an upload, an archive install, or a catalog entry without a signature. invalid: a signature was checked and did not prove that. unknown: not checked, as for an installation from before Silo checked signatures or an install whose check could not run."`
	SourceRepo string   `json:"source_repo,omitempty" format:"uri" doc:"The repository the verified signature names. Present only when state is verified."`
	VerifiedAt *Instant `json:"verified_at,omitempty" doc:"When Silo verified the signature. Present only when state is verified."`
}

// AdminPluginProvisionOwnership exposes only the provisioned version and field names.
type AdminPluginProvisionOwnership struct {
	VersionPin    string              `json:"version_pin,omitempty" doc:"Exact package version the deployment pins, if any."`
	ConfigFields  map[string][]string `json:"config_fields" doc:"Top-level fields owned by the deployment, keyed by global configuration entry."`
	BindingFields map[string][]string `json:"binding_fields" doc:"Binding fields owned by the deployment, keyed by capability ID."`
}

// AdminPluginInstallation is one manageable installation with its redacted
// configuration and bindings.
type AdminPluginInstallation struct {
	EnvManaged         *AdminPluginProvisionOwnership `json:"env_managed,omitempty" doc:"Present when the deployment owns this installation and its package source."`
	ID                 ID                             `json:"id"`
	RepositoryID       *ID                            `json:"repository_id,omitempty"`
	PluginID           string                         `json:"plugin_id"`
	Version            string                         `json:"version"`
	InstallPath        string                         `json:"install_path"`
	Enabled            bool                           `json:"enabled"`
	Kind               string                         `json:"kind"`
	UpdatePolicy       string                         `json:"update_policy"`
	AvailableVersion   string                         `json:"available_version,omitempty"`
	SourceKind         string                         `json:"source_kind" enum:"silo,approved_community,external"`
	RepositoryName     string                         `json:"repository_name,omitempty"`
	RepoURL            string                         `json:"repo_url,omitempty" format:"uri-reference"`
	Presentation       *AdminPluginPresentation       `json:"presentation,omitempty"`
	UpdatesPaused      bool                           `json:"updates_paused" doc:"True while the installation's repository is disabled. Silo does not check it for new versions or install from it, so available_version cannot be applied until the repository is enabled again."`
	UpdateFailure      *AdminPluginUpdateFailure      `json:"update_failure,omitempty" doc:"The last automatic update that failed, such as a download that did not match its catalog checksum. Absent when the last check did not fail for this plugin."`
	Signature          AdminPluginSignature           `json:"signature" doc:"The release signature check of the installed package."`
	Capabilities       []AdminPluginCapability        `json:"capabilities"`
	GlobalConfigSchema []AdminPluginConfigSchema      `json:"global_config_schema"`
	UserConfigSchema   []AdminPluginConfigSchema      `json:"user_config_schema"`
	Routes             []PluginRoute                  `json:"routes"`
	Assets             []PluginAsset                  `json:"assets"`
	Metadata           PluginJSONValue                `json:"metadata"`
	GlobalConfigs      []AdminPluginConfigValue       `json:"global_configs"`
	AuthBindings       []AdminPluginAuthBinding       `json:"auth_bindings"`
	TaskBindings       []AdminPluginTaskBinding       `json:"task_bindings"`
	Runtime            AdminPluginRuntime             `json:"runtime"`
	CreatedAt          Instant                        `json:"created_at"`
	UpdatedAt          Instant                        `json:"updated_at"`

	ConnectionCheckSupported bool `json:"connection_check_supported" doc:"True when POST config/test contacts the provider for this plugin: a plugin declaring configuration_check, a metadata provider that serves movies, or a marker provider. Offer that check only when this is true. For other plugins it either answers that connection checks are not supported or succeeds without contacting anything. A marker provider that does not implement account statistics, or a plugin declaring configuration_check without serving it, can still answer that checks are not supported."`
}

type AdminPluginCatalogInput struct {
	LimitParam
	Cursor string `query:"cursor" maxLength:"8192"`
}
type AdminPluginCatalogOutput struct {
	Body Collection[AdminPluginCatalogEntry]
}
type AdminPluginInstallationsInput struct {
	LimitParam
	Cursor string `query:"cursor" maxLength:"8192"`
}
type AdminPluginInstallationsOutput struct {
	Body Collection[AdminPluginInstallation]
}

func adminPluginPresentationOf(p *handlers.PluginPresentationView) *AdminPluginPresentation {
	if p == nil {
		return nil
	}
	return &AdminPluginPresentation{DisplayName: p.DisplayName, Summary: p.Summary, DescriptionMarkdown: p.DescriptionMarkdown, SetupMarkdown: p.SetupMarkdown, HomepageURL: p.HomepageURL, SourceURL: p.SourceURL, SupportURL: p.SupportURL, ChangelogURL: p.ChangelogURL, PublisherName: p.PublisherName, PublisherURL: p.PublisherURL, LicenseSPDX: p.LicenseSPDX}
}
func adminPluginFormConditionsOf(cs []plugins.AdminFormConditionView) []AdminFormCondition {
	out := make([]AdminFormCondition, 0, len(cs))
	for _, c := range cs {
		out = append(out, AdminFormCondition{Field: c.Field, Equals: NonNil(c.Equals)})
	}
	return out
}
func adminPluginFormOf(f *plugins.AdminFormView) (*AdminPluginForm, error) {
	if f == nil {
		return nil, nil
	}
	out := &AdminPluginForm{Fields: make([]AdminPluginFormField, 0, len(f.Fields)), SubmitLabel: f.SubmitLabel, Sections: make([]AdminPluginFormSection, 0, len(f.Sections))}
	for _, fld := range f.Fields {
		item := AdminPluginFormField{Key: fld.Key, Label: fld.Label, Description: fld.Description, Control: fld.Control, Placeholder: fld.Placeholder, Required: fld.Required, Secret: fld.Secret, Multiline: fld.Multiline, Options: make([]AdminFormOption, 0, len(fld.Options)), Rows: fld.Rows, DynamicOptions: fld.DynamicOptions, ShowWhen: adminPluginFormConditionsOf(fld.ShowWhen), ExclusiveGroupField: fld.ExclusiveGroupField}
		if fld.DefaultValue != nil {
			raw, err := json.Marshal(fld.DefaultValue)
			if err != nil {
				return nil, err
			}
			item.DefaultValue = raw
		}
		for _, o := range fld.Options {
			item.Options = append(item.Options, AdminFormOption{Value: o.Value, Label: o.Label, Description: o.Description})
		}
		if v := fld.Validation; v != nil {
			item.Validation = &AdminPluginFormValidation{HasMin: v.HasMin, Min: v.Min, HasMax: v.HasMax, Max: v.Max, Pattern: v.Pattern, MinLength: v.MinLength, MaxLength: v.MaxLength}
		}
		out.Fields = append(out.Fields, item)
	}
	for _, s := range f.Sections {
		out.Sections = append(out.Sections, AdminPluginFormSection{Key: s.Key, Title: s.Title, Description: s.Description, Collapsible: s.Collapsible, CollapsedDefault: s.CollapsedDefault, FieldKeys: NonNil(s.FieldKeys), ShowWhen: adminPluginFormConditionsOf(s.ShowWhen)})
	}
	return out, nil
}
func adminPluginConfigSchemasOf(views []plugins.ConfigSchemaView) ([]AdminPluginConfigSchema, error) {
	out := make([]AdminPluginConfigSchema, 0, len(views))
	for _, v := range views {
		form, err := adminPluginFormOf(v.AdminForm)
		if err != nil {
			return nil, err
		}
		out = append(out, AdminPluginConfigSchema{Key: v.Key, Title: v.Title, Description: v.Description, JSONSchema: v.JSONSchema, Required: v.Required, AdminForm: form, CheckBeforeSave: v.CheckBeforeSave, DestinationFields: v.DestinationFields, Repeatable: v.Repeatable, NameField: v.NameField})
	}
	return out, nil
}
func adminPluginCapabilitiesOf(views []handlers.PluginCapabilityView) ([]AdminPluginCapability, error) {
	out := make([]AdminPluginCapability, 0, len(views))
	for _, v := range views {
		schemas, err := adminPluginConfigSchemasOf(v.ConfigSchema)
		if err != nil {
			return nil, err
		}
		capability := AdminPluginCapability{Type: v.Type, ID: v.ID, DisplayName: v.DisplayName, Description: v.Description, Subscriptions: NonNil(v.Subscriptions), ConfigSchema: schemas, Metadata: NonNilMap(PluginJSONValue(v.Metadata))}
		if v.Type == sdkcapability.AuthProvider {
			capability.SignInMode = auth.ProviderModeForAuthModes(v.AuthModes)
		}
		if v.Type == sdkcapability.ScheduledTask {
			if trigger := plugins.ManifestDefaultTrigger(v.ScheduledTask); trigger != nil {
				capability.DefaultSchedule = &AdminTaskTrigger{Type: string(trigger.Type), IntervalMs: trigger.IntervalMs, TimeOfDay: trigger.TimeOfDay, DayOfWeek: trigger.DayOfWeek}
			}
		}
		if v.Type == sdkcapability.RequestRouter {
			capability.RequestRouter = &AdminPluginRequestRouter{
				APIKeyOptional:  v.RequestRouter.GetApiKeyOptional(),
				BaseURLOptional: v.RequestRouter.GetBaseUrlOptional(),
			}
		}
		out = append(out, capability)
	}
	return out, nil
}
func pluginRoutesOf(views []handlers.PluginRouteView) []PluginRoute {
	out := make([]PluginRoute, 0, len(views))
	for _, r := range views {
		out = append(out, PluginRoute{ID: r.ID, Method: r.Method, Path: r.Path, Access: r.Access, Navigable: r.Navigable, NavigationLabel: r.NavigationLabel, NavigationKind: r.NavigationKind, StaticAsset: r.StaticAsset})
	}
	return out
}
func pluginAssetsOf(views []handlers.PluginAssetView) []PluginAsset {
	out := make([]PluginAsset, 0, len(views))
	for _, a := range views {
		out = append(out, PluginAsset{Path: a.Path, ContentType: a.ContentType, Integrity: a.Integrity})
	}
	return out
}

func adminPluginCatalogEntryOf(v handlers.PluginCatalogEntryView) (AdminPluginCatalogEntry, error) {
	caps, err := adminPluginCapabilitiesOf(v.Capabilities)
	if err != nil {
		return AdminPluginCatalogEntry{}, err
	}
	global, err := adminPluginConfigSchemasOf(v.GlobalConfigSchema)
	if err != nil {
		return AdminPluginCatalogEntry{}, err
	}
	user, err := adminPluginConfigSchemasOf(v.UserConfigSchema)
	if err != nil {
		return AdminPluginCatalogEntry{}, err
	}
	return AdminPluginCatalogEntry{RepositoryID: IDFromInt(int64(v.RepositoryID)), PluginID: v.PluginID, Version: v.Version, ArchiveURL: v.ArchiveURL, SourceKind: v.SourceKind, RepositoryName: v.RepositoryName, RepoURL: v.RepoURL, Presentation: adminPluginPresentationOf(v.Presentation), Capabilities: caps, GlobalConfigSchema: global, UserConfigSchema: user, Routes: pluginRoutesOf(v.Routes), Assets: pluginAssetsOf(v.Assets), Metadata: NonNilMap(PluginJSONValue(v.Metadata))}, nil
}

func adminPluginRuntimeOf(v *handlers.PluginRuntimeView) AdminPluginRuntime {
	if v == nil {
		return AdminPluginRuntime{State: string(plugins.ResidentStopped)}
	}
	out := AdminPluginRuntime{Resident: v.Resident, State: v.State, RestartCount: v.RestartCount, LastError: v.LastError}
	if out.State == "" {
		out.State = string(plugins.ResidentStopped)
	}
	if v.LastStartedAt != nil {
		out.LastStartedAt = new(NewInstant(*v.LastStartedAt))
	}
	if v.NextRestartAt != nil {
		out.NextRestartAt = new(NewInstant(*v.NextRestartAt))
	}
	return out
}

func (reg *Registry) adminPluginInstallationOf(v handlers.PluginInstallationView) (AdminPluginInstallation, error) {
	caps, err := adminPluginCapabilitiesOf(v.Capabilities)
	if err != nil {
		return AdminPluginInstallation{}, err
	}
	global, err := adminPluginConfigSchemasOf(v.GlobalConfigSchema)
	if err != nil {
		return AdminPluginInstallation{}, err
	}
	user, err := adminPluginConfigSchemasOf(v.UserConfigSchema)
	if err != nil {
		return AdminPluginInstallation{}, err
	}
	out := AdminPluginInstallation{ID: IDFromInt(int64(v.ID)), PluginID: v.PluginID, Version: v.Version, InstallPath: v.InstallPath, Enabled: v.Enabled, Kind: v.Kind, UpdatePolicy: v.UpdatePolicy, SourceKind: v.SourceKind, RepositoryName: v.RepositoryName, RepoURL: v.RepoURL, Presentation: adminPluginPresentationOf(v.Presentation), UpdatesPaused: v.UpdatesPaused, Capabilities: caps, GlobalConfigSchema: global, UserConfigSchema: user, Routes: pluginRoutesOf(v.Routes), Assets: pluginAssetsOf(v.Assets), Metadata: NonNilMap(PluginJSONValue(v.Metadata)), GlobalConfigs: make([]AdminPluginConfigValue, 0, len(v.GlobalConfigs)), AuthBindings: make([]AdminPluginAuthBinding, 0, len(v.AuthBindings)), TaskBindings: make([]AdminPluginTaskBinding, 0, len(v.TaskBindings)), Runtime: adminPluginRuntimeOf(v.Runtime), CreatedAt: NewInstant(v.CreatedAt), UpdatedAt: NewInstant(v.UpdatedAt)}
	if ownership := v.ProvisionOwnership; ownership.Managed {
		out.EnvManaged = &AdminPluginProvisionOwnership{
			VersionPin:    ownership.VersionPin,
			ConfigFields:  NonNilMap(ownership.ConfigFields),
			BindingFields: NonNilMap(ownership.BindingFields),
		}
		for i := range out.Capabilities {
			if out.Capabilities[i].Type == sdkcapability.AuthProvider {
				out.Capabilities[i].EnvManaged = ownership.BindingFields[out.Capabilities[i].ID]
			}
		}
	}
	if v.RepositoryID != nil {
		out.RepositoryID = new(IDFromInt(int64(*v.RepositoryID)))
	}
	if v.AvailableVersion != nil {
		out.AvailableVersion = *v.AvailableVersion
	}
	if f := v.UpdateFailure; f != nil {
		out.UpdateFailure = &AdminPluginUpdateFailure{Version: f.Version, Reason: f.Reason, FailedAt: NewInstant(f.FailedAt)}
	}
	out.Signature = adminPluginSignatureOf(v.Signature)
	out.ConnectionCheckSupported = v.ConnectionCheckSupported
	for _, c := range v.GlobalConfigs {
		out.GlobalConfigs = append(out.GlobalConfigs, AdminPluginConfigValue{Key: c.Key, Value: NonNilMap(PluginJSONValue(c.Value)), ConfiguredSecrets: NonNil(c.ConfiguredSecrets)})
	}
	callbackModes := make(map[string]string, len(v.AuthBindings))
	for _, b := range v.AuthBindings {
		binding := AdminPluginAuthBinding{CapabilityID: b.CapabilityID, Enabled: b.Enabled, DisplayOrder: b.DisplayOrder, AutoProvision: b.AutoProvision, DefaultLogin: b.DefaultLogin, CreatedAt: NewInstant(b.CreatedAt), UpdatedAt: NewInstant(b.UpdatedAt)}
		if authBindingIsOAuth(v.Capabilities, b.CapabilityID) {
			binding.CallbackMode = cmp.Or(b.CallbackMode, plugins.AuthCallbackInstallation)
			callbackModes[b.CapabilityID] = binding.CallbackMode
			if svc := reg.deps.OAuth; svc != nil {
				binding.PostLogoutRedirectURL = svc.PostLogoutRedirectURL()
				binding.CallbackURL = svc.CallbackURL(Prefix, v.ID, binding.CallbackMode)
				binding.CallbackPending = v.Enabled && b.Enabled && binding.CallbackURL == ""
			}
		}
		binding.EnvManaged = v.ProvisionOwnership.BindingFields[b.CapabilityID]
		out.AuthBindings = append(out.AuthBindings, binding)
	}
	for i := range out.Capabilities {
		capability := &out.Capabilities[i]
		if capability.SignInMode == "" {
			continue
		}
		capability.EnvManaged = v.ProvisionOwnership.BindingFields[capability.ID]
		if svc := reg.deps.OAuth; svc != nil && capability.SignInMode == auth.ProviderModeOAuth {
			capability.CallbackURL = new(svc.CallbackURL(Prefix, v.ID, callbackModes[capability.ID]))
			capability.PostLogoutRedirectURL = new(svc.PostLogoutRedirectURL())
		}
	}
	for _, b := range v.TaskBindings {
		out.TaskBindings = append(out.TaskBindings, AdminPluginTaskBinding{CapabilityID: b.CapabilityID, Enabled: b.Enabled, Trigger: NonNilMap(PluginJSONValue(b.Trigger)), CreatedAt: NewInstant(b.CreatedAt), UpdatedAt: NewInstant(b.UpdatedAt)})
	}
	return out, nil
}

func adminPluginSignatureOf(sig plugins.Signature) AdminPluginSignature {
	out := AdminPluginSignature{State: string(sig.State)}
	if out.State == "" {
		out.State = string(plugins.SignatureStateUnknown)
	}
	if sig.State != plugins.SignatureStateVerified {
		return out
	}
	if sig.SourceRepo != nil {
		out.SourceRepo = *sig.SourceRepo
	}
	if sig.VerifiedAt != nil {
		out.VerifiedAt = new(NewInstant(*sig.VerifiedAt))
	}
	return out
}

// authBindingIsOAuth reports whether the installation's auth_provider.v1
// capability capabilityID signs in through the OAuth handshake.
func authBindingIsOAuth(capabilities []handlers.PluginCapabilityView, capabilityID string) bool {
	for _, c := range capabilities {
		if c.Type == sdkcapability.AuthProvider && c.ID == capabilityID {
			return auth.ProviderModeForAuthModes(c.AuthModes) == auth.ProviderModeOAuth
		}
	}
	return false
}

type adminPluginCatalogPosition struct{ PluginID, Version string }

func compareAdminPluginCatalogPosition(a, b adminPluginCatalogPosition) int {
	return cmp.Or(cmp.Compare(a.PluginID, b.PluginID), cmp.Compare(a.Version, b.Version))
}

func registerAdminPluginInventory(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	op := func(method, path, id, summary string) Operation {
		return Operation{Operation: humaOp(method, Prefix+"/admin/plugins/"+path, id, "admin-plugins", summary), Class: ClassActingAdmin, DemoRestricted: isMutatingMethod(method), ServiceBacked: true}
	}
	Register(reg, op("GET", "catalog", "listAdminPluginCatalog", "Read the discoverable plugin catalog. Each page fetches every enabled repository index live and records the fetch time; continuation enumerates that fetch's result and is not a snapshot."), func(ctx context.Context, in *AdminPluginCatalogInput) (*AdminPluginCatalogOutput, error) {
		if reg.deps.AdminPluginInventory == nil {
			return nil, unavailable("plugin inventory")
		}
		scope := CursorScope{OperationID: "listAdminPluginCatalog", Security: strconv.Itoa(claimsFrom(ctx).UserID) + "/" + profileFrom(ctx) + "/" + viewerScopeDigest(ctx), Filter: strconv.Itoa(in.Limit), Sort: "plugin_id", Tiebreaker: "version"}
		var after adminPluginCatalogPosition
		if in.Cursor != "" {
			if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
				return nil, p
			}
		}
		rows, err := reg.deps.AdminPluginInventory.ListAdminPluginCatalog(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		rows = slices.Clone(rows)
		slices.SortFunc(rows, func(a, b handlers.PluginCatalogEntryView) int {
			return compareAdminPluginCatalogPosition(adminPluginCatalogPosition{a.PluginID, a.Version}, adminPluginCatalogPosition{b.PluginID, b.Version})
		})
		for i := 1; i < len(rows); i++ {
			if rows[i].PluginID == rows[i-1].PluginID && rows[i].Version == rows[i-1].Version {
				return nil, serviceProblem(errors.New("duplicate catalog identity"))
			}
		}
		items := make([]AdminPluginCatalogEntry, 0, in.Limit)
		next := ""
		var last adminPluginCatalogPosition
		for _, row := range rows {
			pos := adminPluginCatalogPosition{row.PluginID, row.Version}
			if in.Cursor != "" && compareAdminPluginCatalogPosition(pos, after) <= 0 {
				continue
			}
			if len(items) == in.Limit {
				next, err = cursors.Encode(scope, last)
				if err != nil {
					return nil, serviceProblem(err)
				}
				break
			}
			item, err := adminPluginCatalogEntryOf(row)
			if err != nil {
				return nil, serviceProblem(err)
			}
			items = append(items, item)
			last = pos
		}
		return &AdminPluginCatalogOutput{Body: Paginated(items, next)}, nil
	})
	Register(reg, op("GET", "installations", "listAdminPluginInstallations", "Read manageable installations with manifest surface, redacted global configuration and bindings. The reserved builtin row is excluded. Every page enumerates the full stored list; continuation is live, not a snapshot."), func(ctx context.Context, in *AdminPluginInstallationsInput) (*AdminPluginInstallationsOutput, error) {
		if reg.deps.AdminPluginInventory == nil {
			return nil, unavailable("plugin inventory")
		}
		scope := CursorScope{OperationID: "listAdminPluginInstallations", Security: strconv.Itoa(claimsFrom(ctx).UserID) + "/" + profileFrom(ctx) + "/" + viewerScopeDigest(ctx), Filter: strconv.Itoa(in.Limit), Sort: "id", Tiebreaker: "id"}
		var after int
		if in.Cursor != "" {
			if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
				return nil, p
			}
		}
		rows, err := reg.deps.AdminPluginInventory.ListAdminPluginInstallations(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		rows = slices.Clone(rows)
		seen := map[int]bool{}
		for _, r := range rows {
			if r.ID <= 0 || seen[r.ID] || r.Kind == plugins.KindBuiltin {
				return nil, serviceProblem(errors.New("invalid installation identity"))
			}
			seen[r.ID] = true
		}
		slices.SortFunc(rows, func(a, b handlers.PluginInstallationView) int { return cmp.Compare(a.ID, b.ID) })
		items := make([]AdminPluginInstallation, 0, in.Limit)
		next := ""
		last := 0
		for _, r := range rows {
			if r.ID <= after {
				continue
			}
			if len(items) == in.Limit {
				next, err = cursors.Encode(scope, last)
				if err != nil {
					return nil, serviceProblem(err)
				}
				break
			}
			item, err := reg.adminPluginInstallationOf(r)
			if err != nil {
				return nil, serviceProblem(err)
			}
			items = append(items, item)
			last = r.ID
		}
		return &AdminPluginInstallationsOutput{Body: Paginated(items, next)}, nil
	})
}
