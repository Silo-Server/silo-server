package apiv2

import (
	"context"
	"errors"
	"net/http"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/issues"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// IssueTrackerService manages issue tracker connections, implemented by
// *issues.Trackers.
type IssueTrackerService interface {
	AvailableTrackers(context.Context) ([]issues.TrackerInfo, error)
	List(context.Context) ([]issues.Connection, error)
	Get(context.Context, string) (issues.Connection, error)
	Create(context.Context, issues.ConnectionInput) (issues.Connection, error)
	Update(context.Context, string, issues.ConnectionInput, func(int64) error) (issues.Connection, error)
	Delete(context.Context, string, func(int64) error) error
	Test(context.Context, string) (issues.ConnectionTestResult, error)
}

// AdminIssueTrackerKind is a tracker an enabled plugin provides.
type AdminIssueTrackerKind struct {
	PluginID                string                   `json:"plugin_id"`
	CapabilityID            string                   `json:"capability_id"`
	DisplayName             string                   `json:"display_name"`
	Description             string                   `json:"description"`
	APIKeyOptional          bool                     `json:"api_key_optional"`
	BaseURLOptional         bool                     `json:"base_url_optional"`
	MatchesReportersByEmail bool                     `json:"matches_reporters_by_email" doc:"The tracker can file an issue as its own user for the reporter, matched by email; only then may match_by_email be on"`
	RelaysMessages          bool                     `json:"relays_messages" doc:"The tracker exchanges messages: only then may relay_comments and show_tracker_messages be on"`
	Categories              []string                 `json:"categories" doc:"The issue categories the tracker takes; empty takes every one. Issues in other categories stay on this server"`
	ConnectionSchema        *AdminPluginConfigSchema `json:"connection_schema" doc:"The plugin's connection form, beside the base URL and API key the server asks for itself; null when it declares none"`
}

type AdminIssueTrackerKindListOutput struct {
	Body Collection[AdminIssueTrackerKind]
}

// AdminIssueTrackerConnection is one tracker connection. The API key is never
// returned; api_key_set says whether one is stored.
type AdminIssueTrackerConnection struct {
	ETag                 string          `json:"etag"`
	ID                   ID              `json:"id"`
	Name                 string          `json:"name"`
	PluginID             string          `json:"plugin_id"`
	CapabilityID         string          `json:"capability_id"`
	Enabled              bool            `json:"enabled"`
	BaseURL              string          `json:"base_url" doc:"The tracker's address as entered, empty when the plugin needs none; not validated as a URI"`
	APIKeySet            bool            `json:"api_key_set"`
	Config               PluginJSONValue `json:"config" doc:"Stored settings the plugin's current connection form declares and doesn't mark secret; empty while the plugin is unavailable"`
	SecretConfigSet      []string        `json:"secret_config_set" doc:"Secret settings that hold a stored value. Secret settings are stored encrypted and never returned"`
	RequestIntegrationID ID              `json:"request_integration_id,omitempty" doc:"The request server whose URL and key this connection uses, when it borrows them"`
	MatchByEmail         bool            `json:"match_by_email" doc:"Reporters' email addresses are shared with the tracker to file issues as its matching users"`
	RelayComments        bool            `json:"relay_comments" doc:"Comments are shared with the tracker: reporters' comments written knowing it, later reports' descriptions, and replies to every reporter"`
	ShowTrackerMessages  bool            `json:"show_tracker_messages" doc:"Reporters see the tracker's messages that it wrote for them; administrators always see every message"`
	RelaysMessages       bool            `json:"relays_messages" doc:"The tracker's plugin exchanges messages, as it last declared"`
	Categories           []string        `json:"categories" doc:"The issue categories the tracker's plugin last declared it takes; empty takes every one"`
	Namespace            string          `json:"namespace" doc:"Where the tracker says this connection's issues live, such as its base URL"`
	LastCheckAt          NullableInstant `json:"last_check_at"`
	LastCheckOK          *bool           `json:"last_check_ok"`
	LastCheckMessage     string          `json:"last_check_message,omitempty"`
	CreatedAt            Instant         `json:"created_at"`
}

type AdminIssueTrackerConnectionOutput struct {
	ETag string `header:"ETag"`
	Body AdminIssueTrackerConnection
}

type AdminIssueTrackerConnectionListOutput struct {
	Body Collection[AdminIssueTrackerConnection]
}

// AdminIssueTrackerConnectionWrite creates or changes a connection. A field
// left out is unchanged on PATCH.
type AdminIssueTrackerConnectionWrite struct {
	Name                 *string         `json:"name,omitempty" maxLength:"100"`
	Enabled              *bool           `json:"enabled,omitempty"`
	BaseURL              *string         `json:"base_url,omitempty" maxLength:"2048" doc:"The tracker's address, which the plugin checks; not validated as a URI here"`
	APIKey               *string         `json:"api_key,omitempty" maxLength:"1024" doc:"Write-only. Leave out to keep the stored key; an empty string clears it"`
	Config               PluginJSONValue `json:"config,omitempty" doc:"Settings for the plugin's connection form, merged over the stored ones: a setting left out is unchanged, a non-secret one sent as null is removed, and a secret one sent blank keeps its stored value. A setting the form doesn't declare is refused. A change of address, or of any other setting, needs every stored secret setting entered again"`
	ClearSecrets         []string        `json:"clear_secrets,omitempty" maxItems:"64" doc:"Secret settings to remove"`
	RequestIntegrationID *string         `json:"request_integration_id,omitempty" maxLength:"64" doc:"Borrow this request server's URL and key; it must belong to the same plugin. An empty string stops borrowing"`
	MatchByEmail         *bool           `json:"match_by_email,omitempty"`
	RelayComments        *bool           `json:"relay_comments,omitempty" doc:"Share comments with the tracker; needs a tracker that relays messages"`
	ShowTrackerMessages  *bool           `json:"show_tracker_messages,omitempty" doc:"Show reporters the tracker's messages written for them; needs a tracker that relays messages"`
}

type AdminIssueTrackerConnectionCreateBody struct {
	PluginID     string `json:"plugin_id" minLength:"1" maxLength:"256"`
	CapabilityID string `json:"capability_id" minLength:"1" maxLength:"256"`
	AdminIssueTrackerConnectionWrite
}

type AdminIssueTrackerConnectionCreateInput struct {
	Body AdminIssueTrackerConnectionCreateBody
}

type AdminIssueTrackerConnectionUpdateInput struct {
	ID          string `path:"id" maxLength:"64"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminIssueTrackerConnectionWrite
}

type AdminIssueTrackerConnectionDeleteInput struct {
	ID          string `path:"id" maxLength:"64"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}

type AdminIssueTrackerConnectionGetInput struct {
	ID string `path:"id" maxLength:"64"`
}

type AdminIssueTrackerTestResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

type AdminIssueTrackerTestOutput struct{ Body AdminIssueTrackerTestResult }

func adminIssueTrackerTag(id string, revision int64) EntityTag {
	return RenderETag("issue-tracker", id, revision)
}

func adminIssueTrackerConnectionOf(c issues.Connection) AdminIssueTrackerConnection {
	config := PluginJSONValue(c.Config)
	if config == nil {
		config = PluginJSONValue{}
	}
	return AdminIssueTrackerConnection{
		ETag: adminIssueTrackerTag(c.ID, c.Revision).String(), ID: ID(c.ID), Name: c.Name, PluginID: c.PluginID,
		CapabilityID: c.CapabilityID, Enabled: c.Enabled, BaseURL: c.BaseURL, APIKeySet: c.APIKeySet, Config: config,
		SecretConfigSet:      NonNil(c.SecretConfigSet),
		RequestIntegrationID: ID(c.RequestIntegrationID), MatchByEmail: c.MatchByEmail, Namespace: c.Namespace,
		RelayComments: c.RelayComments, ShowTrackerMessages: c.ShowTrackerMessages, RelaysMessages: c.RelaysMessages,
		Categories:  NonNil(c.Categories),
		LastCheckAt: nullableInstantOf(c.LastCheckAt), LastCheckOK: c.LastCheckOK, LastCheckMessage: c.LastCheckMessage,
		CreatedAt: NewInstant(c.CreatedAt),
	}
}

func (w AdminIssueTrackerConnectionWrite) input() issues.ConnectionInput {
	in := issues.ConnectionInput{Name: w.Name, Enabled: w.Enabled, BaseURL: w.BaseURL, APIKey: w.APIKey,
		ClearSecrets: w.ClearSecrets, RequestIntegrationID: w.RequestIntegrationID, MatchByEmail: w.MatchByEmail,
		RelayComments: w.RelayComments, ShowTrackerMessages: w.ShowTrackerMessages}
	if w.Config != nil {
		in.Config = map[string]any(w.Config)
	}
	return in
}

func issueTrackerProblem(err error) error {
	if invalid, ok := errors.AsType[*issues.ConnectionValidationError](err); ok {
		var fieldErrors []ProblemError
		for field, detail := range invalid.FieldErrors {
			fieldErrors = append(fieldErrors, ProblemError{Location: locationBody + ".config." + field, Code: codeInvalid, Detail: detail})
		}
		if invalid.FormError != "" {
			fieldErrors = append(fieldErrors, ProblemError{Location: locationBody, Code: codeInvalid, Detail: invalid.FormError})
		}
		return NewProblem(TypeValidationFailed, "The tracker refused the connection; see errors.").WithErrors(fieldErrors...)
	}
	if errors.Is(err, issues.ErrTrackerUnavailable) {
		return NewProblem(TypeConflict, "The tracker's plugin isn't installed or is turned off.")
	}
	return issueProblem(err)
}

func (reg *Registry) issueTrackerService() (IssueTrackerService, *Problem) {
	if reg.deps.IssueTrackers == nil {
		return nil, unavailable("issue trackers")
	}
	return reg.deps.IssueTrackers, nil
}

func registerAdminIssueTrackers(reg *Registry) {
	registerAdminIssueTrackerReads(reg)
	registerAdminIssueTrackerWrites(reg)
	registerAdminIssueTrackerRemoval(reg)
}

func adminIssueTrackerOp(method, path, id, summary string) Operation {
	o := Operation{Operation: humaOp(method, Prefix+path, id, "admin", summary), Class: ClassActingAdmin, ServiceBacked: true}
	o.Errors = []int{http.StatusNotFound, http.StatusConflict}
	if method != http.MethodGet {
		o.DemoRestricted = true
		o.RetrySafety = RetrySafetyNonRetryable
	}
	return o
}

func registerAdminIssueTrackerReads(reg *Registry) {
	Register(reg, adminIssueTrackerOp(http.MethodGet, "/admin/issue-trackers/available", "listAvailableIssueTrackers", "List the issue trackers enabled plugins provide, with each one's connection form."),
		func(ctx context.Context, _ *struct{}) (*AdminIssueTrackerKindListOutput, error) {
			svc, p := reg.issueTrackerService()
			if p != nil {
				return nil, p
			}
			kinds, err := svc.AvailableTrackers(ctx)
			if err != nil {
				return nil, issueTrackerProblem(err)
			}
			items := make([]AdminIssueTrackerKind, 0, len(kinds))
			for _, k := range kinds {
				item := AdminIssueTrackerKind{PluginID: k.PluginID, CapabilityID: k.CapabilityID, DisplayName: k.DisplayName,
					Description: k.Description, APIKeyOptional: k.Descriptor.GetApiKeyOptional(),
					BaseURLOptional: k.Descriptor.GetBaseUrlOptional(), MatchesReportersByEmail: k.Descriptor.GetMatchesReportersByEmail(),
					RelaysMessages: k.Descriptor.GetRelaysMessages(), Categories: NonNil(k.Descriptor.GetCategories())}
				if k.ConnectionSchema != nil {
					schemas, err := adminPluginConfigSchemasOf(plugins.ConfigSchemaViews([]*pluginv1.ConfigSchema{k.ConnectionSchema}))
					if err != nil {
						return nil, serviceProblem(err)
					}
					if len(schemas) == 1 {
						item.ConnectionSchema = &schemas[0]
					}
				}
				items = append(items, item)
			}
			return &AdminIssueTrackerKindListOutput{Body: NewCollection(items)}, nil
		})

	Register(reg, adminIssueTrackerOp(http.MethodGet, "/admin/issue-trackers", "listIssueTrackerConnections", "List issue tracker connections."),
		func(ctx context.Context, _ *struct{}) (*AdminIssueTrackerConnectionListOutput, error) {
			svc, p := reg.issueTrackerService()
			if p != nil {
				return nil, p
			}
			conns, err := svc.List(ctx)
			if err != nil {
				return nil, issueTrackerProblem(err)
			}
			items := make([]AdminIssueTrackerConnection, 0, len(conns))
			for _, c := range conns {
				items = append(items, adminIssueTrackerConnectionOf(c))
			}
			return &AdminIssueTrackerConnectionListOutput{Body: NewCollection(items)}, nil
		})

	Register(reg, adminIssueTrackerOp(http.MethodGet, "/admin/issue-trackers/{id}", "getIssueTrackerConnection", "Get an issue tracker connection."),
		func(ctx context.Context, in *AdminIssueTrackerConnectionGetInput) (*AdminIssueTrackerConnectionOutput, error) {
			svc, p := reg.issueTrackerService()
			if p != nil {
				return nil, p
			}
			c, err := svc.Get(ctx, in.ID)
			if err != nil {
				return nil, issueTrackerProblem(err)
			}
			body := adminIssueTrackerConnectionOf(c)
			return &AdminIssueTrackerConnectionOutput{ETag: body.ETag, Body: body}, nil
		})
}

func registerAdminIssueTrackerWrites(reg *Registry) {
	create := adminIssueTrackerOp(http.MethodPost, "/admin/issue-trackers", "createIssueTrackerConnection", "Add an issue tracker connection after its plugin accepts the settings.")
	create.DefaultStatus = http.StatusCreated
	create.MaxBodyBytes = 32768
	Register(reg, create, func(ctx context.Context, in *AdminIssueTrackerConnectionCreateInput) (*AdminIssueTrackerConnectionOutput, error) {
		svc, p := reg.issueTrackerService()
		if p != nil {
			return nil, p
		}
		input := in.Body.input()
		input.PluginID, input.CapabilityID = in.Body.PluginID, in.Body.CapabilityID
		c, err := svc.Create(ctx, input)
		if err != nil {
			return nil, issueTrackerProblem(err)
		}
		body := adminIssueTrackerConnectionOf(c)
		return &AdminIssueTrackerConnectionOutput{ETag: body.ETag, Body: body}, nil
	})

	update := adminIssueTrackerOp(http.MethodPatch, "/admin/issue-trackers/{id}", "updateIssueTrackerConnection", "Change an issue tracker connection. Turning it off pauses mirroring its issues until it is turned back on.")
	update.Guarded = true
	update.RetrySafety = RetrySafetyNaturalIdempotent
	update.MaxBodyBytes = 32768
	Register(reg, update, func(ctx context.Context, in *AdminIssueTrackerConnectionUpdateInput) (*AdminIssueTrackerConnectionOutput, error) {
		svc, p := reg.issueTrackerService()
		if p != nil {
			return nil, p
		}
		c, err := svc.Update(ctx, in.ID, in.Body.input(), func(revision int64) error {
			if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, adminIssueTrackerTag(in.ID, revision)); p != nil {
				return p
			}
			return nil
		})
		if err != nil {
			return nil, issueTrackerProblem(err)
		}
		body := adminIssueTrackerConnectionOf(c)
		return &AdminIssueTrackerConnectionOutput{ETag: body.ETag, Body: body}, nil
	})
}

func registerAdminIssueTrackerRemoval(reg *Registry) {
	remove := adminIssueTrackerOp(http.MethodDelete, "/admin/issue-trackers/{id}", "deleteIssueTrackerConnection", "Delete an issue tracker connection. Its issues stay in Silo and stop being mirrored.")
	remove.Guarded = true
	remove.DefaultStatus = http.StatusNoContent
	remove.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, remove, func(ctx context.Context, in *AdminIssueTrackerConnectionDeleteInput) (*struct{}, error) {
		svc, p := reg.issueTrackerService()
		if p != nil {
			return nil, p
		}
		err := svc.Delete(ctx, in.ID, func(revision int64) error {
			if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, adminIssueTrackerTag(in.ID, revision)); p != nil {
				return p
			}
			return nil
		})
		if err != nil {
			return nil, issueTrackerProblem(err)
		}
		return nil, nil
	})

	test := adminIssueTrackerOp(http.MethodPost, "/admin/issue-trackers/{id}/test", "testIssueTrackerConnection", "Run the tracker plugin's connection test and record the result.")
	test.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, test, func(ctx context.Context, in *AdminIssueTrackerConnectionGetInput) (*AdminIssueTrackerTestOutput, error) {
		svc, p := reg.issueTrackerService()
		if p != nil {
			return nil, p
		}
		res, err := svc.Test(ctx, in.ID)
		if err != nil {
			return nil, issueTrackerProblem(err)
		}
		return &AdminIssueTrackerTestOutput{Body: AdminIssueTrackerTestResult{OK: res.OK, Message: res.Message}}, nil
	})
}
