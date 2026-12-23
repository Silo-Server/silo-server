package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const adminHouseholdBase = Prefix + "/admin/users/7"

// targetScopes gives account 7's profiles library 3 and every other scope
// (the acting administrator's own) library 1, so a filter shows which scope
// it was built from.
type targetScopes struct{ fakeResolver }

func (r targetScopes) Resolve(ctx context.Context, in access.ResolveInput) (access.Scope, error) {
	scope, err := r.fakeResolver.Resolve(ctx, in)
	if err != nil {
		return scope, err
	}
	scope.AllowedLibraryIDs, scope.LibrariesRestricted = []int{1}, true
	if in.UserID == 7 {
		scope.AllowedLibraryIDs = []int{3}
	}
	return scope, nil
}

// accountAvatars records the account the avatar writes reach.
type accountAvatars struct {
	*fakeProfiles
	uploadUser, deleteUser int
}

func (f *accountAvatars) UploadAvatar(ctx context.Context, up handlers.ProfileAvatarUpload) (handlers.ProfileView, error) {
	f.uploadUser = up.UserID
	return f.fakeProfiles.UploadAvatar(ctx, up)
}

func (f *accountAvatars) DeleteAvatar(ctx context.Context, cmd handlers.ProfileAvatarDeleteCommand) (handlers.ProfileView, error) {
	f.deleteUser = cmd.UserID
	return f.fakeProfiles.DeleteAvatar(ctx, cmd)
}

// recordingAllowances records the last allowance call.
type recordingAllowances struct {
	calls     int
	actor     handlers.AllowanceActor
	profileID string
	allowed   bool
}

func (f *recordingAllowances) seen(actor handlers.AllowanceActor, profileID string, allowed bool) {
	f.calls++
	f.actor, f.profileID, f.allowed = actor, profileID, allowed
}
func (*recordingAllowances) Supported(context.Context, int) bool                  { return true }
func (*recordingAllowances) ServerCollectionsSupported(context.Context, int) bool { return true }
func (f *recordingAllowances) ListAllowedTitles(_ context.Context, actor handlers.AllowanceActor, profileID string, _ *userstore.ListKey, _ int) ([]userstore.TitleAllowance, []handlers.CollectionItemView, error) {
	f.seen(actor, profileID, false)
	return nil, nil, nil
}
func (f *recordingAllowances) SetTitleAllowance(_ context.Context, actor handlers.AllowanceActor, profileID, _ string, allowed bool) error {
	f.seen(actor, profileID, allowed)
	return nil
}
func (f *recordingAllowances) PatchTitleAllowances(_ context.Context, actor handlers.AllowanceActor, profileID string, addIDs, _ []string) error {
	f.seen(actor, profileID, len(addIDs) > 0)
	return nil
}
func (f *recordingAllowances) TitleAllowanceStates(_ context.Context, actor handlers.AllowanceActor, _ string) ([]handlers.ProfileAllowanceState, error) {
	f.seen(actor, "", false)
	return nil, nil
}
func (f *recordingAllowances) ListAllowedCollections(_ context.Context, actor handlers.AllowanceActor, profileID string) ([]userstore.CollectionAllowance, error) {
	f.seen(actor, profileID, false)
	return nil, nil
}
func (f *recordingAllowances) SetCollectionAllowance(_ context.Context, actor handlers.AllowanceActor, profileID, _ string, allowed bool) error {
	f.seen(actor, profileID, allowed)
	return nil
}
func (f *recordingAllowances) ListAllowedServerCollections(_ context.Context, actor handlers.AllowanceActor, profileID string) ([]userstore.CollectionAllowance, error) {
	f.seen(actor, profileID, false)
	return nil, nil
}
func (f *recordingAllowances) SetServerCollectionAllowance(_ context.Context, actor handlers.AllowanceActor, profileID, _ string, allowed bool) error {
	f.seen(actor, profileID, allowed)
	return nil
}
func (f *recordingAllowances) AllowCollectionTitles(_ context.Context, actor handlers.AllowanceActor, profileID, _ string) (int, error) {
	f.seen(actor, profileID, true)
	return 0, nil
}

// recordingDismissals records the last dismissal and undismissal.
type recordingDismissals struct {
	calls   int
	dismiss *handlers.HomeDismissalCommand
	undo    string
}

func (f *recordingDismissals) DismissHomeItem(_ context.Context, cmd handlers.HomeDismissalCommand) error {
	f.calls++
	f.dismiss = &cmd
	return nil
}

func (f *recordingDismissals) UndismissHomeItem(_ context.Context, userID int, profileID, surface, itemID string) error {
	f.calls++
	f.undo = fmt.Sprint(userID, " ", profileID, " ", surface, " ", itemID)
	return nil
}

func adminHouseholdDeps() (Dependencies, *accountAvatars, *recordingAllowances, *recordingDismissals) {
	deps := requestDeps(fixtureRequests())
	deps.AdminAccounts = fixtureAdminAccounts()
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(targetScopes{})
	avatars := &accountAvatars{fakeProfiles: &fakeProfiles{view: fixtureProfileView(), avatarStore: true}}
	allowances := &recordingAllowances{}
	dismissals := &recordingDismissals{}
	deps.Profiles, deps.TitleAllowances, deps.HomeDismissals = avatars, allowances, dismissals
	return deps, avatars, allowances, dismissals
}

func TestAdminHouseholdOpsRequireAnAdministrator(t *testing.T) {
	deps, avatars, allowances, dismissals := adminHouseholdDeps()
	h := NewHandler(deps)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodDelete, "/profiles/p-owner/avatar", ""},
		{http.MethodPut, "/profiles/p-kid/allowed-titles/movie:heat-1995", ""},
		{http.MethodPut, "/profiles/p-kid/allowed-server-collections/srv-1", ""},
		{http.MethodGet, "/catalog/items/movie:heat-1995/title-allowances", ""},
		{http.MethodPut, "/profiles/p-kid/home/dismissals/next_up/episode:x-1x1", `{"series_id":"series:x"}`},
	} {
		requireProblem(t, do(t, h, c.method, adminHouseholdBase+c.path, c.body, bearer(memberToken)), TypePermissionDenied)
	}
	if avatars.lastAvatarDelete != "" || allowances.calls != 0 || dismissals.calls != 0 {
		t.Fatal("a member reached a household service")
	}
}

// Every group reaches its service for the addressed account and profile,
// with that profile's own access filter, never the administrator's.
func TestAdminHouseholdOpsActOnTheTarget(t *testing.T) {
	deps, avatars, allowances, dismissals := adminHouseholdDeps()
	h := NewHandler(deps)
	targetFilter := func(t *testing.T, f catalogsvc.AccessFilter) {
		t.Helper()
		if f.UserID != 7 || f.ProfileID != "p-kid" || !slices.Equal(f.AllowedLibraryIDs, []int{3}) {
			t.Fatalf("filter for %d/%s with libraries %v, want account 7's p-kid with library 3", f.UserID, f.ProfileID, f.AllowedLibraryIDs)
		}
	}

	body, ct := avatarForm("image/png", "png-bytes")
	if rec := do(t, h, http.MethodPut, adminHouseholdBase+"/profiles/p-owner/avatar", body, with(actingRequestAdmin, "Content-Type", ct)); rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	if avatars.uploadUser != 7 || avatars.lastUpload.ProfileID != "p-owner" {
		t.Fatalf("upload reached %d/%+v", avatars.uploadUser, avatars.lastUpload)
	}
	if rec := do(t, h, http.MethodDelete, adminHouseholdBase+"/profiles/p-owner/avatar", "", actingRequestAdmin); rec.Code != http.StatusNoContent || avatars.deleteUser != 7 || avatars.lastAvatarDelete != "p-owner" {
		t.Fatalf("delete avatar: %d %s, reached %d/%s", rec.Code, rec.Body, avatars.deleteUser, avatars.lastAvatarDelete)
	}

	if rec := do(t, h, http.MethodPut, adminHouseholdBase+"/profiles/p-kid/allowed-titles/movie:heat-1995", "", actingRequestAdmin); rec.Code != http.StatusNoContent {
		t.Fatalf("allow: %d %s", rec.Code, rec.Body)
	}
	if a := allowances.actor; allowances.profileID != "p-kid" || !allowances.allowed || a.UserID != 7 || !a.AccountAdmin || a.ActiveProfileID != "" || a.VerifyProfile != nil {
		t.Fatalf("allow reached %s with actor %+v", allowances.profileID, a)
	}
	targetFilter(t, allowances.actor.Viewer.Access)
	if rec := do(t, h, http.MethodGet, adminHouseholdBase+"/profiles/p-kid/allowed-titles", "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	targetFilter(t, allowances.actor.Viewer.Access)
	if rec := do(t, h, http.MethodPut, adminHouseholdBase+"/profiles/p-kid/allowed-server-collections/srv-1", "", actingRequestAdmin); rec.Code != http.StatusNoContent {
		t.Fatalf("allow server collection: %d %s", rec.Code, rec.Body)
	}
	if allowances.profileID != "p-kid" || !allowances.allowed || allowances.actor.UserID != 7 || !allowances.actor.AccountAdmin {
		t.Fatalf("allow server collection reached %s with actor %+v", allowances.profileID, allowances.actor)
	}
	if rec := do(t, h, http.MethodGet, adminHouseholdBase+"/profiles/p-kid/allowed-server-collections", "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("list server collections: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodDelete, adminHouseholdBase+"/profiles/p-kid/allowed-server-collections/srv-1", "", actingRequestAdmin); rec.Code != http.StatusNoContent || allowances.allowed {
		t.Fatalf("disallow server collection: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodGet, adminHouseholdBase+"/catalog/items/movie:heat-1995/title-allowances", "", actingRequestAdmin); rec.Code != http.StatusOK || allowances.actor.UserID != 7 || !allowances.actor.AccountAdmin {
		t.Fatalf("states: %d %s, actor %+v", rec.Code, rec.Body, allowances.actor)
	}

	dismissal := adminHouseholdBase + "/profiles/p-kid/home/dismissals/next_up/episode:x-1x1"
	if rec := do(t, h, http.MethodPut, dismissal, `{"series_id":"series:x"}`, actingRequestAdmin); rec.Code != http.StatusNoContent {
		t.Fatalf("dismiss: %d %s", rec.Code, rec.Body)
	}
	if c := dismissals.dismiss; c.UserID != 7 || c.ProfileID != "p-kid" || c.SeriesID != "series:x" || c.Access == nil {
		t.Fatalf("dismiss command = %+v", c)
	}
	targetFilter(t, *dismissals.dismiss.Access)
	if rec := do(t, h, http.MethodDelete, dismissal, "", actingRequestAdmin); rec.Code != http.StatusNoContent || dismissals.undo != "7 p-kid next_up episode:x-1x1" {
		t.Fatalf("undismiss: %d %s, reached %q", rec.Code, rec.Body, dismissals.undo)
	}

	// A profile that is not on the account is not found, before any service.
	allowanceCalls, dismissalCalls := allowances.calls, dismissals.calls
	requireProblem(t, do(t, h, http.MethodPut, adminHouseholdBase+"/profiles/p-elsewhere/allowed-titles/movie:heat-1995", "", actingRequestAdmin), TypeNotFound)
	requireProblem(t, do(t, h, http.MethodPut, adminHouseholdBase+"/profiles/p-elsewhere/home/dismissals/next_up/episode:x-1x1", `{"series_id":"series:x"}`, actingRequestAdmin), TypeNotFound)
	if allowances.calls != allowanceCalls || dismissals.calls != dismissalCalls {
		t.Fatal("a profile of another account reached a service")
	}
	requireProblem(t, do(t, h, http.MethodDelete, adminHouseholdBase+"/profiles/p-elsewhere/avatar", "", actingRequestAdmin), TypeNotFound)
}

// Only the server Owner may change another admin account's profiles; reads
// stay open to every administrator.
func TestAdminHouseholdWritesFollowTheOwnerRule(t *testing.T) {
	deps, _, allowances, _ := adminHouseholdDeps()
	accounts := fixtureAdminAccounts()
	accounts.snapshot.User.Role = models.RoleAdmin
	deps.AdminAccounts = accounts
	h := NewHandler(deps)
	requireProblem(t, do(t, h, http.MethodPut, adminHouseholdBase+"/profiles/p-kid/allowed-titles/movie:heat-1995", "", actingRequestAdmin), TypePermissionDenied)
	if allowances.calls != 0 {
		t.Fatal("a refused write reached the allowance service")
	}
	if rec := do(t, h, http.MethodGet, adminHouseholdBase+"/profiles/p-kid/allowed-collections", "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("read: %d %s", rec.Code, rec.Body)
	}
}
