package apiv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

// scopedSectionStores hands every account the one store of the test.
type scopedSectionStores struct{ store userstore.UserStore }

func (p scopedSectionStores) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}
func (scopedSectionStores) Close() error { return nil }

// newScopedSectionStore is an in-memory user store holding the profiles of the
// scoped-save tests.
func newScopedSectionStore(t *testing.T, profiles ...string) userstore.UserStore {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := userdb.InitSchema(db); err != nil {
		t.Fatal(err)
	}
	store := userdb.NewSQLiteUserStore(db)
	for _, id := range profiles {
		if err := store.CreateProfile(t.Context(), userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func storedOverrides(t *testing.T, store userstore.UserStore, profileID string) []userstore.SectionOverride {
	t.Helper()
	rows, err := store.ListSectionOverrides(t.Context(), profileID, "home", "")
	if err != nil {
		t.Fatalf("ListSectionOverrides: %v", err)
	}
	return rows
}

// requireProblemAt checks that doc carries a field error at location with code.
func requireProblemAt(t *testing.T, doc problemDoc, location, code string) {
	t.Helper()
	for _, e := range doc.Errors {
		if e.Location == location && e.Code == code {
			return
		}
	}
	t.Errorf("errors = %+v, want one at %s with code %s", doc.Errors, location, code)
}

// scopedRouteHandler wires the real section handler to the v2 router for both
// the profile and the admin routes.
func scopedRouteHandler(t *testing.T, sectionHandler *handlers.SectionHandler) http.Handler {
	t.Helper()
	deps := parityDeps(false)
	deps.ProfileSections = sectionHandler
	deps.AdminAccounts = fixtureAdminAccounts()
	deps.AdminProfileSections = sectionHandler
	return newTestHandler(t, deps)
}

// seedBuiltOverrides stores one profile-built row per id for the profile's home page.
func seedBuiltOverrides(t *testing.T, store userstore.UserStore, profileID string, ids ...string) {
	t.Helper()
	rows := make([]userstore.SectionOverride, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, userstore.SectionOverride{ID: id, IsUserAdded: true, UserSectionType: "recently_added", UserTitle: "Built " + id})
	}
	if err := storetest.SaveSectionOverrides(t.Context(), store, profileID, "home", "", nil, rows); err != nil {
		t.Fatalf("seed overrides: %v", err)
	}
}

// scopedHandlerFor serves the v2 routes over the real section handler and the
// given user store.
func scopedHandlerFor(t *testing.T, store userstore.UserStore) http.Handler {
	t.Helper()
	return scopedRouteHandler(t, &handlers.SectionHandler{StoreProvider: scopedSectionStores{store: store}})
}

// TestReplaceProfileSectionOverridesScoped drives scoped saves through the real
// v2 router and section handler over a real user store. It catches a route that
// drops listed_ids before the store, a merge refusal that answers anything but
// 422 at body.overrides with its own code, a refusal that still writes, and an
// admin route that ignores the list.
func TestReplaceProfileSectionOverridesScoped(t *testing.T) {
	const putPath = Prefix + "/profile/sections"
	ownerHeaders := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	handlerFor := scopedHandlerFor
	seedBuilt := seedBuiltOverrides

	t.Run("a present empty list keeps every saved row", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-owner")
		seedBuilt(t, store, "p-owner", "k1", "k2")
		before := storedOverrides(t, store, "p-owner")
		rec := do(t, handlerFor(t, store), http.MethodPut, putPath, `{"overrides":[],"listed_ids":[]}`, ownerHeaders)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body %s", rec.Code, rec.Body.String())
		}
		if after := storedOverrides(t, store, "p-owner"); !reflect.DeepEqual(after, before) {
			t.Errorf("stored set = %+v, want it unchanged: %+v", after, before)
		}
	})

	t.Run("a null list is refused", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-owner")
		seedBuilt(t, store, "p-owner", "k1")
		before := storedOverrides(t, store, "p-owner")
		doc := requireProblem(t, do(t, handlerFor(t, store), http.MethodPut, putPath, `{"overrides":[],"listed_ids":null}`, ownerHeaders), TypeValidationFailed)
		requireProblemAt(t, doc, "body.listed_ids", codeInvalidType)
		if after := storedOverrides(t, store, "p-owner"); !reflect.DeepEqual(after, before) {
			t.Errorf("stored set = %+v, want it unchanged: %+v", after, before)
		}
	})

	t.Run("a result over 500 entries is refused and nothing changes", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-owner")
		ids := make([]string, 499)
		for i := range ids {
			ids[i] = fmt.Sprintf("k%03d", i)
		}
		seedBuilt(t, store, "p-owner", ids...)
		before := storedOverrides(t, store, "p-owner")
		body := `{"listed_ids":[],"overrides":[{"section_id":"s-a","hidden":true},{"section_id":"s-b","hidden":true}]}`
		doc := requireProblem(t, do(t, handlerFor(t, store), http.MethodPut, putPath, body, ownerHeaders), TypeValidationFailed)
		requireProblemAt(t, doc, locationOverrides, codeOutOfRange)
		if after := storedOverrides(t, store, "p-owner"); !reflect.DeepEqual(after, before) {
			t.Errorf("stored set has %d entries after the refused save, want the %d it had", len(after), len(before))
		}
	})

	t.Run("the admin route keeps a row its list does not name", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-kid")
		if err := storetest.SaveSectionOverrides(t.Context(), store, "p-kid", "home", "", nil, []userstore.SectionOverride{{ID: "o-keep", SectionID: "s-keep", Hidden: true}}); err != nil {
			t.Fatalf("seed override: %v", err)
		}
		before := storedOverrides(t, store, "p-kid")
		path := Prefix + "/admin/users/7/profiles/p-kid/sections"
		rec := do(t, handlerFor(t, store), http.MethodPut, path, `{"overrides":[],"listed_ids":[]}`, bearer(adminToken))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body %s", rec.Code, rec.Body.String())
		}
		if after := storedOverrides(t, store, "p-kid"); !reflect.DeepEqual(after, before) {
			t.Errorf("stored set = %+v, want the unlisted entry kept: %+v", after, before)
		}
	})
}

// TestReplaceProfileSectionOverridesScopedRefusals drives the scoped saves the
// collision and required-id refusals decide, through the real v2 router and
// section handler over a real user store. It catches a refusal that is missing,
// answers another location or code, or still writes, one that also refuses a
// save it must keep, and an admin route that skips it.
func TestReplaceProfileSectionOverridesScopedRefusals(t *testing.T) {
	const putPath = Prefix + "/profile/sections"
	ownerHeaders := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	handlerFor := scopedHandlerFor
	seedBuilt := seedBuiltOverrides

	// requireRefusedUnchanged sends body and checks the 422 at location with
	// code and the stored page unchanged.
	requireRefusedUnchanged := func(t *testing.T, store userstore.UserStore, body, location, code string) {
		t.Helper()
		before := storedOverrides(t, store, "p-owner")
		doc := requireProblem(t, do(t, handlerFor(t, store), http.MethodPut, putPath, body, ownerHeaders), TypeValidationFailed)
		requireProblemAt(t, doc, location, code)
		if after := storedOverrides(t, store, "p-owner"); !reflect.DeepEqual(after, before) {
			t.Errorf("stored set = %+v, want it unchanged: %+v", after, before)
		}
	}

	t.Run("listing a built row's id is refused when a saved admin override has it as its section", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-owner")
		if err := storetest.SaveSectionOverrides(t.Context(), store, "p-owner", "home", "", nil, []userstore.SectionOverride{{ID: "o-admin", SectionID: "x", Hidden: true}}); err != nil {
			t.Fatalf("seed override: %v", err)
		}
		body := `{"listed_ids":["x"],"overrides":[{"id":"x","user_section_type":"recently_added","user_title":"Mine"}]}`
		requireRefusedUnchanged(t, store, body, locationListedIDs, codeDuplicate)
	})

	t.Run("listing an id is refused when a saved admin override and a saved built row share it", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-owner")
		if err := storetest.SaveSectionOverrides(t.Context(), store, "p-owner", "home", "", nil, []userstore.SectionOverride{
			{ID: "o-admin", SectionID: "x", Hidden: true},
			{ID: "x", IsUserAdded: true, UserSectionType: "recently_added", UserTitle: "Built x"},
		}); err != nil {
			t.Fatalf("seed overrides: %v", err)
		}
		requireRefusedUnchanged(t, store, `{"listed_ids":["x"],"overrides":[]}`, locationListedIDs, codeDuplicate)
	})

	t.Run("an id-less built row in a scoped save is refused and nothing changes", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-owner")
		seedBuilt(t, store, "p-owner", "k1")
		body := `{"listed_ids":[],"overrides":[{"id":"k2","user_section_type":"recently_added"},{"user_section_type":"recently_added","user_title":"No id"}]}`
		requireRefusedUnchanged(t, store, body, locationOverrides+"[1].id", codeRequired)
	})

	t.Run("an id-less admin write in a scoped save is kept", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-owner")
		rec := do(t, handlerFor(t, store), http.MethodPut, putPath, `{"listed_ids":[],"overrides":[{"section_id":"s-a","hidden":true}]}`, ownerHeaders)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body %s", rec.Code, rec.Body.String())
		}
		if after := storedOverrides(t, store, "p-owner"); len(after) != 1 || after[0].SectionID != "s-a" {
			t.Errorf("stored set = %+v, want the one admin override", after)
		}
	})

	t.Run("a whole-page save still gives an id-less built row an id", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-owner")
		rec := do(t, handlerFor(t, store), http.MethodPut, putPath, `{"overrides":[{"user_section_type":"recently_added","user_title":"No id"}]}`, ownerHeaders)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body %s", rec.Code, rec.Body.String())
		}
		if after := storedOverrides(t, store, "p-owner"); len(after) != 1 || after[0].ID == "" {
			t.Errorf("stored set = %+v, want one built row with a generated id", after)
		}
	})

	t.Run("the admin route refuses an id-less built row in a scoped save", func(t *testing.T) {
		store := newScopedSectionStore(t, "p-kid")
		path := Prefix + "/admin/users/7/profiles/p-kid/sections"
		doc := requireProblem(t, do(t, handlerFor(t, store), http.MethodPut, path, `{"listed_ids":[],"overrides":[{"user_section_type":"recently_added"}]}`, bearer(adminToken)), TypeValidationFailed)
		requireProblemAt(t, doc, locationOverrides+"[0].id", codeRequired)
		if after := storedOverrides(t, store, "p-kid"); len(after) != 0 {
			t.Errorf("stored set = %+v, want it empty", after)
		}
	})
}

// TestReplaceProfileSectionOverridesScopedListedAdminSectionDB is the refusal of
// a listed id that is an admin section of the page and a saved built row, with
// no override saved for the admin section. It catches a refusal that reads only
// the profile's saved overrides, and one that writes anyway.
func TestReplaceProfileSectionOverridesScopedListedAdminSectionDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	repo := sections.NewRepository(pool)
	admin, err := repo.Create(t.Context(), &sections.PageSection{Scope: "home", Title: "Admin row", SectionType: sections.SectionRecentlyAdded, ItemLimit: 20, Enabled: true, Config: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("create admin section: %v", err)
	}
	t.Cleanup(func() { mustExec(t, pool, `DELETE FROM page_sections WHERE id = $1`, admin.ID) })

	store := newScopedSectionStore(t, "p-owner")
	seedBuiltOverrides(t, store, "p-owner", admin.ID)
	before := storedOverrides(t, store, "p-owner")
	sectionHandler := handlers.NewSectionHandler(repo, nil)
	sectionHandler.StoreProvider = scopedSectionStores{store: store}
	body := fmt.Sprintf(`{"listed_ids":[%q],"overrides":[]}`, admin.ID)
	rec := do(t, scopedRouteHandler(t, sectionHandler), http.MethodPut, Prefix+"/profile/sections", body, with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	requireProblemAt(t, requireProblem(t, rec, TypeValidationFailed), locationListedIDs, codeDuplicate)
	if after := storedOverrides(t, store, "p-owner"); !reflect.DeepEqual(after, before) {
		t.Errorf("stored set = %+v, want it unchanged: %+v", after, before)
	}
}

// TestReplaceProfileSectionOverridesScopedAdminSectionDB is the refusal of a
// write that reuses a kept row's id, with the write naming an admin section that
// exists. It catches a refusal that the handler decides only for an unknown
// section, and one that writes anyway.
func TestReplaceProfileSectionOverridesScopedAdminSectionDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	library := seedLibrary(t, pool, fmt.Sprintf("scoped-override-dup-%d", time.Now().UnixNano()))
	t.Cleanup(func() { mustExec(t, pool, `DELETE FROM page_sections WHERE library_id = $1`, library) })
	repo := sections.NewRepository(pool)
	admin, err := repo.Create(t.Context(), &sections.PageSection{Scope: "library", LibraryID: &library, Title: "Admin row", SectionType: sections.SectionRecentlyAdded, ItemLimit: 20, Enabled: true, Config: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("create admin section: %v", err)
	}

	store := newScopedSectionStore(t, "p-owner")
	seedBuiltOverrides(t, store, "p-owner", "p")
	before := storedOverrides(t, store, "p-owner")
	sectionHandler := handlers.NewSectionHandler(repo, nil)
	sectionHandler.StoreProvider = scopedSectionStores{store: store}
	body := fmt.Sprintf(`{"listed_ids":[],"overrides":[{"id":"p","section_id":%q,"title":"Mine"}]}`, admin.ID)
	rec := do(t, scopedRouteHandler(t, sectionHandler), http.MethodPut, Prefix+"/profile/sections", body, with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	requireProblemAt(t, requireProblem(t, rec, TypeValidationFailed), locationOverrides, codeDuplicate)
	if after := storedOverrides(t, store, "p-owner"); !reflect.DeepEqual(after, before) {
		t.Errorf("stored set = %+v, want it unchanged: %+v", after, before)
	}
}
