package templates

import (
	"strings"
	"testing"
)

func TestBuiltinCatalog(t *testing.T) {
	cat := CatalogDefault()
	if len(cat.Categories) == 0 {
		t.Fatal("expected at least one category in the built-in catalog")
	}

	for _, group := range cat.Categories {
		for _, tmpl := range group.Templates {
			if strings.TrimSpace(tmpl.PosterPath) == "" {
				t.Errorf("template %q has empty poster path", tmpl.ID)
			}
			if tmpl.PosterPath != "" && !strings.HasPrefix(tmpl.PosterPath, "/images/collection-templates/") {
				t.Errorf("template %q has invalid poster path %q", tmpl.ID, tmpl.PosterPath)
			}
		}
	}
	kids, ok := Get("tmdb_discover_kids_movies")
	if !ok || kids.TMDBDiscover == nil || kids.TMDBDiscover.CertificationLte != "PG" {
		t.Fatalf("Kids Movies must keep its PG certification ceiling: %+v", kids)
	}
}
