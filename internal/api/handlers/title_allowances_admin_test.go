package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore/pgstoretest"
)

// An administrator acting on an account through the admin API is judged by
// that account: a title outside the account's libraries is refused as it is
// for the household manager (not found), however wide the administrator's
// own access, and one the account reaches but the profile does not is
// no_library_access. The household-manager check and PIN do not apply, and a
// live collection is one the account's primary profile created.
func TestAccountAdminAllowancesJudgeTheAccount(t *testing.T) {
	ctx := context.Background()
	base := pgstoretest.New(t)
	for _, p := range []userstore.Profile{
		{ID: "parent", Name: "Parent"}, // the first profile is the primary
		{ID: "kid", Name: "Kid", MaxContentRating: "PG"},
		{ID: "teen", Name: "Teen"},
	} {
		if err := base.CreateProfile(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	store := &memoryAllowances{titles: map[string]bool{}}
	repo := libraryItemRepo{
		markItemRepo: markItemRepo{items: map[string]*models.MediaItem{
			"movie:r":       {ContentID: "movie:r", Type: "movie", ContentRating: "R"},
			"movie:other":   {ContentID: "movie:other", Type: "movie", ContentRating: "R"},
			"movie:outside": {ContentID: "movie:outside", Type: "movie", ContentRating: "R"},
		}},
		library: map[string]int{"movie:r": 1, "movie:other": 2, "movie:outside": 3},
	}
	// The account reaches libraries 1 and 2 (its account-level scope, the
	// empty profile); the kid only library 1.
	h := NewTitleAllowanceHandler(
		NewPersonalDataHandler(testUserStoreProvider{store: base}, repo),
		libraryScopes{libraries: map[string][]int{"": {1, 2}, "kid": {1}}},
		store,
	).WithServerCollections(memoryServerCollections{
		"srv-in":      {ID: "srv-in", Title: "In", CollectionType: "manual", Visibility: "visible", LibraryIDs: []int{2}},
		"srv-outside": {ID: "srv-outside", Title: "Outside", CollectionType: "manual", Visibility: "visible", LibraryIDs: []int{3}},
		"srv-hidden":  {ID: "srv-hidden", Title: "Hidden", CollectionType: "manual", Visibility: "hidden", LibraryIDs: []int{1}},
	})
	household := AllowanceActor{UserID: 1, ActiveProfileID: "parent", VerifyProfile: func(*userstore.Profile) error { return nil },
		Viewer: PersonalListViewer{Access: catalog.AccessFilter{AllowedLibraryIDs: []int{1, 2}}}}
	// No acting profile, no verifier, and a viewer that sees everything:
	// none of them may decide what can be allowed.
	admin := AllowanceActor{UserID: 1, AccountAdmin: true, Viewer: PersonalListViewer{UserID: 1, ProfileID: "kid"}}

	for item, want := range map[string]int{"movie:outside": 404, "movie:other": 422} {
		got, householdGot := allowanceStatus(h.SetTitleAllowance(ctx, admin, "kid", item, true)), allowanceStatus(h.SetTitleAllowance(ctx, household, "kid", item, true))
		if got != want || got != householdGot {
			t.Errorf("allowing %s: admin %d, household %d; want %d for both", item, got, householdGot, want)
		}
	}
	if err := h.SetTitleAllowance(ctx, admin, "kid", "movie:r", true); err != nil || !store.titles["kid/movie:r"] {
		t.Fatalf("admin allow = %v; allowances %v", err, store.titles)
	}

	states, err := h.TitleAllowanceStates(ctx, admin, "movie:r")
	if err != nil || len(states) != 3 {
		t.Fatalf("admin states = %v, %v; want every profile, the primary included", states, err)
	}

	byParent, err := base.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: "parent", Name: "Parent's", CollectionType: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	byTeen, err := base.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: "teen", Name: "Teen's", CollectionType: "manual", IsShared: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.SetCollectionAllowance(ctx, admin, "kid", byParent.ID, true); err != nil {
		t.Fatalf("allowing the primary profile's collection: %v", err)
	}
	if got := allowanceStatus(h.SetCollectionAllowance(ctx, admin, "kid", byTeen.ID, true)); got != 422 {
		t.Fatalf("allowing another profile's collection = %d, want 422 collection_not_live", got)
	}
	if err := h.SetServerCollectionAllowance(ctx, admin, "kid", "srv-in", true); err != nil || !store.serverCollections["kid/srv-in"] {
		t.Fatalf("admin allow visible server collection = %v; store %v", err, store.serverCollections)
	}
	for _, id := range []string{"srv-outside", "srv-hidden"} {
		if got := allowanceStatus(h.SetServerCollectionAllowance(ctx, admin, "kid", id, true)); got != 404 {
			t.Fatalf("admin allow %s = %d, want 404", id, got)
		}
	}
}

func allowanceStatus(err error) int {
	if err == nil {
		return 200
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status
	}
	return -1
}
