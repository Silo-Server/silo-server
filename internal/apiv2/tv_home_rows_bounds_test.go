package apiv2

import (
	"reflect"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// The On Now row routes take what the store takes, field by field: one set
// of bounds (tv.MaxHomeRow*) for the routes, the store and a profile export.
func TestOnNowRowRoutesTakeTheStoresBounds(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeFor[TVHomeRowWrite](), reflect.TypeFor[AdminTVHomeRow]()} {
		for field, want := range map[string]int{"Title": tv.MaxHomeRowTitle, "Group": tv.MaxHomeRowGroup, "CollectionID": tv.MaxHomeRowCollectionID, "ID": tv.MaxHomeRowCollectionID, "After": tv.MaxHomeRowSection} {
			f, ok := typ.FieldByName(field)
			if !ok {
				t.Fatalf("%s has no %s", typ.Name(), field)
			}
			if got, _ := strconv.Atoi(f.Tag.Get("maxLength")); got != want {
				t.Errorf("%s.%s maxLength %d, want %d", typ.Name(), field, got, want)
			}
			if field == "After" && f.Tag.Get("minLength") != "1" {
				t.Errorf("%s.After takes an empty section id", typ.Name())
			}
		}
	}
}
