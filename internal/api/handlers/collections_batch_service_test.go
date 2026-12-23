package handlers

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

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
