package handlers

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/sections"
)

type stubSectionScopeLister struct {
	all []*sections.PageSection
}

func (s *stubSectionScopeLister) ListByScope(_ context.Context, _ string, _ *int) ([]*sections.PageSection, error) {
	out := make([]*sections.PageSection, 0, len(s.all))
	for _, row := range s.all {
		if row.Enabled {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s *stubSectionScopeLister) ListByScopeAll(_ context.Context, _ string, _ *int) ([]*sections.PageSection, error) {
	return s.all, nil
}

func TestGetProfileSectionBaselineLeavesOutRowsTheProfileCannotSee(t *testing.T) {
	h := &SectionHandler{
		sectionLister: &stubSectionScopeLister{
			all: []*sections.PageSection{
				{ID: "s-home", Scope: "home", Position: 0, SectionType: sections.SectionContinueWatching, Title: "Continue Watching", Enabled: true},
				{ID: "s-kids", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "Kids", Config: json.RawMessage(`{"library_ids":[2]}`), Enabled: true},
				{ID: "s-disabled", Scope: "home", Position: 2, SectionType: sections.SectionCollectionPosters, Title: "Collections", Enabled: false},
				{ID: "s-kids-off", Scope: "home", Position: 3, SectionType: sections.SectionRecentlyAdded, Title: "Kids (off)", Config: json.RawMessage(`{"library_ids":[2]}`), Enabled: false},
			},
		},
	}

	ctx := access.SetScope(context.Background(), access.Scope{
		LibrariesRestricted: true,
		AllowedLibraryIDs:   []int{1},
	})
	got, err := h.GetProfileSectionBaseline(ctx, 1, "home", nil)
	if err != nil {
		t.Fatalf("GetProfileSectionBaseline failed: %v", err)
	}

	// s-kids and the disabled s-kids-off are tied to library 2, which this
	// profile can't see, so neither is listed or counted.
	if !slices.Equal(got.SectionIDs, []string{"s-home", "s-disabled"}) {
		t.Fatalf("SectionIDs = %v, want [s-home s-disabled]", got.SectionIDs)
	}
	if len(got.VisibleSections) != 1 || got.VisibleSections[0].ID != "s-home" {
		t.Fatalf("VisibleSections = %+v, want only s-home", got.VisibleSections)
	}
}
