package abs

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// maxSearchLimit bounds a search's per-list limit. Audiobookshelf has no cap;
// AudioBooth asks for 100, and every book hit is a full item with its files.
const maxSearchLimit = 1000

// absSearchResult is libraryItemsBookFilters.search's result.
type absSearchResult struct {
	Book      []absBookHit     `json:"book"`
	Narrators []absNarratorHit `json:"narrators"`
	Tags      []absCountHit    `json:"tags"`
	Genres    []absCountHit    `json:"genres"`
	Series    []absSeriesHit   `json:"series"`
	Authors   []*absAuthor     `json:"authors"`
}

type absBookHit struct {
	LibraryItem map[string]any `json:"libraryItem"`
}

type absNarratorHit struct {
	Name     string `json:"name"`
	NumBooks int    `json:"numBooks"`
}

// absCountHit is a tag or genre hit.
type absCountHit struct {
	Name     string `json:"name"`
	NumItems int    `json:"numItems"`
}

type absSeriesHit struct {
	Series *absSeries       `json:"series"`
	Books  []map[string]any `json:"books"`
}

// handleLibrarySearch — GET /libraries/{libraryId}/search?q=…&limit=…
//
// Matches Audiobookshelf's libraryItemsBookFilters.search, the branch every
// book library takes:
//
//   - book: {libraryItem} per book whose title contains q, the item in the
//     expanded detail shape. Author and narrator names do not match here.
//   - authors: Author.toOldJSONExpanded(numBooks) per author whose name
//     contains q.
//   - series: {series: Series.toOldJSON, books} per series whose name
//     contains q, books being every visible book as LibraryItem.toOldJSON
//     with empty authors and series.
//   - narrators: {name, numBooks}; genres: {name, numItems}; tags:
//     {name, numItems}, always empty because Silo audiobooks carry no tags.
//
// limit caps each list and defaults to 12 when missing or 0.
func (h *Handler) handleLibrarySearch(w http.ResponseWriter, r *http.Request) {
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	limit, _, ok := libraryPagingChecked(w, r)
	if !ok {
		return
	}
	raw := r.URL.Query().Get("q")
	if raw == "" {
		writeABSText(w, http.StatusBadRequest, `Invalid request. Query param "q" must be a string`)
		return
	}
	if limit <= 0 {
		limit = 12
	}
	limit = min(limit, maxSearchLimit)
	q := strings.TrimSpace(raw)
	books, err := h.deps.MediaStore.SearchAudiobooks(r.Context(), lib.ID, q, limit, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs search failed", "component", "audiobooks", "library", lib.ID, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, h.searchLists(r.Context(), lib, access, h.absBaseURL(r), q, limit, books))
}

// searchLists runs the name searches beside the book hits and renders the
// result. A failed list is logged and left empty, so the books still show.
func (h *Handler) searchLists(ctx context.Context, lib AudiobookLibrary, access catalog.AccessFilter, baseURL, q string, limit int, books []*models.MediaItem) absSearchResult {
	store := h.deps.MediaStore
	logFailure := func(what string, err error) {
		if err != nil {
			slog.WarnContext(ctx, "abs search list failed", "component", "audiobooks", "library", lib.ID, "list", what, "err", err)
		}
	}
	authors, err := store.SearchLibraryAuthors(ctx, lib.ID, q, limit, access)
	logFailure("authors", err)
	series, err := store.SearchLibrarySeries(ctx, lib.ID, q, limit, access)
	logFailure("series", err)
	narrators, err := store.SearchLibraryNarrators(ctx, lib.ID, q, limit, access)
	logFailure("narrators", err)
	genres, err := store.SearchLibraryGenres(ctx, lib.ID, q, limit, access)
	logFailure("genres", err)

	// Series books load in one batch and share one files query with the
	// book hits.
	var seriesIDs []string
	for _, s := range series {
		seriesIDs = append(seriesIDs, s.BookIDs...)
	}
	seriesBooks, err := h.orderedAudiobooks(ctx, seriesIDs, access)
	logFailure("series books", err)
	expanded := h.expandedItems(ctx, append(append([]*models.MediaItem{}, books...), seriesBooks...), lib, baseURL, access)

	libID := audiobookLibraryID(lib)
	out := absSearchResult{
		Book:      make([]absBookHit, 0, len(books)),
		Narrators: make([]absNarratorHit, 0, len(narrators)),
		Tags:      []absCountHit{},
		Genres:    make([]absCountHit, 0, len(genres)),
		Series:    make([]absSeriesHit, 0, len(series)),
		Authors:   make([]*absAuthor, 0, len(authors)),
	}
	for _, b := range books {
		out.Book = append(out.Book, absBookHit{LibraryItem: expanded[b.ContentID]})
	}
	for _, s := range series {
		hit := absSeriesHit{Series: seriesJSON(s.ID, s.Name, libID, s.AddedAt, s.UpdatedAt), Books: make([]map[string]any, 0, len(s.BookIDs))}
		for _, id := range s.BookIDs {
			if item, ok := expanded[id]; ok {
				hit.Books = append(hit.Books, oldLibraryItemMap(item, false))
			}
		}
		if len(hit.Books) > 0 {
			out.Series = append(out.Series, hit)
		}
	}
	for _, a := range authors {
		out.Authors = append(out.Authors, authorSummaryJSON(a, libID))
	}
	for _, n := range narrators {
		out.Narrators = append(out.Narrators, absNarratorHit{Name: n.Name, NumBooks: n.Count})
	}
	for _, g := range genres {
		out.Genres = append(out.Genres, absCountHit{Name: g.Name, NumItems: g.Count})
	}
	return out
}
