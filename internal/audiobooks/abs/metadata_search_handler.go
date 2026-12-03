package abs

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/logredact"
)

// MetadataSearcher looks books up with Silo's audiobook metadata providers,
// the plugins Silo matches audiobooks with.
type MetadataSearcher interface {
	// BookProviders lists the providers, highest priority first.
	BookProviders(ctx context.Context) ([]MetadataProviderInfo, error)
	// SearchBooks asks the provider with slug for books matching title and
	// author.
	SearchBooks(ctx context.Context, slug, title, author string) ([]BookMatch, error)
}

// MetadataProviderInfo names one metadata provider.
type MetadataProviderInfo struct {
	Slug string
	Name string
}

// BookMatch is one book a provider found.
type BookMatch struct {
	Title         string
	Author        string
	PublishedYear int
	Description   string
	Cover         string
	ISBN          string
	ASIN          string
}

// The search routes follow Audiobookshelf's SearchController with Silo's
// providers in place of Audiobookshelf's built-in ones: a provider's value is
// its Silo slug. A provider name Silo does not have (Audiobookshelf's default
// "google", say) searches with Silo's first provider, as Audiobookshelf falls
// back to Google Books. Silo has no podcast directory, author lookup, or
// chapter source, so those searches find nothing, answered as
// Audiobookshelf answers when its sources find nothing.

// queryParamString reads a query parameter as Audiobookshelf's
// getQueryParamAsString: 400 {"error": ...} when it is required and missing,
// sent more than once, or longer than 1000 characters. On false the response
// is written.
func queryParamString(w http.ResponseWriter, r *http.Request, name string, required bool) (string, bool) {
	if msg := queryParamError(r, name, required); msg != "" {
		writeABSError(w, http.StatusBadRequest, msg)
		return "", false
	}
	return r.URL.Query().Get(name), true
}

// writeABSError answers Audiobookshelf's {"error": msg} body.
func writeABSError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, struct {
		Error string `json:"error"`
	}{msg})
}

// queryParamError is the ValidationError message for a query parameter, or
// "" when it is acceptable.
func queryParamError(r *http.Request, name string, required bool) string {
	values, sent := r.URL.Query()[name]
	switch {
	case !sent && required:
		return `Query parameter "` + name + `" is required`
	case len(values) > 1:
		return `Query parameter "` + name + `" is an array`
	case sent && len(values[0]) > 1000:
		return `Query parameter "` + name + `" is too long`
	}
	return ""
}

// bookProviders lists Silo's audiobook providers; a failed read is logged
// and lists none.
func (h *Handler) bookProviders(ctx context.Context) []MetadataProviderInfo {
	if h.deps.MetadataSearcher == nil {
		return nil
	}
	providers, err := h.deps.MetadataSearcher.BookProviders(ctx)
	if err != nil {
		slog.WarnContext(ctx, "abs metadata providers unavailable", "component", "audiobooks", "err", err)
		return nil
	}
	return providers
}

type providerOption struct {
	Value string `json:"value"`
	Text  string `json:"text"`
}

// handleSearchProviders — GET /api/search/providers.
func (h *Handler) handleSearchProviders(w http.ResponseWriter, r *http.Request) {
	books := []providerOption{}
	for _, p := range h.bookProviders(r.Context()) {
		books = append(books, providerOption{Value: p.Slug, Text: p.Name})
	}
	covers := append([]providerOption{{Value: "best", Text: "Best"}}, books...)
	covers = append(covers, providerOption{Value: "all", Text: "All"})
	writeJSON(w, http.StatusOK, map[string]any{"providers": map[string]any{
		"books":       books,
		"booksCovers": covers,
		keyPodcasts:   []providerOption{},
	}})
}

// searchProviders resolves a provider value to the slugs to search: every
// provider for "best" and "all", the named one when Silo has it, else the
// first.
func searchProviders(providers []MetadataProviderInfo, value string) []string {
	if len(providers) == 0 {
		return nil
	}
	if value == "best" || value == "all" {
		out := make([]string, len(providers))
		for i, p := range providers {
			out[i] = p.Slug
		}
		return out
	}
	for _, p := range providers {
		if p.Slug == value {
			return []string{p.Slug}
		}
	}
	return []string{providers[0].Slug}
}

// searchBooks runs a book search on the given providers in order. A
// provider that fails is logged and skipped, as Audiobookshelf's providers
// answer an empty list on error.
func (h *Handler) searchBooks(ctx context.Context, slugs []string, title, author string) []BookMatch {
	var out []BookMatch
	for _, slug := range slugs {
		found, err := h.deps.MetadataSearcher.SearchBooks(ctx, slug, title, author)
		if err != nil {
			slog.WarnContext(ctx, "abs metadata search failed", "component", "audiobooks", "provider", slug, "err", logredact.SanitizeURLError(err))
			continue
		}
		out = append(out, found...)
	}
	return out
}

// bookMatchJSON is a book search result in the shape Audiobookshelf's
// providers share; values a Silo provider does not report are null.
type bookMatchJSON struct {
	Title         string   `json:"title"`
	Subtitle      *string  `json:"subtitle"`
	Author        *string  `json:"author"`
	Narrator      *string  `json:"narrator"`
	Publisher     *string  `json:"publisher"`
	PublishedYear *string  `json:"publishedYear"`
	Description   *string  `json:"description"`
	Cover         *string  `json:"cover"`
	Genres        []string `json:"genres"`
	ISBN          *string  `json:"isbn"`
	ASIN          *string  `json:"asin"`
}

func bookMatchToJSON(m BookMatch) bookMatchJSON {
	out := bookMatchJSON{
		Title:       m.Title,
		Author:      optString(m.Author),
		Description: optString(m.Description),
		Cover:       optString(m.Cover),
		ISBN:        optString(m.ISBN),
		ASIN:        optString(m.ASIN),
	}
	if m.PublishedYear > 0 {
		y := strconv.Itoa(m.PublishedYear)
		out.PublishedYear = &y
	}
	return out
}

// handleSearchBooks — GET /api/search/books?title=&author=&provider=&id=.
func (h *Handler) handleSearchBooks(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	provider, ok := queryParamString(w, r, "provider", false)
	if !ok {
		return
	}
	title, ok := queryParamString(w, r, "title", false)
	if !ok {
		return
	}
	author, ok := queryParamString(w, r, "author", false)
	if !ok {
		return
	}
	if msg := queryParamError(r, "id", false); msg != "" {
		writeABSError(w, http.StatusBadRequest, msg)
		return
	}
	if id := r.URL.Query().Get("id"); id != "" {
		access, ok := h.requireAccess(w, r, a)
		if !ok {
			return
		}
		item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), id, access)
		if err != nil {
			slog.ErrorContext(r.Context(), "abs book search: item lookup failed", "component", "audiobooks", "err", err)
			writeABSError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		if item == nil {
			writeABSError(w, http.StatusNotFound, `library item "`+id+`" not found`)
			return
		}
	}
	out := []bookMatchJSON{}
	if title != "" {
		slugs := searchProviders(h.bookProviders(r.Context()), provider)
		for _, m := range h.searchBooks(r.Context(), slugs, title, author) {
			out = append(out, bookMatchToJSON(m))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleSearchCovers — GET /api/search/covers?title=&author=&provider=:
// {results: [cover URLs]}, each once.
func (h *Handler) handleSearchCovers(w http.ResponseWriter, r *http.Request) {
	title, ok := queryParamString(w, r, "title", true)
	if !ok {
		return
	}
	author, ok := queryParamString(w, r, "author", false)
	if !ok {
		return
	}
	provider, ok := queryParamString(w, r, "provider", false)
	if !ok {
		return
	}
	results := []string{}
	if q := r.URL.Query().Get("podcast"); q != "1" {
		seen := map[string]bool{}
		slugs := searchProviders(h.bookProviders(r.Context()), provider)
		for _, m := range h.searchBooks(r.Context(), slugs, title, author) {
			if m.Cover != "" && !seen[m.Cover] {
				seen[m.Cover] = true
				results = append(results, m.Cover)
			}
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Results []string `json:"results"`
	}{results})
}

// handleSearchAuthor — GET /api/search/authors?q=: the author a lookup finds,
// or null. Silo has no author lookup by name.
func (h *Handler) handleSearchAuthor(w http.ResponseWriter, r *http.Request) {
	if _, ok := queryParamString(w, r, "q", true); !ok {
		return
	}
	writeJSON(w, http.StatusOK, nil)
}

var asinPattern = regexp.MustCompile(`^[A-Z0-9]{10}$`)

// handleSearchChapters — GET /api/search/chapters?asin=&region=. Errors are
// answered 200 with an error body, as Audiobookshelf does; Silo has no
// chapter source, so a valid ASIN finds no chapters.
func (h *Handler) handleSearchChapters(w http.ResponseWriter, r *http.Request) {
	type chapterError struct {
		Error     string `json:"error"`
		StringKey string `json:"stringKey"`
	}
	invalidASIN := chapterError{"Invalid ASIN", "MessageInvalidAsin"}
	switch {
	case queryParamError(r, "asin", true) != "":
		writeJSON(w, http.StatusOK, invalidASIN)
	case queryParamError(r, "region", false) != "":
		writeJSON(w, http.StatusOK, chapterError{"Invalid region", "MessageInvalidRegion"})
	case !asinPattern.MatchString(strings.ToUpper(r.URL.Query().Get("asin"))):
		writeJSON(w, http.StatusOK, invalidASIN)
	default:
		writeJSON(w, http.StatusOK, chapterError{"Chapters not found", "MessageChaptersNotFound"})
	}
}

// Custom metadata providers are Audiobookshelf's HTTP metadata endpoints.
// Silo's counterpart is its metadata provider plugins, so the list shows
// those (read-only) and adding or removing one is refused with 403: plugins
// are installed and removed in Silo.

// customProviderJSON is a provider in CustomMetadataProvider.toClientJson
// shape.
type customProviderJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	Slug      string `json:"slug"`
}

// handleListCustomProviders — GET /api/custom-metadata-providers.
func (h *Handler) handleListCustomProviders(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdminRequest(w, r); !ok {
		return
	}
	out := []customProviderJSON{}
	for _, p := range h.bookProviders(r.Context()) {
		out = append(out, customProviderJSON{ID: p.Slug, Name: p.Name, MediaType: LibraryMediaType, Slug: p.Slug})
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": out})
}

// handleCreateCustomProvider — POST /api/custom-metadata-providers: the
// body is validated as Audiobookshelf validates it, then refused.
func (h *Handler) handleCreateCustomProvider(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdminRequest(w, r); !ok {
		return
	}
	var body struct {
		Name      any `json:"name"`
		URL       any `json:"url"`
		MediaType any `json:"mediaType"`
	}
	_ = decodeABSBody(r, &body)
	if !jsTruthyValue(body.Name) || !jsTruthyValue(body.URL) || !jsTruthyValue(body.MediaType) {
		writeABSText(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if !validABSURL(body.URL) {
		writeABSText(w, http.StatusBadRequest, "Invalid url")
		return
	}
	writeABSStatus(w, http.StatusForbidden)
}

// handleDeleteCustomProvider — DELETE /api/custom-metadata-providers/{id}:
// 404 for an unknown provider, 403 for one of Silo's.
func (h *Handler) handleDeleteCustomProvider(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdminRequest(w, r); !ok {
		return
	}
	id := chi.URLParam(r, "id")
	for _, p := range h.bookProviders(r.Context()) {
		if p.Slug == id {
			writeABSStatus(w, http.StatusForbidden)
			return
		}
	}
	writeABSStatus(w, http.StatusNotFound)
}

// jsTruthy reports whether a decoded JSON value is truthy in JavaScript.
func jsTruthyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	default:
		return true
	}
}
