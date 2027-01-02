package storetest

import (
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// RunCollectionUpdateRefusals pins the errors handlers turn into a 403 and a
// 404: an update by a profile that did not create the collection, and one of a
// collection that does not exist.
func RunCollectionUpdateRefusals(t *testing.T, newStore func(*testing.T) userstore.UserStore) {
	store := newStore(t)
	ctx := t.Context()
	for _, id := range []string{"owner", "other"} {
		if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatalf("CreateProfile(%s): %v", id, err)
		}
	}
	c, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{
		CreatorProfileID: "owner", Name: "Mine", CollectionType: userstore.CollectionTypeManual, IsShared: true,
	})
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	name := "Changed"
	for _, tc := range []struct {
		profile, id string
		want        error
	}{
		{profile: "other", id: c.ID, want: userstore.ErrCollectionNotCreator},
		{profile: "owner", id: "missing", want: userstore.ErrCollectionNotFound},
	} {
		err := store.UpdateCollection(ctx, userstore.UpdateCollectionInput{ID: tc.id, RequestProfileID: tc.profile, Name: &name})
		if !errors.Is(err, tc.want) {
			t.Errorf("UpdateCollection(%s) by %s = %v, want %v", tc.id, tc.profile, err, tc.want)
		}
	}
	if got, err := store.GetCollection(ctx, c.ID); err != nil || got.Name != "Mine" {
		t.Errorf("collection after the refused update = %+v, %v; want its name kept", got, err)
	}
}
