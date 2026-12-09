package abs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	_ "golang.org/x/image/webp" // decodes stored covers for jpeg and png requests

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ---------------------------------------------------------------------------
// /libraries list + single-library detail
// ---------------------------------------------------------------------------

// handleLibraries — GET /abs/api/libraries (and /api/libraries)
//
// Returns the list of audiobook media_folders. ABS clients call this to
// populate the library picker and to know which library IDs are valid.
func (h *Handler) handleLibraries(w http.ResponseWriter, r *http.Request) {
	access, _, err := h.accessFilterFromRequest(r)
	if err != nil {
		absError(w, r, http.StatusForbidden, "resolve access", err)
		return
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "list libraries", err)
		return
	}
	withStats := includeHas(r.URL.Query().Get("include"), "stats")
	out := make([]map[string]any, 0, len(libs))
	for _, lib := range libs {
		m := audiobookLibraryMap(lib)
		if withStats {
			// ABS LibraryController.findAll adds getBookLibraryStats to each
			// book library; the Android app asks for it on launch.
			totals, err := h.deps.MediaStore.LibraryTotals(r.Context(), lib.ID, access)
			if err != nil {
				absError(w, r, http.StatusInternalServerError, "library stats", err)
				return
			}
			m["stats"] = totals
		}
		out = append(out, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"libraries": out})
}

// handleLibraryDetail — GET /abs/api/libraries/{libraryId}
func (h *Handler) handleLibraryDetail(w http.ResponseWriter, r *http.Request) {
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	library := audiobookLibraryMap(lib)
	// Real ABS LibraryController.findOne returns the library object DIRECTLY
	// when there is no ?include=filterdata; only the filterdata request wraps
	// it in { filterdata, issues, numUserPlaylists, library }. Returning the
	// wrapped shape unconditionally breaks clients that read library fields
	// off the top level.
	if !includeHas(r.URL.Query().Get("include"), "filterdata") {
		writeJSON(w, http.StatusOK, library)
		return
	}
	fd, err := h.libraryFilterData(r, lib, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "filter data", err)
		return
	}
	// numUserPlaylists drives the bottom-nav "Playlists" tab visibility on the
	// ABS mobile client (BookshelfNavBar.vue gates the tab on it being truthy).
	writeJSON(w, http.StatusOK, map[string]any{
		"filterdata":       fd,
		"issues":           fd.NumIssues,
		"numUserPlaylists": h.countUserPlaylists(r),
		"library":          library,
	})
}

// countUserPlaylists returns the playlist count for the authenticated
// caller, or 0 when no auth / no store is wired (open-mode endpoints
// still serve library detail).
func (h *Handler) countUserPlaylists(r *http.Request) int {
	if h.deps.PlaylistStore == nil {
		return 0
	}
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		return 0
	}
	rows, err := h.deps.PlaylistStore.ListUserPlaylists(r.Context(), a.UserID, a.ProfileID)
	if err != nil {
		return 0
	}
	return len(rows)
}

// ---------------------------------------------------------------------------
// /libraries/{libraryId}/items — paginated audiobook browse
// ---------------------------------------------------------------------------

// handleLibraryItems — GET /abs/api/libraries/{libraryId}/items
//
// LibraryController.getLibraryItems: one page of the library's books, as
// minified items whatever `minified` says (ABS getByFilterAndSort always
// minifies), filtered, sorted, collapsed and paged in SQL.
//
//   - limit / page      — limit 0 or absent is the whole library
//   - filter=<group>.<value> — see ParseFilter and the store's filter rules
//   - sort / desc       — ABS getOrder sort keys
//   - collapseseries=1  — fold books by series; one entry per series
func (h *Handler) handleLibraryItems(w http.ResponseWriter, r *http.Request) {
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}

	q := r.URL.Query()
	limit, page := libraryPaging(q)
	envelope := newLibraryItemsPage(q, limit, page)
	collapse := q.Get("collapseseries") == "1"
	filter := ParseFilter(q.Get("filter"))
	a, _ := absAuthFrom(r)
	query := ItemsQuery{Filter: filter, Sort: q.Get("sort"), Desc: q.Get("desc") == "1", UserID: a.UserID, ProfileID: a.ProfileID}
	inSeries := filter.Kind == FilterSeries && filter.Value != SentinelNoSeries
	if filter.Kind == FilterSeries && collapse {
		// A series filter never collapses. Inside a series ABS folds only the
		// books' other series (libraryHelpers.handleCollapseSubseries); a Silo
		// book belongs to one series, so nothing folds and the series' books
		// are listed by sequence, unless another sort ABS accepts there is
		// asked for.
		if inSeries && query.Sort != "" && !slices.Contains(subseriesSorts, query.Sort) {
			envelope.SortBy = nil
			query.Sort = ""
		}
		if inSeries && query.Sort == "" {
			query.Sort = SortSequence
		}
		collapse = false
	}

	if limit == 0 && !collapse {
		// Stream the whole library rather than building every book in memory
		// before the first byte goes out.
		h.streamLibraryItems(w, r, lib, access, query, inSeries, envelope)
		return
	}

	baseURL := h.absBaseURL(r)
	results, total, err := h.fetchLibraryItemsPage(r.Context(), lib, limit, page, collapse, inSeries, access, query, baseURL)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "list audiobooks", err)
		return
	}
	h.annotateListedItems(r.Context(), a, q.Get("include"), results)
	envelope.Results, envelope.Total = results, total
	writeJSON(w, http.StatusOK, envelope)
}

func (h *Handler) fetchLibraryItemsPage(ctx context.Context, lib AudiobookLibrary, limit, page int, collapse, inSeries bool, access catalog.AccessFilter, query ItemsQuery, baseURL string) ([]MinifiedLibraryItem, int, error) {
	offset, okOffset := pageOffset(page, limit)
	queryLimit := limit
	if !okOffset {
		queryLimit, offset = 1, math.MaxInt32
	}
	results := []MinifiedLibraryItem{}
	if collapse {
		entries, total, err := h.deps.MediaStore.ListAudiobooksCollapsed(ctx, lib.ID, queryLimit, offset, access, query)
		if err != nil || !okOffset {
			return results, total, err
		}
		for _, e := range entries {
			results = append(results, collapsedLibraryItem(listedItem(e.Item, lib, baseURL, false), e))
		}
		return results, total, nil
	}
	items, total, err := h.deps.MediaStore.ListAudiobooks(ctx, lib.ID, queryLimit, offset, access, query)
	if err != nil || !okOffset {
		return results, total, err
	}
	for _, item := range items {
		results = append(results, listedItem(item, lib, baseURL, inSeries))
	}
	return results, total, nil
}

// subseriesSorts are the sorts ABS accepts for a collapsed series filter
// (libraryHelpers VALID_COLLAPSE_SUBSERIES_SORTS).
var subseriesSorts = []string{
	SortAddedAt, SortSize, SortBirthtime, SortMtime, SortDuration, SortPublishedYear, SortAuthorName,
	SortAuthorNameLF, SortTitle, SortSequence, SortProgress, SortProgressCreatedAt, SortProgressFinished, SortRandom,
}

// libraryItemsPage is the getLibraryItems payload. sortBy and filterBy
// appear only when the request sent sort and filter, and include is the
// lowercased, trimmed list ABS echoes. A nil Results leaves the key out, for
// the streamed tail.
type libraryItemsPage struct {
	Results        any     `json:"results,omitempty"`
	Total          int     `json:"total"`
	Limit          int     `json:"limit"`
	Page           int     `json:"page"`
	SortBy         *string `json:"sortBy,omitempty"`
	SortDesc       bool    `json:"sortDesc"`
	FilterBy       *string `json:"filterBy,omitempty"`
	MediaType      string  `json:"mediaType"`
	Minified       bool    `json:"minified"`
	CollapseSeries bool    `json:"collapseseries"`
	Include        string  `json:"include"`
	Offset         int     `json:"offset"`
}

func newLibraryItemsPage(q url.Values, limit, page int) *libraryItemsPage {
	include := []string{}
	for _, v := range strings.Split(q.Get("include"), ",") {
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			include = append(include, v)
		}
	}
	offset, _ := pageOffset(page, limit)
	env := &libraryItemsPage{
		Results:        []MinifiedLibraryItem{},
		Limit:          limit,
		Page:           page,
		SortDesc:       q.Get("desc") == "1",
		MediaType:      LibraryMediaType,
		Minified:       q.Get("minified") == "1",
		CollapseSeries: q.Get("collapseseries") == "1",
		Include:        strings.Join(include, ","),
		Offset:         offset,
	}
	if q.Has("sort") {
		sortBy := q.Get("sort")
		env.SortBy = &sortBy
	}
	if q.Has("filter") {
		filterBy := q.Get("filter")
		env.FilterBy = &filterBy
	}
	return env
}

// The paging query parameters of the ABS library routes.
const (
	limitParam = "limit"
	pageParam  = "page"
)

// libraryPaging reads limit and page as the ABS library middleware leaves
// them: a value that is not a number counts as 0. resolveLibrary has already
// rejected negative and fractional ones.
func libraryPaging(q url.Values) (limit, page int) {
	limit, _ = libraryPageParam(q, limitParam)
	limit = min(limit, maxLibraryPageLimit)
	page, _ = libraryPageParam(q, pageParam)
	return limit, page
}

// libraryPageParam parses one paging parameter like JavaScript Number():
// absent or not a number is 0; ok is false for a negative, fractional, NaN or
// infinite number, which the ABS middleware answers with 400.
func libraryPageParam(q url.Values, key string) (n int, ok bool) {
	raw := strings.TrimSpace(q.Get(key))
	if raw == "" {
		return 0, true
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, true
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f != math.Trunc(f) {
		return 0, false
	}
	return int(min(f, math.MaxInt32)), true
}

// ---------------------------------------------------------------------------
// Cover and stub endpoints for authors / series / search / personalized
// ---------------------------------------------------------------------------

// handleItemCover — GET /api/items/{id}/cover (unauthenticated, as in ABS)
//
// Real ABS resizes the cover to width (default 400) and height, encodes it as
// format (webp when the request accepts it, else jpeg), and serves the
// original file for raw=1; a malformed width, height or format is 400 and a
// book without a cover 404. Silo keeps covers as webp variants on its
// artwork ladder, so width (or height, covers being square) picks the
// narrowest variant at least that wide and raw the stored original, and the
// response redirects to it. An explicit jpeg or png format is transcoded
// from that variant and served, for clients that cannot decode webp
// (AudioBooth's watch app asks for jpeg). Without a format the webp variant
// is served whatever the Accept header says, which keeps covers off the
// transcoding path.
func (h *Handler) handleItemCover(w http.ResponseWriter, r *http.Request) {
	contentID := chi.URLParam(r, "id")
	if contentID == "" {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	if q.Get("ts") != "" {
		w.Header().Set("Cache-Control", "private, max-age=86400")
	}
	size := "original"
	format := ""
	if q.Get("raw") == "" {
		width, okW := coverDimension(q.Get("width"))
		height, okH := coverDimension(q.Get("height"))
		format = strings.ToLower(q.Get("format"))
		if !okW || !okH || (format != "" && format != imageWebP && format != imageJPEG && format != imagePNG) {
			writeABSStatus(w, http.StatusBadRequest)
			return
		}
		if width == 0 {
			width = 400
		}
		size = string(imagesize.Width(max(width, height)))
	}
	// Reads only the poster column: this route runs once per cover on every
	// bookshelf page.
	target, err := h.deps.MediaStore.AudiobookPosterPath(r.Context(), contentID)
	if err != nil || target == "" {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	// Raw silo paths (e.g. "local/audiobooks/.../original.webp") resolve
	// through the CoverResolver into a URL the client can fetch.
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		resolved := ""
		if h.deps.CoverResolver != nil {
			resolved = h.deps.CoverResolver(r.Context(), target, size)
		}
		if resolved == "" {
			writeABSStatus(w, http.StatusNotFound)
			return
		}
		target = resolved
	}
	if format == imageJPEG || format == imagePNG {
		h.serveTranscodedCover(w, r, target, format)
		return
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// coverDimension parses a cover width or height: 0 when absent, ok false
// when it is not a positive integer. Values above 4096 are clamped, as ABS
// clamps them.
func coverDimension(raw string) (int, bool) {
	if raw == "" {
		return 0, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, false
	}
	return min(n, 4096), true
}

const (
	// MaxCoverBytes bounds a cover read for transcoding.
	MaxCoverBytes             = 16 << 20
	coverFetchTimeout         = 15 * time.Second
	coverTranscodeConcurrency = 4
	maxCoverDecodeDimension   = 4096
	maxCoverDecodePixels      = 4096 * 4096
	coverCacheMaxEntries      = 64
	coverCacheMaxBytes        = 16 << 20
	coverCacheTTL             = 10 * time.Minute
)

var (
	errCoverUnavailable = errors.New("cover unavailable")
	errCoverEncode      = errors.New("cover encode failed")
)

type coverCacheEntry struct {
	data      []byte
	expiresAt time.Time
	lastUsed  time.Time
}

type coverTranscodeCache struct {
	mu      sync.Mutex
	entries map[string]coverCacheEntry
	bytes   int
}

func newCoverTranscodeCache() *coverTranscodeCache {
	return &coverTranscodeCache{entries: make(map[string]coverCacheEntry)}
}

func (c *coverTranscodeCache) get(key string, now time.Time) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if !now.Before(e.expiresAt) {
		delete(c.entries, key)
		c.bytes -= len(e.data)
		return nil, false
	}
	e.lastUsed = now
	c.entries[key] = e
	return e.data, true
}

func (c *coverTranscodeCache) put(key string, data []byte, now time.Time) {
	if c == nil || len(data) == 0 || len(data) > coverCacheMaxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if prev, ok := c.entries[key]; ok {
		c.bytes -= len(prev.data)
		delete(c.entries, key)
	}
	for k, e := range c.entries {
		if !now.Before(e.expiresAt) {
			delete(c.entries, k)
			c.bytes -= len(e.data)
		}
	}
	for len(c.entries) >= coverCacheMaxEntries || c.bytes+len(data) > coverCacheMaxBytes {
		oldestKey := ""
		var oldestTime time.Time
		for k, e := range c.entries {
			if oldestKey == "" || e.lastUsed.Before(oldestTime) {
				oldestKey, oldestTime = k, e.lastUsed
			}
		}
		if oldestKey == "" {
			break
		}
		c.bytes -= len(c.entries[oldestKey].data)
		delete(c.entries, oldestKey)
	}
	c.entries[key] = coverCacheEntry{data: data, expiresAt: now.Add(coverCacheTTL), lastUsed: now}
	c.bytes += len(data)
}

// serveTranscodedCover fetches the cover at target and serves it encoded as
// format (jpeg or png), coalescing concurrent requests, bounding concurrency
// and decoded dimensions, and caching recent variants. A cover that cannot be
// fetched or decoded is 404, as a missing cover is.
func (h *Handler) serveTranscodedCover(w http.ResponseWriter, r *http.Request, target, format string) {
	key := format + "\x00" + target
	if cached, ok := h.coverCache.get(key, time.Now()); ok {
		writeCoverBytes(w, r, format, cached)
		return
	}
	ch := h.coverFlight.DoChan(key, func() (any, error) {
		if cached, ok := h.coverCache.get(key, time.Now()); ok {
			return cached, nil
		}
		ctx, cancel := h.batchContext(coverFetchTimeout)
		defer cancel()
		return h.transcodeCover(ctx, key, target, format)
	})
	select {
	case <-r.Context().Done():
		return
	case res := <-ch:
		if res.Err != nil {
			if errors.Is(res.Err, errCoverEncode) {
				writeABSStatus(w, http.StatusInternalServerError)
				return
			}
			writeABSStatus(w, http.StatusNotFound)
			return
		}
		out, _ := res.Val.([]byte)
		writeCoverBytes(w, r, format, out)
	}
}

func (h *Handler) transcodeCover(ctx context.Context, key, target, format string) ([]byte, error) {
	if h.coverSem != nil {
		select {
		case h.coverSem <- struct{}{}:
			defer func() { <-h.coverSem }()
		case <-ctx.Done():
			return nil, errCoverUnavailable
		}
	}
	raw, err := h.fetchCoverBytes(ctx, target)
	if err != nil || len(raw) == 0 || len(raw) > MaxCoverBytes {
		return nil, errCoverUnavailable
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxCoverDecodeDimension || cfg.Height > maxCoverDecodeDimension ||
		int64(cfg.Width)*int64(cfg.Height) > maxCoverDecodePixels {
		slog.DebugContext(ctx, "abs cover: rejected image dimensions", "component", "audiobooks", "width", cfg.Width, "height", cfg.Height, "err", err)
		return nil, errCoverUnavailable
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		slog.DebugContext(ctx, "abs cover: decode failed", "component", "audiobooks", "err", err)
		return nil, errCoverUnavailable
	}
	var buf bytes.Buffer
	if format == imagePNG {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errCoverEncode, err)
	}
	out := buf.Bytes()
	h.coverCache.put(key, out, time.Now())
	return out, nil
}

func (h *Handler) fetchCoverBytes(ctx context.Context, target string) ([]byte, error) {
	if h.deps.CoverFetcher != nil {
		return h.deps.CoverFetcher(ctx, target)
	}
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		return nil, errCoverUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	client := h.coverClient
	if client == nil {
		return nil, errCoverUnavailable
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errCoverUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxCoverBytes+1))
	if err != nil || len(data) > MaxCoverBytes {
		return nil, errCoverUnavailable
	}
	return data, nil
}

func writeCoverBytes(w http.ResponseWriter, r *http.Request, format string, data []byte) {
	w.Header().Set("Content-Type", "image/"+format)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// ---------------------------------------------------------------------------
// Library resolver
// ---------------------------------------------------------------------------

// resolveLibrary looks up the library identified by the {libraryId} URL
// param, handling the virtual "silo-audiobooks" sentinel, within the caller's
// access scope. Returns (lib, access, true) on success, so the handler reads
// the library with the same filter that authorized it, or writes an error and
// returns (zero, zero, false).
func (h *Handler) resolveLibrary(w http.ResponseWriter, r *http.Request) (AudiobookLibrary, catalog.AccessFilter, bool) {
	idStr := chi.URLParam(r, "libraryId")
	if idStr == "" {
		idStr = chi.URLParam(r, "id")
	}

	a, _ := absAuthFrom(r)
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return AudiobookLibrary{}, catalog.AccessFilter{}, false
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "list libraries", err)
		return AudiobookLibrary{}, catalog.AccessFilter{}, false
	}

	// Virtual sentinel → first library.
	if idStr == "" || idStr == VirtualLibraryID {
		if !validLibraryPaging(w, r) {
			return AudiobookLibrary{}, catalog.AccessFilter{}, false
		}
		if len(libs) > 0 {
			return libs[0], access, true
		}
		// No libraries configured yet: return a virtual one so ABS clients
		// still get a sensible (empty) browse response.
		return virtualAudiobookLibrary(), access, true
	}

	n, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeLibraryText(w, http.StatusNotFound, "Library not found")
		return AudiobookLibrary{}, catalog.AccessFilter{}, false
	}
	for _, lib := range libs {
		if lib.ID == n {
			if !validLibraryPaging(w, r) {
				return AudiobookLibrary{}, catalog.AccessFilter{}, false
			}
			return lib, access, true
		}
	}
	writeLibraryText(w, http.StatusNotFound, "Library not found")
	return AudiobookLibrary{}, catalog.AccessFilter{}, false
}

// validLibraryPaging rejects a negative or fractional limit or page, as the
// ABS library middleware does for every /libraries/{id} route.
func validLibraryPaging(w http.ResponseWriter, r *http.Request) bool {
	for _, key := range []string{limitParam, pageParam} {
		if _, ok := libraryPageParam(r.URL.Query(), key); !ok {
			writeLibraryText(w, http.StatusBadRequest, "Invalid request. "+key+" must be a positive integer")
			return false
		}
	}
	return true
}

// writeLibraryText writes an ABS plain-text answer, such as
// res.status(404).send('Library not found').
func writeLibraryText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// ---------------------------------------------------------------------------
// silo MediaItem → ABS LibraryItem translation
// ---------------------------------------------------------------------------

// siloItemToLibraryItem converts an audiobook into the ABS expanded item
// without its files: paths, counts and sizes come from the file summary the
// store loads with every listing (no filesystem read), and the file lists
// are empty. List and shelf endpoints send it minified. lib is the library
// the item is shown in; its folders give the item's folderId and relPath.
func siloItemToLibraryItem(item *models.MediaItem, lib AudiobookLibrary, _ string) LibraryItem {
	stats := item.AudiobookFiles
	if stats == nil {
		stats = &models.AudiobookFileStats{}
	}
	addedAtMs := int64(0)
	if item.AddedAt != nil {
		addedAtMs = item.AddedAt.UnixMilli()
	}
	li := LibraryItem{
		ID:          item.ContentID,
		LibraryID:   audiobookLibraryID(lib),
		MediaType:   LibraryMediaType,
		AddedAt:     addedAtMs,
		UpdatedAt:   item.UpdatedAt.UnixMilli(),
		MtimeMs:     msOr(stats.NewestModifiedAt, addedAtMs),
		CtimeMs:     msOr(stats.NewestModifiedAt, addedAtMs),
		BirthtimeMs: msOr(stats.OldestModifiedAt, addedAtMs),
		// A book whose files are all gone (or out of the caller's reach) is
		// missing, as an ABS item whose folder disappeared.
		IsMissing:   item.AudiobookFiles != nil && stats.NumFiles == 0,
		NumFiles:    stats.NumFiles,
		Size:        stats.Size,
		LastScan:    msOr(stats.ScannedAt, addedAtMs),
		ScanVersion: ServerVersion,
		Media: LibraryItemMedia{
			ID:            item.ContentID,
			LibraryItemID: item.ContentID,
			Metadata:      siloItemToMetadata(item),
			CoverPath:     itemCoverPath(item, ""),
			Tags:          []string{},
			NumTracks:     stats.NumFiles,
			NumAudioFiles: stats.NumFiles,
			NumChapters:   stats.NumChapters,
			Duration:      audiobookDurationSeconds(item),
			Size:          stats.Size,
			AudioFiles:    []AudioFile{},
			Chapters:      []ChapterABS{},
			Tracks:        []AudioTrack{},
		},
		LibraryFiles: []LibraryFile{},
	}
	if item.AudiobookChapters != nil {
		li.Media.NumChapters = len(item.AudiobookChapters)
	}
	setItemRoot(&li, lib, stats.RootPath, stats.RootIsFile)
	return li
}

// adminChapters is an admin's chapter list for a book in ABS shape, or nil
// when the book has none and its chapters come from its files.
func adminChapters(item *models.MediaItem) []ChapterABS {
	if item.AudiobookChapters == nil {
		return nil
	}
	out := make([]ChapterABS, 0, len(item.AudiobookChapters))
	for i, c := range item.AudiobookChapters {
		out = append(out, ChapterABS{ID: i, Start: c.StartSeconds, End: c.EndSeconds, Title: c.Title})
	}
	return out
}

// setItemRoot fills the item's ino, folder, and paths from its root (its
// folder, or its file for a loose single-file book).
func setItemRoot(li *LibraryItem, lib AudiobookLibrary, root string, isFile bool) {
	li.IsFile = isFile
	li.FolderID = VirtualFolderID
	if len(lib.Folders) > 0 {
		li.FolderID = strconv.FormatInt(lib.Folders[0].ID, 10)
	}
	if root == "" {
		li.Ino = inoForPath(li.ID)
		return
	}
	li.Ino = inoForPath(root)
	li.Path = filepath.ToSlash(root)
	rel, folder, ok := libraryRelPath(lib, root)
	li.RelPath = rel
	if ok {
		li.FolderID = strconv.FormatInt(folder.ID, 10)
	}
}

// itemCoverPath is ABS media.coverPath: null when the book has no cover, so
// clients show their placeholder instead of fetching a cover that 404s. ABS
// sends the cover file's server path; Silo sends that path when the cover
// is an image in the book's folder: the one an admin picked (its source is
// a file:// path), or else, for a cover the scan took from the folder (no
// source), the folder's cover image (sidecar, found in a folder listing).
// Any other cover, uploaded or fetched, is the cover route, which serves the
// stored cover either way.
func itemCoverPath(item *models.MediaItem, sidecar string) *string {
	if strings.TrimSpace(item.PosterPath) == "" {
		return nil
	}
	if picked, ok := strings.CutPrefix(item.PosterSourcePath, localCoverSourcePrefix); ok && picked != "" {
		return &picked
	}
	if sidecar != "" && item.PosterSourcePath == "" {
		return &sidecar
	}
	p := "/api/items/" + item.ContentID + "/cover"
	return &p
}

func msOr(t time.Time, fallback int64) int64 {
	if t.IsZero() {
		return fallback
	}
	return t.UnixMilli()
}

// optString is s, or nil when s is blank: ABS sends null for a metadata
// field without a value.
func optString(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// siloItemToMetadata is ABS Book.oldMetadataToJSONExpanded for a Silo
// audiobook. Authors and narrators come from item.People, series from the
// audiobook_series rows hydrated onto the item, the publisher from Studios,
// and the subtitle from the tagline enrichment fills. Silo stores no ISBN or
// ASIN on the item, so those are null.
func siloItemToMetadata(item *models.MediaItem) Metadata {
	authors := make([]AuthorObj, 0)
	narrators := make([]string, 0)
	authorNames := make([]string, 0)
	lfNames := make([]string, 0)
	for _, p := range item.People {
		switch p.Kind {
		case models.PersonKindAuthor:
			authors = append(authors, AuthorObj{ID: strconv.FormatInt(p.ID, 10), Name: p.Name})
			authorNames = append(authorNames, p.Name)
			lfNames = append(lfNames, lastFirst(p.Name))
		case models.PersonKindNarrator:
			narrators = append(narrators, p.Name)
		}
	}

	series := make([]SeriesObj, 0, len(item.AudiobookSeries))
	seriesNames := make([]string, 0, len(item.AudiobookSeries))
	for _, membership := range item.AudiobookSeries {
		name := strings.TrimSpace(membership.Name)
		if name == "" {
			continue
		}
		id := membership.Key
		if id == "" {
			id = SeriesID(name)
		}
		obj := SeriesObj{ID: id, Name: name}
		label := name
		if membership.Index != nil {
			obj.Sequence = strconv.FormatFloat(*membership.Index, 'f', -1, 64)
			label += " #" + obj.Sequence
		}
		series = append(series, obj)
		seriesNames = append(seriesNames, label)
	}

	var publishedYear, publishedDate *string
	if item.Year > 0 {
		y := strconv.Itoa(item.Year)
		publishedYear = &y
	}
	// A release date the scanner padded from a bare year (YYYY-01-01) is a
	// year, not a date.
	if item.ReleaseDate != nil && *item.ReleaseDate != "" &&
		(publishedYear == nil || *item.ReleaseDate != *publishedYear+"-01-01") {
		publishedDate = optString(*item.ReleaseDate)
	}

	genres := item.Genres
	if genres == nil {
		genres = []string{}
	}
	var publisher *string
	if len(item.Studios) > 0 {
		publisher = optString(item.Studios[0])
	}

	return Metadata{
		Title:             item.Title,
		Subtitle:          optString(item.Tagline),
		Authors:           authors,
		Narrators:         narrators,
		Series:            series,
		Genres:            genres,
		PublishedYear:     publishedYear,
		PublishedDate:     publishedDate,
		Publisher:         publisher,
		Description:       optString(item.Overview),
		Language:          optString(item.OriginalLanguage),
		TitleIgnorePrefix: titleIgnorePrefix(item.Title),
		AuthorName:        strings.Join(authorNames, ", "),
		AuthorNameLF:      strings.Join(lfNames, ", "),
		NarratorName:      strings.Join(narrators, ", "),
		SeriesName:        strings.Join(seriesNames, ", "),
		DescriptionPlain:  optString(stripHTML(item.Overview)),
	}
}

// audiobookLanguage preserves the source language when it is known. Older
// audiobook rows may not have a language tag; an empty value is preferable to
// claiming every book is English.
func audiobookLanguage(item *models.MediaItem) string {
	if item == nil {
		return ""
	}
	if language := strings.TrimSpace(item.OriginalLanguage); language != "" {
		return language
	}
	return strings.TrimSpace(item.DefaultMetadataLanguage)
}

func audiobookDurationSeconds(item *models.MediaItem) float64 {
	if item == nil {
		return 0
	}
	if item.AudiobookDurationSeconds > 0 {
		return item.AudiobookDurationSeconds
	}
	return float64(item.Runtime) * 60
}

// siloItemToLibraryItemDetail is ABS LibraryItem.toOldJSONExpanded for one
// audiobook: siloItemToLibraryItem plus its audio files, tracks, chapters,
// and library files. The library files come from a listing of the book's
// folder, so they include its cover image and other extras; when the folder
// cannot be read they are the audio files alone.
func siloItemToLibraryItemDetail(item *models.MediaItem, files []*models.MediaFile, lib AudiobookLibrary, baseURL string) LibraryItem {
	return buildLibraryItemDetail(item, files, lib, baseURL, true)
}

func buildLibraryItemDetail(item *models.MediaItem, files []*models.MediaFile, lib AudiobookLibrary, baseURL string, withListing bool) LibraryItem {
	li := siloItemToLibraryItem(item, lib, baseURL)
	root := itemRootPath(files)
	if root == "" && item.AudiobookFiles != nil {
		root = item.AudiobookFiles.RootPath
	}
	isFile := len(files) == 1 && files[0] != nil && files[0].FilePath == root
	if root != "" {
		setItemRoot(&li, lib, root, isFile)
	}

	pathTitle, pathYear := bookPathTitleYear(li.RelPath, isFile)
	audioFiles := buildAudioFiles(root, files, pathTitle, pathYear)
	tracks := buildTracks(item.ContentID, audioFiles)

	var listing []folderEntry
	if withListing && root != "" {
		var err error
		if listing, err = listBookFolder(root, files); err != nil {
			slog.Debug("abs item detail: book folder not readable", "component", "audiobooks", "item", item.ContentID, "err", err)
		}
	}
	var libraryFiles []LibraryFile
	var size int64
	if withListing {
		libraryFiles = buildLibraryFiles(root, audioFiles, listing, li.AddedAt)
		for _, lf := range libraryFiles {
			size += lf.Metadata.Size
		}
	}

	duration := 0.0
	var mediaSize int64
	for _, af := range audioFiles {
		mediaSize += af.Metadata.Size
	}
	for _, t := range tracks {
		duration += t.Duration
	}
	if duration == 0 {
		duration = li.Media.Duration
	}

	li.Media.AudioFiles = audioFiles
	li.Media.Tracks = tracks
	li.Media.Chapters = buildChapters(item.Title, audioFiles)
	if chapters := adminChapters(item); chapters != nil {
		li.Media.Chapters = chapters
	}
	li.Media.NumTracks = len(tracks)
	li.Media.NumAudioFiles = len(audioFiles)
	li.Media.NumChapters = len(li.Media.Chapters)
	li.Media.Duration = duration
	if withListing {
		li.Media.Size = mediaSize
		li.Media.CoverPath = itemCoverPath(item, sidecarCoverPath(root, listing))
		li.LibraryFiles = libraryFiles
		li.NumFiles = len(libraryFiles)
		li.Size = size
		li.IsMissing = len(files) == 0
	}
	return li
}

// slugify produces a stable ID-from-name, identical to the plugin's translate.go
// implementation so derived IDs round-trip consistently.
func slugify(name string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(name) {
		switch {
		case isLetterOrDigit(r):
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteRune('-')
				prevDash = true
			}
		}
	}
	return strings.TrimRight(b.String(), "-")
}

func isLetterOrDigit(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}

// includeHas tests whether an "include" comma-separated query value contains
// the given key.
func includeHas(raw, want string) bool {
	if raw == "" {
		return false
	}
	for _, p := range strings.Split(raw, ",") {
		if strings.EqualFold(strings.TrimSpace(p), want) {
			return true
		}
	}
	return false
}

// streamLibraryItems writes a whole-library items response as the store hands
// over batches: `{"results":[` then each item, then the rest of envelope with
// its total. A store failure before the first byte is a 500; after it, the
// response is cut short, which the client sees as a broken body.
func (h *Handler) streamLibraryItems(w http.ResponseWriter, r *http.Request, lib AudiobookLibrary, access catalog.AccessFilter, query ItemsQuery, inSeries bool, envelope *libraryItemsPage) {
	baseURL := h.absBaseURL(r)
	enc := json.NewEncoder(w)
	started, first := false, true
	onTotal := func(total int) error {
		envelope.Total = total
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		started = true
		_, err := io.WriteString(w, `{"results":[`)
		return err
	}
	a, _ := absAuthFrom(r)
	include := r.URL.Query().Get("include")
	emit := func(items []*models.MediaItem) error {
		batch := make([]MinifiedLibraryItem, len(items))
		for i, item := range items {
			batch[i] = listedItem(item, lib, baseURL, inSeries)
		}
		h.annotateListedItems(r.Context(), a, include, batch)
		for _, it := range batch {
			if !first {
				if _, err := io.WriteString(w, ","); err != nil {
					return err
				}
			}
			first = false
			if err := enc.Encode(it); err != nil {
				return err
			}
		}
		return nil
	}
	err := h.deps.MediaStore.StreamAudiobooks(r.Context(), lib.ID, access, query, onTotal, emit)
	if err != nil && !started {
		absError(w, r, http.StatusInternalServerError, "list audiobooks", err)
		return
	}
	if err != nil {
		slog.WarnContext(r.Context(), "abs whole-library listing cut short", "component", "audiobooks", "library", lib.ID, "err", err)
		return
	}
	if !started {
		// Nothing matched: the store reports no total and emits nothing.
		writeJSON(w, http.StatusOK, envelope)
		return
	}
	envelope.Results = nil
	tail, err := json.Marshal(envelope)
	if err != nil {
		return
	}
	_, _ = io.WriteString(w, "],")
	_, _ = w.Write(tail[1:])
	_, _ = io.WriteString(w, "\n")
}
