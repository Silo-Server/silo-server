package apiv2

import (
	"context"
	"errors"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/policy"
)

// The operations under /admin/users/{id}/profiles/{profile_id} act on one
// profile of another account. The acting administrator holds neither the
// account nor the profile, so each operation resolves both from the path and
// passes them, with the profile's own viewer scope, to the service
// explicitly. Nothing here changes the request's claims, profile or scope:
// audit records and rate limits still name the administrator.

// adminTarget is the account and profile an admin-on-user operation acts on,
// with the viewer scope that profile browses under.
type adminTarget struct {
	UserID    int
	ProfileID string
	// Scope is what the profile may see, resolved without its PIN; see
	// adminTargetOptions.ContentAccessOnly for the libraries it hides.
	Scope access.Scope
}

// Filter is the target profile's catalog access filter, as its own requests
// would build it, metadata language included.
func (t adminTarget) Filter() catalogsvc.AccessFilter {
	return handlers.AccessFilterForScope(t.Scope, t.UserID, t.ProfileID, "")
}

// adminTargetOptions selects how an admin-on-user operation resolves its
// target.
type adminTargetOptions struct {
	// Write applies the Owner rules (auth.CheckOwnerTarget): only the server
	// Owner may change the Owner's account or another admin account. Reads
	// are open to every acting administrator, as the other /admin/users
	// reads are.
	Write bool
	// ContentAccessOnly resolves what the profile may access, ignoring the
	// libraries it hides from its own browsing (ui.disabled_library_ids).
	// Search, collection building and allowances use it: a hidden library
	// is a browsing preference, not an access limit.
	ContentAccessOnly bool
}

// adminTargetAccount resolves the addressed account: 422 for a malformed
// identifier, 404 when it does not exist, and 403 owner-protected on a write
// the Owner rules refuse.
func (reg *Registry) adminTargetAccount(ctx context.Context, rawID ID, write bool) (handlers.AdminAccountView, *Problem) {
	accounts, p := reg.adminAccounts()
	if p != nil {
		return handlers.AdminAccountView{}, p
	}
	id, p := adminAccountID(rawID)
	if p != nil {
		return handlers.AdminAccountView{}, p
	}
	view, err := accounts.GetAdminAccount(ctx, id)
	if err != nil {
		return handlers.AdminAccountView{}, adminAccountError(err)
	}
	if write {
		if p := reg.adminOwnerRule(ctx, accounts, view); p != nil {
			return handlers.AdminAccountView{}, p
		}
	}
	return view, nil
}

// adminOwnerRule applies auth.CheckOwnerTarget for the acting administrator
// against target.
func (reg *Registry) adminOwnerRule(ctx context.Context, accounts AdminAccountService, target handlers.AdminAccountView) *Problem {
	claims := claimsFrom(ctx)
	if claims == nil {
		return NewProblem(TypeAuthenticationRequired, "Authentication required.")
	}
	actor := auth.OwnerActor{ID: claims.UserID}
	if claims.UserID != target.User.ID && (target.User.IsOwner || target.User.Role == models.RoleAdmin) {
		self, err := accounts.GetAdminAccount(ctx, claims.UserID)
		if err != nil && !errors.Is(err, auth.ErrNotFound) {
			return adminAccountError(err)
		}
		actor.IsOwner = err == nil && self.User.IsOwner
	}
	err := auth.CheckOwnerTarget(actor, &models.User{ID: target.User.ID, Role: target.User.Role, IsOwner: target.User.IsOwner})
	switch {
	case errors.Is(err, auth.ErrOwnerProtected):
		return NewProblem(TypePermissionDenied, "Only the server owner can change the owner account.")
	case errors.Is(err, auth.ErrAdminProtected):
		return NewProblem(TypePermissionDenied, "Only the server owner can change another admin account.")
	case err != nil:
		return serviceProblem(err)
	}
	return nil
}

// adminProfileTarget resolves the addressed account and one of its profiles,
// with the profile's viewer scope: 404 not_found when the account does not
// exist or the profile does not belong to it.
func (reg *Registry) adminProfileTarget(ctx context.Context, rawID ID, profileID string, opts adminTargetOptions) (adminTarget, *Problem) {
	view, p := reg.adminTargetAccount(ctx, rawID, opts.Write)
	if p != nil {
		return adminTarget{}, p
	}
	if profileID == "" {
		// An empty profile would resolve the account's own scope
		// (adminResolveAccountScope), not a profile's.
		return adminTarget{}, NewProblem(TypeNotFound, "Profile not found.")
	}
	scope, p := reg.adminResolve(ctx, view.User.ID, profileID, opts.ContentAccessOnly)
	if p != nil {
		return adminTarget{}, p
	}
	return adminTarget{UserID: view.User.ID, ProfileID: profileID, Scope: scope}, nil
}

// adminResolveAccountScope resolves account userID's own viewer scope, with
// no profile: its access group and account overrides, as a request from the
// account that names no profile resolves.
func (reg *Registry) adminResolveAccountScope(ctx context.Context, userID int) (access.Scope, *Problem) {
	return reg.adminResolve(ctx, userID, "", false)
}

// adminResolve resolves profileID's viewer scope on account userID (the
// account's own with no profile) without its PIN: the administrator acts on
// the profile's behalf and never proves its PIN.
func (reg *Registry) adminResolve(ctx context.Context, userID int, profileID string, contentOnly bool) (access.Scope, *Problem) {
	if reg.deps.ViewerAccess == nil {
		return access.Scope{}, unavailable("profile access")
	}
	scope, err := reg.deps.ViewerAccess.ResolveCurrent(ctx, access.ResolveInput{
		UserID: userID, ProfileID: profileID, SkipPINVerification: true, ContentAccessOnly: contentOnly,
	})
	switch {
	case err == nil:
		return scope, nil
	case errors.Is(err, access.ErrProfileNotFound):
		return access.Scope{}, NewProblem(TypeNotFound, "Profile not found.")
	case errors.Is(err, access.ErrProfileUnverified):
		// Resolution skips the PIN, so this means the profile refused access
		// some other way; the administrator cannot prove anything for it.
		return access.Scope{}, NewProblem(TypePermissionDenied, "The profile's access could not be resolved for an administrator.")
	case errors.Is(err, policy.ErrPolicyEvalTimeout):
		return access.Scope{}, NewProblem(TypeDependencyUnavailable, "The profile's access policy took too long to evaluate; try again.").WithRetryAfter(1)
	}
	return access.Scope{}, serviceProblem(err)
}

// adminProfileCapabilities fills the admin-on-user flags of
// getAdminAccountCapabilities: each is true only when every service its
// operations call is wired, so a flag never promises a 503.
func (reg *Registry) adminProfileCapabilities(out *AdminAccountCapabilitiesOutputBody) {
	d := reg.deps
	account := d.AdminAccounts != nil
	target := account && d.ViewerAccess != nil
	_, libraries := d.UserLibraries.(AdminProfileLibraryService)
	_, settingsMore := d.AdminAccountSettings.(adminAccountSettingsMore)
	_, settingsFilter := d.AdminAccountSettings.(adminAccountSettingsFilterer)
	_, plugins := d.PluginSettings.(adminPluginSettings)
	cursors := len(d.CursorSecret) > 0
	_, collections := d.PersonalCollections.(AdminPersonalCollectionService)
	_, lifecycle := d.PersonalCollections.(personalCollectionLifecycle)
	_, imports := d.CollectionImports.(personalCollectionImportLifecycle)
	_, serverCollections := d.LibraryCollections.(interface {
		ListServerCollections(context.Context, catalogsvc.AccessFilter) (handlers.ServerCollectionsView, error)
	})
	_, libraryCollections := d.LibraryCollections.(AdminLibraryCollectionPager)
	_, dismissals := d.HomeDismissals.(AdminHomeDismissalLister)
	avatars, _ := d.Profiles.(interface{ AvatarUploadEnabled() bool })
	sections := target && d.AdminProfileSections != nil

	out.ProfileCollections = target && cursors && collections && lifecycle && imports && serverCollections && libraryCollections
	out.ProfileCatalog = target && cursors && d.CatalogBrowse != nil && d.CatalogItems != nil && d.CatalogAccess != nil
	out.ProfileLibraries = target && libraries
	out.SettingsEffective = target && settingsMore
	out.SettingsBatch = account && settingsMore
	out.SettingsFilters = account && settingsFilter
	out.NavigationShortcuts = target && d.SettingValues != nil
	out.PluginSettings = account && plugins
	out.ProfileSectionPreview = sections
	out.ProfileSectionBaseline = sections && cursors
	out.ProfileSectionVisibility = sections
	out.ProfileSectionValidation = sections
	out.ProfileAvatarWrites = account && avatars != nil && avatars.AvatarUploadEnabled()
	out.TitleAllowances = target && d.TitleAllowances != nil
	// ServerCollectionsSupported depends only on handler wiring, not the user ID.
	out.ServerCollectionAllowances = out.TitleAllowances && d.TitleAllowances.ServerCollectionsSupported(context.Background(), 0)
	out.HomeDismissals = target && dismissals
}
