package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestRefuseListedIDCollision pins which facts make a listed id name both an
// admin section and a profile-built row. It catches a refusal that counts only
// stored overrides (the admin section has none saved), one that counts a
// section the profile may not see, and one that refuses an id that names one
// kind only.
func TestRefuseListedIDCollision(t *testing.T) {
	page := &stubSectionScopeLister{all: []*sections.PageSection{
		{ID: "s-open", Scope: "home", SectionType: sections.SectionRecentlyAdded, Title: "Open", Enabled: true},
		{ID: "s-off", Scope: "home", SectionType: sections.SectionRecentlyAdded, Title: "Off", Enabled: false},
		{ID: "s-kids", Scope: "home", SectionType: sections.SectionRecentlyAdded, Title: "Kids", Config: json.RawMessage(`{"library_ids":[2]}`), Enabled: true},
	}}
	ctx := access.SetScope(context.Background(), access.Scope{LibrariesRestricted: true, AllowedLibraryIDs: []int{1}})

	for _, tc := range listedIDCollisionCases() {
		t.Run(tc.name, func(t *testing.T) {
			h := &SectionHandler{sectionLister: page}
			if tc.lister != nil {
				h.sectionLister = tc.lister
			}
			live, err := h.livePage(ctx, "home", nil)
			if err != nil {
				t.Fatal(err)
			}
			filter, err := h.sectionBaselineAccessFilter(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			err = refuseListedIDCollision(live, allowedLibrariesFilter(ctx, filter), tc.listed, tc.existing, tc.writes)
			if !tc.refused {
				if err != nil {
					t.Fatalf("refuseListedIDCollision = %v, want nil", err)
				}
				return
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Code != listedIDCollisionCode {
				t.Fatalf("refuseListedIDCollision = %v, want a 400 %s APIError", err, listedIDCollisionCode)
			}
		})
	}
}

// listedIDCollisionCase is one row of TestRefuseListedIDCollision.
type listedIDCollisionCase struct {
	name     string
	listed   []string
	existing []userstore.SectionOverride
	writes   []SectionOverrideWrite
	lister   *stubSectionScopeLister
	refused  bool
}

func builtOverride(id string) userstore.SectionOverride {
	return userstore.SectionOverride{ID: id, IsUserAdded: true, UserSectionType: "recently_added"}
}

func adminOverride(id, sectionID string) userstore.SectionOverride {
	return userstore.SectionOverride{ID: id, SectionID: sectionID, Hidden: true}
}

// listedIDCollisionCases are the saves TestRefuseListedIDCollision runs, over
// the page it builds: s-open and s-off (a disabled section) are open to the
// profile, s-kids is limited to library 2, which the profile cannot see.
func listedIDCollisionCases() []listedIDCollisionCase {
	return []listedIDCollisionCase{
		{
			name:     "an admin section of the page and a saved built row with its id",
			listed:   []string{"s-open"},
			existing: []userstore.SectionOverride{builtOverride("s-open")},
			refused:  true,
		},
		{
			name:     "a disabled admin section of the page and a saved built row with its id",
			listed:   []string{"s-off"},
			existing: []userstore.SectionOverride{builtOverride("s-off")},
			refused:  true,
		},
		{
			name:    "an admin section of the page and a built row written with its id",
			listed:  []string{"s-open"},
			writes:  []SectionOverrideWrite{{ID: "s-open", UserSectionType: "recently_added"}},
			refused: true,
		},
		{
			name:     "a saved admin override and a saved built row with the same id",
			listed:   []string{"x"},
			existing: []userstore.SectionOverride{adminOverride("o-1", "x"), builtOverride("x")},
			refused:  true,
		},
		{
			name:     "a saved admin override and a built row written with its section id",
			listed:   []string{"x"},
			existing: []userstore.SectionOverride{adminOverride("o-1", "x")},
			writes:   []SectionOverrideWrite{{ID: "x", UserSectionType: "recently_added"}},
			refused:  true,
		},
		{
			name:     "a saved built row and an admin override written for the section with its id",
			listed:   []string{"x"},
			existing: []userstore.SectionOverride{builtOverride("x")},
			writes:   []SectionOverrideWrite{{ID: "o-1", SectionID: "x", Hidden: true}},
			refused:  true,
		},
		{
			name:     "an admin section the profile may not see does not count",
			listed:   []string{"s-kids"},
			existing: []userstore.SectionOverride{builtOverride("s-kids")},
		},
		{
			name:     "a built row whose id no admin section has",
			listed:   []string{"b-1"},
			existing: []userstore.SectionOverride{builtOverride("b-1")},
		},
		{
			name:   "an admin section with no built row",
			listed: []string{"s-open"},
		},
		{
			name:     "both kinds exist but the id is not listed",
			listed:   []string{},
			existing: []userstore.SectionOverride{builtOverride("s-open")},
		},
		{
			name:     "a page with no admin sections",
			listed:   []string{"s-open"},
			existing: []userstore.SectionOverride{builtOverride("s-open")},
			lister:   &stubSectionScopeLister{},
		},
	}
}
