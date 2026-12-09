package abs

import (
	"cmp"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// maxUnpaginatedAuthors clamps the "return all" form of the author list. Real
// ABS has no cap, but at Silo scale (a 250k-book library carries ~98k
// authors) a truly unbounded response crashes non-paginating mobile clients,
// which real ABS never has to survive. Paginated requests are not clamped.
const maxUnpaginatedAuthors = 10000

// absMillis is a timestamp as Audiobookshelf's epoch milliseconds; 0 when
// unknown.
func absMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// absAuthor is Audiobookshelf's Author.toOldJSON, with the optional fields
// its routes add: numBooks (toOldJSONExpanded), lastFirst (author list),
// and libraryItems and series (author page includes).
type absAuthor struct {
	ID           string             `json:"id"`
	ASIN         *string            `json:"asin"`
	Name         string             `json:"name"`
	Description  *string            `json:"description"`
	ImagePath    *string            `json:"imagePath"`
	LibraryID    string             `json:"libraryId"`
	AddedAt      int64              `json:"addedAt"`
	UpdatedAt    int64              `json:"updatedAt"`
	NumBooks     *int               `json:"numBooks,omitempty"`
	LastFirst    *string            `json:"lastFirst,omitempty"`
	Series       *[]absAuthorSeries `json:"series,omitempty"`
	LibraryItems *[]map[string]any  `json:"libraryItems,omitempty"`
}

// absSeriesRef is the series a book of an author page series group carries
// as media.metadata.series.
type absSeriesRef struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	NameIgnorePrefix string `json:"nameIgnorePrefix"`
	Sequence         any    `json:"sequence"`
}

// absAuthorSeries is one series group of the author page.
type absAuthorSeries struct {
	ID    string           `json:"id"`
	Name  string           `json:"name"`
	Items []map[string]any `json:"items"`
}

// authorJSON builds Author.toOldJSON. Silo has no ASIN for people.
// imagePath is a server-local filesystem path in real ABS; clients treat any
// non-null value as "this author has a photo" and fetch it via
// GET /api/authors/{id}/image rather than dereferencing the path, so a
// synthetic ABS-shaped path is emitted when Silo has a photo for the person.
func authorJSON(id, name, description string, hasPhoto bool, libraryID string, addedAt, updatedAt time.Time) *absAuthor {
	out := &absAuthor{
		ID:          id,
		Name:        name,
		Description: optionalText(description),
		LibraryID:   libraryID,
		AddedAt:     absMillis(addedAt),
		UpdatedAt:   absMillis(updatedAt),
	}
	if hasPhoto {
		path := "/metadata/authors/" + id + ".jpg"
		out.ImagePath = &path
	}
	return out
}

// authorSummaryJSON builds Author.toOldJSONExpanded(numBooks), the shape of
// author list entries and search hits.
func authorSummaryJSON(a AuthorSummary, libraryID string) *absAuthor {
	obj := authorJSON(a.ID, a.Name, a.Description, a.HasPhoto, libraryID, a.AddedAt, a.UpdatedAt)
	numBooks := a.NumBooks
	obj.NumBooks = &numBooks
	return obj
}

// absSeries is Audiobookshelf's Series.toOldJSON, with the optional fields
// its routes add. Silo series carry no description.
type absSeries struct {
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	NameIgnorePrefix string  `json:"nameIgnorePrefix"`
	Description      *string `json:"description"`
	AddedAt          int64   `json:"addedAt"`
	UpdatedAt        int64   `json:"updatedAt"`
	LibraryID        string  `json:"libraryId"`
	// TotalDuration is set when the series list sorts by it.
	TotalDuration float64 `json:"totalDuration,omitempty"`
	// Books is set on series list entries.
	Books *[]MinifiedLibraryItem `json:"books,omitempty"`
	// Progress is set by include=progress on the series routes.
	Progress *absSeriesProgress `json:"progress,omitempty"`
	// RSSFeed is the series' feed (or null on the detail routes) for
	// include=rssfeed.
	RSSFeed json.RawMessage `json:"rssFeed,omitempty"`
}

// absSeriesProgress is the caller's progress through a series.
type absSeriesProgress struct {
	LibraryItemIDs         []string `json:"libraryItemIds"`
	LibraryItemIDsFinished []string `json:"libraryItemIdsFinished"`
	IsFinished             bool     `json:"isFinished"`
}

// seriesJSON builds Series.toOldJSON.
func seriesJSON(id, name, libraryID string, addedAt, updatedAt time.Time) *absSeries {
	return &absSeries{
		ID:               id,
		Name:             name,
		NameIgnorePrefix: titleIgnorePrefix(name),
		AddedAt:          absMillis(addedAt),
		UpdatedAt:        absMillis(updatedAt),
		LibraryID:        libraryID,
	}
}

// handleAuthorDetail — GET /authors/{id}. Plain Author.toOldJSON; with
// include=items it adds libraryItems (minified, most recently added first)
// and with include=items,series also series, the books grouped by series
// in series order (AuthorController.findOne).
func (h *Handler) handleAuthorDetail(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	author, err := h.deps.MediaStore.GetAuthorByID(r.Context(), id, access)
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "abs author detail failed", "component", "audiobooks", "err", err, "id", id)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	lib := h.resolveDefaultLibrary(r.Context(), access)
	obj := authorJSON(author.ID, author.Name, author.Description, author.PosterPath != "", audiobookLibraryID(lib), author.AddedAt, author.UpdatedAt)
	// Audiobookshelf splits include on commas without trimming.
	include := strings.Split(r.URL.Query().Get("include"), ",")
	if slices.Contains(include, "items") {
		items, series := authorBooks(author.Books, lib, h.absBaseURL(r))
		obj.LibraryItems = &items
		if slices.Contains(include, "series") {
			obj.Series = &series
		}
	}
	writeJSON(w, http.StatusOK, obj)
}

// authorBooks renders an author's books as minified items and as series
// groups: each book once per series it is in, carrying that series as
// media.metadata.series, the groups in the order their first book appears
// and each in sequence order, books without a sequence last.
func authorBooks(books []*models.MediaItem, lib AudiobookLibrary, baseURL string) ([]map[string]any, []absAuthorSeries) {
	type entry struct {
		item  map[string]any
		index *float64
	}
	items := make([]map[string]any, 0, len(books))
	var order []string
	groups := map[string]*absAuthorSeries{}
	entries := map[string][]entry{}
	for _, b := range books {
		minified := Minify(siloItemToLibraryItem(b, lib, baseURL))
		items = append(items, toWireMap(minified))
		for _, m := range b.AudiobookSeries {
			name := strings.TrimSpace(m.Name)
			if name == "" {
				continue
			}
			sid := cmp.Or(m.Key, SeriesID(name))
			var sequence any
			if m.Index != nil {
				sequence = strconv.FormatFloat(*m.Index, 'f', -1, 64)
			}
			item := toWireMap(minified)
			if meta := wireMetadata(item); meta != nil {
				meta["series"] = absSeriesRef{ID: sid, Name: name, NameIgnorePrefix: titleIgnorePrefix(name), Sequence: sequence}
			}
			if groups[sid] == nil {
				groups[sid] = &absAuthorSeries{ID: sid, Name: name}
				order = append(order, sid)
			}
			entries[sid] = append(entries[sid], entry{item: item, index: m.Index})
		}
	}
	series := make([]absAuthorSeries, 0, len(order))
	for _, sid := range order {
		list := entries[sid]
		slices.SortStableFunc(list, func(a, b entry) int {
			switch {
			case a.index == nil && b.index == nil:
				return 0
			case a.index == nil:
				return 1
			case b.index == nil:
				return -1
			}
			return cmp.Compare(*a.index, *b.index)
		})
		g := groups[sid]
		for _, e := range list {
			g.Items = append(g.Items, e.item)
		}
		series = append(series, *g)
	}
	return items, series
}

// seriesURLID reads a series ID route parameter. Series IDs are lowercased
// names, so clients may send them percent-encoded.
func seriesURLID(r *http.Request, key string) string {
	raw := chi.URLParam(r, key)
	if id, err := url.PathUnescape(raw); err == nil {
		return id
	}
	return raw
}

// handleSeriesDetail — GET /series/{id}. Series.toOldJSON; include=progress
// adds the caller's progress through the series, include=rssfeed adds
// rssFeed (the series' feed, or null).
func (h *Handler) handleSeriesDetail(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	include := strings.Split(r.URL.Query().Get("include"), ",")
	for i := range include {
		include[i] = strings.TrimSpace(include[i])
	}
	h.writeSeriesDetail(w, r, a, access, h.resolveDefaultLibrary(r.Context(), access), seriesURLID(r, "id"), include)
}

// handleLibrarySeriesDetail — GET /libraries/{libraryId}/series/{seriesId}:
// handleSeriesDetail for a series with books in that library.
func (h *Handler) handleLibrarySeriesDetail(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	h.writeSeriesDetail(w, r, a, accessInLibrary(access, lib.ID), lib, seriesURLID(r, "seriesId"), splitInclude(r.URL.Query().Get("include")))
}

func (h *Handler) writeSeriesDetail(w http.ResponseWriter, r *http.Request, a ctxAuth, access catalog.AccessFilter, lib AudiobookLibrary, id string, include []string) {
	series, err := h.deps.MediaStore.GetSeriesByName(r.Context(), id, access)
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "abs series detail failed", "component", "audiobooks", "err", err, "id", id)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	obj := seriesJSON(series.ID, series.Name, audiobookLibraryID(lib), series.AddedAt, series.UpdatedAt)
	if slices.Contains(include, "progress") {
		ids := make([]string, 0, len(series.Books))
		for _, b := range series.Books {
			ids = append(ids, b.ContentID)
		}
		finished, err := h.deps.MediaStore.FinishedAudiobooks(r.Context(), a.UserID, a.ProfileID, ids)
		if err != nil {
			slog.ErrorContext(r.Context(), "abs series progress failed", "component", "audiobooks", "err", err, "id", id)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		done := make([]string, 0, len(finished))
		for _, cid := range ids {
			if finished[cid] {
				done = append(done, cid)
			}
		}
		obj.Progress = &absSeriesProgress{LibraryItemIDs: ids, LibraryItemIDsFinished: done, IsFinished: len(done) >= len(ids)}
	}
	if slices.Contains(include, "rssfeed") {
		obj.RSSFeed = h.seriesFeed(r.Context(), a, access, series.ID)
	}
	writeJSON(w, http.StatusOK, obj)
}

// seriesBookMinified builds a full real-ABS minified library item from the
// limited fields the series-LIST query carries (no full MediaItem). Every
// required minified key is present with a safe placeholder so strict clients
// (Plappa) decode the series card's books[] without crashing.
func seriesBookMinified(contentID, title, libID, baseURL string, updatedAtMs int64) MinifiedLibraryItem {
	return MinifiedLibraryItem{
		ID:          contentID,
		Ino:         contentID,
		LibraryID:   libID,
		FolderID:    VirtualFolderID,
		IsFile:      true,
		MtimeMs:     updatedAtMs,
		CtimeMs:     updatedAtMs,
		BirthtimeMs: updatedAtMs,
		AddedAt:     updatedAtMs,
		UpdatedAt:   updatedAtMs,
		MediaType:   LibraryMediaType,
		Media: minifiedMedia{
			ID: contentID,
			Metadata: minifiedMetadata{
				Title:             title,
				TitleIgnorePrefix: titleIgnorePrefix(title),
				Genres:            []string{},
			},
			CoverPath:     optString("/api/items/" + contentID + "/cover"),
			Tags:          []string{},
			NumTracks:     1,
			NumAudioFiles: 1,
		},
		NumFiles: 1,
	}
}

// handleLibraryAuthors — GET /libraries/{libraryId}/authors. Like
// Audiobookshelf's getAuthors: a request with a limit and a page gets the
// paged envelope, any other the whole list as {authors: [...]}. Entries are
// Author.toOldJSONExpanded plus lastFirst.
func (h *Handler) handleLibraryAuthors(w http.ResponseWriter, r *http.Request) {
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	limit, page, ok := libraryPagingChecked(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	paginated := limit > 0 && q.Has(paramPage)
	sortBy := q.Get("sort")
	sortDesc := q.Get("desc") == "1"
	storeLimit, offset := maxUnpaginatedAuthors, 0
	okOffset := true
	if paginated {
		offset, okOffset = pageOffset(page, limit)
		storeLimit = limit
		if !okOffset {
			storeLimit, offset = 1, math.MaxInt32
		}
	}
	authors, total, err := h.deps.MediaStore.ListLibraryAuthors(r.Context(), lib.ID, storeLimit, offset, sortBy, sortDesc, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs list authors failed", "component", "audiobooks", "library", lib.ID, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !okOffset {
		authors = nil
	}
	if !paginated && total > len(authors) {
		slog.WarnContext(r.Context(), "abs authors truncated for non-paginated request", "component", "audiobooks",
			"library", lib.ID, "total", total, "returned", len(authors))
	}
	libID := audiobookLibraryID(lib)
	results := make([]*absAuthor, 0, len(authors))
	for _, a := range authors {
		obj := authorSummaryJSON(a, libID)
		lf := lastFirst(a.Name)
		obj.LastFirst = &lf
		results = append(results, obj)
	}
	if !paginated {
		writeJSON(w, http.StatusOK, struct {
			Authors []*absAuthor `json:"authors"`
		}{results})
		return
	}
	writeJSON(w, http.StatusOK, absListEnvelope{
		absPage:  absPage{Results: results, Total: total, Limit: limit, Page: page},
		SortBy:   sentParam(q, "sort"),
		SortDesc: sortDesc,
		FilterBy: sentParam(q, "filter"),
		Minified: q.Get("minified") == "1",
		Include:  sentParam(q, "include"),
	})
}

// handleLibrarySeries — GET /libraries/{libraryId}/series. Audiobookshelf's
// series list: every series with a visible book, single-book series
// included, filtered and sorted per the query, each with all its books as
// minified items in series order. Like Audiobookshelf, a request without a
// limit (or limit=0) lists no series but still reports the total.
func (h *Handler) handleLibrarySeries(w http.ResponseWriter, r *http.Request) {
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	limit, page, ok := libraryPagingChecked(w, r)
	if !ok {
		return
	}
	a, _ := absAuthFrom(r)
	q := r.URL.Query()
	include := splitInclude(q.Get("include"))
	offset, okOffset := pageOffset(page, limit)
	queryLimit := limit
	if !okOffset {
		queryLimit, offset = 0, 0
	}
	query := SeriesQuery{
		Sort:      q.Get("sort"),
		Desc:      q.Get("desc") == "1",
		UserID:    a.UserID,
		ProfileID: a.ProfileID,
		Limit:     queryLimit,
		Offset:    offset,
	}
	if f := ParseFilter(q.Get("filter")); f.Kind != "" {
		query.Filter = f
	}
	series, total, err := h.deps.MediaStore.ListLibrarySeriesPage(r.Context(), lib.ID, query, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs list series failed", "component", "audiobooks", "library", lib.ID, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !okOffset {
		series = nil
	}
	var ids []string
	for _, s := range series {
		ids = append(ids, s.BookIDs...)
	}
	byID, err := h.deps.MediaStore.GetAudiobooksByIDs(r.Context(), ids, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs list series books failed", "component", "audiobooks", "library", lib.ID, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	libID := audiobookLibraryID(lib)
	baseURL := h.absBaseURL(r)
	seriesIDs := make([]string, len(series))
	for i, s := range series {
		seriesIDs[i] = s.ID
	}
	feeds := h.seriesFeeds(r.Context(), a, access, include, seriesIDs)
	results := make([]*absSeries, 0, len(series))
	for _, s := range series {
		obj := seriesJSON(s.ID, s.Name, libID, s.AddedAt, s.UpdatedAt)
		obj.RSSFeed = feeds[s.ID]
		if query.Sort == "totalDuration" {
			obj.TotalDuration = s.TotalDuration
		}
		books := make([]MinifiedLibraryItem, 0, len(s.BookIDs))
		for _, id := range s.BookIDs {
			if b := byID[id]; b != nil {
				books = append(books, Minify(siloItemToLibraryItem(b, lib, baseURL)))
			}
		}
		obj.Books = &books
		results = append(results, obj)
	}
	writeJSON(w, http.StatusOK, libraryListEnvelope(results, total, limit, page, q, include))
}

// handleAuthorImage — GET /authors/{id}/image. Public unauthenticated
// route (mounted outside bearerAuth in handler.go). Like Audiobookshelf it
// answers 400 for an image format it cannot render and 404 when the author
// has no image; otherwise CoverResolver mints a URL for the photo and the
// request is redirected there.
func (h *Handler) handleAuthorImage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("raw") == "" {
		switch q.Get("format") {
		case "", "webp", "jpeg", "png":
		default:
			writeABSStatus(w, http.StatusBadRequest)
			return
		}
	}
	photo, err := h.deps.MediaStore.AuthorPhotoPath(r.Context(), chi.URLParam(r, "id"))
	if err != nil || photo == "" || h.deps.CoverResolver == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	target := h.deps.CoverResolver(r.Context(), photo, "")
	if target == "" {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	http.Redirect(w, r, target, http.StatusFound)
}
