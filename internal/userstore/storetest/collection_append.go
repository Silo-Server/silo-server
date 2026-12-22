package storetest

import (
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// RunCollectionAppend checks that a batch append adds only the titles the
// collection lacks, after its last one and in the order given, leaves the
// members it holds where they are, and refuses a collection that is gone.
func RunCollectionAppend(t *testing.T, store userstore.UserStore) {
	t.Helper()
	ctx := t.Context()
	appender, ok := store.(userstore.CollectionItemsAppender)
	if !ok {
		t.Fatal("store does not implement batch append")
	}
	const heldA, heldB, newZ, newA = "held-a", "held-b", "new-z", "new-a"
	collection, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: "append-owner", Name: "Append", CollectionType: userstore.CollectionTypeManual})
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{heldA, heldB} {
		if err := store.AddCollectionItem(ctx, collection.ID, id, i*10); err != nil {
			t.Fatal(err)
		}
	}
	request := []string{newZ, heldB, newA}
	added, err := appender.AppendCollectionItems(ctx, collection.ID, request)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(added, []string{newZ, newA}) {
		t.Fatalf("added = %v", added)
	}
	order := func() []string {
		items, err := store.ListCollectionItems(ctx, collection.ID)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.MediaItemID)
		}
		return ids
	}
	want := []string{heldA, heldB, newZ, newA}
	if got := order(); !slices.Equal(got, want) {
		t.Fatalf("order after append = %v, want %v", got, want)
	}
	again, err := appender.AppendCollectionItems(ctx, collection.ID, request)
	if err != nil || len(again) != 0 {
		t.Fatalf("repeated append = %v, %v", again, err)
	}
	if got := order(); !slices.Equal(got, want) {
		t.Fatalf("order after repeat = %v, want %v", got, want)
	}
	if _, err := appender.AppendCollectionItems(ctx, "missing-collection", []string{"x"}); !errors.Is(err, userstore.ErrCollectionNotFound) {
		t.Fatalf("append to a missing collection = %v", err)
	}
}

// RunCollectionSortPreferenceList checks that the list holds every
// preference of the profile, and only its own, ordered by kind then id.
func RunCollectionSortPreferenceList(t *testing.T, store userstore.UserStore) {
	t.Helper()
	ctx := t.Context()
	lister, ok := store.(userstore.CollectionSortPreferenceLister)
	if !ok {
		t.Fatal("store does not list sort preferences")
	}
	const profileID, otherProfileID = "sorts-mine", "sorts-other"
	for _, id := range []string{profileID, otherProfileID} {
		if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	const byTitle, byYear, asc, desc = "title", "year", "asc", "desc"
	for _, p := range []userstore.CollectionSortPreference{
		{ProfileID: profileID, CollectionKind: userstore.CollectionKindUser, CollectionID: "c2", SortField: byTitle, SortOrder: asc},
		{ProfileID: profileID, CollectionKind: userstore.CollectionKindLibrary, CollectionID: "l1", SortField: "", SortOrder: ""},
		{ProfileID: profileID, CollectionKind: userstore.CollectionKindUser, CollectionID: "c1", SortField: byYear, SortOrder: desc},
		{ProfileID: otherProfileID, CollectionKind: userstore.CollectionKindUser, CollectionID: "c1", SortField: byTitle, SortOrder: asc},
	} {
		if err := store.SetCollectionSortPreference(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	prefs, err := lister.ListCollectionSortPreferences(ctx, profileID)
	if err != nil {
		t.Fatal(err)
	}
	type ref struct{ kind, id, field, order string }
	got := make([]ref, 0, len(prefs))
	for _, p := range prefs {
		if p.ProfileID != profileID || p.UpdatedAt == "" {
			t.Fatalf("preference %+v", p)
		}
		got = append(got, ref{p.CollectionKind, p.CollectionID, p.SortField, p.SortOrder})
	}
	want := []ref{
		{userstore.CollectionKindLibrary, "l1", "", ""},
		{userstore.CollectionKindUser, "c1", byYear, desc},
		{userstore.CollectionKindUser, "c2", byTitle, asc},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("preferences = %+v, want %+v", got, want)
	}
}
