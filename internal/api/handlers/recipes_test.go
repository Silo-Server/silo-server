package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/sections"
)

// The Add row gallery offers the request rows only while requests are on,
// and leaves them out when that can't be read.
func TestRecipesOfferRequestRowsOnlyWhileRequestsAreOn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		err     error
		want    bool
	}{
		{"on", true, nil, true},
		{"off", false, nil, false},
		{"unreadable", false, errors.New("database down"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &RecipeHandler{RequestsEnabled: func(context.Context) (bool, error) { return tc.enabled, tc.err }}
			offered := map[sections.SectionType]bool{}
			for _, cat := range h.Recipes(t.Context()) {
				for _, def := range cat.Recipes {
					offered[sections.SectionType(def.Type)] = true
				}
			}
			if !offered[sections.SectionRecentlyAdded] {
				t.Fatal("the gallery lost rows that don't depend on requests")
			}
			for _, row := range []sections.SectionType{sections.SectionRequestedByYou, sections.SectionRecentlyRequested} {
				if offered[row] != tc.want {
					t.Errorf("%s offered = %v, want %v", row, offered[row], tc.want)
				}
			}
		})
	}
}
