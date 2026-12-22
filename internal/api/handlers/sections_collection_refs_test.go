package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// An override of an admin section may send back the collections that
// section's own config names, even ones the profile cannot see: the
// administrator chose them, and clients resend a row's config unchanged. Any
// other new reference is still refused.
func TestCheckWrittenCollectionsAcceptsTheAdminSectionsOwnReferences(t *testing.T) {
	store := newAccountProfileStore(t, "refs", "p1")
	h := &SectionHandler{StoreProvider: accountStores{1: store}}
	adminSection := func(sectionID string) *sections.PageSection {
		if sectionID == "s-admin" {
			return &sections.PageSection{ID: sectionID, SectionType: sections.SectionCollection, Config: json.RawMessage(`{"user_collection_id":"c-admin"}`)}
		}
		return nil
	}
	check := func(writes ...SectionOverrideWrite) error {
		return h.sectionCollectionAccess(1, "p1", catalog.AccessFilter{}, nil).checkWrittenCollections(t.Context(), nil, writes, adminSection)
	}

	if err := check(SectionOverrideWrite{ID: "o1", SectionID: "s-admin", Hidden: true, Config: json.RawMessage(`{"user_collection_id":"c-admin"}`)}); err != nil {
		t.Fatalf("resending the admin section's own collection: %v, want accepted", err)
	}
	// An admin row naming a collection its section does not.
	requireRefError(t, check(SectionOverrideWrite{ID: "o1", SectionID: "s-admin", Config: json.RawMessage(`{"user_collection_id":"c-other"}`)}), "config.user_collection_id", false)
	// A profile-built row naming the admin section's collection.
	requireRefError(t, check(SectionOverrideWrite{ID: "k1", UserSectionType: "collection", UserConfig: json.RawMessage(`{"user_collection_id":"c-admin"}`)}), "user_config.user_collection_id", false)
}

// requireRefError fails unless err is a *SectionCollectionRefError at member,
// of the wrong type or not as wrongType says.
func requireRefError(t *testing.T, err error, member string, wrongType bool) {
	t.Helper()
	refErr, ok := errors.AsType[*SectionCollectionRefError](err)
	if !ok || refErr.Member != member || refErr.WrongType != wrongType {
		t.Fatalf("error = %v (%+v), want a reference error at %s with WrongType %v", err, refErr, member, wrongType)
	}
}

// Each reference member is read on its own, the way the row's fetcher reads
// it. It catches a check that skips a config whose sibling member has the
// wrong type, though the row still renders the collection the other member
// names, and one that misses a key the fetcher matches case-insensitively or
// an id a later null leaves in place.
func TestSectionCollectionRefsReadEachMemberAsTheRowDoes(t *testing.T) {
	store := newAccountProfileStore(t, "refs", "p1", "p2")
	own := createPersonalCollection(t, store, "p1", false)
	private := createPersonalCollection(t, store, "p2", false)
	h := &SectionHandler{StoreProvider: accountStores{1: store}}
	checkRow := func(config, rowType string, adminRow bool) error {
		a := h.sectionCollectionAccess(1, "p1", catalog.AccessFilter{}, nil)
		a.collections = stubLibraryCollections{"c-any": {ID: "c-any", Visibility: catalog.LibraryCollectionVisibilityVisible, LibraryIDs: []int{1}}}
		return a.check(t.Context(), 0, "config", json.RawMessage(config), rowType, adminRow, nil)
	}
	check := func(config string) error { return checkRow(config, "", false) }

	requireRefError(t, check(`{"user_collection_id":"`+private+`","library_collection_id":123}`), "config.library_collection_id", true)
	requireRefError(t, check(`{"library_collection_id":{},"user_collection_id":"`+own+`"}`), "config.library_collection_id", true)
	requireRefError(t, check(`{"User_Collection_ID":"`+private+`"}`), "config.user_collection_id", false)
	requireRefError(t, check(`{"user_collection_id":"`+private+`","user_collection_id":null}`), "config.user_collection_id", false)
	requireRefError(t, check(`{"collections":[{"user_collection_id":"`+own+`"},{"library_collection_id":5}]}`), "config.collections[1].library_collection_id", true)
	// An admin row of collections never shows a personal collection.
	requireRefError(t, checkRow(`{"collections":[{"user_collection_id":"`+own+`"}]}`, "", true), "config.collections[0].user_collection_id", false)
	// A row reads only the members its type renders: a collection row not
	// its collections list, a row of collections not its top-level ids, and
	// any other row neither.
	strayList := `{"user_collection_id":"` + own + `","collections":[{"user_collection_id":"` + private + `"}]}`
	strayTop := `{"user_collection_id":"` + private + `","collections":[{"user_collection_id":"` + own + `"}]}`
	for _, tc := range []struct{ config, rowType string }{
		{strayList, string(sections.SectionCollection)},
		{strayTop, string(sections.SectionCollectionPosters)},
		{strayTop, string(sections.SectionRecentlyAdded)},
	} {
		if err := checkRow(tc.config, tc.rowType, false); err != nil {
			t.Errorf("check(%s) as %s = %v, want accepted", tc.config, tc.rowType, err)
		}
	}
	requireRefError(t, checkRow(strayList, string(sections.SectionCollectionPosters), false), "config.collections[0].user_collection_id", false)
	// Of two ids, only the one the renderer reads counts: a collection row
	// reads the personal one, a list entry the server one.
	for _, config := range []string{
		`{"user_collection_id":null}`, `{"user_collection_id":"` + own + `"}`, `[1]`, `"x"`, `{"collections":"x"}`,
		`{"user_collection_id":"` + own + `","library_collection_id":"c-missing"}`,
		`{"collections":[{"library_collection_id":"c-any","user_collection_id":"` + private + `"}]}`,
	} {
		if err := check(config); err != nil {
			t.Errorf("check(%s) = %v, want accepted", config, err)
		}
	}
}

// A reference is accepted again only on the row that held it: the override
// of the same admin section, or the profile-built row with the same id. It
// catches a check that pools every reference the page held, which would let
// one row newly name a collection the profile cannot see because another row
// once held it.
func TestCheckWrittenCollectionsGrandfathersPerRow(t *testing.T) {
	store := newAccountProfileStore(t, "refs", "p1", "p2")
	private := createPersonalCollection(t, store, "p2", false)
	h := &SectionHandler{StoreProvider: accountStores{1: store}}
	named := `{"user_collection_id":"` + private + `"}`
	existing := []userstore.SectionOverride{
		{ID: "k1", IsUserAdded: true, UserSectionType: "collection", UserConfig: named},
		{ID: "o1", SectionID: "s1", Config: named},
		{ID: "o2", SectionID: "s2", Config: `{"library_collection_id":123}`},
	}
	check := func(writes ...SectionOverrideWrite) error {
		return h.sectionCollectionAccess(1, "p1", catalog.AccessFilter{}, nil).checkWrittenCollections(t.Context(), existing, writes, nil)
	}

	kept := []SectionOverrideWrite{
		{ID: "k1", UserSectionType: "collection", UserConfig: json.RawMessage(named)},
		{ID: "o1-new-id", SectionID: "s1", Config: json.RawMessage(named)},
		{ID: "o2", SectionID: "s2", Config: json.RawMessage(`{"library_collection_id":123}`)},
	}
	if err := check(kept...); err != nil {
		t.Fatalf("resending the saved rows: %v, want accepted", err)
	}
	requireRefError(t, check(append(kept, SectionOverrideWrite{ID: "k2", UserSectionType: "collection", UserConfig: json.RawMessage(named)})...), "user_config.user_collection_id", false)
	requireRefError(t, check(SectionOverrideWrite{ID: "o3", SectionID: "s3", Config: json.RawMessage(named)}), "config.user_collection_id", false)
	requireRefError(t, check(SectionOverrideWrite{ID: "o3", SectionID: "s3", Config: json.RawMessage(`{"library_collection_id":123}`)}), "config.library_collection_id", true)
}

// stubLibraryPage holds the rows of one library's page; other pages have none.
type stubLibraryPage struct {
	libraryID int
	stubSectionScopeLister
}

func (p *stubLibraryPage) ListByScopeAll(ctx context.Context, scope string, libraryID *int) ([]*sections.PageSection, error) {
	if scope != "library" || libraryID == nil || *libraryID != p.libraryID {
		return nil, nil
	}
	return p.stubSectionScopeLister.ListByScopeAll(ctx, scope, libraryID)
}

// An override may resend what its admin section names only when that
// section is a row of the page being saved. It catches a lookup that finds
// an admin section of another page by id, which would let a home-page
// override name any collection a library page's section names.
func TestSaveProfileOverridesReadsTheAdminSectionOfTheSavedPage(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid", "p-main")
	private := createPersonalCollection(t, store, "p-main", false)
	named := json.RawMessage(`{"user_collection_id":"` + private + `"}`)
	h := &SectionHandler{StoreProvider: accountStores{7: store}, sectionLister: &stubLibraryPage{libraryID: 5, stubSectionScopeLister: stubSectionScopeLister{all: []*sections.PageSection{
		{ID: "s-lib", Scope: "library", LibraryID: new(5), SectionType: sections.SectionCollection, Config: named, Enabled: true},
	}}}}
	writes := []SectionOverrideWrite{{ID: "o1", SectionID: "s-lib", Config: named}}
	save := func(q SectionOverridesQuery) error {
		return h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, nil, writes)
	}

	requireRefError(t, save(SectionOverridesQuery{UserID: 7, ProfileID: "p-kid", Scope: "home"}), "config.user_collection_id", false)
	requireRefError(t, save(SectionOverridesQuery{UserID: 7, ProfileID: "p-kid", Scope: "library", LibraryID: "6"}), "config.user_collection_id", false)
	if err := save(SectionOverridesQuery{UserID: 7, ProfileID: "p-kid", Scope: "library", LibraryID: "5"}); err != nil {
		t.Fatalf("resending the library page section's own collection on its page: %v, want accepted", err)
	}
}

type stubLibraryCollections map[string]*models.LibraryCollection

func (s stubLibraryCollections) GetByID(_ context.Context, id string) (*models.LibraryCollection, error) {
	if c, ok := s[id]; ok {
		return c, nil
	}
	return nil, catalog.ErrLibraryCollectionNotFound
}

type stubFolders []*models.MediaFolder

func (s stubFolders) List(context.Context) ([]*models.MediaFolder, error) { return s, nil }

// A server collection passes only where the row would show it: a collection
// row shows a hidden collection but not one whose only library is disabled;
// a row of collections shows neither, nor one with no library; on a library
// page both show only that library's collections. It catches a check that
// accepts a reference the row renders empty, and one stricter than the row.
func TestLibraryCollectionRefsFollowWhatTheRowShows(t *testing.T) {
	visible := catalog.LibraryCollectionVisibilityVisible
	collections := stubLibraryCollections{
		"c-on":     {ID: "c-on", Visibility: visible, LibraryIDs: []int{1}},
		"c-off":    {ID: "c-off", Visibility: visible, LibraryIDs: []int{2}},
		"c-hidden": {ID: "c-hidden", Visibility: "hidden", LibraryIDs: []int{1}},
		"c-three":  {ID: "c-three", Visibility: visible, LibraryIDs: []int{3}},
		"c-global": {ID: "c-global", Visibility: visible},
	}
	folders := stubFolders{{ID: 1, Enabled: true}, {ID: 2, Enabled: false}, {ID: 3, Enabled: true}}
	h := &SectionHandler{}
	check := func(libraries catalog.AccessFilter, page *int, config string) error {
		a := h.sectionCollectionAccess(1, "p1", libraries, page)
		a.collections, a.folders = collections, folders
		return a.check(t.Context(), 0, "config", json.RawMessage(config), "", false, nil)
	}
	scalar := func(id string) string { return `{"library_collection_id":"` + id + `"}` }
	list := func(id string) string { return `{"collections":[{"library_collection_id":"` + id + `"}]}` }
	unrestricted := catalog.AccessFilter{}
	onlyThree := catalog.AccessFilter{AllowedLibraryIDs: []int{3}}

	for _, tc := range []struct {
		name      string
		libraries catalog.AccessFilter
		page      *int
		config    string
		want      bool
	}{
		{"collection row, enabled library", unrestricted, nil, scalar("c-on"), true},
		{"collection row, disabled library", unrestricted, nil, scalar("c-off"), false},
		{"collection row, hidden collection", unrestricted, nil, scalar("c-hidden"), true},
		{"collection row, no library, unrestricted", unrestricted, nil, scalar("c-global"), true},
		{"collection row, no library, restricted", onlyThree, nil, scalar("c-global"), false},
		{"collection row, library not allowed", onlyThree, nil, scalar("c-on"), false},
		{"collection row, library allowed", onlyThree, nil, scalar("c-three"), true},
		{"collection row, missing", unrestricted, nil, scalar("c-missing"), false},
		// The row reads the id as stored, so a padded id names no collection.
		{"collection row, padded id", unrestricted, nil, scalar(" c-on"), false},
		{"collection row, this library page", unrestricted, new(1), scalar("c-on"), true},
		{"collection row, another library page", unrestricted, new(1), scalar("c-three"), false},
		{"row of collections, enabled library", unrestricted, nil, list("c-on"), true},
		{"row of collections, disabled library", unrestricted, nil, list("c-off"), false},
		{"row of collections, hidden collection", unrestricted, nil, list("c-hidden"), false},
		{"row of collections, no library", unrestricted, nil, list("c-global"), false},
		{"row of collections, another library page", unrestricted, new(1), list("c-three"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := check(tc.libraries, tc.page, tc.config)
			if tc.want && err != nil {
				t.Fatalf("check = %v, want accepted", err)
			}
			if !tc.want {
				if _, ok := errors.AsType[*SectionCollectionRefError](err); !ok {
					t.Fatalf("check = %v, want a reference error", err)
				}
			}
		})
	}
}

// The admin preview of a profile's row applies the save's new-row gate with
// the owning account's role, so it refuses what the save would: an
// admin-only recipe on an account that is not an admin, and a type no row
// may be added of. It catches a preview that answers for a row the
// administrator could never save onto the profile.
func TestPreviewAccountProfileSectionGatesAsANewRow(t *testing.T) {
	family := newAccountProfileStore(t, "family", "p-kid")
	fetcher := &recordingPreviewFetcher{}
	h := &SectionHandler{StoreProvider: accountStores{7: family}, previewFetcher: fetcher}
	q := SectionOverridesQuery{UserID: 7, ProfileID: "p-kid"}
	preview := func(sectionType, config string) error {
		_, err := h.PreviewAccountProfileSection(adminContext(), q, access.Scope{}, AdminSectionPreviewRequest{SectionType: sectionType, Config: json.RawMessage(config)})
		return err
	}

	if apiErr := requireAPIStatus(t, preview("admin_curated_list", `{"item_ids":["a"]}`), http.StatusForbidden); apiErr.Code != "custom_disabled" {
		t.Errorf("admin-only recipe refused with %q, want custom_disabled", apiErr.Code)
	}
	if apiErr := requireAPIStatus(t, preview(string(sections.SectionNextUp), ""), http.StatusBadRequest); !strings.Contains(apiErr.Message, "cannot be added") {
		t.Errorf("next_up refused with %q, want the new-row refusal", apiErr.Message)
	}
	if fetcher.calls != 0 {
		t.Errorf("a refused preview reached the fetcher %d times", fetcher.calls)
	}
}
