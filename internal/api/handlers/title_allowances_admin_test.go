package handlers

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// An administrator acting on an account through the admin API is judged by
// that account: a title outside the account's libraries is refused as it is
// for the household manager (not found), however wide the administrator's
// own access, and one the account reaches but the profile does not is
// no_library_access. The household-manager check and PIN do not apply, and a
// live collection is one the account's primary profile created.
func TestAccountAdminAllowancesJudgeTheAccount(t *testing.T) {
	ctx := context.Background()
	base := newHouseholdTestStore(t)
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

// An administrator copying a maturity-limited profile's collection keeps its
// unrated titles when the server lets unrated titles through
// (access.unrated_content): the copy intersects the administrator's side
// with the owner's limits and keeps the administrator's unrated decision.
func TestAccountAdminCollectionCopyKeepsUnratedTitles(t *testing.T) {
	ctx := context.Background()
	base := newHouseholdTestStore(t)
	for _, p := range []userstore.Profile{
		{ID: "parent", Name: "Parent"},
		{ID: "kid", Name: "Kid", MaxContentRating: "PG"},
		{ID: "teen", Name: "Teen", MaxContentRating: "PG-13"},
	} {
		if err := base.CreateProfile(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	collection, err := base.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: "teen", Name: "Teen's list", CollectionType: "manual", IsShared: true})
	if err != nil {
		t.Fatal(err)
	}
	repo := unratedItemRepo{libraryItemRepo{
		markItemRepo: markItemRepo{items: map[string]*models.MediaItem{
			"movie:unrated": {ContentID: "movie:unrated", Type: "movie"},
			"movie:pg":      {ContentID: "movie:pg", Type: "movie", ContentRating: "PG"},
		}},
		library: map[string]int{"movie:unrated": 1, "movie:pg": 1},
	}}
	store := &memoryAllowances{titles: map[string]bool{}, candidates: []string{"movie:unrated", "movie:pg"}}
	h := NewTitleAllowanceHandler(
		NewPersonalDataHandler(testUserStoreProvider{store: base}, repo),
		unratedScopes{libraryScopes{libraries: map[string][]int{"": {1}, "kid": {1}}}}, store,
	).WithCollectionOwners(ratedOwners{"teen": "PG-13"})
	admin := AllowanceActor{UserID: 1, AccountAdmin: true, Viewer: PersonalListViewer{UserID: 1, ProfileID: "kid"}}

	added, err := h.AllowCollectionTitles(ctx, admin, "kid", collection.ID)
	if err != nil || added != 2 || !slices.Equal(store.copied, []string{"movie:unrated", "movie:pg"}) {
		t.Fatalf("AllowCollectionTitles = %d, %v; copied %v; want both titles, the unrated one included", added, err, store.copied)
	}
}

// unratedScopes resolves every scope with the server letting unrated titles
// through.
type unratedScopes struct{ libraryScopes }

func (s unratedScopes) Resolve(ctx context.Context, in access.ResolveInput) (access.Scope, error) {
	scope, err := s.libraryScopes.Resolve(ctx, in)
	scope.AllowUnratedContent = true
	return scope, err
}

// unratedItemRepo also hides a title with no rating under a ceiling unless the
// filter lets unrated titles through.
type unratedItemRepo struct{ libraryItemRepo }

func (r unratedItemRepo) EnsureAccessible(ctx context.Context, id string, filter catalog.AccessFilter) error {
	if err := r.libraryItemRepo.EnsureAccessible(ctx, id, filter); err != nil {
		return err
	}
	if filter.MaxContentRating != "" && r.items[id].ContentRating == "" && !filter.AllowUnratedContent {
		return catalog.ErrItemNotFound
	}
	return nil
}

func (r unratedItemRepo) EnsureAccessibleIDs(ctx context.Context, ids []string, filter catalog.AccessFilter) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = r.EnsureAccessible(ctx, id, filter) == nil
	}
	return out, nil
}

// ratedOwners gives each collection owner a rating ceiling.
type ratedOwners map[string]string

func (o ratedOwners) OwnerFilter(_ context.Context, _ int, ownerProfileID string) (catalog.AccessFilter, error) {
	return catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: o[ownerProfileID]}}, nil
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
