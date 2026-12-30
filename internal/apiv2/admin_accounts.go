package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
)

type AdminAccountService interface {
	AdminAccountCapabilities() (bool, bool)
	GetAdminAccount(context.Context, int) (handlers.AdminAccountView, error)
	CreateAdminAccount(context.Context, auth.CreateAccountInput) (int, error)
	UpdateAdminAccount(context.Context, int, int64, int64, models.UpdateUserInput) (int64, error)
	DeleteAdminAccount(context.Context, int, int64, int64) error
	ImpersonateAdminAccount(context.Context, int, string, string) (handlers.TokenPairView, error)
	TransferAdminOwnership(context.Context, int) error
	ListAdminAccountProfiles(context.Context, int) ([]handlers.AdminProfileView, error)
}
type AdminAccountInput struct {
	ID          ID     `path:"id"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}
type AdminAccountOutput struct {
	Status int
	ETag   string `header:"ETag"`
	Body   AdminUser
}
type AdminAccountSaved struct {
	ETag string `header:"ETag"`
}
type AdminAccountCreated struct {
	Location string `header:"Location"`
	Body     struct {
		ID ID `json:"id"`
	}
}
type AdminAccountCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AdminAccountCapabilitiesOutputBody
}

type AdminAccountCapabilitiesOutputBody struct {
	Capability
	Available                  bool `json:"available"`
	GuardedConfiguration       bool `json:"guarded_configuration"`
	DefaultProfile             bool `json:"default_profile"`
	ExactIdentityFilter        bool `json:"exact_identity_filter"`
	AccessGroups               bool `json:"access_groups"`
	ProfileLimits              bool `json:"profile_limits" doc:"Whether access groups and account policy overrides take max_profiles, the household profile limit; null on an account inherits its group's limit"`
	PasswordResetLink          bool `json:"password_reset_link" doc:"Whether createAdminUserPasswordReset can return a link to share; needs the server's public URL"`
	PasswordResetEmail         bool `json:"password_reset_email" doc:"Whether createAdminUserPasswordReset can email the link; needs the public URL and a configured mail server"`
	OwnershipTransfer          bool `json:"ownership_transfer" doc:"Whether transferAdminUserOwnership can make another enabled admin the server Owner"`
	AccountDevices             bool `json:"account_devices" doc:"Whether listAdminUserDevices can list an account's registered devices"`
	LoginSessions              bool `json:"login_sessions" doc:"Whether administrators can inspect and revoke a user's login sessions; separate from playback sessions and device registrations"`
	WatchSummary               bool `json:"watch_summary" doc:"Whether getAdminUserWatchSummary can total an account's finalized plays"`
	AccountDownloads           bool `json:"account_downloads" doc:"Whether listAdminUserDownloads, getAdminUserDownloadSummary and listAdminUserDownloadSubscriptions are available"`
	RequestUsage               bool `json:"request_usage" doc:"Whether getAdminRequestUserUsage can report an account's request quota use"`
	PolicyDefaults             bool `json:"policy_defaults" doc:"Whether getAdminUserPolicyDefaults reports the policy an admin or a regular account with no access group uses for fields it does not override"`
	ProfileAvatars             bool `json:"profile_avatars" doc:"Whether listAdminUserProfiles returns each profile's avatar, avatar_url and avatar_source as listProfiles does"`
	ProfileSections            bool `json:"profile_sections" doc:"Whether listAdminUserProfileSectionOverrides, getAdminUserProfileSectionSettings, replaceAdminUserProfileSectionOverrides and resetAdminUserProfileSectionOverrides can read and change one profile's page layout"`
	ProfileManagement          bool `json:"profile_management" doc:"Whether getAdminUserProfile, createAdminUserProfile, updateAdminUserProfile and deleteAdminUserProfile can read and change an account's profiles, including setting or removing a local profile's PIN, and whether listAdminUserProfiles reports has_pin, is_primary and is_child"`
	ProfileCollections         bool `json:"profile_collections" doc:"Whether the operations under /admin/users/{id}/profiles/{profile_id}/collections (listAdminUserProfileCollections and the rest) can read and change one profile's personal collections, their items, posters, imports and sort preferences, and list the server collections that profile can see"`
	ProfileCatalog             bool `json:"profile_catalog" doc:"Whether listAdminUserProfileCatalogItems, queryAdminUserProfileCatalogItems, getAdminUserProfileCatalogFilters and getAdminUserProfileCatalogItem can search and read the catalog as one profile of an account sees it, with that profile's access and watch state. False without a pagination signing secret, which the catalog pages need; the filters and item reads work without one"`
	ProfileLibraries           bool `json:"profile_libraries" doc:"Whether listAdminUserProfileLibraries lists the libraries one profile of an account sees, resolved by the server, with include_hidden and hidden_by_profile"`
	SettingsEffective          bool `json:"settings_effective" doc:"Whether listAdminUserEffectiveSettings and resolveAdminUserEffectiveSettings resolve an account's or profile's effective settings, with server policy constraints"`
	SettingsBatch              bool `json:"settings_batch" doc:"Whether updateAdminUserSettingValues stores and clears up to 200 setting values in one all-or-nothing request"`
	SettingsFilters            bool `json:"settings_filters" doc:"Whether listAdminUserSettingValues takes the scope, profile_id and keys filters"`
	NavigationShortcuts        bool `json:"navigation_shortcuts" doc:"Whether updateAdminUserProfileNavigationShortcut adds or removes one navigation shortcut of a profile"`
	PluginSettings             bool `json:"plugin_settings" doc:"Whether listAdminUserPluginSettings, getAdminUserPluginSettings and updateAdminUserPluginSettings read and replace an account's plugin settings; secret values are withheld"`
	ProfileSectionPreview      bool `json:"profile_section_preview" doc:"Whether previewAdminUserProfileSection previews a section definition as one profile of an account would see it"`
	ProfileSectionBaseline     bool `json:"profile_section_baseline" doc:"Whether getAdminUserProfileSectionBaseline answers one profile's pre-override section baseline, with tokens bound to that profile; false when layout baseline signing is not configured"`
	ProfileSectionVisibility   bool `json:"profile_section_visibility" doc:"Whether getAdminUserProfileSectionSettings rows carry visible_to_profile"`
	ProfileSectionValidation   bool `json:"profile_section_validation" doc:"Whether replaceAdminUserProfileSectionOverrides refuses a row naming a collection the profile cannot see with 422 at that reference"`
	ProfileAvatarWrites        bool `json:"profile_avatar_writes" doc:"Whether uploadAdminUserProfileAvatar and deleteAdminUserProfileAvatar upload and remove a profile's avatar"`
	TitleAllowances            bool `json:"title_allowances" doc:"Whether the /admin/users/{id}/profiles/{profile_id}/allowed-titles and allowed-collections operations and listAdminUserTitleAllowanceProfiles read and change the titles and personal collections a profile is allowed above its limits. False on a server whose user store cannot keep allowances, where those operations answer 503"`
	ServerCollectionAllowances bool `json:"server_collection_allowances" doc:"Whether the /admin/users/{id}/profiles/{profile_id}/allowed-server-collections operations read and change the server collections a profile is allowed live above its limits. False on a server whose user store cannot keep allowances, where those operations answer 503"`
	HomeDismissals             bool `json:"home_dismissals" doc:"Whether listAdminUserProfileHomeDismissals, dismissAdminUserProfileHomeItem and undismissAdminUserProfileHomeItem list, dismiss and restore a profile's Continue Watching and Next Up cards"`
	SignInLinks                bool `json:"sign_in_links" doc:"Whether createAdminUserSignInLink can make sign-in links: the server's public URL is set. For one account, read its local_password_allowed, which says whether the account passes the local-password rule a link needs; this member says whether the server has what every link needs besides"`
	SignInLinkEmail            bool `json:"sign_in_link_email" doc:"Whether createAdminUserSignInLink can also email the link: sign_in_links, and a mail server is configured"`
	AppKeys                    bool `json:"app_keys" doc:"Whether listAdminUserAppKeys, revokeAdminUserDeviceKey, revokeAdminUserPersonKey and denyAdminUserPendingKey are served. Read the app key capability (getAppKeyCapability) for whether keys sign in now"`
	ProfileSetEdits            bool `json:"profile_set_edits" doc:"Whether listAdminUserProfileSetEdits, clearAdminUserProfileOverride, clearAdminUserHiddenProfile and dismissAdminUserSettledProfileEdit can show and clear the edits made on this server to profiles from an account's app"`
}

type AdminAccountPolicyInput struct {
	LibraryIDs                 []ID    `json:"library_ids,omitempty" nullable:"true"`
	MaxPlaybackQuality         *string `json:"max_playback_quality,omitempty" nullable:"true"`
	MaxStreams                 *int    `json:"max_streams,omitempty" nullable:"true" minimum:"0"`
	ReservedLiveStreams        *int    `json:"reserved_live_streams,omitempty" minimum:"0" maximum:"2147483647"`
	ConditionalLiveStreams     *int    `json:"conditional_live_streams,omitempty" nullable:"true" minimum:"-1" maximum:"2147483647"`
	LiveStreamPriority         *int    `json:"live_stream_priority,omitempty" minimum:"0" maximum:"100"`
	MaxTranscodes              *int    `json:"max_transcodes,omitempty" nullable:"true" minimum:"0"`
	MaxRemoteStreamBitrateKbps *int    `json:"max_remote_stream_bitrate_kbps,omitempty" nullable:"true" minimum:"0"`
	MaxLocalStreamBitrateKbps  *int    `json:"max_local_stream_bitrate_kbps,omitempty" nullable:"true" minimum:"0"`
	MaxProfiles                *int    `json:"max_profiles,omitempty" nullable:"true" minimum:"1" doc:"Household profile limit override; null inherits the access group's limit"`
	TranscodeAllowed           *bool   `json:"transcode_allowed,omitempty" nullable:"true"`
	AudioTranscodeAllowed      *bool   `json:"audio_transcode_allowed,omitempty" nullable:"true"`
	DownloadAllowed            *bool   `json:"download_allowed,omitempty" nullable:"true"`
	DownloadTranscodeAllowed   *bool   `json:"download_transcode_allowed,omitempty" nullable:"true"`
	RequestsAllowed            *bool   `json:"requests_allowed,omitempty" nullable:"true"`
	AccessGroupID              *ID     `json:"access_group_id,omitempty" nullable:"true"`
}
type AdminAccountCreateBody struct {
	AdminAccountPolicyInput
	Username              string       `json:"username" minLength:"1" maxLength:"255"`
	Email                 string       `json:"email" minLength:"1" maxLength:"320"`
	Password              string       `json:"password" minLength:"8" maxLength:"72"`
	RequirePasswordChange bool         `json:"require_password_change,omitempty" doc:"Make password temporary: the account must choose a new one at its first sign-in before it can do anything else"`
	Role                  string       `json:"role" enum:"admin,user"`
	Permissions           []Permission `json:"permissions,omitempty"`
	CreateDefaultProfile  bool         `json:"create_default_profile"`
	DefaultProfileName    string       `json:"default_profile_name,omitempty" maxLength:"100"`
}
type AdminAccountUpdateBody struct {
	AdminAccountPolicyInput
	Username              *string      `json:"username,omitempty" minLength:"1" maxLength:"255"`
	Email                 *string      `json:"email,omitempty" minLength:"1" maxLength:"320"`
	Password              *string      `json:"password,omitempty" minLength:"8" maxLength:"72" doc:"New local password. Setting one also turns the account's local password sign-in back on (password_login), for example to recover an account whose external sign-in provider is gone. Only the server Owner may set its own account's password while password_login is false for it (403 permission_denied otherwise)"`
	RequirePasswordChange *bool        `json:"require_password_change,omitempty" doc:"Only with password: make it temporary, so the account must choose a new one at its next sign-in before it can do anything else. A password sent without it is not temporary"`
	Role                  *string      `json:"role,omitempty" enum:"admin,user"`
	Permissions           []Permission `json:"permissions,omitempty"`
	Enabled               *bool        `json:"enabled,omitempty"`
	BreakGlass            *bool        `json:"break_glass,omitempty" doc:"Make the admin account a break-glass account, which keeps local password sign-in while the server turns it off, or clear it. Clearing it also turns off local password sign-in for an account with a usable OIDC or LDAP link unless the account must replace a temporary password or the same update sets a password. Only admins may hold it, and only the server Owner may set or clear it (403 permission_denied otherwise); clearing the last usable one while local password sign-in is off is 409 break_glass_required; setting it, while local password sign-in is off, on an account whose Silo app keys would then be its only way in (no usable password, no usable sign-in provider account) is 409 last_sign_in_method"`
}
type AdminAccountCreateInput struct {
	Body    AdminAccountCreateBody
	RawBody []byte
}
type AdminAccountUpdateInput struct {
	ID          ID     `path:"id"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminAccountUpdateBody
	RawBody     []byte
}
type AdminAccountTransferInput struct {
	ID ID `path:"id"`
}
type AdminAccountImpersonateInput struct {
	ID        ID     `path:"id"`
	UserAgent string `header:"User-Agent"`
}
type AdminAccountProfile struct {
	ID     ID      `json:"id"`
	SyncID *string `json:"sync_id" nullable:"true" format:"uuid" doc:"The profile's shared ID: a lower-case UUID that is the same for this profile on every server its person uses; null when the profile has none"`
	Name   string  `json:"name"`
	ProfileAvatar
	HasPIN     bool            `json:"has_pin" doc:"Whether the profile is locked with a PIN"`
	IsPrimary  bool            `json:"is_primary" doc:"The household parent (not the server admin role)"`
	IsChild    bool            `json:"is_child"`
	LastSeenAt NullableInstant `json:"last_seen_at" doc:"Latest time any device reported this profile; null when no device has"`
}
type AdminAccountProfilesOutput struct {
	Body Collection[AdminAccountProfile]
}

var adminAccountNullable = map[string]bool{groupLibraryIDsField: true, "max_playback_quality": true, "max_streams": true, "conditional_live_streams": true, "max_transcodes": true, "max_remote_stream_bitrate_kbps": true, "max_local_stream_bitrate_kbps": true, "max_profiles": true, "transcode_allowed": true, "audio_transcode_allowed": true, "download_allowed": true, "download_transcode_allowed": true, "requests_allowed": true, "access_group_id": true}

func adminAccountID(id ID) (int, *Problem) {
	n, err := strconv.Atoi(string(id))
	if err != nil || n <= 0 || strconv.Itoa(n) != string(id) {
		return 0, NewProblem(TypeValidationFailed, "Expected a positive account identifier.")
	}
	return n, nil
}
func adminAccountTag(ctx context.Context, id int, revision, groupRevision int64) EntityTag {
	return collectionEditorTag(ctx, "admin-account/group/"+strconv.FormatInt(groupRevision, 10), strconv.Itoa(id), revision)
}
func adminAccountError(err error) *Problem {
	// A password the policy refused is a validation problem at the password
	// member, as on every other path that sets a password.
	if p, ok := passwordRuleProblem(err, "password"); ok {
		return p
	}
	switch {
	case errors.Is(err, auth.ErrNotFound):
		return NewProblem(TypeNotFound, "Account not found.")
	case errors.Is(err, auth.ErrTransactionalProfileUnavailable):
		return NewProblem(TypeCapabilityUnsupported, "The selected profile store cannot provision atomically.")
	case errors.Is(err, auth.ErrDuplicate):
		return NewProblem(TypeConflict, "Username or email already exists.")
	case errors.Is(err, auth.ErrAdminUserRevision):
		return NewProblem(TypePreconditionFailed, "The account changed. Reload before saving.")
	case errors.Is(err, auth.ErrSessionRevoked):
		return NewProblem(TypeAuthenticationRequired, "Login session is no longer valid.")
	case errors.Is(err, auth.ErrAlreadyImpersonating):
		return NewProblem(TypeConflict, "Already impersonating an account.")
	case errors.Is(err, auth.ErrImpersonationNotAllowed):
		return NewProblem(TypePermissionDenied, "Impersonation is not allowed.")
	}
	return serviceProblem(err)
}
func adminAccountOperation(method, path, id string, guard bool) Operation {
	op := Operation{Operation: humaOp(method, Prefix+"/admin/users"+path, id, "admin-users", "Manage login accounts and their household configuration."), Class: ClassActingAdmin, DemoRestricted: isMutatingMethod(method), ServiceBacked: true, Guarded: guard}
	if method != http.MethodGet {
		op.RetrySafety = RetrySafetyNonRetryable
	}
	return op
}
func (reg *Registry) adminAccounts() (AdminAccountService, *Problem) {
	if reg.deps.AdminAccounts == nil {
		return nil, unavailable("account administration")
	}
	return reg.deps.AdminAccounts, nil
}
func (reg *Registry) adminAccountGuard(ctx context.Context, in AdminAccountInput) (int, int64, int64, *Problem) {
	svc, p := reg.adminAccounts()
	if p != nil {
		return 0, 0, 0, p
	}
	id, p := adminAccountID(in.ID)
	if p != nil {
		return 0, 0, 0, p
	}
	snapshot, err := svc.GetAdminAccount(ctx, id)
	if err != nil {
		return 0, 0, 0, adminAccountError(err)
	}
	if p = EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, adminAccountTag(ctx, id, snapshot.Revision, snapshot.GroupRevision)); p != nil {
		return 0, 0, 0, p
	}
	revision := snapshot.Revision
	if strings.TrimSpace(in.IfMatch) == "*" {
		revision = -1
	}
	return id, revision, snapshot.GroupRevision, nil
}
func (b AdminAccountPolicyInput) model(raw []byte) (models.UpdateUserInput, *Problem) {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	var libraries *[]int
	if b.LibraryIDs != nil {
		values := make([]int, 0, len(b.LibraryIDs))
		for _, id := range b.LibraryIDs {
			n, p := adminAccountID(id)
			if p != nil {
				return models.UpdateUserInput{}, p
			}
			values = append(values, n)
		}
		libraries = &values
	}
	var group *int64
	if b.AccessGroupID != nil {
		n, p := adminAccountID(*b.AccessGroupID)
		if p != nil {
			return models.UpdateUserInput{}, p
		}
		group = new(int64(n))
	}
	present := func(k string) bool { _, ok := m[k]; return ok }
	return models.UpdateUserInput{
		LibraryIDs:                 models.Optional[[]int]{Set: present(groupLibraryIDsField), Value: libraries},
		MaxPlaybackQuality:         models.Optional[string]{Set: present("max_playback_quality"), Value: b.MaxPlaybackQuality},
		MaxStreams:                 models.Optional[int]{Set: present("max_streams"), Value: b.MaxStreams},
		ReservedLiveStreams:        b.ReservedLiveStreams,
		ConditionalLiveStreams:     models.Optional[int]{Set: present("conditional_live_streams"), Value: b.ConditionalLiveStreams},
		LiveStreamPriority:         b.LiveStreamPriority,
		MaxTranscodes:              models.Optional[int]{Set: present("max_transcodes"), Value: b.MaxTranscodes},
		MaxRemoteStreamBitrateKbps: models.Optional[int]{Set: present("max_remote_stream_bitrate_kbps"), Value: b.MaxRemoteStreamBitrateKbps},
		MaxLocalStreamBitrateKbps:  models.Optional[int]{Set: present("max_local_stream_bitrate_kbps"), Value: b.MaxLocalStreamBitrateKbps},
		MaxProfiles:                models.Optional[int]{Set: present("max_profiles"), Value: b.MaxProfiles},
		TranscodeAllowed:           models.Optional[bool]{Set: present("transcode_allowed"), Value: b.TranscodeAllowed},
		AudioTranscodeAllowed:      models.Optional[bool]{Set: present("audio_transcode_allowed"), Value: b.AudioTranscodeAllowed},
		DownloadAllowed:            models.Optional[bool]{Set: present("download_allowed"), Value: b.DownloadAllowed},
		DownloadTranscodeAllowed:   models.Optional[bool]{Set: present("download_transcode_allowed"), Value: b.DownloadTranscodeAllowed},
		RequestsAllowed:            models.Optional[bool]{Set: present("requests_allowed"), Value: b.RequestsAllowed},
		AccessGroupID:              models.Optional[int64]{Set: present("access_group_id"), Value: group},
	}, nil
}
func registerAdminAccounts(reg *Registry) {
	Register(reg, adminAccountOperation(http.MethodGet, "/capabilities", "getAdminAccountCapabilities", false), func(ctx context.Context, _ *CapabilityInput) (*AdminAccountCapabilitiesOutput, error) {
		out := new(AdminAccountCapabilitiesOutput)
		if svc := reg.deps.AdminAccounts; svc != nil {
			out.Body.Available, out.Body.DefaultProfile = svc.AdminAccountCapabilities()
			out.Body.GuardedConfiguration = out.Body.Available
			out.Body.OwnershipTransfer = out.Body.Available
		}
		out.Body.AccessGroups = reg.deps.AdminAccessGroups != nil
		out.Body.ProfileLimits = out.Body.AccessGroups
		out.Body.ExactIdentityFilter = reg.deps.AdminUsers != nil
		out.Body.AccountDevices = reg.deps.AdminAccountDevices != nil
		out.Body.LoginSessions = reg.deps.AdminLoginSessions != nil && reg.deps.AdminLoginSessions.AdminLoginSessionsAvailable()
		out.Body.AppKeys = reg.deps.AdminAppKeys != nil
		out.Body.WatchSummary = reg.deps.AdminWatchSummary != nil
		out.Body.AccountDownloads = reg.deps.AdminAccountDownloads != nil
		out.Body.RequestUsage = reg.deps.AdminRequestUsage != nil
		out.Body.PolicyDefaults = true
		out.Body.ProfileAvatars = reg.deps.AdminAccounts != nil
		out.Body.ProfileSections = reg.deps.AdminAccounts != nil && reg.deps.ViewerAccess != nil && reg.deps.AdminProfileSections != nil
		out.Body.ProfileManagement = reg.deps.AdminAccounts != nil && reg.deps.Profiles != nil
		out.Body.ProfileSetEdits = reg.deps.AdminAccounts != nil && reg.deps.ProfileSetEdits != nil &&
			reg.deps.ProfileSet != nil && reg.deps.ProfileSet.ProfileSetSupported()
		if links := reg.deps.SignInLinks; links != nil {
			caps, err := links.SignInLinkCapabilities(ctx)
			if err != nil {
				return nil, serviceProblem(err)
			}
			out.Body.SignInLinks, out.Body.SignInLinkEmail = caps.Links, caps.Email
		}
		reg.adminProfileCapabilities(&out.Body)
		if resets := reg.deps.PasswordResets; resets != nil {
			caps := resets.PasswordResetCapabilities(ctx)
			out.Body.PasswordResetLink, out.Body.PasswordResetEmail = caps.Link, caps.Email
		}
		return out, nil
	})
	get := adminAccountOperation(http.MethodGet, "/{id}", "getAdminUser", false)
	get.Conditional = true
	Register(reg, get, func(ctx context.Context, in *AdminAccountInput) (*AdminAccountOutput, error) {
		svc, p := reg.adminAccounts()
		if p != nil {
			return nil, p
		}
		id, p := adminAccountID(in.ID)
		if p != nil {
			return nil, p
		}
		snapshot, err := svc.GetAdminAccount(ctx, id)
		if err != nil {
			return nil, adminAccountError(err)
		}
		tag := adminAccountTag(ctx, id, snapshot.Revision, snapshot.GroupRevision)
		out := &AdminAccountOutput{ETag: tag.String(), Body: adminUserFromView(snapshot.User)}
		if matched, p := EvaluateReadPreconditions(in.IfMatch, in.IfNoneMatch, tag); p != nil {
			return nil, p
		} else if matched {
			return NotModified(out, tag), nil
		}
		return out, nil
	})
	create := adminAccountOperation(http.MethodPost, "", "createAdminUser", false)
	create.DefaultStatus = 201
	create.Description = "Creates an account. An administrator with two-step sign-in needs a recent second step (403 recent_second_factor_required, see verifySecondFactor) to create an administrator; any other account needs none. An API key of such an administrator cannot do it (403 permission_denied)."
	// A taken username or email, or an access group on a server without
	// access groups, is 409; a default profile the user store cannot create
	// in the same transaction is 501 capability_unsupported.
	create.Errors = append(create.Errors, http.StatusConflict, http.StatusNotImplemented)
	Register(reg, create, reg.createAdminAccount)
	update := adminAccountOperation(http.MethodPut, "/{id}", "updateAdminUser", true)
	update.DefaultStatus = 204
	update.Description = "An administrator with two-step sign-in needs a recent second step (403 recent_second_factor_required, see verifySecondFactor) to make an account an administrator, to set a password, to change the break-glass flag, or to change another account's email address, which receives its password reset links. One request that carries any of them is refused whole."
	// A taken username or email is 409 conflict; demoting, disabling or
	// clearing the last usable break-glass admin while local password
	// sign-in is off is 409 break_glass_required.
	update.Errors = append(update.Errors, http.StatusConflict)
	Register(reg, update, reg.updateAdminAccount)
	del := adminAccountOperation(http.MethodDelete, "/{id}", "deleteAdminUser", true)
	del.DefaultStatus = 204
	del.Description = "Deleting the last usable break-glass admin while local password sign-in is off (auth.local_password_login) is 409 break_glass_required. On a server with an avatar store, the delete first takes the account's avatar lock: while an avatar write on the account holds it for 30 seconds, the account is not deleted and the answer is 503 dependency_unavailable with Retry-After: 30; repeat it then. Deleting the account also removes its uploaded avatar files, on a best-effort basis."
	del.Errors = append(del.Errors, http.StatusConflict)
	Register(reg, del, func(ctx context.Context, in *AdminAccountInput) (*struct{}, error) {
		id, rev, groupRev, p := reg.adminAccountGuard(ctx, *in)
		if p != nil {
			return nil, p
		}
		if err := reg.deps.AdminAccounts.DeleteAdminAccount(ctx, id, rev, groupRev); err != nil {
			return nil, adminAccountError(err)
		}
		return &struct{}{}, nil
	})
	// Impersonating while already impersonating, or on a server without
	// impersonation configured, is 409.
	impersonate := adminAccountOperation(http.MethodPost, "/{id}/impersonate", "impersonateAdminUser", false)
	impersonate.Errors = append(impersonate.Errors, http.StatusConflict)
	Register(reg, impersonate, func(ctx context.Context, in *AdminAccountImpersonateInput) (*TokenPairOutput, error) {
		svc, p := reg.adminAccounts()
		if p != nil {
			return nil, p
		}
		id, p := adminAccountID(in.ID)
		if p != nil {
			return nil, p
		}
		view, err := svc.ImpersonateAdminAccount(ctx, id, in.UserAgent, clientip.FromContext(ctx))
		if err != nil {
			return nil, adminAccountError(err)
		}
		return &TokenPairOutput{Body: tokenPairFromView(view)}, nil
	})
	// Only the Owner, from a signed-in session, may make another enabled
	// admin the Owner; the caller stays an admin.
	transfer := adminAccountOperation(http.MethodPost, "/{id}/transfer-ownership", "transferAdminUserOwnership", false)
	transfer.Summary = "Transfer server ownership to another enabled admin account."
	transfer.Description = "Only the server Owner may call this, from a signed-in session: an API key or an impersonation session is refused with 403, like any caller that is not the Owner. The previous Owner stays an admin."
	transfer.DefaultStatus = 204
	// A target that is not another enabled admin is 422.
	transfer.Errors = append(transfer.Errors, http.StatusUnprocessableEntity)
	Register(reg, transfer, func(ctx context.Context, in *AdminAccountTransferInput) (*struct{}, error) {
		svc, p := reg.adminAccounts()
		if p != nil {
			return nil, p
		}
		id, p := adminAccountID(in.ID)
		if p != nil {
			return nil, p
		}
		if err := svc.TransferAdminOwnership(ctx, id); err != nil {
			return nil, adminAccountError(err)
		}
		return &struct{}{}, nil
	})
	Register(reg, adminAccountOperation(http.MethodGet, "/{id}/profiles", "listAdminUserProfiles", false), func(ctx context.Context, in *AdminAccountInput) (*AdminAccountProfilesOutput, error) {
		svc, p := reg.adminAccounts()
		if p != nil {
			return nil, p
		}
		id, p := adminAccountID(in.ID)
		if p != nil {
			return nil, p
		}
		rows, err := svc.ListAdminAccountProfiles(ctx, id)
		if err != nil {
			return nil, adminAccountError(err)
		}
		items := make([]AdminAccountProfile, 0, len(rows))
		for _, row := range rows {
			items = append(items, AdminAccountProfile{ID: ID(row.ID), SyncID: syncIDOf(row.SyncID), Name: row.Name, ProfileAvatar: profileAvatarOf(row.Avatar, row.AvatarURL, row.AvatarSource), HasPIN: row.HasPIN, IsPrimary: row.IsPrimary, IsChild: row.IsChild, LastSeenAt: nullableInstantOf(row.LastSeenAt)})
		}
		return &AdminAccountProfilesOutput{Body: Paginated(items, "")}, nil
	})
}
func (reg *Registry) createAdminAccount(ctx context.Context, in *AdminAccountCreateInput) (*AdminAccountCreated, error) {
	svc, p := reg.adminAccounts()
	if p != nil {
		return nil, p
	}
	if p = rejectNonNullableNulls(in.RawBody, adminAccountNullable); p != nil {
		return nil, p
	}
	policy, p := in.Body.model(in.RawBody)
	if p != nil {
		return nil, p
	}
	if p = reg.rejectUnknownLibraries(ctx, policy.LibraryIDs.Value, locationLibraryIDs); p != nil {
		return nil, p
	}
	b := in.Body
	if p := invalidEmailProblem(b.Email); p != nil {
		return nil, p
	}
	var libraries []int
	if policy.LibraryIDs.Value != nil {
		libraries = *policy.LibraryIDs.Value
	}
	permissions := make([]string, 0, len(b.Permissions))
	for _, v := range b.Permissions {
		permissions = append(permissions, string(v))
	}
	if b.Permissions == nil {
		permissions = nil
	}
	id, err := svc.CreateAdminAccount(ctx, auth.CreateAccountInput{User: models.CreateUserInput{Username: b.Username, Email: b.Email, Password: b.Password, PasswordChangeRequired: b.RequirePasswordChange, Role: b.Role, Permissions: permissions, MaxProfiles: b.MaxProfiles, LibraryIDs: libraries, AccessGroupID: policy.AccessGroupID.Value, MaxPlaybackQuality: b.MaxPlaybackQuality, MaxStreams: b.MaxStreams, ReservedLiveStreams: b.ReservedLiveStreams, ConditionalLiveStreams: b.ConditionalLiveStreams, LiveStreamPriority: b.LiveStreamPriority, MaxTranscodes: b.MaxTranscodes, MaxRemoteStreamBitrateKbps: b.MaxRemoteStreamBitrateKbps, MaxLocalStreamBitrateKbps: b.MaxLocalStreamBitrateKbps, TranscodeAllowed: b.TranscodeAllowed, AudioTranscodeAllowed: b.AudioTranscodeAllowed, DownloadAllowed: b.DownloadAllowed, DownloadTranscodeAllowed: b.DownloadTranscodeAllowed, RequestsAllowed: b.RequestsAllowed}, DefaultProfile: auth.DefaultProfileOptions{Enabled: b.CreateDefaultProfile, Name: b.DefaultProfileName}})
	if err != nil {
		return nil, adminAccountError(err)
	}
	out := &AdminAccountCreated{Location: Prefix + "/admin/users/" + strconv.Itoa(id)}
	out.Body.ID = ID(strconv.Itoa(id))
	return out, nil
}
func (reg *Registry) updateAdminAccount(ctx context.Context, in *AdminAccountUpdateInput) (*AdminAccountSaved, error) {
	id, revision, groupRevision, p := reg.adminAccountGuard(ctx, AdminAccountInput{ID: in.ID, IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch})
	if p != nil {
		return nil, p
	}
	if p = rejectNonNullableNulls(in.RawBody, adminAccountNullable); p != nil {
		return nil, p
	}
	input, p := in.Body.model(in.RawBody)
	if p != nil {
		return nil, p
	}
	if p = reg.rejectUnknownLibraries(ctx, input.LibraryIDs.Value, locationLibraryIDs); p != nil {
		return nil, p
	}
	b := in.Body
	if b.Email != nil {
		if p := invalidEmailProblem(*b.Email); p != nil {
			return nil, p
		}
	}
	if b.RequirePasswordChange != nil && b.Password == nil {
		return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody + ".require_password_change", Code: codeInvalid, Detail: "Only a new password can be made temporary; send password with it."})
	}
	input.Username = b.Username
	input.Email = b.Email
	input.Password = b.Password
	input.PasswordChangeRequired = b.RequirePasswordChange != nil && *b.RequirePasswordChange
	input.Role = b.Role
	input.Enabled = b.Enabled
	input.BreakGlass = b.BreakGlass
	var members map[string]json.RawMessage
	_ = json.Unmarshal(in.RawBody, &members)
	if _, ok := members["permissions"]; ok {
		values := make([]string, 0, len(b.Permissions))
		for _, v := range b.Permissions {
			values = append(values, string(v))
		}
		input.Permissions = &values
	}
	_, err := reg.deps.AdminAccounts.UpdateAdminAccount(ctx, id, revision, groupRevision, input)
	if err != nil {
		return nil, adminAccountError(err)
	}
	return &AdminAccountSaved{}, nil
}

type AdminUserAPIKeysInput struct {
	ID ID `path:"id"`
	LimitParam
	Cursor string `query:"cursor"`
}

func registerAdminUserAPIKeys(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, adminAccountOperation(http.MethodGet, "/{id}/api-keys", "listAdminUserAPIKeys", false), func(ctx context.Context, in *AdminUserAPIKeysInput) (*AdminAPIKeyCollectionOutput, error) {
		svc, p := reg.adminAccounts()
		if p != nil {
			return nil, p
		}
		id, p := adminAccountID(in.ID)
		if p != nil {
			return nil, p
		}
		if _, err := svc.GetAdminAccount(ctx, id); err != nil {
			return nil, adminAccountError(err)
		}
		keys, ok := reg.deps.AdminAPIKeys.(interface {
			ListAdminUserAPIKeysPage(context.Context, int, *auth.APIKeyPageKey, int) ([]handlers.AdminAPIKeyListItem, bool, error)
		})
		if !ok {
			return nil, unavailable("account API keys")
		}
		scope := adminPolicyListScope(ctx, "listAdminUserAPIKeys", strconv.Itoa(id)+"/"+strconv.Itoa(in.Limit), "-created_at,-id", "id")
		var after *auth.APIKeyPageKey
		if in.Cursor != "" {
			after = new(auth.APIKeyPageKey)
			if p := cursors.Decode(scope, in.Cursor, after); p != nil {
				return nil, p
			}
		}
		rows, more, err := keys.ListAdminUserAPIKeysPage(ctx, id, after, in.Limit)
		if err != nil {
			return nil, adminAPIKeyProblem(ctx, err)
		}
		items := make([]AdminAPIKeyListItem, 0, len(rows))
		for _, row := range rows {
			item := AdminAPIKeyListItem{AdminAPIKey: adminAPIKeyOf(&row.APIKeyConfiguration), Username: row.Username}
			if row.LastUsedAt != nil {
				item.LastUsedAt = new(NewInstant(*row.LastUsedAt))
			}
			items = append(items, item)
		}
		next := ""
		if more && len(rows) > 0 {
			last := rows[len(rows)-1]
			next, err = cursors.Encode(scope, auth.APIKeyPageKey{ID: last.ID, CreatedAt: last.CreatedAt})
			if err != nil {
				return nil, serviceProblem(err)
			}
		}
		return &AdminAPIKeyCollectionOutput{Body: Paginated(items, next)}, nil
	})
}

func (c AdminAccountCapabilitiesOutputBody) capabilityState() string {
	return configuredCapabilityState(c.Available)
}
