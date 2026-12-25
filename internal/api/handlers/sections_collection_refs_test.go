package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore/pgstoretest"
)

// requireRefError fails unless err is a *SectionCollectionRefError at member,
// of the wrong type or not as wrongType says.
func requireRefError(t *testing.T, err error, member string, wrongType bool) {
	t.Helper()
	refErr, ok := errors.AsType[*SectionCollectionRefError](err)
	if !ok || refErr.Member != member || refErr.WrongType != wrongType {
		t.Fatalf("error = %v (%+v), want a reference error at %s with WrongType %v", err, refErr, member, wrongType)
	}
}

// A reference is accepted again only on the row that held it: the override
// of the same admin section, or the profile-built row with the same id. It
// catches a check that pools every reference the page held, which would let
// one row newly name a collection the profile cannot see because another row
// once held it.
func TestCheckWrittenCollectionsGrandfathersPerRow(t *testing.T) {
	store := pgstoretest.New(t, "p1", "p2")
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
