package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// AdminAuthGroupMappingService is the sign-in provider group mapping
// administration (*auth.AccountResolver).
type AdminAuthGroupMappingService interface {
	GroupMapping(ctx context.Context, installationID int) (auth.GroupMapping, error)
	SaveGroupMapping(ctx context.Context, installationID int, in auth.GroupMappingInput) (auth.GroupMapping, error)
	GroupMappingAccounts(ctx context.Context, installationID, afterUserID, limit int, pinned *bool) ([]auth.GroupMappingAccount, bool, error)
	AdoptGroupMappingAccounts(ctx context.Context, installationID int, userIDs []int) (int, error)
	AccountGroupManagement(ctx context.Context, userID int) (auth.AccountGroupManagement, error)
	SetAccessGroupPinned(ctx context.Context, userID int, pinned bool) (auth.AccountGroupManagement, error)
}

// AdminProviderGroup is one group a sign-in provider reported a person in.
type AdminProviderGroup struct {
	ID   string `json:"id" doc:"The provider's stable group id, compared byte for byte (an OIDC claim value, a canonical LDAP DN)"`
	Name string `json:"name" doc:"The group's display name; empty when the provider sent none"`
}

// AdminGroupMappingRule maps one provider group to an access group.
type AdminGroupMappingRule struct {
	ProviderGroupID   string `json:"provider_group_id" minLength:"1" maxLength:"2048" doc:"The provider's group id the rule matches exactly"`
	ProviderGroupName string `json:"provider_group_name,omitempty" maxLength:"512" doc:"The group's display name, for administrators"`
	AccessGroupID     ID     `json:"access_group_id" doc:"The access group a person in this provider group gets"`
}

// AdminSeenProviderGroup is a group the provider reported for linked accounts.
type AdminSeenProviderGroup struct {
	AdminProviderGroup
	Accounts   int     `json:"accounts" doc:"Linked accounts whose latest membership holds the group"`
	LastSeenAt Instant `json:"last_seen_at" doc:"When the provider last reported a linked account in the group"`
}

// AdminGroupMapping is a sign-in provider's group mapping.
type AdminGroupMapping struct {
	Supported       bool                     `json:"supported" doc:"Whether the plugin's sign-in provider reports group membership. Without it the mapping can't be saved"`
	ProviderActive  bool                     `json:"provider_active" doc:"Whether the plugin is enabled and its sign-in binding is the enabled sign-in provider. The mapping can be turned on only then"`
	State           string                   `json:"state" enum:"off,on,releasing" doc:"releasing: the mapping was turned off and its accounts are moving to the fallback group"`
	FallbackGroupID *ID                      `json:"fallback_access_group_id" nullable:"true" doc:"The access group of an account no rule matches, or whose groups are unknown or older than auth.refresh_token_expiry. Before the first save, the server's default access group; null when there is none"`
	Source          string                   `json:"source" doc:"The provider group namespace the rules were written for; empty before any membership was seen"`
	CurrentSource   string                   `json:"current_source" doc:"The namespace the provider reported most recently. When it differs from source, accounts keep their access group until a save confirms it"`
	Rules           []AdminGroupMappingRule  `json:"rules" doc:"In order: the first rule whose provider group the person is in picks the access group"`
	SeenGroups      []AdminSeenProviderGroup `json:"seen_groups" doc:"Groups reported for linked accounts under current_source, most common first, at most 500"`
	ManagedAccounts int                      `json:"managed_accounts" doc:"Linked user accounts the rules place now"`
	PinnedAccounts  int                      `json:"pinned_accounts" doc:"Linked user accounts whose access group an administrator keeps; adoptAdminPluginGroupMappingAccounts hands them to the rules"`
	LinkedAccounts  *int                     `json:"linked_accounts,omitempty" doc:"Every account linked to the provider, admins included. Uninstalling the plugin deletes these links"`
	ReleaseAccounts *int                     `json:"release_accounts,omitempty" doc:"Accounts that move to the fallback group when the mapping, the provider or the plugin is turned off; 0 while the mapping is off"`
}

type AdminGroupMappingOutput struct {
	ETag string `header:"ETag"`
	Body AdminGroupMapping
}

type AdminGroupMappingIDInput struct {
	ID ID `path:"id" pattern:"^[1-9][0-9]*$"`
}

// AdminGroupMappingWrite replaces the mapping.
type AdminGroupMappingWrite struct {
	Enabled         bool                    `json:"enabled" doc:"Turn the mapping on. Turning it off moves every account it placed to the fallback group before the response"`
	FallbackGroupID ID                      `json:"fallback_access_group_id"`
	Source          string                  `json:"source" maxLength:"256" doc:"The namespace the rules are written for: the current_source read, to confirm a changed one, or the stored source to keep it"`
	Rules           []AdminGroupMappingRule `json:"rules" maxItems:"200"`
}

type AdminGroupMappingUpdateInput struct {
	ID          ID     `path:"id" pattern:"^[1-9][0-9]*$"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminGroupMappingWrite
}

// AdminGroupMappingAccount is a user account linked to the provider.
type AdminGroupMappingAccount struct {
	ID                    ID                   `json:"id"`
	Username              string               `json:"username"`
	AccessGroupID         *ID                  `json:"access_group_id" nullable:"true"`
	Pinned                bool                 `json:"pinned" doc:"An administrator keeps the account's access group; the rules leave it alone"`
	Groups                []AdminProviderGroup `json:"groups" nullable:"true" doc:"The provider's latest membership; null when it never reported one"`
	GroupsSeenAt          NullableInstant      `json:"groups_seen_at"`
	ExpectedAccessGroupID *ID                  `json:"expected_access_group_id" nullable:"true" doc:"The access group the rules give the account now; null without a saved mapping or when the provider's group namespace changed"`
	Reason                string               `json:"reason" doc:"Why: rule, no_match, unknown (no groups reported), stale (older than auth.refresh_token_expiry), source_changed; empty without a saved mapping"`
}

type AdminGroupMappingAccountsInput struct {
	CursorListInput
	ID     ID     `path:"id" pattern:"^[1-9][0-9]*$"`
	Pinned string `query:"pinned" enum:"true,false" doc:"Only accounts an administrator keeps (pinned, true) or the rest (false), which the rules place while the mapping is on"`
}

type AdminGroupMappingAccountsOutput struct {
	Body Collection[AdminGroupMappingAccount]
}

type AdminGroupMappingAdoptInput struct {
	ID   ID `path:"id" pattern:"^[1-9][0-9]*$"`
	Body struct {
		UserIDs []ID `json:"user_ids" minItems:"1" maxItems:"500" doc:"Accounts to hand to the rules; accounts not linked to this provider, admins and accounts already managed are skipped"`
	}
}

type AdminGroupMappingAdoptOutput struct {
	Body struct {
		Adopted int `json:"adopted" doc:"Accounts handed to the rules"`
	}
}

// AdminAccountGroupManagement is who owns an account's access group.
type AdminAccountGroupManagement struct {
	Pinned   bool                       `json:"pinned" doc:"An administrator keeps the account's access group; a linked provider's rules leave it alone. Changing access_group_id with updateAdminUser pins it"`
	Pending  bool                       `json:"pending" doc:"A rule's change failed and is retried by the scheduled pass"`
	Provider *AdminAccountGroupProvider `json:"provider,omitempty" doc:"The linked sign-in provider with a group mapping; absent when none"`
}

type AdminAccountGroupProvider struct {
	InstallationID        ID                   `json:"installation_id"`
	PluginID              string               `json:"plugin_id"`
	MappingState          string               `json:"mapping_state" enum:"off,on,releasing"`
	Managed               bool                 `json:"managed" doc:"The provider's rules place the account now"`
	Groups                []AdminProviderGroup `json:"groups" nullable:"true"`
	GroupsSeenAt          NullableInstant      `json:"groups_seen_at"`
	ExpectedAccessGroupID *ID                  `json:"expected_access_group_id" nullable:"true" doc:"The access group the rules give the account; null when the provider's group namespace changed"`
	Reason                string               `json:"reason" doc:"rule, no_match, unknown, stale or source_changed"`
}

type AdminAccountGroupManagementOutput struct {
	Body AdminAccountGroupManagement
}

type AdminAccountGroupManagementInput struct {
	ID ID `path:"id"`
}

type AdminAccountGroupManagementUpdateInput struct {
	ID   ID `path:"id"`
	Body struct {
		Pinned bool `json:"pinned" doc:"true keeps the current access group; false hands it to the linked provider's rules, which apply at once when the provider has reported the account's groups"`
	}
}

func adminProviderGroups(groups []auth.ProviderGroup) []AdminProviderGroup {
	if groups == nil {
		return nil
	}
	out := make([]AdminProviderGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, AdminProviderGroup{ID: g.ID, Name: g.Name})
	}
	return out
}

func groupIDOrNil(v *int64) *ID {
	if v == nil || *v == 0 {
		return nil
	}
	id := IDFromInt(*v)
	return &id
}

func adminGroupMappingOf(m auth.GroupMapping) AdminGroupMapping {
	out := AdminGroupMapping{Supported: m.Supported, ProviderActive: m.ProviderActive, State: m.State,
		FallbackGroupID: groupIDOrNil(&m.FallbackGroupID), Source: m.Source, CurrentSource: m.CurrentSource,
		Rules: make([]AdminGroupMappingRule, 0, len(m.Rules)), SeenGroups: make([]AdminSeenProviderGroup, 0, len(m.SeenGroups)),
		ManagedAccounts: m.ManagedAccounts, PinnedAccounts: m.PinnedAccounts,
		LinkedAccounts: &m.LinkedAccounts, ReleaseAccounts: &m.ReleaseAccounts}
	for _, r := range m.Rules {
		out.Rules = append(out.Rules, AdminGroupMappingRule{ProviderGroupID: r.ProviderGroupID, ProviderGroupName: r.ProviderGroupName, AccessGroupID: IDFromInt(r.AccessGroupID)})
	}
	for _, g := range m.SeenGroups {
		out.SeenGroups = append(out.SeenGroups, AdminSeenProviderGroup{AdminProviderGroup: AdminProviderGroup{ID: g.ID, Name: g.Name}, Accounts: g.Accounts, LastSeenAt: NewInstant(g.LastSeenAt)})
	}
	return out
}

func adminAccountGroupManagementOf(m auth.AccountGroupManagement) AdminAccountGroupManagement {
	out := AdminAccountGroupManagement{Pinned: m.Pinned, Pending: m.Pending}
	if p := m.Provider; p != nil {
		out.Provider = &AdminAccountGroupProvider{InstallationID: IDFromInt(int64(p.InstallationID)), PluginID: p.PluginID,
			MappingState: p.MappingState, Managed: p.Managed, Groups: adminProviderGroups(p.Groups),
			ExpectedAccessGroupID: groupIDOrNil(&p.ExpectedGroup), Reason: p.Reason}
		if p.GroupsSeenAt != nil {
			out.Provider.GroupsSeenAt = NullableInstant{Valid: true, Time: NewInstant(*p.GroupsSeenAt)}
		}
	}
	return out
}

func groupMappingTag(installationID int, revision int64) EntityTag {
	return RenderETag("admin-plugin-group-mapping", strconv.Itoa(installationID), revision)
}

func groupMappingProblem(err error) *Problem {
	if invalid, ok := errors.AsType[*auth.GroupMappingValidationError](err); ok {
		return validationProblem(locationBody+"."+invalid.Field, codeInvalid, invalid.Message)
	}
	switch {
	case errors.Is(err, plugins.ErrInstallationNotFound):
		return NewProblem(TypeNotFound, "Plugin installation not found.")
	case errors.Is(err, auth.ErrNotFound):
		return NewProblem(TypeNotFound, "Account not found.")
	case errors.Is(err, auth.ErrGroupMappingRevision):
		return NewProblem(TypePreconditionFailed, "The group mapping changed. Reload before saving.")
	case errors.Is(err, auth.ErrGroupMembershipUnsupported):
		return NewProblem(TypeConflict, "This plugin's sign-in provider doesn't report group membership. Update the plugin to a release that does.")
	case errors.Is(err, auth.ErrGroupMappingProviderInactive):
		return NewProblem(TypeConflict, "Turn on this plugin's sign-in provider before turning on its group mapping.")
	case errors.Is(err, auth.ErrGroupMappingReleasing):
		return NewProblem(TypeConflict, "Accounts are still moving to the fallback group. Try again in a moment.")
	}
	return serviceProblem(err)
}

func groupMappingOp(method, path, id, summary string, guarded bool) Operation {
	o := Operation{Operation: humaOp(method, Prefix+"/admin/plugins/installations/{id}/group-mapping"+path, id, "admin-plugins", summary), Class: ClassActingAdmin, DemoRestricted: isMutatingMethod(method), ServiceBacked: true, Guarded: guarded}
	if method != http.MethodGet {
		o.RetrySafety = RetrySafetyNonRetryable
	}
	o.Errors = []int{http.StatusNotFound, http.StatusConflict}
	return o
}

func (reg *Registry) groupMappings() (AdminAuthGroupMappingService, *Problem) {
	if reg.deps.AdminAuthGroupMappings == nil {
		return nil, unavailable("sign-in group mapping")
	}
	return reg.deps.AdminAuthGroupMappings, nil
}

// groupMappingWriteOf converts a mapping write; the revision comes from the guard.
func groupMappingWriteOf(body AdminGroupMappingWrite) (auth.GroupMappingInput, *Problem) {
	write := auth.GroupMappingInput{Enabled: body.Enabled, Source: body.Source}
	var p *Problem
	if write.FallbackGroupID, p = body.FallbackGroupID.positive64(locationBody + ".fallback_access_group_id"); p != nil {
		return write, p
	}
	for i, r := range body.Rules {
		at := locationBody + ".rules[" + strconv.Itoa(i) + "]"
		group, p := r.AccessGroupID.positive64(at + ".access_group_id")
		if p != nil {
			return write, p
		}
		if strings.TrimSpace(r.ProviderGroupID) != r.ProviderGroupID {
			return write, validationProblem(at+".provider_group_id", codeInvalid, "Remove the spaces around the group id.")
		}
		write.Rules = append(write.Rules, auth.GroupMappingRule{ProviderGroupID: r.ProviderGroupID, ProviderGroupName: strings.TrimSpace(r.ProviderGroupName), AccessGroupID: group})
	}
	return write, nil
}

func registerAdminPluginGroupMapping(reg *Registry) {
	op, svc := groupMappingOp, reg.groupMappings
	Register(reg, op(http.MethodGet, "", "getAdminPluginGroupMapping", "Read how a sign-in provider's groups set access groups: the rules, the fallback group, the groups the provider reported, and how many linked accounts the rules place.", false), func(ctx context.Context, in *AdminGroupMappingIDInput) (*AdminGroupMappingOutput, error) {
		s, p := svc()
		if p != nil {
			return nil, p
		}
		id, p := adminPluginInstallationID(in.ID)
		if p != nil {
			return nil, p
		}
		m, err := s.GroupMapping(ctx, id)
		if err != nil {
			return nil, groupMappingProblem(err)
		}
		return &AdminGroupMappingOutput{ETag: groupMappingTag(id, m.Revision).String(), Body: adminGroupMappingOf(m)}, nil
	})
	Register(reg, op(http.MethodPut, "", "updateAdminPluginGroupMapping", "Replace a sign-in provider's group mapping. Requires If-Match with the read ETag. Turning it off moves every account it placed to the fallback group before the response. Saving it on applies the rules at once to accounts whose groups the provider reported, and asks the provider about the rest at the next scheduled re-check. Accounts an administrator keeps (pinned) are left alone.", true), func(ctx context.Context, in *AdminGroupMappingUpdateInput) (*AdminGroupMappingOutput, error) {
		s, p := svc()
		if p != nil {
			return nil, p
		}
		id, p := adminPluginInstallationID(in.ID)
		if p != nil {
			return nil, p
		}
		write, p := groupMappingWriteOf(in.Body)
		if p != nil {
			return nil, p
		}
		// A write that lost a race to another save is checked again against
		// the new revision: If-Match: * still matches it, a tag doesn't.
		for attempt := 0; ; attempt++ {
			current, err := s.GroupMapping(ctx, id)
			if err != nil {
				return nil, groupMappingProblem(err)
			}
			tag := groupMappingTag(id, current.Revision)
			if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, tag); p != nil {
				if attempt > 0 {
					return nil, StaleVersionProblem(tag)
				}
				return nil, p
			}
			write.Revision = current.Revision
			saved, err := s.SaveGroupMapping(ctx, id, write)
			if errors.Is(err, auth.ErrGroupMappingRevision) && attempt < 2 {
				continue
			}
			if err != nil {
				return nil, groupMappingProblem(err)
			}
			return &AdminGroupMappingOutput{ETag: groupMappingTag(id, saved.Revision).String(), Body: adminGroupMappingOf(saved)}, nil
		}
	})
	registerAdminPluginGroupMappingAccounts(reg)
	registerAdminUserAccessGroupManagement(reg)
}

func registerAdminPluginGroupMappingAccounts(reg *Registry) {
	op, svc := groupMappingOp, reg.groupMappings
	cursors := NewCursors(reg.deps.CursorSecret)
	const opList = "listAdminPluginGroupMappingAccounts"
	Register(reg, op(http.MethodGet, "/accounts", opList, "List the user accounts linked to a sign-in provider, in account id order, with the provider's latest groups for each and the access group the rules give it.", false), func(ctx context.Context, in *AdminGroupMappingAccountsInput) (*AdminGroupMappingAccountsOutput, error) {
		s, p := svc()
		if p != nil {
			return nil, p
		}
		id, p := adminPluginInstallationID(in.ID)
		if p != nil {
			return nil, p
		}
		var pinned *bool
		if in.Pinned != "" {
			value, _ := strconv.ParseBool(in.Pinned)
			pinned = &value
		}
		scope := CursorScope{OperationID: opList, Security: strconv.Itoa(claimsFrom(ctx).UserID), Filter: strconv.Itoa(id) + "/" + in.Pinned, Sort: "id", Tiebreaker: "id"}
		after := 0
		if in.Cursor != "" {
			var pos adminUserPosition
			if p := cursors.Decode(scope, in.Cursor, &pos); p != nil {
				return nil, p
			}
			after = pos.ID
		}
		accounts, more, err := s.GroupMappingAccounts(ctx, id, after, in.Limit, pinned)
		if err != nil {
			return nil, groupMappingProblem(err)
		}
		items := make([]AdminGroupMappingAccount, 0, len(accounts))
		for _, a := range accounts {
			item := AdminGroupMappingAccount{ID: IDFromInt(int64(a.UserID)), Username: a.Username, AccessGroupID: groupIDOrNil(a.AccessGroupID),
				Pinned: a.Pinned, Groups: adminProviderGroups(a.Groups), ExpectedAccessGroupID: groupIDOrNil(a.ExpectedGroup), Reason: a.Reason}
			if a.GroupsSeenAt != nil {
				item.GroupsSeenAt = NullableInstant{Valid: true, Time: NewInstant(*a.GroupsSeenAt)}
			}
			items = append(items, item)
		}
		next := ""
		if more && len(accounts) > 0 {
			if next, err = cursors.Encode(scope, adminUserPosition{ID: accounts[len(accounts)-1].UserID}); err != nil {
				return nil, NewProblem(TypeInternalError, "Unable to encode cursor.")
			}
		}
		return &AdminGroupMappingAccountsOutput{Body: Paginated(items, next)}, nil
	})
	adopt := op(http.MethodPost, "/adopt", "adoptAdminPluginGroupMappingAccounts", "Hand the access group of the listed linked user accounts to the provider's rules (unpin them). The rules apply at once to accounts whose groups the provider reported and at the next scheduled re-check to the rest, except an account that can also sign in with a password and whose provider can't re-check accounts, which gets its group at its next sign-in through the provider. Repeating the call for accounts already unpinned applies the rules again.", false)
	Register(reg, adopt, func(ctx context.Context, in *AdminGroupMappingAdoptInput) (*AdminGroupMappingAdoptOutput, error) {
		s, p := svc()
		if p != nil {
			return nil, p
		}
		id, p := adminPluginInstallationID(in.ID)
		if p != nil {
			return nil, p
		}
		users := make([]int, 0, len(in.Body.UserIDs))
		for i, raw := range in.Body.UserIDs {
			n, p := raw.positive(locationBody + ".user_ids[" + strconv.Itoa(i) + "]")
			if p != nil {
				return nil, p
			}
			users = append(users, n)
		}
		adopted, err := s.AdoptGroupMappingAccounts(ctx, id, users)
		if err != nil {
			return nil, groupMappingProblem(err)
		}
		out := &AdminGroupMappingAdoptOutput{}
		out.Body.Adopted = adopted
		return out, nil
	})
}

func registerAdminUserAccessGroupManagement(reg *Registry) {
	svc := reg.groupMappings
	accountOp := func(method, id, summary string) Operation {
		o := adminAccountOperation(method, "/{id}/access-group-management", id, false)
		o.Summary = summary
		return o
	}
	Register(reg, accountOp(http.MethodGet, "getAdminUserAccessGroupManagement", "Read who owns an account's access group: an administrator (pinned) or a linked sign-in provider's group rules."), func(ctx context.Context, in *AdminAccountGroupManagementInput) (*AdminAccountGroupManagementOutput, error) {
		s, p := svc()
		if p != nil {
			return nil, p
		}
		id, p := adminAccountID(in.ID)
		if p != nil {
			return nil, p
		}
		m, err := s.AccountGroupManagement(ctx, id)
		if err != nil {
			return nil, groupMappingProblem(err)
		}
		return &AdminAccountGroupManagementOutput{Body: adminAccountGroupManagementOf(m)}, nil
	})
	Register(reg, accountOp(http.MethodPut, "updateAdminUserAccessGroupManagement", "Pin an account's access group, or hand it to its linked sign-in provider's group rules."), func(ctx context.Context, in *AdminAccountGroupManagementUpdateInput) (*AdminAccountGroupManagementOutput, error) {
		s, p := svc()
		if p != nil {
			return nil, p
		}
		id, p := adminAccountID(in.ID)
		if p != nil {
			return nil, p
		}
		m, err := s.SetAccessGroupPinned(ctx, id, in.Body.Pinned)
		if err != nil {
			return nil, groupMappingProblem(err)
		}
		return &AdminAccountGroupManagementOutput{Body: adminAccountGroupManagementOf(m)}, nil
	})
}
