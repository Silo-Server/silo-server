package recommendations

import (
	"maps"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog/shelftest"
)

// The IDs a recommendation row keeps include a book when the viewer may see one
// of its editions. Skips unless SILO_TEST_DATABASE_URL is set.
func TestRecommendedBooksNeedAVisibleEditionDB(t *testing.T) {
	shelf := shelftest.New(t)
	ids := shelf.Played()
	for book := range shelf.Books {
		ids = append(ids, shelf.ID(book))
	}
	repo := NewRepo(shelf.Pool)
	for _, viewer := range shelf.Viewers {
		kept, err := repo.FilterAccessibleItemIDs(t.Context(), ids, shelf.Filter(viewer))
		if err != nil {
			t.Fatal(err)
		}
		want := slices.Concat(shelf.Titles(viewer), shelf.Editions(viewer, shelftest.Audiobook), shelf.Editions(viewer, shelftest.Ebook))
		slices.Sort(want)
		want = slices.Compact(want)
		// A title in no library passes this read by ID, which rows apply later.
		got := slices.DeleteFunc(slices.Sorted(maps.Keys(kept)), func(id string) bool { return slices.Contains(shelf.InNoLibrary(), id) })
		if !slices.Equal(got, want) {
			t.Errorf("%s keeps\n%q\nwant\n%q", viewer.Name, got, want)
		}
	}
}
