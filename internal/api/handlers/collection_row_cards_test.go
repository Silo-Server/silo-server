package handlers

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// The libraries a row of collections may draw from follow the filter the row
// is read under, never the request's own scope: an administrator previewing
// another account's profile carries its own scope in the context.
func TestOpenableLibrariesFollowTheFilterNotTheRequestScope(t *testing.T) {
	ctx := access.SetScope(context.Background(), access.Scope{AllowedLibraryIDs: []int{1}, LibrariesRestricted: true})
	page := 5
	c := &CollectionRowCards{}
	got, err := c.openableLibraries(ctx, &page, catalog.AccessFilter{AllowedLibraryIDs: []int{5}})
	if err != nil || !slices.Equal(got, []int{5}) {
		t.Fatalf("profile allowed library 5, request scope only 1: %v %v, want [5]", got, err)
	}
	got, err = c.openableLibraries(ctx, &page, catalog.AccessFilter{AllowedLibraryIDs: []int{1}})
	if err != nil || len(got) != 0 {
		t.Fatalf("profile without library 5: %v %v, want none", got, err)
	}
}
