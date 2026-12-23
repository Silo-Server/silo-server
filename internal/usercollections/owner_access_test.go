package usercollections

import (
	"context"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

type recordingScopeResolver struct {
	inputs []access.ResolveInput
	scope  access.Scope
	err    error
}

func (r *recordingScopeResolver) Resolve(_ context.Context, input access.ResolveInput) (access.Scope, error) {
	r.inputs = append(r.inputs, input)
	return r.scope, r.err
}

func TestOwnerAccessResolvesTheOwnersContentAccess(t *testing.T) {
	resolver := &recordingScopeResolver{scope: access.Scope{
		UserID:             7,
		ProfileID:          "owner",
		AllowedLibraryIDs:  []int{1, 2},
		DisabledLibraryIDs: []int{9},
		MaturityLimits:     access.MaturityLimits{MaxContentRating: "PG", MaxAdvisoryAge: 10, RequireAdvisoryAge: true},
		MaxPlaybackQuality: "480p",
	}}
	got, err := NewOwnerAccess(resolver).OwnerFilter(t.Context(), 7, "owner")
	if err != nil {
		t.Fatal(err)
	}
	want := catalog.AccessFilter{
		AllowedLibraryIDs: []int{1, 2},
		MaturityLimits:    access.MaturityLimits{MaxContentRating: "PG", MaxAdvisoryAge: 10, RequireAdvisoryAge: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OwnerFilter = %+v, want only the owner's libraries and maturity limits %+v", got, want)
	}
	// The owner is not the requester: no PIN applies, and its hidden
	// libraries are a browsing preference rather than access.
	wantInput := access.ResolveInput{UserID: 7, ProfileID: "owner", SkipPINVerification: true, ContentAccessOnly: true}
	if !reflect.DeepEqual(resolver.inputs, []access.ResolveInput{wantInput}) {
		t.Fatalf("resolve inputs = %+v, want %+v", resolver.inputs, wantInput)
	}
}
