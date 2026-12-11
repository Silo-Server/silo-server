package catalog

import (
	"reflect"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

// TestFacetSnapshotServeRefusesOtherFilters pins which BrowseFilters fields a
// facet snapshot answers. Every field outside the scope it holds sends the
// list to the live query, except fields no facet query reads; for those the
// test proves the live facet SQL ignores them. A new field is refused until it
// is added to one of the lists.
func TestFacetSnapshotServeRefusesOtherFilters(t *testing.T) {
	scope := map[string]bool{"Type": true, "LibraryID": true, "LibraryIDs": true, "ScopeFacetFilesToAccess": true, "MaxPlaybackQuality": true}
	inert := map[string]bool{
		"UserID": true, "ProfileID": true, "Genre": true, "ContentRating": true, "YearMin": true, "YearMax": true,
		"Sort": true, "Order": true, "Limit": true, "MaxLimit": true, "Offset": true, "SnapshotAt": true, "RequireBackdrop": true,
	}
	facetSQL := func(filters BrowseFilters) []any {
		from, where, args, empty := filterWhereClauseForSource(filters, mediaItemsBaseRelation, "")
		filters.ScopeFacetFilesToAccess = true
		fileAccess, fileArgs := facetFileAccessSQL(filters, nil)
		return []any{from, where, args, empty, fileAccess, fileArgs}
	}
	base := BrowseFilters{LibraryIDs: []int{1, 2}, MaxPlaybackQuality: "1080p"}
	if !facetSnapshotServe(base, mediaItemsBaseRelation, "") {
		t.Fatal("snapshot refuses a whole-library scope")
	}

	fields := reflect.VisibleFields(reflect.TypeFor[BrowseFilters]())
	for _, field := range fields {
		if len(field.Index) > 1 {
			continue // promoted from an embedded struct; the struct itself is tested
		}
		filters := base
		value := reflect.ValueOf(&filters).Elem().FieldByIndex(field.Index)
		switch {
		case field.Name == "MaturityLimits":
			filters.MaxContentRating = "PG-13"
		case !field.IsExported():
			switch field.Name {
			case "contentSourceSQL", "contentSourceArgs":
				filters.RestrictToLibraryCollection("collection")
			default:
				t.Fatalf("unexported field %s: decide whether a facet snapshot answers it", field.Name)
			}
		default:
			value.Set(nonZeroFilterValue(t, field))
		}
		served := facetSnapshotServe(filters, mediaItemsBaseRelation, "")
		switch {
		case scope[field.Name]:
			if !served {
				t.Errorf("%s: refused, but a snapshot answers it", field.Name)
			}
		case inert[field.Name]:
			if !served {
				t.Errorf("%s: refused, but no facet query reads it", field.Name)
			}
			if !reflect.DeepEqual(facetSQL(filters), facetSQL(base)) {
				t.Errorf("%s: the facet queries read it, so a snapshot cannot ignore it", field.Name)
			}
		default:
			if served {
				t.Errorf("%s: served from a snapshot, which cannot apply it", field.Name)
			}
		}
	}

	// A maturity setting that hides nothing is served.
	unrated := base
	unrated.AllowUnratedContent = true
	if !facetSnapshotServe(unrated, mediaItemsBaseRelation, "") {
		t.Error("an unrated-content allowance without a ceiling was refused")
	}
	for name, refused := range map[string]bool{
		"advisory age":        facetSnapshotServe(BrowseFilters{MaturityLimits: access.MaturityLimits{MaxAdvisoryAge: 7}}, mediaItemsBaseRelation, ""),
		"empty allowance":     facetSnapshotServe(BrowseFilters{LibraryIDs: []int{}}, mediaItemsBaseRelation, ""),
		"episode scope":       facetSnapshotServe(base, mediaItemsBaseRelation, "episode"),
		"episode relation":    facetSnapshotServe(base, episodeCatalogBaseRelation, "episode"),
		"other base relation": facetSnapshotServe(base, "audiobook_items mi", ""),
	} {
		if refused {
			t.Errorf("%s: served from a snapshot", name)
		}
	}
}

func nonZeroFilterValue(t *testing.T, field reflect.StructField) reflect.Value {
	t.Helper()
	switch field.Type {
	case reflect.TypeFor[string]():
		return reflect.ValueOf("x")
	case reflect.TypeFor[int]():
		return reflect.ValueOf(7)
	case reflect.TypeFor[int64]():
		return reflect.ValueOf(int64(7))
	case reflect.TypeFor[float64]():
		return reflect.ValueOf(7.5)
	case reflect.TypeFor[bool]():
		return reflect.ValueOf(true)
	case reflect.TypeFor[*bool]():
		v := true
		return reflect.ValueOf(&v)
	case reflect.TypeFor[[]string]():
		return reflect.ValueOf([]string{"x"})
	case reflect.TypeFor[[]int]():
		return reflect.ValueOf([]int{7})
	case reflect.TypeFor[*time.Time]():
		v := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		return reflect.ValueOf(&v)
	}
	t.Fatalf("field %s: no test value for %s", field.Name, field.Type)
	return reflect.Value{}
}
