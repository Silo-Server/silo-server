package abs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// writeABSStatus answers like Express's res.sendStatus(code), which
// Audiobookshelf uses for most refusals: the status text as a plain-text body.
func writeABSStatus(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(http.StatusText(code)))
}

// writeABSText answers like Express's res.status(code).send(text), which
// Audiobookshelf uses for validation errors. Express labels a string body
// HTML.
func writeABSText(w http.ResponseWriter, code int, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(text))
}

// absError logs a failed request's cause and answers with the status text
// only, as Audiobookshelf's res.sendStatus does; internal error text never
// reaches the client.
func absError(w http.ResponseWriter, r *http.Request, status int, what string, err error) {
	level := slog.LevelWarn
	if status >= http.StatusInternalServerError {
		level = slog.LevelError
	}
	slog.Log(r.Context(), level, "abs request failed", "component", "audiobooks", "what", what, "path", r.URL.Path, "status", status, "err", err)
	writeABSStatus(w, status)
}

// writeABSOK answers 200 with "OK", Audiobookshelf's res.sendStatus(200).
func writeABSOK(w http.ResponseWriter) { writeABSStatus(w, http.StatusOK) }

// keyPodcasts is the podcasts member of Audiobookshelf's per-media-type
// responses; Silo's are always empty.
const keyPodcasts = "podcasts"

// Query parameters the library list routes read.
const (
	paramLimit = "limit"
	paramPage  = "page"
	// maxLibraryPageLimit caps explicit non-zero page sizes so a client cannot
	// trigger huge allocations or int32 overflow via limit=2147483647.
	maxLibraryPageLimit = 10000
)

// libraryPagingChecked reads limit and page as Audiobookshelf's library routes do
// (LibraryController.middleware): a non-numeric value counts as 0, and a
// negative, non-finite, or fractional one is refused with 400.
func libraryPagingChecked(w http.ResponseWriter, r *http.Request) (limit, page int, ok bool) {
	q := r.URL.Query()
	for _, key := range []string{paramLimit, paramPage} {
		raw, sent := q[key]
		if !sent || len(raw) == 0 {
			continue
		}
		n := 0
		if f, err := strconv.ParseFloat(strings.TrimSpace(raw[0]), 64); err == nil {
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f != math.Trunc(f) || f > math.MaxInt32 {
				writeABSText(w, http.StatusBadRequest, "Invalid request. "+key+" must be a positive integer")
				return 0, 0, false
			}
			n = int(f)
		}
		if key == paramLimit {
			limit = min(n, maxLibraryPageLimit)
		} else {
			page = n
		}
	}
	return limit, page, true
}

// splitInclude parses an include= list the way Audiobookshelf's library
// routes do: comma-separated, trimmed, lowercased, empties dropped.
func splitInclude(raw string) []string {
	out := []string{}
	for _, v := range strings.Split(raw, ",") {
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// absPage is the paged list envelope of Audiobookshelf's playlists route.
type absPage struct {
	Results any `json:"results"`
	Total   int `json:"total"`
	Limit   int `json:"limit"`
	Page    int `json:"page"`
}

// absListEnvelope is the paged envelope of Audiobookshelf's series, authors
// and collections routes. sortBy, filterBy and (for authors) include are
// omitted when the client sent none, as JSON drops their undefined values
// there.
type absListEnvelope struct {
	absPage
	SortBy   *string `json:"sortBy,omitempty"`
	SortDesc bool    `json:"sortDesc"`
	FilterBy *string `json:"filterBy,omitempty"`
	Minified bool    `json:"minified"`
	Include  *string `json:"include,omitempty"`
}

// sentParam returns the query parameter's first value, or nil when absent.
func sentParam(q url.Values, key string) *string {
	if v, ok := q[key]; ok && len(v) > 0 {
		return &v[0]
	}
	return nil
}

// libraryListEnvelope builds the series and collections list envelope, whose
// include is the parsed list rejoined.
func libraryListEnvelope(results any, total, limit, page int, q url.Values, include []string) absListEnvelope {
	joined := strings.Join(include, ",")
	return absListEnvelope{
		absPage:  absPage{Results: results, Total: total, Limit: limit, Page: page},
		SortBy:   sentParam(q, "sort"),
		SortDesc: q.Get("desc") == "1",
		FilterBy: sentParam(q, "filter"),
		Minified: q.Get("minified") == "1",
		Include:  &joined,
	}
}

// pageBounds returns the [start, end) slice bounds of page for limit over
// total entries; limit 0 means every entry, as in Audiobookshelf's
// collections and playlists lists. Uses overflow-safe arithmetic so large
// page or limit values return an empty slice instead of panicking.
func pageBounds(total, limit, page int) (int, int) {
	if total <= 0 {
		return 0, 0
	}
	if limit <= 0 {
		return 0, total
	}
	if page < 0 {
		return 0, 0
	}
	if page >= total || (page > 0 && limit > total/page) {
		return total, total
	}
	start := page * limit
	if start >= total {
		return total, total
	}
	if limit > total-start {
		return start, total
	}
	return start, start + limit
}

// pageOffset computes page*limit without integer overflow, bounded to
// math.MaxInt32 for PostgreSQL int4 OFFSET safety. ok is false when the
// requested page lies past addressable rows.
func pageOffset(page, limit int) (int, bool) {
	if page < 0 {
		return 0, false
	}
	if page == 0 || limit <= 0 {
		return 0, true
	}
	if page > math.MaxInt32/limit {
		return 0, false
	}
	return page * limit, true
}

// pageCount returns ceil(total / perPage) without integer overflow.
func pageCount(total, perPage int) int {
	if total <= 0 || perPage <= 0 {
		return 0
	}
	return (total-1)/perPage + 1
}

// clampJSInt converts a finite float64 from jsToNumber into [minVal, maxVal],
// falling back when v is NaN or infinite.
func clampJSInt(v float64, fallback, minVal, maxVal int) int {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fallback
	}
	if v < float64(minVal) {
		return minVal
	}
	if v > float64(maxVal) {
		return maxVal
	}
	return int(v)
}

// absActingAdmin reports whether the caller holds Audiobookshelf's update and
// delete permissions. Silo grants them to the acting administrator only: the
// primary profile of an admin account, or an admin account without
// profiles, when the operator's acting-admin policy also allows it. Every
// other user gets read-only access to shared library content such as
// collections, as an Audiobookshelf user without those permissions.
func (h *Handler) absActingAdmin(ctx context.Context, a ctxAuth) (bool, error) {
	if h.deps.AccessResolver == nil {
		return false, nil
	}
	_, actingAdmin, err := h.deps.AccessResolver.ResolveABSOwnerAccess(ctx, a.UserID, a.ProfileID)
	if errors.Is(err, ErrOwnerUnavailable) {
		return false, nil
	}
	if err != nil || !actingAdmin {
		return false, err
	}
	return h.allowedByAdminPolicy(ctx, a)
}

// ActingAdminPolicy decides, as the native admin routes do, whether an admin
// account acting as profileID ("" for none) may exercise admin powers: the
// operator's policy over the request's client address and time. ctx carries
// the request's client address when there is one.
type ActingAdminPolicy func(ctx context.Context, userID, profileID string) (bool, error)

// SetActingAdminPolicy installs the operator's acting-admin policy, which the
// router builds after this handler. It can only take admin powers away: it is
// asked only once the built-in rule grants them.
func (h *Handler) SetActingAdminPolicy(p ActingAdminPolicy) {
	h.actingAdminPolicy = p
}

// allowedByAdminPolicy applies the acting-admin policy, if any, to a caller
// the built-in rule makes an acting admin.
func (h *Handler) allowedByAdminPolicy(ctx context.Context, a ctxAuth) (bool, error) {
	if h.actingAdminPolicy == nil {
		return true, nil
	}
	return h.actingAdminPolicy(ctx, a.UserID, a.ProfileID)
}

// requireABSWrite answers 403 unless the caller holds Audiobookshelf's
// update (or delete) permission, and 500 when that cannot be told.
func (h *Handler) requireABSWrite(w http.ResponseWriter, r *http.Request, a ctxAuth) bool {
	ok, err := h.absActingAdmin(r.Context(), a)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs permission check failed", "component", "audiobooks", "user", a.UserID, "path", r.URL.Path, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return false
	}
	if !ok {
		writeABSStatus(w, http.StatusForbidden)
		return false
	}
	return true
}

// accessInLibrary narrows access to one library the caller already may see,
// so a store read answers for that library only.
func accessInLibrary(access catalog.AccessFilter, libraryID int64) catalog.AccessFilter {
	access.AllowedLibraryIDs = []int{int(libraryID)}
	return access
}

// expandedItems renders books as Audiobookshelf's
// LibraryItem.toOldJSONExpanded, the item-detail shape with audio files,
// tracks and chapters, keyed by content ID. Files for all of them come from
// one query; when it fails the items still render, without files.
func (h *Handler) expandedItems(ctx context.Context, items []*models.MediaItem, lib AudiobookLibrary, baseURL string, access catalog.AccessFilter) map[string]map[string]any {
	out := make(map[string]map[string]any, len(items))
	if len(items) == 0 {
		return out
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		if it != nil {
			ids = append(ids, it.ContentID)
		}
	}
	files, err := h.deps.MediaStore.GetMediaFilesForAudiobooks(ctx, ids, access)
	if err != nil {
		slog.WarnContext(ctx, "abs expanded items: files unavailable", "component", "audiobooks", "err", err)
		files = nil
	}
	list := h.bookFolders(ctx, access)
	for _, it := range items {
		if it == nil {
			continue
		}
		out[it.ContentID] = toWireMap(siloItemToLibraryItemDetail(it, files[it.ContentID], lib, baseURL, list))
	}
	return out
}

// Keys of the expanded library item wire map that the derivations below
// read.
const (
	wireKeyMedia    = "media"
	wireKeyMetadata = "metadata"
)

// Keys LibraryItem.toOldJSONExpanded adds to toOldJSON, per level.
var (
	expandedOnlyItemKeys     = keySet("numFiles size")
	expandedOnlyMediaKeys    = keySet("numTracks numAudioFiles numChapters duration size tracks")
	expandedOnlyMetadataKeys = keySet("titleIgnorePrefix authorName authorNameLF narratorName seriesName descriptionPlain")
)

func keySet(keys string) map[string]bool {
	out := map[string]bool{}
	for _, k := range strings.Fields(keys) {
		out[k] = true
	}
	return out
}

// oldLibraryItemJSON derives Audiobookshelf's LibraryItem.toOldJSON from the
// expanded wire map: the same item without the expanded-only counts, sizes
// and tracks, and without the derived metadata strings. withPeople false
// empties authors and series, as series search results carry them.
func oldLibraryItemMap(expanded map[string]any, withPeople bool) map[string]any {
	item := withoutKeys(expanded, expandedOnlyItemKeys)
	media, ok := item[wireKeyMedia].(map[string]any)
	if !ok {
		return item
	}
	media = withoutKeys(media, expandedOnlyMediaKeys)
	item[wireKeyMedia] = media
	meta, ok := media[wireKeyMetadata].(map[string]any)
	if !ok {
		return item
	}
	meta = withoutKeys(meta, expandedOnlyMetadataKeys)
	if !withPeople {
		meta["authors"] = []any{}
		meta["series"] = []any{}
	}
	media[wireKeyMetadata] = meta
	return item
}

// withoutKeys returns a shallow copy of m without the keys in drop.
func withoutKeys(m map[string]any, drop map[string]bool) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if !drop[k] {
			out[k] = v
		}
	}
	return out
}

// wireMetadata returns the media.metadata map of a library item wire map,
// or nil.
func wireMetadata(item map[string]any) map[string]any {
	media, _ := item[wireKeyMedia].(map[string]any)
	meta, _ := media[wireKeyMetadata].(map[string]any)
	return meta
}

// toWireMap renders v through its JSON tags as a generic map, so a typed
// item can be adjusted before it is written.
func toWireMap(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return map[string]any{}
	}
	return m
}
