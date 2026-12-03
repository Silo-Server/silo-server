package abs

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"golang.org/x/net/html"
)

// Podcast routes answer what Audiobookshelf answers on a server whose
// libraries hold books only, which every Silo library does: the
// administrator checks and body validation run as in PodcastController, a
// book where a podcast is expected is its 500 (PodcastController.middleware)
// or 400 (episode playback), and nothing reaches a podcast feed. Creating a
// podcast would create a folder in a library, which Silo never does
// (docs/non-goals.md), so a request that passes every check is refused with
// 403.

// validABSURL reports whether raw is a URL as JavaScript's URL constructor
// accepts it (Audiobookshelf's validateUrl): absolute, and with a host for
// web URLs.
func validABSURL(raw any) bool {
	s, ok := raw.(string)
	if !ok || s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ws", "wss", "ftp":
		return u.Host != ""
	}
	return true
}

// requireAdminRequest answers 401 without a principal and 403 unless the
// caller is an acting administrator.
func (h *Handler) requireAdminRequest(w http.ResponseWriter, r *http.Request) (ctxAuth, bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return ctxAuth{}, false
	}
	return a, h.requireABSWrite(w, r, a)
}

// findLibraryFolder returns, among the caller's libraries, the library with
// ID libraryID and its folder folderID. Either may be missing.
func (h *Handler) findLibraryFolder(w http.ResponseWriter, r *http.Request, a ctxAuth, libraryID, folderID string) (lib *AudiobookLibrary, folder *AudiobookLibraryFolder, ok bool) {
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return nil, nil, false
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs podcast: list libraries failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return nil, nil, false
	}
	for i := range libs {
		if audiobookLibraryID(libs[i]) != libraryID {
			continue
		}
		lib = &libs[i]
		for j := range lib.Folders {
			if strconv.FormatInt(lib.Folders[j].ID, 10) == folderID {
				folder = &lib.Folders[j]
			}
		}
	}
	return lib, folder, true
}

// handleCreatePodcast — POST /api/podcasts.
func (h *Handler) handleCreatePodcast(w http.ResponseWriter, r *http.Request) {
	a, ok := h.requireAdminRequest(w, r)
	if !ok {
		return
	}
	var body struct {
		Media *struct {
			Metadata map[string]any `json:"metadata"`
		} `json:"media"`
		LibraryID any `json:"libraryId"`
		FolderID  any `json:"folderId"`
		Path      any `json:"path"`
	}
	_ = decodeABSBody(r, &body)
	if body.Media == nil || body.Media.Metadata == nil {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "media" and "media.metadata" are required`)
		return
	}
	libraryID, _ := body.LibraryID.(string)
	folderID, _ := body.FolderID.(string)
	lib, folder, ok := h.findLibraryFolder(w, r, a, libraryID, folderID)
	if !ok {
		return
	}
	if lib == nil {
		writeABSText(w, http.StatusNotFound, "Library not found")
		return
	}
	if folder == nil {
		writeABSText(w, http.StatusNotFound, "Folder not found")
		return
	}
	podcastPath, _ := body.Path.(string)
	if strings.TrimSpace(podcastPath) == "" {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "path" must be a non-empty string`)
		return
	}
	root := path.Clean(strings.ReplaceAll(folder.Path, `\`, "/"))
	p := path.Clean(strings.ReplaceAll(podcastPath, `\`, "/"))
	if p != root && !strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/") {
		writeABSText(w, http.StatusBadRequest, "Podcast path must be inside the selected library folder")
		return
	}
	writeABSStatus(w, http.StatusForbidden)
}

// handlePodcastFeed — POST /api/podcasts/feed. Silo reads no podcast feeds,
// so a valid URL gets Audiobookshelf's answer for a feed it could not read.
func (h *Handler) handlePodcastFeed(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdminRequest(w, r); !ok {
		return
	}
	var body struct {
		RSSFeed any `json:"rssFeed"`
	}
	_ = decodeABSBody(r, &body)
	if !validABSURL(body.RSSFeed) {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "rssFeed" must be a valid URL`)
		return
	}
	writeABSText(w, http.StatusNotFound, "Podcast RSS feed request failed or invalid response data")
}

// handleParseOPML — POST /api/podcasts/opml/parse: the RSS feeds an OPML
// document lists, as {feeds: [{title, feedUrl}]}.
func (h *Handler) handleParseOPML(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdminRequest(w, r); !ok {
		return
	}
	var body struct {
		OPMLText any `json:"opmlText"`
	}
	_ = decodeABSBody(r, &body)
	text, ok := body.OPMLText.(string)
	if !ok || text == "" {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"feeds": parseOPMLFeeds(text)})
}

// opmlFeed is one feed parseOPML finds.
type opmlFeed struct {
	Title   string `json:"title"`
	FeedURL string `json:"feedUrl"`
}

// parseOPMLFeeds is Audiobookshelf's parseOPML: every outline tag with
// type="rss" and an xmlUrl, read leniently as htmlparser2 reads it (tag and
// attribute names in any case, malformed markup tolerated).
func parseOPMLFeeds(text string) []opmlFeed {
	feeds := []opmlFeed{}
	z := html.NewTokenizer(strings.NewReader(text))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			if !errors.Is(z.Err(), io.EOF) {
				slog.Debug("abs opml parse stopped", "component", "audiobooks", "err", z.Err())
			}
			return feeds
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		t := z.Token()
		if t.Data != "outline" {
			continue
		}
		attrs := map[string]string{}
		for _, at := range t.Attr {
			attrs[strings.ToLower(at.Key)] = at.Val
		}
		if attrs["type"] != "rss" || attrs["xmlurl"] == "" {
			continue
		}
		title := attrs["title"]
		if title == "" {
			title = attrs["text"]
		}
		feeds = append(feeds, opmlFeed{Title: title, FeedURL: attrs["xmlurl"]})
	}
}

// handleCreatePodcastsFromOPML — POST /api/podcasts/opml/create.
func (h *Handler) handleCreatePodcastsFromOPML(w http.ResponseWriter, r *http.Request) {
	a, ok := h.requireAdminRequest(w, r)
	if !ok {
		return
	}
	var body struct {
		Feeds     []any `json:"feeds"`
		LibraryID any   `json:"libraryId"`
		FolderID  any   `json:"folderId"`
	}
	_ = decodeABSBody(r, &body)
	valid := len(body.Feeds) > 0
	for _, f := range body.Feeds {
		valid = valid && validABSURL(f)
	}
	if !valid {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "feeds" must be an array of RSS feed URLs`)
		return
	}
	libraryID, okLib := nonEmptyString(body.LibraryID)
	folderID, okFolder := nonEmptyString(body.FolderID)
	if !okLib || !okFolder {
		writeABSText(w, http.StatusBadRequest, `Invalid request body. "libraryId" and "folderId" are required`)
		return
	}
	_, folder, ok := h.findLibraryFolder(w, r, a, libraryID, folderID)
	if !ok {
		return
	}
	if folder == nil {
		writeABSText(w, http.StatusNotFound, "Folder not found")
		return
	}
	writeABSStatus(w, http.StatusForbidden)
}

// handlePodcastItemRoute serves every /api/podcasts/{id}/... route
// (PodcastController.middleware): 404 for an item the caller cannot see,
// 500 for a book, since none of them is a podcast.
func (h *Handler) handlePodcastItemRoute(w http.ResponseWriter, r *http.Request) {
	h.bookInsteadOf(w, r, "id", http.StatusInternalServerError)
}

// handlePlayEpisode — POST /api/items/{libraryItemId}/play/{episodeId}:
// 400 for a book (LibraryItemController.startEpisodePlaybackSession).
func (h *Handler) handlePlayEpisode(w http.ResponseWriter, r *http.Request) {
	h.bookInsteadOf(w, r, "libraryItemId", http.StatusBadRequest)
}

// bookInsteadOf answers a podcast-only route on the item named by param:
// 404 "Not Found" when the caller cannot see it, else status.
func (h *Handler) bookInsteadOf(w http.ResponseWriter, r *http.Request, param string, status int) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), chi.URLParam(r, param), access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs podcast route: item lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	writeABSStatus(w, status)
}

// handleSearchPodcast — GET /api/search/podcast. Silo queries no podcast
// directory, so a valid search finds nothing.
func (h *Handler) handleSearchPodcast(w http.ResponseWriter, r *http.Request) {
	if _, ok := queryParamString(w, r, "term", true); !ok {
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}
