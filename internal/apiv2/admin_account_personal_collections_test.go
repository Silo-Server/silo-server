package apiv2

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The admin collection operations find these methods by runtime assertion,
// so a removed one would only show up as a 503; keep the check at compile
// time.
var _ AdminPersonalCollectionService = (*handlers.CollectionHandler)(nil)

// profileLibraryResolver gives each fixture profile its own library, so a
// filter shows whose scope built it, and records what it was asked.
type profileLibraryResolver struct{ asked []access.ResolveInput }

var profileLibraries = map[string]int{"p-owner": 5, "p-kid": 3, "p-primary": 9}

func (r *profileLibraryResolver) Resolve(ctx context.Context, in access.ResolveInput) (access.Scope, error) {
	r.asked = append(r.asked, in)
	scope, err := fakeResolver{}.Resolve(ctx, in)
	if err == nil && in.ProfileID != "" {
		scope.LibrariesRestricted, scope.AllowedLibraryIDs = true, []int{profileLibraries[in.ProfileID]}
	}
	return scope, err
}

// accountsByID answers GetAdminAccount for each fixture account: 1 the
// member, 2 the acting administrator (not the Owner), 7 a user and 9 another
// administrator.
type accountsByID struct{ AdminAccountService }

func (accountsByID) GetAdminAccount(_ context.Context, id int) (handlers.AdminAccountView, error) {
	role := map[int]string{1: "user", 2: "admin", 7: "user", 9: "admin"}[id]
	if role == "" {
		return handlers.AdminAccountView{}, auth.ErrNotFound
	}
	return handlers.AdminAccountView{User: handlers.AdminUserView{ID: id, Role: role, Enabled: true}, Revision: 1}, nil
}

// collectionCall is one service call: whose collection and under which
// access.
type collectionCall struct {
	op        string
	userID    int
	profileID string
	libraries []int
}

// fakeAdminProfileCollections records the account, profile and access each
// call receives. Calls the tests do not make reach the nil embedded
// interfaces and panic.
type fakeAdminProfileCollections struct {
	PersonalCollectionService
	AdminPersonalCollectionService
	personalCollectionLifecycle
	calls []collectionCall
}

func (f *fakeAdminProfileCollections) record(op string, userID int, profileID string, filter *catalogsvc.AccessFilter) {
	call := collectionCall{op: op, userID: userID, profileID: profileID}
	if filter != nil {
		call.libraries = filter.AllowedLibraryIDs
	}
	f.calls = append(f.calls, call)
}

func (f *fakeAdminProfileCollections) ListPersonalCollectionsWithAccess(_ context.Context, userID int, profileID string, filter catalogsvc.AccessFilter) (handlers.PersonalCollectionListView, error) {
	f.record("list", userID, profileID, &filter)
	return handlers.PersonalCollectionListView{Collections: []handlers.PersonalCollectionView{fixtureCollectionView()}, Groups: []handlers.CollectionGroupView{}}, nil
}

func (f *fakeAdminProfileCollections) PersonalCollectionsHoldingItemWithAccess(_ context.Context, userID int, profileID, _ string, filter catalogsvc.AccessFilter) (map[string]bool, error) {
	f.record("holding", userID, profileID, &filter)
	return map[string]bool{"c1": true}, nil
}

func (f *fakeAdminProfileCollections) CreatePersonalCollection(_ context.Context, cmd handlers.PersonalCollectionCreateCommand) (handlers.PersonalCollectionView, error) {
	f.record("create", cmd.UserID, cmd.ProfileID, cmd.Access)
	return fixtureCollectionView(), nil
}

func (f *fakeAdminProfileCollections) ReorderPersonalCollections(_ context.Context, userID int, profileID string, _ []string) error {
	f.record("reorder", userID, profileID, nil)
	return nil
}

func (f *fakeAdminProfileCollections) UpdatePersonalCollection(_ context.Context, cmd handlers.PersonalCollectionUpdateCommand) (handlers.PersonalCollectionView, error) {
	f.record("update", cmd.UserID, cmd.ProfileID, cmd.Access)
	return fixtureCollectionView(), nil
}

func (f *fakeAdminProfileCollections) DeletePersonalCollection(_ context.Context, userID int, profileID, _ string) error {
	f.record("delete", userID, profileID, nil)
	return nil
}

func (f *fakeAdminProfileCollections) editor() handlers.PersonalCollectionEditorView {
	return handlers.PersonalCollectionEditorView{Collection: fixtureCollectionView(), Revision: 1}
}

// PersonalCollectionEditor serves the acting profile's own getCollection.
func (f *fakeAdminProfileCollections) PersonalCollectionEditor(context.Context, int, string, string) (handlers.PersonalCollectionEditorView, error) {
	return f.editor(), nil
}

func (f *fakeAdminProfileCollections) PersonalCollectionEditorWithAccess(_ context.Context, userID int, profileID, _ string, filter catalogsvc.AccessFilter) (handlers.PersonalCollectionEditorView, error) {
	f.record("editor", userID, profileID, &filter)
	return f.editor(), nil
}

func (f *fakeAdminProfileCollections) PersonalCollectionOrderEditor(context.Context, int, string) (handlers.PersonalCollectionOrderView, error) {
	return handlers.PersonalCollectionOrderView{OrderedIDs: []string{"c1"}, Revision: 1}, nil
}

func (f *fakeAdminProfileCollections) PersonalCollectionItemsOrderEditor(context.Context, int, string, string) (handlers.PersonalCollectionOrderView, error) {
	return handlers.PersonalCollectionOrderView{OrderedIDs: []string{}, Revision: 1}, nil
}

func (f *fakeAdminProfileCollections) PersonalCollectionGroupsEditor(context.Context, int) ([]handlers.CollectionGroupView, int64, error) {
	return nil, 0, errGroupsUnsupported
}

func (f *fakeAdminProfileCollections) PersonalCollectionGroupEditor(context.Context, int, string) (handlers.PersonalCollectionGroupEditorView, error) {
	return handlers.PersonalCollectionGroupEditorView{}, errGroupsUnsupported
}

func (f *fakeAdminProfileCollections) PersonalCollectionItemsPage(_ context.Context, userID int, profileID, _ string, filter catalogsvc.AccessFilter, _ userstore.CollectionItemsPageOptions, _ *catalogsvc.QueryCursor) (handlers.PersonalCollectionPageView, error) {
	f.record("items", userID, profileID, &filter)
	return handlers.PersonalCollectionPageView{Items: []handlers.PersonalCollectionItemView{}, Revision: 1}, nil
}

func (f *fakeAdminProfileCollections) PreviewPersonalCollection(_ context.Context, _ handlers.PersonalCollectionPreviewRequest, filter catalogsvc.AccessFilter) (handlers.PersonalCollectionPreviewView, error) {
	f.record("preview", filter.UserID, filter.ProfileID, &filter)
	return handlers.PersonalCollectionPreviewView{Items: []handlers.PersonalCollectionPreviewItemView{}}, nil
}

// fakeServerCollections records the access the server collection read
// receives.
type fakeServerCollections struct {
	LibraryCollectionService
	seen []catalogsvc.AccessFilter
}

func (f *fakeServerCollections) ListServerCollections(_ context.Context, filter catalogsvc.AccessFilter) (handlers.ServerCollectionsView, error) {
	f.seen = append(f.seen, filter)
	return handlers.ServerCollectionsView{Libraries: []handlers.ServerCollectionsLibraryView{}}, nil
}

func adminProfileCollectionsHandler(t *testing.T) (http.Handler, *fakeAdminProfileCollections, *fakeServerCollections, *profileLibraryResolver) {
	t.Helper()
	svc, server, resolver := &fakeAdminProfileCollections{}, &fakeServerCollections{}, &profileLibraryResolver{}
	deps := requestDeps(fixtureRequests())
	deps.AdminAccounts = accountsByID{}
	deps.PersonalCollections = svc
	deps.LibraryCollections = server
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(resolver)
	return NewHandler(deps), svc, server, resolver
}

const adminProfileCollectionsBase = Prefix + "/admin/users/7/profiles/p-kid/collections"

func TestAdminProfileCollectionsRequireAnAdministrator(t *testing.T) {
	h, svc, server, _ := adminProfileCollectionsHandler(t)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, adminProfileCollectionsBase, ""},
		{http.MethodPost, adminProfileCollectionsBase, `{"name":"Rainy days"}`},
		{http.MethodPatch, adminProfileCollectionsBase + "/c1", `{"name":"Wet"}`},
		{http.MethodPost, adminProfileCollectionsBase + "/preview", `{"query_definition":{}}`},
		{http.MethodGet, adminProfileCollectionsBase + "/server", ""},
	} {
		requireProblem(t, do(t, h, c.method, c.path, c.body, with(bearer(memberToken), "If-Match", "*")), TypePermissionDenied)
	}
	if len(svc.calls) != 0 || len(server.seen) != 0 {
		t.Fatalf("a member reached the services: %+v %+v", svc.calls, server.seen)
	}
}

// The addressed account and profile, and that profile's own content access,
// reach every service; the administrator's profile (library 9) never does.
func TestAdminProfileCollectionsActAsTheAddressedProfile(t *testing.T) {
	h, svc, server, resolver := adminProfileCollectionsHandler(t)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, adminProfileCollectionsBase + "?contains_item=t1", ""},
		{http.MethodGet, adminProfileCollectionsBase + "/c1/items", ""},
		{http.MethodPost, adminProfileCollectionsBase + "/preview", `{"query_definition":{},"limit":20}`},
		{http.MethodGet, adminProfileCollectionsBase + "/server", ""},
	} {
		if rec := do(t, h, c.method, c.path, c.body, actingRequestAdmin); rec.Code != http.StatusOK {
			t.Fatalf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	kid := []int{profileLibraries["p-kid"]}
	want := []collectionCall{
		{op: "list", userID: 7, profileID: "p-kid", libraries: kid},
		{op: "holding", userID: 7, profileID: "p-kid", libraries: kid},
		{op: "items", userID: 7, profileID: "p-kid", libraries: kid},
		{op: "preview", userID: 7, profileID: "p-kid", libraries: kid},
	}
	if !slices.EqualFunc(svc.calls, want, func(a, b collectionCall) bool {
		return a.op == b.op && a.userID == b.userID && a.profileID == b.profileID && slices.Equal(a.libraries, b.libraries)
	}) {
		t.Fatalf("calls = %+v, want %+v", svc.calls, want)
	}
	if len(server.seen) != 1 || server.seen[0].UserID != 7 || server.seen[0].ProfileID != "p-kid" || !slices.Equal(server.seen[0].AllowedLibraryIDs, kid) {
		t.Fatalf("server collections filter = %+v", server.seen)
	}
	// The target is resolved without its PIN and ignoring the libraries it
	// hides from its own browsing.
	for _, in := range resolver.asked {
		if in.ProfileID == "p-kid" && (in.UserID != 7 || !in.SkipPINVerification || !in.ContentAccessOnly) {
			t.Fatalf("target resolved as %+v", in)
		}
	}
}

func TestAdminProfileCollectionsRefuseAProfileOfAnotherAccount(t *testing.T) {
	h, svc, _, _ := adminProfileCollectionsHandler(t)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/admin/users/7/profiles/p-elsewhere/collections", "", actingRequestAdmin), TypeNotFound)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/admin/users/404/profiles/p-kid/collections", "", actingRequestAdmin), TypeNotFound)
	if len(svc.calls) != 0 {
		t.Fatalf("a foreign profile reached the service: %+v", svc.calls)
	}
}

// A validator the profile's own getCollection answered names the same
// collection, account, profile and access, yet the admin route refuses it:
// the two surfaces never share validators.
func TestAdminProfileCollectionValidatorsAreNotTheProfiles(t *testing.T) {
	h, svc, _, _ := adminProfileCollectionsHandler(t)
	own := do(t, h, http.MethodGet, Prefix+"/collections/c1", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	admin := do(t, h, http.MethodGet, Prefix+"/admin/users/1/profiles/p-owner/collections/c1", "", actingRequestAdmin)
	if own.Code != http.StatusOK || admin.Code != http.StatusOK {
		t.Fatalf("reads = %d %s / %d %s", own.Code, own.Body, admin.Code, admin.Body)
	}
	ownTag, adminTag := own.Header().Get("ETag"), admin.Header().Get("ETag")
	if ownTag == "" || ownTag == adminTag {
		t.Fatalf("ETags own=%q admin=%q", ownTag, adminTag)
	}
	path := Prefix + "/admin/users/1/profiles/p-owner/collections/c1"
	requireProblem(t, do(t, h, http.MethodPatch, path, `{"name":"Wet"}`, with(actingRequestAdmin, "If-Match", ownTag)), TypePreconditionFailed)
	if slices.ContainsFunc(svc.calls, func(c collectionCall) bool { return c.op == "update" }) {
		t.Fatalf("a stale validator reached the update: %+v", svc.calls)
	}
	if rec := do(t, h, http.MethodPatch, path, `{"name":"Wet"}`, with(actingRequestAdmin, "If-Match", adminTag)); rec.Code != http.StatusOK {
		t.Fatalf("PATCH with the admin validator = %d %s", rec.Code, rec.Body)
	}
	i := slices.IndexFunc(svc.calls, func(c collectionCall) bool { return c.op == "update" })
	if i < 0 || svc.calls[i].userID != 1 || svc.calls[i].profileID != "p-owner" || !slices.Equal(svc.calls[i].libraries, []int{profileLibraries["p-owner"]}) {
		t.Fatalf("update call = %+v", svc.calls)
	}
}

// Reads of another admin account's profile are open to every administrator;
// writes are the Owner's alone.
func TestAdminProfileCollectionWritesFollowTheOwnerRule(t *testing.T) {
	h, svc, _, _ := adminProfileCollectionsHandler(t)
	base := Prefix + "/admin/users/9/profiles/p-owner/collections"
	if rec := do(t, h, http.MethodGet, base, "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("read = %d %s", rec.Code, rec.Body)
	}
	requireProblem(t, do(t, h, http.MethodPost, base, `{"name":"Rainy days"}`, actingRequestAdmin), TypePermissionDenied)
	if slices.ContainsFunc(svc.calls, func(c collectionCall) bool { return c.op == "create" }) {
		t.Fatalf("a refused write reached the service: %+v", svc.calls)
	}
	if rec := do(t, h, http.MethodPost, adminProfileCollectionsBase, `{"name":"Rainy days"}`, actingRequestAdmin); rec.Code != http.StatusCreated ||
		rec.Header().Get("Location") != adminProfileCollectionsBase+"/c1" {
		t.Fatalf("create on a user account = %d %s %q", rec.Code, rec.Body, rec.Header().Get("Location"))
	}
}
