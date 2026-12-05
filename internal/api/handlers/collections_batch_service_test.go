package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// appendStore is lifecycleStore with a batch append over the titles it
// holds, recording what each append was asked to add.
type appendStore struct {
	*lifecycleStore
	held    []string
	appends [][]string
}

func (s *appendStore) AppendCollectionItems(_ context.Context, _ string, ids []string) ([]string, error) {
	s.appends = append(s.appends, ids)
	added := []string{}
	for _, id := range ids {
		if !slices.Contains(s.held, id) {
			s.held = append(s.held, id)
			added = append(added, id)
		}
	}
	return added, nil
}

type storeOnlyProvider struct {
	userstore.UserStoreProvider
	store userstore.UserStore
}

func (p storeOnlyProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}

// visibleReader answers the requested titles that exist within access, and
// records the access it was asked under.
type visibleReader struct {
	visible map[string]bool
	filter  catalog.AccessFilter
}

func (r *visibleReader) GetByIDsWithAccess(_ context.Context, ids []string, filter catalog.AccessFilter) ([]*models.MediaItem, error) {
	r.filter = filter
	var out []*models.MediaItem
	for _, id := range ids {
		if r.visible[id] {
			out = append(out, &models.MediaItem{ContentID: id})
		}
	}
	return out, nil
}

// A batch add skips the titles the profile cannot access instead of failing
// the rest, appends the others in request order in one write, reports the
// ones the collection already held, and changes nothing when repeated.
func TestPersonalCollectionBatchAddSkipsAndIsIdempotent(t *testing.T) {
	store := &appendStore{lifecycleStore: &lifecycleStore{collection: userstore.Collection{ID: "c", CreatorProfileID: "owner", CollectionType: "manual"}}, held: []string{"a"}}
	reader := &visibleReader{visible: map[string]bool{"a": true, "b": true, "c": true}}
	h := NewCollectionHandler(storeOnlyProvider{store: store})
	h.ItemReader = reader
	access := catalog.AccessFilter{UserID: 7, ProfileID: "owner", AllowedLibraryIDs: []int{3}}
	request := []string{"b", "hidden", "a", "c"}

	got, err := h.AddPersonalCollectionItemsWithAccess(t.Context(), 7, "owner", "c", request, access)
	if err != nil {
		t.Fatal(err)
	}
	want := PersonalCollectionBatchAddView{Added: []string{"b", "c"}, AlreadyPresent: []string{"a"}, Skipped: []PersonalCollectionBatchSkip{{ItemID: "hidden", Reason: CollectionBatchSkipNotFound}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("first add = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(store.appends, [][]string{{"b", "a", "c"}}) || !slices.Equal(reader.filter.AllowedLibraryIDs, []int{3}) {
		t.Fatalf("appends %v under %+v", store.appends, reader.filter)
	}

	again, err := h.AddPersonalCollectionItemsWithAccess(t.Context(), 7, "owner", "c", request, access)
	if err != nil {
		t.Fatal(err)
	}
	want = PersonalCollectionBatchAddView{Added: []string{}, AlreadyPresent: []string{"b", "a", "c"}, Skipped: want.Skipped}
	if !reflect.DeepEqual(again, want) || !slices.Equal(store.held, []string{"a", "b", "c"}) {
		t.Fatalf("repeat = %+v, held %v", again, store.held)
	}
}

// The batch add refuses whatever the single add refuses, for the whole
// request: a collection that is not manual (409) and another profile's
// shared collection (403). Neither reaches the store.
func TestPersonalCollectionBatchAddRefusesWhatTheSingleAddRefuses(t *testing.T) {
	for _, tc := range []struct {
		kind, creator string
		status        int
	}{
		{kind: "smart", creator: "owner", status: 409},
		{kind: "mdblist", creator: "owner", status: 409},
		{kind: "tmdb", creator: "owner", status: 409},
		{kind: "manual", creator: "other", status: 403},
	} {
		t.Run(tc.kind+"/"+tc.creator, func(t *testing.T) {
			store := &appendStore{lifecycleStore: &lifecycleStore{collection: userstore.Collection{ID: "c", CreatorProfileID: tc.creator, IsShared: true, CollectionType: tc.kind}}}
			h := NewCollectionHandler(storeOnlyProvider{store: store})
			h.ItemReader = &visibleReader{visible: map[string]bool{"a": true}}
			_, err := h.AddPersonalCollectionItemsWithAccess(t.Context(), 7, "owner", "c", []string{"a"}, catalog.AccessFilter{})
			if e, ok := errors.AsType[*APIError](err); !ok || e.Status != tc.status {
				t.Fatalf("err = %v, want %d", err, tc.status)
			}
			if len(store.appends) != 0 {
				t.Fatalf("a refused batch reached the store: %v", store.appends)
			}
		})
	}
}

// sortPrefStore lists saved sort preferences and answers the personal
// collections it holds.
type sortPrefStore struct {
	userstore.UserStore
	prefs       []userstore.CollectionSortPreference
	collections map[string]*userstore.Collection
}

func (s *sortPrefStore) ListCollectionSortPreferences(context.Context, string) ([]userstore.CollectionSortPreference, error) {
	return s.prefs, nil
}

func (s *sortPrefStore) GetCollection(_ context.Context, id string) (*userstore.Collection, error) {
	if c, ok := s.collections[id]; ok {
		return c, nil
	}
	return nil, userstore.ErrCollectionNotFound
}

type libraryCollectionsByID map[string]*models.LibraryCollection

func (l libraryCollectionsByID) GetByID(_ context.Context, id string) (*models.LibraryCollection, error) {
	if c, ok := l[id]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("scanning library collection: %w", pgx.ErrNoRows)
}

// The list keeps only the preferences the profile could save again: its
// watchlist and favorites, and the collections it can still open under its
// access. The others stay stored but are not listed.
func TestListPersonalCollectionSortPreferencesKeepsWhatTheProfileCanOpen(t *testing.T) {
	pref := func(kind, id, field, order string) userstore.CollectionSortPreference {
		return userstore.CollectionSortPreference{ProfileID: "owner", CollectionKind: kind, CollectionID: id, SortField: field, SortOrder: order}
	}
	store := &sortPrefStore{
		prefs: []userstore.CollectionSortPreference{
			pref("favorites", "personal", "title", "asc"),
			pref("library", "open", "year", "desc"),
			pref("library", "closed", "year", "desc"),
			pref("library", "gone", "title", "asc"),
			pref("user", "mine", "", ""),
			pref("user", "private", "title", "asc"),
			pref("user", "deleted", "title", "asc"),
			pref("watchlist", "personal", "added", "desc"),
		},
		collections: map[string]*userstore.Collection{
			"mine":    {ID: "mine", CreatorProfileID: "owner"},
			"private": {ID: "private", CreatorProfileID: "other"},
		},
	}
	h := NewCollectionHandler(storeOnlyProvider{store: store})
	h.LibraryCollections = libraryCollectionsByID{
		"open":   {ID: "open", Visibility: catalog.LibraryCollectionVisibilityVisible, LibraryIDs: []int{3}},
		"closed": {ID: "closed", Visibility: catalog.LibraryCollectionVisibilityVisible, LibraryIDs: []int{4}},
	}
	got, err := h.ListPersonalCollectionSortPreferences(t.Context(), 7, "owner", catalog.AccessFilter{AllowedLibraryIDs: []int{3}})
	if err != nil {
		t.Fatal(err)
	}
	want := []CollectionSortPreferenceResponse{
		{CollectionKind: "favorites", CollectionID: "personal", Field: "title", Order: "asc"},
		{CollectionKind: "library", CollectionID: "open", Field: "year", Order: "desc"},
		{CollectionKind: "user", CollectionID: "mine", Field: "", Order: ""},
		{CollectionKind: "watchlist", CollectionID: "personal", Field: "added", Order: "desc"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("preferences = %+v, want %+v", got, want)
	}
}

type failingLibraryCollections struct{}

func (failingLibraryCollections) GetByID(context.Context, string) (*models.LibraryCollection, error) {
	return nil, errors.New("connection reset")
}

// A collection the list cannot read for a reason other than its being gone
// fails the list: a tool copying the list must not get it short by one.
func TestListPersonalCollectionSortPreferencesFailsOnAReadError(t *testing.T) {
	store := &sortPrefStore{prefs: []userstore.CollectionSortPreference{
		{ProfileID: "owner", CollectionKind: "library", CollectionID: "open", SortField: "year", SortOrder: "desc"},
	}}
	h := NewCollectionHandler(storeOnlyProvider{store: store})
	h.LibraryCollections = failingLibraryCollections{}
	got, err := h.ListPersonalCollectionSortPreferences(t.Context(), 7, "owner", catalog.AccessFilter{})
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusInternalServerError {
		t.Fatalf("list = %+v, %v; want 500", got, err)
	}
}
