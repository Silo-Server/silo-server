package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

// fakeAdminProfileSections keeps one override set per profile of account 7
// and refuses a profile it does not hold, the way *handlers.SectionHandler
// answers for a profile of another account.
type fakeAdminProfileSections struct {
	rows        map[string][]userstore.SectionOverride
	lastQuery   handlers.SectionOverridesQuery
	lastViewer  access.Scope
	lastPreview handlers.AdminSectionPreviewRequest
	lastWrites  []handlers.SectionOverrideWrite
	writes      int
}

func fixtureAdminProfileSections() *fakeAdminProfileSections {
	return &fakeAdminProfileSections{rows: map[string][]userstore.SectionOverride{
		"p-owner": fixtureSectionOverrides(),
		"p-kid":   {{ID: "o-kid", ProfileID: "p-kid", Scope: "home", SectionID: "s-continue", Hidden: true}},
	}}
}

func (f *fakeAdminProfileSections) target(q handlers.SectionOverridesQuery) error {
	f.lastQuery = q
	if _, ok := f.rows[q.ProfileID]; !ok || q.UserID != 7 {
		return &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Profile not found"}
	}
	return nil
}

func (f *fakeAdminProfileSections) ListAccountProfileOverrides(_ context.Context, q handlers.SectionOverridesQuery) ([]userstore.SectionOverride, error) {
	if err := f.target(q); err != nil {
		return nil, err
	}
	return f.rows[q.ProfileID], nil
}

func (f *fakeAdminProfileSections) SaveAccountProfileOverrides(_ context.Context, q handlers.SectionOverridesQuery, viewer access.Scope, _ []string, writes []handlers.SectionOverrideWrite) error {
	if err := f.target(q); err != nil {
		return err
	}
	f.lastViewer = viewer
	f.lastWrites = writes
	f.writes++
	rows := make([]userstore.SectionOverride, 0, len(writes))
	for _, w := range writes {
		rows = append(rows, userstore.SectionOverride{ID: w.ID, ProfileID: q.ProfileID, Scope: q.Scope, SectionID: w.SectionID, Position: w.Position, Hidden: w.Hidden})
	}
	f.rows[q.ProfileID] = rows
	return nil
}

func (f *fakeAdminProfileSections) ResetAccountProfileOverrides(_ context.Context, q handlers.SectionOverridesQuery) error {
	if err := f.target(q); err != nil {
		return err
	}
	f.writes++
	f.rows[q.ProfileID] = []userstore.SectionOverride{}
	return nil
}

func (f *fakeAdminProfileSections) ResolveAccountProfileSectionSettings(_ context.Context, q handlers.SectionOverridesQuery, _ *int) ([]sections.ResolvedSection, bool, error) {
	if err := f.target(q); err != nil {
		return nil, false, err
	}
	return []sections.ResolvedSection{
		{ID: "s-continue", SectionType: "continue_watching", Title: "Continue Watching", DefaultTitle: "Continue Watching", ItemLimit: 20, Position: 0, Customized: true, Hidden: true},
		{ID: "u-gems", SectionType: "hidden_gems", Title: "Hidden gems", ItemLimit: 12, Position: 1, IsCustom: true, Config: json.RawMessage(`{"library_ids":[3]}`)},
	}, true, nil
}

func (f *fakeAdminProfileSections) GetAccountProfileSectionBaseline(_ context.Context, q handlers.SectionOverridesQuery, _ *int, viewer access.Scope) (handlers.ProfileSectionBaseline, error) {
	if err := f.target(q); err != nil {
		return handlers.ProfileSectionBaseline{}, err
	}
	f.lastViewer = viewer
	return handlers.ProfileSectionBaseline{
		SectionIDs:      []string{"s-continue"},
		VisibleSections: []sections.ResolvedSection{{ID: "s-continue", SectionType: "continue_watching", Title: "Continue Watching", ItemLimit: 20}},
	}, nil
}

// PreviewAccountProfileSection refuses a row naming c-other, a collection the
// profile cannot see, as the section handler does.
func (f *fakeAdminProfileSections) PreviewAccountProfileSection(_ context.Context, q handlers.SectionOverridesQuery, viewer access.Scope, req handlers.AdminSectionPreviewRequest) (handlers.AdminSectionPreviewResult, error) {
	if err := f.target(q); err != nil {
		return handlers.AdminSectionPreviewResult{}, err
	}
	f.lastViewer, f.lastPreview = viewer, req
	if bytes.Contains(req.Config, []byte("c-other")) {
		return handlers.AdminSectionPreviewResult{}, &handlers.SectionCollectionRefError{Index: -1, Member: "config.user_collection_id"}
	}
	item := &models.MediaItem{ContentID: "m-picked", Type: "movie", Title: "Picked", Year: 2024}
	return handlers.AdminSectionPreviewResult{Items: []*models.MediaItem{item}, TotalCount: 1}, nil
}

func adminProfileSectionsHandler(t *testing.T) (http.Handler, *fakeAdminAccounts, *fakeAdminProfileSections) {
	t.Helper()
	accounts := fixtureAdminAccounts()
	svc := fixtureAdminProfileSections()
	deps := requestDeps(fixtureRequests())
	deps.AdminAccounts = accounts
	deps.AdminProfileSections = svc
	return NewHandler(deps), accounts, svc
}

const adminProfileSectionsBase = Prefix + "/admin/users/7/profiles/"

func TestAdminProfileSectionsRequireAnAdministrator(t *testing.T) {
	h, _, svc := adminProfileSectionsHandler(t)
	path := adminProfileSectionsBase + "p-kid/sections"
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, path, ""},
		{http.MethodGet, path + "/settings", ""},
		{http.MethodGet, path + "/baseline", ""},
		{http.MethodPost, path + "/preview", `{"section_type":"recently_added"}`},
		{http.MethodPut, path, `{"overrides":[]}`},
		{http.MethodDelete, path, ""},
	} {
		requireProblem(t, do(t, h, c.method, c.path, c.body, bearer(memberToken)), TypePermissionDenied)
	}
	if svc.writes != 0 || svc.lastQuery != (handlers.SectionOverridesQuery{}) {
		t.Fatalf("a member reached the service: %+v", svc.lastQuery)
	}
}

// kidScopeResolver resolves the fixture profiles as fakeResolver does and
// limits p-kid, the addressed profile, to library 5, so a read that ran under
// the administrator's scope instead shows.
type kidScopeResolver struct{}

func (kidScopeResolver) Resolve(ctx context.Context, in access.ResolveInput) (access.Scope, error) {
	scope, err := fakeResolver{}.Resolve(ctx, in)
	if err == nil && in.ProfileID == "p-kid" {
		scope.LibrariesRestricted, scope.AllowedLibraryIDs = true, []int{5}
	}
	return scope, err
}

func adminProfileSectionsKidHandler(t *testing.T) (http.Handler, *fakeAdminAccounts, *fakeAdminProfileSections) {
	t.Helper()
	accounts := fixtureAdminAccounts()
	svc := fixtureAdminProfileSections()
	deps := requestDeps(fixtureRequests())
	deps.AdminAccounts = accounts
	deps.AdminProfileSections = svc
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(kidScopeResolver{})
	return NewHandler(deps), accounts, svc
}

// The profile reads (preview, baseline, settings) run under the addressed
// profile's own scope and answer for it. It catches a read that hands the
// service the administrator's scope or profile, a baseline token bound to
// another profile, a visibility flag that ignores the profile's libraries,
// and a refused collection that answers anything but 422 at the reference.
func TestAdminProfileSectionReadsAnswerForTheProfile(t *testing.T) {
	h, _, svc := adminProfileSectionsKidHandler(t)
	path := adminProfileSectionsBase + "p-kid/sections"
	wantTarget := func(t *testing.T) {
		t.Helper()
		if svc.lastQuery.UserID != 7 || svc.lastQuery.ProfileID != "p-kid" || !slices.Equal(svc.lastViewer.AllowedLibraryIDs, []int{5}) {
			t.Errorf("service got %+v under libraries %v, want account 7, p-kid, [5]", svc.lastQuery, svc.lastViewer.AllowedLibraryIDs)
		}
	}

	t.Run("preview", func(t *testing.T) {
		rec := do(t, h, http.MethodPost, path+"/preview", `{"section_type":"collection","config":{"user_collection_id":"c-kid"}}`, bearer(adminToken))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		wantTarget(t)
		if !bytes.Contains(svc.lastPreview.Config, []byte("c-kid")) {
			t.Errorf("preview config = %s, want the personal collection passed on", svc.lastPreview.Config)
		}
		refused := requireProblem(t, do(t, h, http.MethodPost, path+"/preview", `{"section_type":"collection","config":{"user_collection_id":"c-other"}}`, bearer(adminToken)), TypeValidationFailed)
		requireProblemAt(t, refused, "body.config.user_collection_id", codeInvalid)
	})

	t.Run("baseline", func(t *testing.T) {
		rec := do(t, h, http.MethodGet, path+"/baseline", "", bearer(adminToken))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		wantTarget(t)
		var body ProfileSectionBaseline
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		want := baselineSectionToken([]byte("synthetic-test-cursor-key"), "p-kid", "home", "", "s-continue")
		if len(body.VisibleSections) != 1 || body.VisibleSections[0].Token != want {
			t.Errorf("visible sections = %+v, want s-continue with the token bound to p-kid", body.VisibleSections)
		}
	})

	t.Run("settings", func(t *testing.T) {
		rec := do(t, h, http.MethodGet, path+"/settings", "", bearer(adminToken))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		var body AdminProfileSectionSettingCollection
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		visible := map[string]bool{}
		for _, row := range body.Items {
			visible[row.ID] = row.VisibleToProfile
		}
		// u-gems filters to library 3, which p-kid cannot open; it stays listed.
		if len(visible) != 2 || !visible["s-continue"] || visible["u-gems"] {
			t.Errorf("visible_to_profile = %v, want s-continue true and u-gems false", visible)
		}
	})

	t.Run("a profile not on the account", func(t *testing.T) {
		svc.lastQuery = handlers.SectionOverridesQuery{}
		requireProblem(t, do(t, h, http.MethodGet, adminProfileSectionsBase+"p-elsewhere/sections/baseline", "", bearer(adminToken)), TypeNotFound)
		requireProblem(t, do(t, h, http.MethodPost, adminProfileSectionsBase+"p-elsewhere/sections/preview", `{"section_type":"recently_added"}`, bearer(adminToken)), TypeNotFound)
		if svc.lastQuery != (handlers.SectionOverridesQuery{}) {
			t.Errorf("the service was reached for a profile not on the account: %+v", svc.lastQuery)
		}
	})
}

// Only the server Owner changes the layout of a profile on another admin
// account; any administrator still reads it. It catches a write path that
// skips the Owner rules, and one that applies them to reads.
func TestAdminProfileSectionWritesFollowTheOwnerRules(t *testing.T) {
	h, accounts, svc := adminProfileSectionsHandler(t)
	accounts.snapshot.User.Role = "admin"
	path := adminProfileSectionsBase + "p-kid/sections"

	requireProblem(t, do(t, h, http.MethodPut, path, `{"overrides":[]}`, bearer(adminToken)), TypePermissionDenied)
	requireProblem(t, do(t, h, http.MethodDelete, path, "", bearer(adminToken)), TypePermissionDenied)
	if svc.writes != 0 {
		t.Fatalf("a refused write reached the service %d times", svc.writes)
	}
	if rec := do(t, h, http.MethodGet, path+"/settings", "", bearer(adminToken)); rec.Code != http.StatusOK {
		t.Errorf("settings read of an admin account's profile = %d, want 200", rec.Code)
	}
}

// A save naming a collection the profile cannot see is refused at that
// reference and writes nothing, on the admin route and the profile's own; a
// row the page already held is resent as it was. It runs the real section
// handler over a real user store. It catches a pin that saves and renders
// empty, a refusal that still writes or answers elsewhere, and a check that
// refuses a saved layout the client sends back.
func TestReplaceProfileSectionOverridesChecksNamedCollections(t *testing.T) {
	const adminPath = adminProfileSectionsBase + "p-kid/sections"
	builtRow := func(config string) string {
		return `{"overrides":[{"id":"k1","user_section_type":"collection","user_title":"Picks","user_config":` + config + `}]}`
	}

	t.Run("a missing collection", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-kid")
		doc := requireProblem(t, do(t, scopedHandlerFor(t, store), http.MethodPut, adminPath, builtRow(`{"user_collection_id":"c-missing"}`), bearer(adminToken)), TypeValidationFailed)
		requireProblemAt(t, doc, locationOverrides+"[0].user_config.user_collection_id", codeInvalid)
		if after := storedOverrides(t, store, "p-kid"); len(after) != 0 {
			t.Errorf("stored set = %+v, want nothing written", after)
		}
	})

	t.Run("another profile's unshared collection, then a shared one", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-kid", "p-owner")
		private, err := store.CreateCollection(t.Context(), userstore.CreateCollectionInput{CreatorProfileID: "p-owner", Name: "Private", CollectionType: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		shared, err := store.CreateCollection(t.Context(), userstore.CreateCollectionInput{CreatorProfileID: "p-owner", Name: "Shared", CollectionType: "manual", IsShared: true})
		if err != nil {
			t.Fatal(err)
		}
		h := scopedHandlerFor(t, store)
		posters := `{"collections":[{"user_collection_id":"` + shared.ID + `"},{"user_collection_id":"` + private.ID + `"}]}`
		body := `{"overrides":[{"id":"k1","user_section_type":"collection_posters","user_title":"Rows","user_config":` + posters + `}]}`
		doc := requireProblem(t, do(t, h, http.MethodPut, adminPath, body, bearer(adminToken)), TypeValidationFailed)
		requireProblemAt(t, doc, locationOverrides+"[0].user_config.collections[1].user_collection_id", codeInvalid)
		if rec := do(t, h, http.MethodPut, adminPath, builtRow(`{"user_collection_id":"`+shared.ID+`"}`), bearer(adminToken)); rec.Code != http.StatusNoContent {
			t.Fatalf("save naming a shared collection = %d, want 204; body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("a reference of the wrong type beside one the profile cannot see", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-kid")
		body := `{"overrides":[{"id":"o1","section_id":"s-pinned","config":{"user_collection_id":"c-missing","library_collection_id":7}}]}`
		doc := requireProblem(t, do(t, scopedHandlerFor(t, store), http.MethodPut, adminPath, body, bearer(adminToken)), TypeValidationFailed)
		requireProblemAt(t, doc, locationOverrides+"[0].config.library_collection_id", codeInvalidType)
		if after := storedOverrides(t, store, "p-kid"); len(after) != 0 {
			t.Errorf("stored set = %+v, want nothing written", after)
		}
	})

	// The web layout import resends server collection references it cannot
	// check, so the profile's own save must keep accepting them.
	t.Run("the profile's own save leaves references unchecked", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-owner")
		rec := do(t, scopedHandlerFor(t, store), http.MethodPut, Prefix+"/profile/sections", builtRow(`{"user_collection_id":"c-missing"}`), with(bearer(memberToken), "X-Profile-Id", "p-owner"))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("own save naming a missing collection = %d, want 204; body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("a saved row naming a deleted collection is sent back", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-owner")
		if err := storetest.SaveSectionOverrides(t.Context(), store, "p-owner", "home", "", nil, []userstore.SectionOverride{
			{ID: "k1", IsUserAdded: true, UserSectionType: "collection", UserTitle: "Picks", UserConfig: `{"user_collection_id":"c-gone"}`},
		}); err != nil {
			t.Fatalf("seed override: %v", err)
		}
		rec := do(t, scopedHandlerFor(t, store), http.MethodPut, Prefix+"/profile/sections", builtRow(`{"user_collection_id":"c-gone"}`), with(bearer(memberToken), "X-Profile-Id", "p-owner"))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body %s", rec.Code, rec.Body.String())
		}
	})
}

// The admin preview of a profile's row refuses what saving that row onto the
// profile refuses, with the same problem: 403 for a recipe only admins may
// add on an account that is not an admin, 422 for a type no row may be added
// of. A collection reference of the wrong type is 422 at that config member.
// It runs the real section handler. It catches a preview that shows a row the
// save then refuses, or that answers the refusal with another problem.
func TestAdminProfileSectionPreviewRefusesWhatTheSaveRefuses(t *testing.T) {
	const path = adminProfileSectionsBase + "p-kid/sections"
	h := scopedHandlerFor(t, newScopedSectionStore(t, "p-kid"))
	for _, tc := range []struct {
		name, sectionType, config string
		want                      ProblemType
	}{
		{"admin-only recipe", "admin_curated_list", `{"item_ids":["a"]}`, TypePermissionDenied},
		{"a type no row may be added of", "next_up", `{}`, TypeValidationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			save := `{"overrides":[{"id":"k1","user_section_type":"` + tc.sectionType + `","user_config":` + tc.config + `}]}`
			saved := requireProblem(t, do(t, h, http.MethodPut, path, save, bearer(adminToken)), tc.want)
			previewed := requireProblem(t, do(t, h, http.MethodPost, path+"/preview", `{"section_type":"`+tc.sectionType+`","config":`+tc.config+`}`, bearer(adminToken)), tc.want)
			if saved.Detail != previewed.Detail || len(saved.Errors) != len(previewed.Errors) {
				t.Fatalf("preview problem %+v, want the save's %+v", previewed, saved)
			}
			for i := range saved.Errors {
				if saved.Errors[i].Code != previewed.Errors[i].Code || saved.Errors[i].Detail != previewed.Errors[i].Detail {
					t.Errorf("preview error %+v, want the save's %+v", previewed.Errors[i], saved.Errors[i])
				}
			}
		})
	}

	doc := requireProblem(t, do(t, h, http.MethodPost, path+"/preview", `{"section_type":"recently_added","config":{"user_collection_id":5}}`, bearer(adminToken)), TypeValidationFailed)
	requireProblemAt(t, doc, locationBody+".config.user_collection_id", codeInvalidType)
}
