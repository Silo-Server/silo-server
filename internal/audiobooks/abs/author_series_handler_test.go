package abs

import (
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// The author page AudioBooth opens asks for include=items,series and cannot
// decode an author without series; a plain request carries neither books
// nor a count, as in Audiobookshelf.
func TestAuthorDetailIncludes(t *testing.T) {
	media := newCatalogStub("Second", "First", "Standalone")
	one, two := 1.0, 2.0
	media.books["b1"].AudiobookSeries = []models.AudiobookSeriesMembership{{Key: "saga", Name: "Saga", Index: &two}}
	media.books["b2"].AudiobookSeries = []models.AudiobookSeriesMembership{{Key: "saga", Name: "Saga", Index: &one}}
	media.author = Author{ID: "7", Name: "Ada Lab", Books: []*models.MediaItem{media.books["b1"], media.books["b2"], media.books["b3"]}}
	hb := newLibraryContentHarness(t, media)

	code, plain := hb.doJSON("2", http.MethodGet, "/api/authors/7", "")
	if code != http.StatusOK || plain["name"] != "Ada Lab" || plain["libraryId"] != "1" {
		t.Fatalf("author = %d %v", code, plain)
	}
	for _, key := range []string{"libraryItems", "series", "numBooks"} {
		if _, ok := plain[key]; ok {
			t.Errorf("plain author carries %q", key)
		}
	}
	if _, withItems := hb.doJSON("2", http.MethodGet, "/api/authors/7?include=items", ""); len(ids(withItems["libraryItems"], "")) != 3 || withItems["series"] != nil {
		t.Errorf("include=items = %v, want three books and no series", withItems)
	}

	_, full := hb.doJSON("2", http.MethodGet, "/api/authors/7?include=items,series", "")
	series, _ := full["series"].([]any)
	if len(series) != 1 {
		t.Fatalf("series = %v, want Saga", full["series"])
	}
	saga := series[0].(map[string]any)
	if saga["id"] != "saga" || saga["name"] != "Saga" || !slices.Equal(ids(saga["items"], ""), []string{"b2", "b1"}) {
		t.Errorf("series = %v, want Saga with b2 then b1 in sequence order", saga)
	}
	first := saga["items"].([]any)[0].(map[string]any)
	meta := first["media"].(map[string]any)["metadata"].(map[string]any)
	if s, _ := meta["series"].(map[string]any); s["sequence"] != "1" || s["id"] != "saga" {
		t.Errorf("series item metadata.series = %v, want saga #1", meta["series"])
	}
	if code, _ := hb.do("2", http.MethodGet, "/api/authors/8", ""); code != http.StatusNotFound {
		t.Errorf("unknown author = %d, want 404", code)
	}
}

// Library search answers in Audiobookshelf's shape: book hits and series
// books are full library items (AudioBooth fails to decode a series hit whose
// books lack addedAt), the client's limit reaches the store, and a search
// without q is refused.
func TestLibrarySearchShape(t *testing.T) {
	media := newCatalogStub("Saga One", "Saga Two")
	media.series = []SeriesSummary{{ID: "saga", Name: "Saga", NumBooks: 2, BookIDs: []string{"b1", "b2"}}}
	hb := newLibraryContentHarness(t, media)

	code, got := hb.doJSON("2", http.MethodGet, "/api/libraries/1/search?q=saga&limit=100", "")
	if code != http.StatusOK || media.searchLimit != 100 {
		t.Fatalf("search = %d (store limit %d), want 200 with limit 100", code, media.searchLimit)
	}
	for _, key := range []string{"book", "narrators", "tags", "genres", "series", "authors"} {
		if _, ok := got[key].([]any); !ok {
			t.Errorf("search lacks %q list: %v", key, got)
		}
	}
	if _, ok := got["podcast"]; ok {
		t.Errorf("book-library search carries a podcast list")
	}
	books, _ := got["book"].([]any)
	if len(books) != 2 {
		t.Fatalf("book hits = %v, want two", got["book"])
	}
	item := books[0].(map[string]any)["libraryItem"].(map[string]any)
	if item["addedAt"] == nil || item["media"].(map[string]any)["metadata"].(map[string]any)["authorName"] == nil {
		t.Errorf("book hit = %v, want an expanded library item", item)
	}
	hits, _ := got["series"].([]any)
	if len(hits) != 1 {
		t.Fatalf("series hits = %v, want Saga", got["series"])
	}
	hit := hits[0].(map[string]any)
	if s := hit["series"].(map[string]any); s["id"] != "saga" || s["nameIgnorePrefix"] != "Saga" || s["numBooks"] != nil {
		t.Errorf("series = %v, want Series.toOldJSON", s)
	}
	seriesBooks, _ := hit["books"].([]any)
	if len(seriesBooks) != 2 {
		t.Fatalf("series books = %v, want two", hit["books"])
	}
	book := seriesBooks[0].(map[string]any)
	meta := book["media"].(map[string]any)["metadata"].(map[string]any)
	if book["addedAt"] == nil || book["mediaType"] != "book" || book["media"].(map[string]any)["audioFiles"] == nil ||
		meta["authorName"] != nil || len(meta["authors"].([]any)) != 0 {
		t.Errorf("series book = %v, want LibraryItem.toOldJSON with empty authors", book)
	}

	if code, body := hb.do("2", http.MethodGet, "/api/libraries/1/search", ""); code != http.StatusBadRequest || body != `Invalid request. Query param "q" must be a string` {
		t.Errorf("search without q = %d %q, want 400", code, body)
	}
	if code, _ := hb.do("2", http.MethodGet, "/api/libraries/1/search?q=saga&limit=-1", ""); code != http.StatusBadRequest {
		t.Errorf("negative limit = %d, want 400", code)
	}
}
