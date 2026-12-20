package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// The personal import policy: what people may import watch history from on
// their own. An admin edits it under /admin/history-imports/policy; the
// person-facing read says what the caller may use. Admin-run imports never
// read it.

// personalPolicyReader is the optional seam the history import dependencies
// implement to report the policy. A dependency without it enforces none, so
// the default policy describes it.
type personalPolicyReader interface {
	PersonalPolicy(context.Context) (historyimport.PersonalPolicy, error)
}

// HistoryImportPolicyProvider is one installed watch provider that can
// import history.
type HistoryImportPolicyProvider struct {
	Key         string `json:"key" doc:"The provider key used by the watch-provider operations" example:"simkl"`
	DisplayName string `json:"display_name" example:"Simkl"`
	Allowed     bool   `json:"allowed" doc:"Whether people may import history from this provider; an admin can block it" example:"true"`
}

// HistoryImportPolicy is the getHistoryImportPolicy response body.
type HistoryImportPolicy struct {
	PersonalImports     string                        `json:"personal_imports" enum:"off,admin_sources,own_servers" doc:"What people may import from on their own: nothing, only sources the admin set up, or also their own servers" example:"own_servers"`
	AdminSourcesAllowed bool                          `json:"admin_sources_allowed" doc:"Whether the caller may import from the sources an admin set up (listHistoryImportSources)" example:"true"`
	OwnServersAllowed   bool                          `json:"own_servers_allowed" doc:"Whether the caller may sign in to their own Plex, Emby or Jellyfin server or account to import from it" example:"true"`
	WatchProviders      []HistoryImportPolicyProvider `json:"watch_providers" doc:"Installed watch providers that can import history; empty, never null"`
	ChildProfile        bool                          `json:"child_profile,omitempty" doc:"Present and true when the acting profile is a child profile. A child profile never imports watch history on its own, whatever the policy: admin_sources_allowed and own_servers_allowed are false, and the personal import operations answer 403 personal_import_not_allowed. An admin-run import may still write into it. Absent means false" example:"true"`
}

// HistoryImportPolicyOutput is the getHistoryImportPolicy response.
type HistoryImportPolicyOutput struct {
	Body HistoryImportPolicy
}

// AdminHistoryImportPolicy is the admin view of the policy.
type AdminHistoryImportPolicy struct {
	PersonalImports       string                        `json:"personal_imports" enum:"off,admin_sources,own_servers" doc:"What people may import from on their own: nothing, only sources the admin set up, or also their own Plex, Emby and Jellyfin servers (the default)" example:"own_servers"`
	BlockedWatchProviders []string                      `json:"blocked_watch_providers" doc:"Watch-provider keys people may not import history from, sorted; may name providers that are not installed. Empty, never null" example:"[\"simkl\"]"`
	WatchProviders        []HistoryImportPolicyProvider `json:"watch_providers" doc:"Installed watch providers that can import history, with whether the policy allows each; empty, never null"`
}

// AdminHistoryImportPolicyOutput is the admin policy read and write response.
type AdminHistoryImportPolicyOutput struct {
	ETag string `header:"ETag"`
	Body AdminHistoryImportPolicy
}

// AdminHistoryImportPolicyUpdate is the updateAdminHistoryImportPolicy body:
// the whole policy.
type AdminHistoryImportPolicyUpdate struct {
	PersonalImports       string   `json:"personal_imports" enum:"off,admin_sources,own_servers" doc:"What people may import from on their own" example:"admin_sources"`
	BlockedWatchProviders []string `json:"blocked_watch_providers" maxItems:"64" doc:"Watch-provider keys people may not import history from; replaces the stored list" example:"[\"simkl\"]"`
}

// AdminHistoryImportPolicyUpdateInput is the updateAdminHistoryImportPolicy
// request.
type AdminHistoryImportPolicyUpdateInput struct {
	RawBody     []byte
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminHistoryImportPolicyUpdate
}

func registerHistoryImportPolicy(reg *Registry) {
	read := Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/history-imports/policy", "getHistoryImportPolicy", "history-imports",
			"Say what the caller may import watch history from on their own under the server's personal import policy."),
		Class: ClassProfileScoped, ProfileOptional: true, HouseholdProfileGate: true, ServiceBacked: true,
	}
	Register(reg, withOrigins(read, grantedRefusedExternalReads), reg.getHistoryImportPolicy)

	admin := func(method, id, summary string) Operation {
		o := Operation{Operation: humaOp(method, Prefix+"/admin/history-imports/policy", id, "admin", summary), Class: ClassActingAdmin, DemoRestricted: isMutatingMethod(method), ServiceBacked: true}
		if method != http.MethodGet {
			o.Guarded = true
			o.RetrySafety = RetrySafetyNonRetryable
		}
		return o
	}
	Register(reg, admin(http.MethodGet, "getAdminHistoryImportPolicy", "Read the personal history import policy and its ETag."), reg.getAdminHistoryImportPolicy)
	Register(reg, admin(http.MethodPut, "updateAdminHistoryImportPolicy", "Replace the personal history import policy; requires If-Match from getAdminHistoryImportPolicy. Admin-run imports are not affected."), reg.updateAdminHistoryImportPolicy)
}

// historyImportPolicyProviders lists the installed watch providers that can
// import history, with whether policy allows each.
// A child profile may import from none of them.
func (reg *Registry) historyImportPolicyProviders(policy historyimport.PersonalPolicy, child bool) []HistoryImportPolicyProvider {
	out := []HistoryImportPolicyProvider{}
	if reg.deps.WatchProviders == nil {
		return out
	}
	for _, row := range reg.deps.WatchProviders.ListProviders() {
		if !watchsync.CapabilitiesImport(row.Capabilities) {
			continue
		}
		out = append(out, HistoryImportPolicyProvider{Key: row.Key, DisplayName: row.DisplayName, Allowed: policy.WatchProviderAllowed(row.Key) && !child})
	}
	return out
}

func (reg *Registry) getHistoryImportPolicy(ctx context.Context, _ *struct{}) (*HistoryImportPolicyOutput, error) {
	if reg.deps.HistoryImports == nil {
		return nil, unavailable("history import")
	}
	policy := historyimport.DefaultPersonalPolicy()
	if reader, ok := reg.deps.HistoryImports.(personalPolicyReader); ok {
		var err error
		if policy, err = reader.PersonalPolicy(ctx); err != nil {
			return nil, historyImportProblem(err)
		}
	}
	userID, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	child := false
	if err := reg.deps.HistoryImports.AdmitPersonalProfile(ctx, userID, profileFrom(ctx)); err != nil {
		if !errors.Is(err, historyimport.ErrChildProfileImport) {
			return nil, historyImportProblem(err)
		}
		child = true
	}
	return &HistoryImportPolicyOutput{
		Body: HistoryImportPolicy{
			PersonalImports:     policy.PersonalImports,
			AdminSourcesAllowed: policy.AdminSourcesAllowed() && !child,
			OwnServersAllowed:   policy.OwnServersAllowed() && !child,
			WatchProviders:      reg.historyImportPolicyProviders(policy, child),
			ChildProfile:        child,
		},
	}, nil
}

// adminHistoryImportPolicyOf reads the policy from effective settings.
func (reg *Registry) adminHistoryImportPolicyOf(ctx context.Context, effective map[string]string) *AdminHistoryImportPolicyOutput {
	mode := effective[config.HistoryImportPersonalImportsSettingKey]
	blocked := effective[config.HistoryImportBlockedWatchProvidersSettingKey]
	policy := historyimport.ParsePersonalPolicy(mode, blocked)
	keys := append([]string{}, policy.BlockedWatchProviders...)
	return &AdminHistoryImportPolicyOutput{
		ETag: adminHistoryImportPolicyTag(ctx, mode, blocked).String(),
		Body: AdminHistoryImportPolicy{
			PersonalImports:       policy.PersonalImports,
			BlockedWatchProviders: keys,
			WatchProviders:        reg.historyImportPolicyProviders(policy, false),
		},
	}
}

// adminHistoryImportPolicyTag validates the two effective setting values, so
// an unrelated settings write does not make a policy edit stale.
func adminHistoryImportPolicyTag(ctx context.Context, mode, blocked string) EntityTag {
	return RenderETag("admin-history-imports/"+strconv.Itoa(claimsFrom(ctx).UserID)+"/"+profileFrom(ctx)+"/policy", mode+"\x00"+blocked, 1)
}

func (reg *Registry) getAdminHistoryImportPolicy(ctx context.Context, _ *struct{}) (*AdminHistoryImportPolicyOutput, error) {
	if reg.deps.AdminSettingsWrite == nil {
		return nil, unavailable("administrator settings")
	}
	snapshot, err := reg.deps.AdminSettingsWrite.InspectAdminSettingsSnapshot(ctx)
	if err != nil {
		return nil, adminSettingsInspectionProblem(err)
	}
	return reg.adminHistoryImportPolicyOf(ctx, snapshot.Effective), nil
}

func (reg *Registry) updateAdminHistoryImportPolicy(ctx context.Context, in *AdminHistoryImportPolicyUpdateInput) (*AdminHistoryImportPolicyOutput, error) {
	if reg.deps.AdminSettingsWrite == nil {
		return nil, unavailable("administrator settings")
	}
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	blocked := make([]string, 0, len(in.Body.BlockedWatchProviders))
	for _, key := range in.Body.BlockedWatchProviders {
		blocked = append(blocked, strings.TrimSpace(key))
	}
	encoded, _ := json.Marshal(blocked)
	values := map[string]string{
		config.HistoryImportPersonalImportsSettingKey:       in.Body.PersonalImports,
		config.HistoryImportBlockedWatchProvidersSettingKey: string(encoded),
	}
	// The guard runs inside the settings transaction, against the values the
	// write would replace.
	guard := func(snapshot handlers.AdminSettingsSnapshot) error {
		tag := adminHistoryImportPolicyTag(ctx,
			snapshot.Effective[config.HistoryImportPersonalImportsSettingKey],
			snapshot.Effective[config.HistoryImportBlockedWatchProvidersSettingKey])
		if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, tag); p != nil {
			if p.Status == http.StatusPreconditionFailed {
				return StaleVersionProblem(tag)
			}
			return p
		}
		return nil
	}
	out, err := reg.deps.AdminSettingsWrite.UpdateAdminSettings(ctx, values, guard)
	if err != nil {
		return nil, adminHistoryImportPolicyWriteProblem(err)
	}
	if out.CommittedSnapshot != nil {
		return reg.adminHistoryImportPolicyOf(ctx, out.CommittedSnapshot.Effective), nil
	}
	return reg.getAdminHistoryImportPolicy(ctx, nil)
}

// adminHistoryImportPolicyWriteProblem names the body members a settings
// validation failure is about, rather than the setting keys behind them.
func adminHistoryImportPolicyWriteProblem(err error) error {
	written := adminSettingsWriteProblem(err)
	p, ok := errors.AsType[*Problem](written)
	if !ok || p.Type != TypeValidationFailed.URI() {
		return written
	}
	for i := range p.Errors {
		switch p.Errors[i].Location {
		case locationBody + "." + config.HistoryImportPersonalImportsSettingKey:
			p.Errors[i].Location = locationBody + ".personal_imports"
		case locationBody + "." + config.HistoryImportBlockedWatchProvidersSettingKey:
			p.Errors[i].Location = locationBody + ".blocked_watch_providers"
		}
	}
	return p
}
