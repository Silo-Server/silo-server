package storetest

import (
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// RunProfileExcludedTags checks that a profile's excluded custom tags
// round-trip through create, get, list and update, and that an update to
// an empty list clears them.
func RunProfileExcludedTags(t *testing.T, newStore func(*testing.T) userstore.UserStore) {
	const parent, kid, scary = "tags-parent", "tags-kid", "Scary"
	ctx := t.Context()
	store := newStore(t)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: parent, Name: "Tags parent"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: kid, Name: "Kid", ExcludedTags: []string{"Gore", "Late night"}}); err != nil {
		t.Fatal(err)
	}
	tagsOf := func(id string) []string {
		t.Helper()
		p, err := store.GetProfile(ctx, id)
		if err != nil || p == nil {
			t.Fatalf("GetProfile(%s) = %+v, %v", id, p, err)
		}
		return p.ExcludedTags
	}
	if got := tagsOf(parent); len(got) != 0 {
		t.Fatalf("a profile created without tags excludes %v", got)
	}
	if got := tagsOf(kid); !slices.Equal(got, []string{"Gore", "Late night"}) {
		t.Fatalf("created excluded tags = %v", got)
	}
	listed, err := store.ListProfiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range listed {
		if want := p.ID == kid; (len(p.ExcludedTags) == 2) != want {
			t.Fatalf("ListProfiles = %+v; want only the kid excluding two tags", listed)
		}
	}

	for _, want := range [][]string{{scary}, {}} {
		tags := want
		if err := store.UpdateProfile(ctx, kid, userstore.UpdateProfileInput{ExcludedTags: &tags}); err != nil {
			t.Fatal(err)
		}
		if got := tagsOf(kid); !slices.Equal(got, want) && (len(got) != 0 || len(want) != 0) {
			t.Fatalf("excluded tags after update to %v = %v", want, got)
		}
	}
	// An update that leaves the member out keeps the tags.
	tags := []string{scary}
	if err := store.UpdateProfile(ctx, kid, userstore.UpdateProfileInput{ExcludedTags: &tags}); err != nil {
		t.Fatal(err)
	}
	name := "Kiddo"
	if err := store.UpdateProfile(ctx, kid, userstore.UpdateProfileInput{Name: &name}); err != nil {
		t.Fatal(err)
	}
	if got := tagsOf(kid); !slices.Equal(got, []string{scary}) {
		t.Fatalf("a rename changed the excluded tags to %v", got)
	}
}
