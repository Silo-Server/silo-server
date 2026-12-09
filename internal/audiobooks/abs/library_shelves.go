package abs

import (
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// NamedID is an {id, name} pair of the ABS filter data.
type NamedID struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// FilterData is a book library's filter menu, the shape of ABS
// libraryFilters.getFilterData. The store fills the values, counts and load
// time (Unix ms); handlers sort the lists.
type FilterData struct {
	Authors          []NamedID `json:"authors"`
	Genres           []string  `json:"genres"`
	Tags             []string  `json:"tags"`
	Series           []NamedID `json:"series"`
	Narrators        []string  `json:"narrators"`
	Languages        []string  `json:"languages"`
	Publishers       []string  `json:"publishers"`
	PublishedDecades []string  `json:"publishedDecades"`
	BookCount        int       `json:"bookCount"`
	AuthorCount      int       `json:"authorCount"`
	SeriesCount      int       `json:"seriesCount"`
	PodcastCount     int       `json:"podcastCount"`
	NumIssues        int       `json:"numIssues"`
	LoadedAt         int64     `json:"loadedAt"`
}

// NarratorSummary is one narrator of a library's books.
type NarratorSummary struct {
	Name     string
	NumBooks int
}

// LibraryStats is ABS /libraries/{id}/stats for a book library.
type LibraryStats struct {
	LargestItems     []StatsItemSize   `json:"largestItems"`
	TotalAuthors     int               `json:"totalAuthors"`
	AuthorsWithCount []StatsAuthor     `json:"authorsWithCount"`
	TotalGenres      int               `json:"totalGenres"`
	GenresWithCount  []StatsGenre      `json:"genresWithCount"`
	TotalItems       int               `json:"totalItems"`
	LongestItems     []StatsItemLength `json:"longestItems"`
	TotalSize        int64             `json:"totalSize"`
	TotalDuration    float64           `json:"totalDuration"`
	NumAudioTracks   int               `json:"numAudioTracks"`
}

// LibraryTotals is ABS getBookLibraryStats: the stats object GET
// /api/libraries attaches to each book library with include=stats.
type LibraryTotals struct {
	TotalSize     int64   `json:"totalSize"`
	TotalDuration float64 `json:"totalDuration"`
	NumAudioFiles int64   `json:"numAudioFiles"`
	TotalItems    int64   `json:"totalItems"`
}

// StatsItemSize is a largestItems entry.
type StatsItemSize struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Size  int64  `json:"size"`
}

// StatsItemLength is a longestItems entry.
type StatsItemLength struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	Duration float64 `json:"duration"`
}

// StatsAuthor is an authorsWithCount entry.
type StatsAuthor struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// StatsGenre is a genresWithCount entry.
type StatsGenre struct {
	Genre string `json:"genre"`
	Count int    `json:"count"`
}

// ContinueSeriesEntry is a Continue Series shelf entry: the next unfinished
// book of a series, and the series.
type ContinueSeriesEntry struct {
	Item                           *models.MediaItem
	SeriesID, SeriesName, Sequence string
}

// RecentSeries is a Recent Series shelf entry with every book of the series
// the viewer may see, in sequence order.
type RecentSeries struct {
	ID, Name           string
	AddedAt, UpdatedAt time.Time
	Books              []*models.MediaItem
}

// ShelfAuthor is a Newest Authors shelf entry.
type ShelfAuthor struct {
	AuthorSummary
	AddedAt, UpdatedAt time.Time
}

// handleLibraryFilterData — GET /libraries/{libraryId}/filterdata
// (LibraryController.getLibraryFilterData).
func (h *Handler) handleLibraryFilterData(w http.ResponseWriter, r *http.Request) {
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	fd, err := h.libraryFilterData(r, lib, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "filter data", err)
		return
	}
	writeJSON(w, http.StatusOK, fd)
}

// libraryFilterData loads the filter menu and sorts its lists the way ABS
// does (natural, case-insensitive order).
func (h *Handler) libraryFilterData(r *http.Request, lib AudiobookLibrary, access catalog.AccessFilter) (FilterData, error) {
	fd, err := h.deps.MediaStore.LibraryFilterData(r.Context(), lib.ID, access)
	if err != nil {
		return FilterData{}, err
	}
	byName := func(a, b NamedID) int {
		if c := naturalCompare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	}
	slices.SortFunc(fd.Authors, byName)
	slices.SortFunc(fd.Series, byName)
	for _, list := range [][]string{fd.Genres, fd.Tags, fd.Narrators, fd.Languages, fd.Publishers, fd.PublishedDecades} {
		slices.SortFunc(list, func(a, b string) int {
			if c := naturalCompare(a, b); c != 0 {
				return c
			}
			return strings.Compare(a, b)
		})
	}
	return fd, nil
}

// handleLibraryNarrators — GET /libraries/{libraryId}/narrators
// (LibraryController.getNarrators): each narrator with the number of books
// they read; the ID is the URL-encoded base64 of the name, the value the
// narrators filter takes.
func (h *Handler) handleLibraryNarrators(w http.ResponseWriter, r *http.Request) {
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	rows, err := h.deps.MediaStore.ListLibraryNarrators(r.Context(), lib.ID, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "list narrators", err)
		return
	}
	slices.SortFunc(rows, func(a, b NarratorSummary) int {
		if c := naturalCompare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	type narrator struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		NumBooks int    `json:"numBooks"`
	}
	out := make([]narrator, 0, len(rows))
	for _, n := range rows {
		out = append(out, narrator{ID: url.QueryEscape(base64.StdEncoding.EncodeToString([]byte(n.Name))), Name: n.Name, NumBooks: n.NumBooks})
	}
	writeJSON(w, http.StatusOK, struct {
		Narrators []narrator `json:"narrators"`
	}{out})
}

// handleLibraryStats — GET /libraries/{libraryId}/stats (LibraryController.stats).
func (h *Handler) handleLibraryStats(w http.ResponseWriter, r *http.Request) {
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	stats, err := h.deps.MediaStore.LibraryStats(r.Context(), lib.ID, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "library stats", err)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

// handleEpisodeDownloads — GET /libraries/{libraryId}/episode-downloads.
// Silo downloads no podcast episodes, so the queue is always empty.
func (h *Handler) handleEpisodeDownloads(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.resolveLibrary(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Queue []any `json:"queue"`
	}{[]any{}})
}

// handlePersonalized — GET /libraries/{libraryId}/personalized
//
// The Home shelves of a book library in ABS order
// (LibraryItem.getPersonalizedShelves): Continue Listening, Continue Series,
// Recently Added, Recent Series, Discover, Listen Again, Newest Authors. A
// shelf with nothing on it is left out, as ABS does. `limit` caps each shelf
// (default 10); Recent Series always holds up to five series.
func (h *Handler) handlePersonalized(w http.ResponseWriter, r *http.Request) {
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	limit, _ := libraryPaging(r.URL.Query())
	if limit == 0 {
		limit = 10
	}
	ctx := r.Context()
	store := h.deps.MediaStore
	b := &shelfBuilder{r: r, lib: lib, baseURL: h.absBaseURL(r), shelves: []homeShelf{}}

	inProgress := ItemsQuery{
		Filter: Filter{Kind: FilterProgress, Value: ProgressInProgress}, Sort: SortProgress, Desc: true,
		UserID: a.UserID, ProfileID: a.ProfileID, SkipHiddenProgress: true,
	}
	items, total, err := store.ListAudiobooks(ctx, lib.ID, limit, 0, access, inProgress)
	b.addBooks("continue-listening", "Continue Listening", items, total, err)

	entries, total, err := store.ListContinueSeriesShelf(ctx, lib.ID, a.UserID, a.ProfileID, limit, access)
	b.addContinueSeries(entries, total, err)

	recent := ItemsQuery{Filter: Filter{Kind: FilterRecent}, Sort: SortAddedAt, Desc: true}
	items, total, err = store.ListAudiobooks(ctx, lib.ID, limit, 0, access, recent)
	b.addBooks("recently-added", "Recently Added", items, total, err)

	series, total, err := store.ListRecentSeriesShelf(ctx, lib.ID, 5, access)
	b.addRecentSeries(series, total, err)

	items, total, err = store.ListDiscoverShelf(ctx, lib.ID, a.UserID, a.ProfileID, limit, access)
	b.addBooks("discover", "Discover", items, total, err)

	finished := ItemsQuery{
		Filter: Filter{Kind: FilterProgress, Value: ProgressFinished}, Sort: SortProgress, Desc: true,
		UserID: a.UserID, ProfileID: a.ProfileID,
	}
	items, total, err = store.ListAudiobooks(ctx, lib.ID, limit, 0, access, finished)
	b.addBooks("listen-again", "Listen Again", items, total, err)

	authors, total, err := store.ListNewestAuthorsShelf(ctx, lib.ID, limit, access)
	b.addNewestAuthors(authors, total, err)

	writeJSON(w, http.StatusOK, b.shelves)
}

// homeShelf is one shelf of the personalized response.
type homeShelf struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	LabelStringKey string `json:"labelStringKey"`
	Type           string `json:"type"`
	Entities       any    `json:"entities"`
	Total          int    `json:"total"`
}

// shelfBuilder collects the shelves of one personalized response. A shelf
// whose query failed is logged and left out, like an empty one.
type shelfBuilder struct {
	r       *http.Request
	lib     AudiobookLibrary
	baseURL string
	shelves []homeShelf
}

// ok reports whether a shelf has entries to show, logging a failed query.
func (b *shelfBuilder) ok(id string, n int, err error) bool {
	if err != nil {
		slog.WarnContext(b.r.Context(), "abs home shelf failed", "component", "audiobooks", "library", b.lib.ID, "shelf", id, "err", err)
		return false
	}
	return n > 0
}

// add appends a shelf; ABS's label key is "Label" and the label without
// spaces.
func (b *shelfBuilder) add(id, label, kind string, entities any, total int) {
	b.shelves = append(b.shelves, homeShelf{
		ID: id, Label: label, LabelStringKey: "Label" + strings.ReplaceAll(label, " ", ""), Type: kind, Entities: entities, Total: total,
	})
}

func (b *shelfBuilder) addBooks(id, label string, items []*models.MediaItem, total int, err error) {
	if !b.ok(id, len(items), err) {
		return
	}
	out := make([]MinifiedLibraryItem, 0, len(items))
	for _, it := range items {
		out = append(out, listedItem(it, b.lib, b.baseURL, false))
	}
	b.add(id, label, LibraryMediaType, out, total)
}

// addContinueSeries lists each series' next book. ABS drops the book's own
// series list and names the series the shelf continues instead.
func (b *shelfBuilder) addContinueSeries(entries []ContinueSeriesEntry, total int, err error) {
	if !b.ok("continue-series", len(entries), err) {
		return
	}
	out := make([]MinifiedLibraryItem, 0, len(entries))
	for _, e := range entries {
		item := *e.Item
		item.AudiobookSeries = nil
		it := listedItem(&item, b.lib, b.baseURL, false)
		it.Media.Metadata.Series = &SeriesSequence{ID: e.SeriesID, Name: e.SeriesName, Sequence: optionalText(e.Sequence)}
		out = append(out, it)
	}
	b.add("continue-series", "Continue Series", LibraryMediaType, out, total)
}

// shelfSeries is a Recent Series entity, ABS Series.toOldJSON with books.
type shelfSeries struct {
	ID               string                `json:"id"`
	Name             string                `json:"name"`
	NameIgnorePrefix string                `json:"nameIgnorePrefix"`
	Description      *string               `json:"description"`
	AddedAt          int64                 `json:"addedAt"`
	UpdatedAt        int64                 `json:"updatedAt"`
	LibraryID        string                `json:"libraryId"`
	Books            []MinifiedLibraryItem `json:"books"`
}

func (b *shelfBuilder) addRecentSeries(series []RecentSeries, total int, err error) {
	if !b.ok("recent-series", len(series), err) {
		return
	}
	out := make([]shelfSeries, 0, len(series))
	for _, s := range series {
		books := make([]MinifiedLibraryItem, 0, len(s.Books))
		for _, book := range s.Books {
			// ABS lists these books without their authors and series.
			books = append(books, listedItem(withoutAuthorsAndSeries(book), b.lib, b.baseURL, false))
		}
		out = append(out, shelfSeries{
			ID: s.ID, Name: s.Name, NameIgnorePrefix: titleIgnorePrefix(s.Name),
			AddedAt: s.AddedAt.UnixMilli(), UpdatedAt: s.UpdatedAt.UnixMilli(), LibraryID: audiobookLibraryID(b.lib), Books: books,
		})
	}
	b.add("recent-series", "Recent Series", "series", out, total)
}

// shelfAuthorEntity is a Newest Authors entity, ABS Author.toOldJSONExpanded.
type shelfAuthorEntity struct {
	ID          string  `json:"id"`
	ASIN        *string `json:"asin"`
	Name        string  `json:"name"`
	Description *string `json:"description"`
	ImagePath   *string `json:"imagePath"`
	LibraryID   string  `json:"libraryId"`
	AddedAt     int64   `json:"addedAt"`
	UpdatedAt   int64   `json:"updatedAt"`
	NumBooks    int     `json:"numBooks"`
}

func (b *shelfBuilder) addNewestAuthors(authors []ShelfAuthor, total int, err error) {
	if !b.ok("newest-authors", len(authors), err) {
		return
	}
	out := make([]shelfAuthorEntity, 0, len(authors))
	for _, au := range authors {
		e := shelfAuthorEntity{
			ID: au.ID, Name: au.Name, LibraryID: audiobookLibraryID(b.lib),
			AddedAt: au.AddedAt.UnixMilli(), UpdatedAt: au.UpdatedAt.UnixMilli(), NumBooks: au.NumBooks,
		}
		if au.HasPhoto {
			// The path the author list reports (authorObjectABS).
			e.ImagePath = optionalText("/metadata/authors/" + au.ID + ".jpg")
		}
		out = append(out, e)
	}
	b.add("newest-authors", "Newest Authors", "authors", out, total)
}

// listedItem converts a listed book to the minified shape every ABS list
// uses. In a series filter the metadata names the book's place in that series.
func listedItem(item *models.MediaItem, lib AudiobookLibrary, baseURL string, inSeries bool) MinifiedLibraryItem {
	it := Minify(siloItemToLibraryItem(item, lib, baseURL))
	if inSeries {
		it.Media.Metadata.Series = seriesSequenceOf(item)
	}
	return it
}

// seriesSequenceOf is the book's series and sequence, or nil for none.
func seriesSequenceOf(item *models.MediaItem) *SeriesSequence {
	for _, m := range item.AudiobookSeries {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			continue
		}
		id := m.Key
		if id == "" {
			id = SeriesID(name)
		}
		s := &SeriesSequence{ID: id, Name: name}
		if m.Index != nil {
			s.Sequence = optionalText(absSequenceString(*m.Index))
		}
		return s
	}
	return nil
}

// withoutAuthorsAndSeries copies item without its authors and series.
func withoutAuthorsAndSeries(item *models.MediaItem) *models.MediaItem {
	cp := *item
	cp.AudiobookSeries = nil
	cp.People = nil
	for _, p := range item.People {
		if p.Kind != models.PersonKindAuthor {
			cp.People = append(cp.People, p)
		}
	}
	return &cp
}

// absSequenceString renders a series index as ABS stores a sequence: "2",
// not "2.0".
func absSequenceString(index float64) string {
	return strconv.FormatFloat(index, 'f', -1, 64)
}

// naturalCompare orders strings the way ABS's naturalSort does (an
// Intl.Collator with numeric collation and base sensitivity): letters compare
// without case, and runs of digits compare by value.
func naturalCompare(a, b string) int {
	ar, br := []rune(a), []rune(b)
	i, j := 0, 0
	for i < len(ar) && j < len(br) {
		if unicode.IsDigit(ar[i]) && unicode.IsDigit(br[j]) {
			si, sj := i, j
			for i < len(ar) && unicode.IsDigit(ar[i]) {
				i++
			}
			for j < len(br) && unicode.IsDigit(br[j]) {
				j++
			}
			na := strings.TrimLeft(string(ar[si:i]), "0")
			nb := strings.TrimLeft(string(br[sj:j]), "0")
			if len(na) != len(nb) {
				return len(na) - len(nb)
			}
			if c := strings.Compare(na, nb); c != 0 {
				return c
			}
			continue
		}
		ca, cb := unicode.ToLower(ar[i]), unicode.ToLower(br[j])
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
		i++
		j++
	}
	return (len(ar) - i) - (len(br) - j)
}
