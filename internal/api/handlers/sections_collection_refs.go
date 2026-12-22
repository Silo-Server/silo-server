package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A section row can name collections in its config: a collection row's
// library_collection_id or user_collection_id, and each entry of a row of
// collections. A row naming one the profile cannot see renders empty, so a
// save or a preview refuses it instead.

// SectionCollectionRefError refuses a section row that names a collection the
// profile cannot see: a personal collection that is neither the profile's own
// nor shared on its login, or a server collection that does not exist or that
// the row would not show (see sectionCollectionAccess.libraryVisible). Index
// is the row in the save (-1 for a preview) and Member the reference's path
// inside the row, such as "user_config.collections[1].user_collection_id".
// WrongType is set when the member holds a value that is not a string, which
// names no collection.
type SectionCollectionRefError struct {
	Index     int
	Member    string
	WrongType bool
}

func (e *SectionCollectionRefError) Error() string {
	if e.WrongType {
		return "a collection reference in the section config is not a string"
	}
	return "the section names a collection that does not exist or that the profile cannot see"
}

// sectionCollectionRef is one collection a section config names, at path
// inside the config.
type sectionCollectionRef struct {
	path string
	// key is the reference's kind and id, the same for the same collection
	// wherever a config names it. A reference of the wrong type is keyed by
	// its path instead.
	key string
	id  string
	// personal is true for a personal collection, false for a server one.
	personal bool
	// inList is true for an entry of a row of collections' list, which
	// shows a server collection by other rules than a collection row does.
	inList bool
	// adminRow is true for a personal collection in the list of an admin
	// page row of collections, which never shows one.
	adminRow bool
	// wrongType is true when the member is present with a value that is not
	// a string.
	wrongType bool
}

const (
	refLibraryCollectionID = "library_collection_id"
	refUserCollectionID    = "user_collection_id"
)

// sectionCollectionRefsOf lists the collections config names, each member
// read on its own as the row's renderer reads it, so a sibling of the wrong
// type cannot hide a reference. rowType is the row's section type: a
// collection row reads only the ids at the top of its config, a row of
// collections only its collections list, and any other row neither, so only
// those ids are references; an empty rowType (a row whose type is unknown)
// reads both. A member of the wrong type is listed wherever it is, since it
// names no collection on any row. adminRow is set for the config of an admin
// page row (an override of an admin section), whose row of collections never
// shows a personal collection (sections.CollectionCardScope.AdminRow). A
// config that is not a JSON object names none here; the recipe check reports
// it.
func sectionCollectionRefsOf(config json.RawMessage, rowType string, adminRow bool) []sectionCollectionRef {
	if !isJSONObject(config) {
		return nil
	}
	refs := collectionRefsIn(nil, config, "", false, adminRow)
	var list struct {
		Collections []json.RawMessage `json:"collections"`
	}
	// A collections member that is not a list holds no references; a row of
	// collections whose list does not parse shows nothing.
	_ = json.Unmarshal(config, &list)
	for i, entry := range list.Collections {
		if isJSONObject(entry) {
			refs = collectionRefsIn(refs, entry, "collections["+strconv.Itoa(i)+"].", true, adminRow)
		}
	}
	if rowType == "" {
		return refs
	}
	readsTop := rowType == string(sections.SectionCollection)
	readsList := sections.HoldsCollections(sections.SectionType(rowType))
	return slices.DeleteFunc(refs, func(ref sectionCollectionRef) bool {
		reads := readsTop
		if ref.inList {
			reads = readsList
		}
		return !ref.wrongType && !reads
	})
}

// collectionRefsIn appends the references the JSON object holds, at prefix.
// The ids are decoded as the row fetchers decode them
// (sections.ParseCollectionConfig and sections.ParseCollectionPostersConfig
// read into string fields and ignore the error): keys match
// case-insensitively, a later null or value of the wrong type leaves an
// earlier id in place, and a member of the wrong type does not stop its
// sibling from being read. A member whose last value is neither a string nor
// null is also a reference of the wrong type.
//
// Of two ids the object holds, only the one its renderer reads is a
// reference: a collection row (sections.Fetcher's fetchCollection) reads a
// non-blank user_collection_id and else library_collection_id, as stored, not
// trimmed; an entry of a row of collections (CollectionRowCards) reads a
// non-blank library_collection_id and else user_collection_id, both trimmed.
func collectionRefsIn(refs []sectionCollectionRef, object json.RawMessage, prefix string, inList, adminRow bool) []sectionCollectionRef {
	var ids struct {
		Library string `json:"library_collection_id"`
		User    string `json:"user_collection_id"`
	}
	_ = json.Unmarshal(object, &ids)
	var raw struct {
		Library json.RawMessage `json:"library_collection_id"`
		User    json.RawMessage `json:"user_collection_id"`
	}
	_ = json.Unmarshal(object, &raw)
	for _, m := range [...]struct {
		name string
		raw  json.RawMessage
	}{{refLibraryCollectionID, raw.Library}, {refUserCollectionID, raw.User}} {
		if m.raw != nil && json.Unmarshal(m.raw, new(string)) != nil {
			path := prefix + m.name
			refs = append(refs, sectionCollectionRef{path: path, key: "wrong_type\x00" + path, wrongType: true})
		}
	}
	library, user := strings.TrimSpace(ids.Library), strings.TrimSpace(ids.User)
	switch {
	case inList && library != "":
		// A list entry's server collection shows by the list rules, so it
		// is keyed apart from the same collection in a collection row.
		refs = append(refs, sectionCollectionRef{path: prefix + refLibraryCollectionID, key: refLibraryCollectionID + "\x00list\x00" + library, id: library, inList: true})
	case user != "":
		ref := sectionCollectionRef{path: prefix + refUserCollectionID, key: refUserCollectionID + "\x00" + user, id: user, personal: true, inList: inList}
		if inList && adminRow {
			ref.key += "\x00admin"
			ref.adminRow = true
		}
		refs = append(refs, ref)
	case !inList && library != "":
		refs = append(refs, sectionCollectionRef{path: prefix + refLibraryCollectionID, key: refLibraryCollectionID + "\x00" + ids.Library, id: ids.Library})
	}
	return refs
}

func isJSONObject(raw json.RawMessage) bool {
	var members map[string]json.RawMessage
	return len(raw) > 0 && json.Unmarshal(raw, &members) == nil && members != nil
}

// storedOverrideConfig is the config a stored override's row runs, read the
// way the resolver reads it: a profile-built row's user_config, else its
// legacy config.
func storedOverrideConfig(o userstore.SectionOverride) string {
	if o.SectionID == "" && o.UserConfig != "" {
		return o.UserConfig
	}
	return o.Config
}

// writeOverrideConfig is the config a written override's row runs, with the
// member it was sent in.
func writeOverrideConfig(o SectionOverrideWrite) (json.RawMessage, string) {
	if o.SectionID == "" && len(o.UserConfig) > 0 {
		return o.UserConfig, "user_config"
	}
	return o.Config, "config"
}

// overrideRowKey is the row an override customizes on its page: the admin
// section it overrides, or, for a row the profile built, its own id. Empty
// for a new profile-built row, which has no id yet.
func overrideRowKey(sectionID, id string) string {
	if sectionID != "" {
		return "section\x00" + sectionID
	}
	if id == "" {
		return ""
	}
	return "row\x00" + id
}

// libraryFolderLister is the read the check makes of *catalog.FolderRepository.
type libraryFolderLister interface {
	List(context.Context) ([]*models.MediaFolder, error)
}

// sectionCollectionAccess answers whether one profile may see the collections
// section rows name, reading each collection once.
type sectionCollectionAccess struct {
	h         *SectionHandler
	userID    int
	profileID string
	// libraries is the profile's library access, including the libraries it
	// hid from its own browsing: a hidden library is a browsing preference,
	// not an access limit.
	libraries catalog.AccessFilter
	// page is the library page the rows are on, nil for Home.
	page        *int
	collections collectionPreferenceLibraryReader
	folders     libraryFolderLister
	store       userstore.UserStore
	// enabled holds the enabled libraries once read.
	enabled map[int]bool
	seen    map[string]bool
}

func (h *SectionHandler) sectionCollectionAccess(userID int, profileID string, libraries catalog.AccessFilter, page *int) *sectionCollectionAccess {
	a := &sectionCollectionAccess{h: h, userID: userID, profileID: profileID, libraries: libraries, page: page, seen: map[string]bool{}}
	if h.CollectionRepo != nil {
		a.collections = h.CollectionRepo
	}
	if h.FolderRepo != nil {
		a.folders = h.FolderRepo
	}
	return a
}

// pageLibrary is the library of q's page, nil for Home. q has passed the
// page check, so its library id parses.
func pageLibrary(q SectionOverridesQuery) *int {
	id, err := overrideLibraryID(q.Scope, q.LibraryID)
	if err != nil || id == 0 {
		return nil
	}
	return &id
}

// check refuses the first collection config names that the profile cannot
// see, or that is not a string, as a *SectionCollectionRefError at index and
// member, skipping the references grandfathered holds. rowType and adminRow
// describe the row; see sectionCollectionRefsOf.
func (a *sectionCollectionAccess) check(ctx context.Context, index int, member string, config json.RawMessage, rowType string, adminRow bool, grandfathered map[string]bool) error {
	for _, ref := range sectionCollectionRefsOf(config, rowType, adminRow) {
		if grandfathered[ref.key] {
			continue
		}
		if ref.wrongType {
			return &SectionCollectionRefError{Index: index, Member: member + "." + ref.path, WrongType: true}
		}
		ok, err := a.visible(ctx, ref)
		if err != nil {
			return err
		}
		if !ok {
			return &SectionCollectionRefError{Index: index, Member: member + "." + ref.path}
		}
	}
	return nil
}

// visible reports whether the row would show the collection ref names to the
// profile. ref.key already tells the visibility rules apart, so each key is
// read once.
func (a *sectionCollectionAccess) visible(ctx context.Context, ref sectionCollectionRef) (bool, error) {
	if ref.adminRow {
		return false, nil
	}
	if ok, done := a.seen[ref.key]; done {
		return ok, nil
	}
	var ok bool
	var err error
	if ref.personal {
		ok, err = a.personalVisible(ctx, ref.id)
	} else {
		ok, err = a.libraryVisible(ctx, ref.id, ref.inList)
	}
	if err != nil {
		return false, err
	}
	a.seen[ref.key] = ok
	return ok, nil
}

// personalVisible reports whether the personal collection id is the
// profile's own or shared on its login, as the section fetcher requires.
func (a *sectionCollectionAccess) personalVisible(ctx context.Context, id string) (bool, error) {
	if a.store == nil {
		if a.h.StoreProvider == nil {
			return false, apiError(http.StatusInternalServerError, "internal_error", "User store not available")
		}
		store, err := a.h.StoreProvider.ForUser(ctx, a.userID)
		if err != nil {
			return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
		}
		a.store = store
	}
	collection, err := a.store.GetCollection(ctx, id)
	if errors.Is(err, userstore.ErrCollectionNotFound) {
		return false, nil
	}
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to load collection")
	}
	return collection.VisibleTo(a.profileID), nil
}

// libraryVisible reports whether the row would show the server collection id
// to the profile, by the rule the row's fetcher applies:
//
//   - A collection row (sections.Fetcher's fetchCollection) reads the
//     collection by id, hidden ones included, and shows its titles in the
//     libraries the profile may open. It needs an enabled library the
//     profile may access that holds the collection; one with no library
//     scope is open to an unrestricted profile only, as
//     catalog.CanAccessLibraryCollection decides.
//   - An entry of a row of collections (CollectionRowCards) shows only a
//     collection the collection lists show (visibility "visible") that an
//     enabled library the profile may access holds; one with no library
//     scope never shows there.
//
// On a library page both show only what the page's library holds. The
// profile's hidden libraries count as accessible, and the titles a profile
// sees in a collection do not count: both change without the row changing.
// Without a collection repository it answers true, the check it cannot make.
func (a *sectionCollectionAccess) libraryVisible(ctx context.Context, id string, inList bool) (bool, error) {
	if a.collections == nil {
		return true, nil
	}
	collection, err := a.collections.GetByID(ctx, id)
	if errors.Is(err, catalog.ErrLibraryCollectionNotFound) {
		return false, nil
	}
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to load collection")
	}
	if inList && collection.Visibility != catalog.LibraryCollectionVisibilityVisible {
		return false, nil
	}
	libraries := slices.Clone(collection.LibraryIDs)
	if collection.LibraryID > 0 && !slices.Contains(libraries, collection.LibraryID) {
		libraries = append(libraries, collection.LibraryID)
	}
	if len(libraries) == 0 {
		return !inList && a.libraries.AllowedLibraryIDs == nil, nil
	}
	if a.page != nil {
		if !slices.Contains(libraries, *a.page) {
			return false, nil
		}
		libraries = []int{*a.page}
	}
	for _, library := range libraries {
		if !filterCanAccessLibrary(a.libraries, library) {
			continue
		}
		enabled, err := a.libraryEnabled(ctx, library)
		if err != nil {
			return false, err
		}
		if enabled {
			return true, nil
		}
	}
	return false, nil
}

// libraryEnabled reports whether the library exists and is enabled. Without
// a folder repository it answers true, the check it cannot make.
func (a *sectionCollectionAccess) libraryEnabled(ctx context.Context, id int) (bool, error) {
	if a.folders == nil {
		return true, nil
	}
	if a.enabled == nil {
		folders, err := a.folders.List(ctx)
		if err != nil {
			return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to load libraries")
		}
		a.enabled = make(map[int]bool, len(folders))
		for _, folder := range folders {
			if folder != nil && folder.Enabled {
				a.enabled[folder.ID] = true
			}
		}
	}
	return a.enabled[id], nil
}

// load answers visibility for every collection writes name, so
// checkWrittenCollections reads nothing: it runs inside the store's
// transaction, which must not wait for a second connection.
func (a *sectionCollectionAccess) load(ctx context.Context, writes []SectionOverrideWrite) error {
	if a == nil {
		return nil
	}
	for _, o := range writes {
		config, _ := writeOverrideConfig(o)
		for _, ref := range sectionCollectionRefsOf(config, "", o.SectionID != "") {
			if ref.wrongType {
				continue
			}
			if _, err := a.visible(ctx, ref); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkWrittenCollections refuses a save whose rows name a collection the
// profile cannot see. A row may keep naming what the same row named when the
// page was last saved (the admin section it overrides, or the profile-built
// row with the same id): a saved row whose collection was deleted or whose
// library the profile lost renders empty, and refusing it would refuse every
// later save of the page from a client that sends its rows back. What one row
// held does not carry to another. An override of an admin section may also
// name what that section's own config names: the administrator chose those
// collections, and a client may send the row's config back unchanged.
// adminSection answers the admin section with that id on the save's page, nil
// when the page has none: an override runs its admin section's type, and a
// profile-built row its own recipe.
//
// A nil a checks nothing: the profile's own save passes nil.
func (a *sectionCollectionAccess) checkWrittenCollections(ctx context.Context, existing []userstore.SectionOverride, writes []SectionOverrideWrite, adminSection func(sectionID string) *sections.PageSection) error {
	if a == nil {
		return nil
	}
	baseOf := func(sectionID string) *sections.PageSection {
		if sectionID == "" || adminSection == nil {
			return nil
		}
		return adminSection(sectionID)
	}
	saved := map[string]map[string]bool{}
	for _, o := range existing {
		row := overrideRowKey(o.SectionID, o.ID)
		if row == "" {
			continue
		}
		base := baseOf(o.SectionID)
		rowType := userAddedRecipe(o)
		if o.SectionID != "" {
			rowType = sectionTypeOf(base)
		}
		for _, ref := range sectionCollectionRefsOf(json.RawMessage(storedOverrideConfig(o)), rowType, o.SectionID != "") {
			if saved[row] == nil {
				saved[row] = map[string]bool{}
			}
			saved[row][ref.key] = true
		}
	}
	for i, o := range writes {
		base := baseOf(o.SectionID)
		rowType := o.UserSectionType
		if rowType == "" {
			rowType = o.SectionType
		}
		if o.SectionID != "" {
			rowType = sectionTypeOf(base)
		}
		accepted := withAdminSectionRefs(saved[overrideRowKey(o.SectionID, o.ID)], base)
		config, member := writeOverrideConfig(o)
		if err := a.check(ctx, i, member, config, rowType, o.SectionID != "", accepted); err != nil {
			return err
		}
	}
	return nil
}

// sectionTypeOf is the type of the admin section an override runs, empty
// when its page holds none (the override never renders, and every member is
// read).
func sectionTypeOf(base *sections.PageSection) string {
	if base == nil {
		return ""
	}
	return string(base.SectionType)
}

// withAdminSectionRefs adds to a row's accepted references what the admin
// section it overrides (nil for none) names in its own config, leaving
// accepted unchanged.
func withAdminSectionRefs(accepted map[string]bool, base *sections.PageSection) map[string]bool {
	if base == nil {
		return accepted
	}
	refs := sectionCollectionRefsOf(base.Config, string(base.SectionType), true)
	if len(refs) == 0 {
		return accepted
	}
	out := maps.Clone(accepted)
	if out == nil {
		out = make(map[string]bool, len(refs))
	}
	for _, ref := range refs {
		out[ref.key] = true
	}
	return out
}
