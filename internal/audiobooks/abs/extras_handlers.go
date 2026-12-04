package abs

import (
	"cmp"
	"context"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// extras_handlers.go bundles the ABS endpoints that don't fit naturally
// into the existing per-domain handler files: auth settings, year-in-review
// stats, the ebook / e-reader / email
// surface (stub responses until the scanner extends), and the podcast
// endpoints (also stubs — silo's catalog is audiobook-only in v1).
//
// Each handler emits a shape compatible with the official audiobookshelf
// clients (AudioBooth, audiobookshelf-app) so a request never explodes the
// client. Stub endpoints return the well-formed "empty" / "unavailable"
// shape rather than 404/500: clients have been observed to render error
// dialogs on hard failures but to silently degrade on empty arrays.

// ---------------------------------------------------------------------------
// Year-in-review stats — /me/stats/year/{year}
// ---------------------------------------------------------------------------

// handleYearStats — GET /api/me/stats/year/{year}
// userStats.getStatsForYear: the caller's sessions started in the year and
// the books they finished in it. A year outside 2000-9999 is 400.
//
// Silo stores no finish time; a finished book's last progress update stands
// in for it. booksWithCovers and finishedBooksWithCovers list books with a
// poster, in session order rather than Audiobookshelf's random order.
func (h *Handler) handleYearStats(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	year, err := strconv.Atoi(chi.URLParam(r, "year"))
	if err != nil || year < 2000 || year > 9999 {
		writeABSText(w, http.StatusBadRequest, "Invalid year")
		return
	}
	from := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
	before := from.AddDate(1, 0, 0)

	var sessions []ABSPlaybackSession
	if h.deps.PlaybackSessionStore != nil {
		sessions, _, err = h.deps.PlaybackSessionStore.ListListeningSessions(r.Context(), ListeningSessionQuery{
			UserID: a.UserID, ProfileID: a.ProfileID, StartedFrom: from, StartedBefore: before,
		})
		if err != nil {
			slog.ErrorContext(r.Context(), "abs year stats failed", "component", "audiobooks", "err", err, "user", a.UserID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
	}
	finished, err := h.finishedAudiobooksInRange(r.Context(), a, from, before)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs year stats failed", "component", "audiobooks", "err", err, "user", a.UserID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	all := append([]ABSPlaybackSession{}, sessions...)
	for _, row := range finished {
		all = append(all, ABSPlaybackSession{ContentID: row.ContentID})
	}
	items := h.sessionItems(r.Context(), a, all)
	writeJSON(w, http.StatusOK, yearStats(sessions, finished, items))
}

func (h *Handler) finishedAudiobooksInRange(ctx context.Context, a ctxAuth, from, before time.Time) ([]ProgressRow, error) {
	if h.deps.ProgressStore == nil {
		return nil, nil
	}
	if rangeStore, ok := h.deps.ProgressStore.(FinishedProgressRangeStore); ok {
		return rangeStore.ListFinishedProgressInRange(ctx, a.UserID, a.ProfileID, from, before)
	}
	rows, err := h.deps.ProgressStore.ListProgressForAudiobooks(ctx, a.UserID, a.ProfileID, 0)
	if err != nil {
		return nil, err
	}
	var finished []ProgressRow
	for _, row := range rows {
		if row.IsFinished && !row.UpdatedAt.Before(from) && row.UpdatedAt.Before(before) {
			finished = append(finished, row)
		}
	}
	return finished, nil
}

// yearStatsBody is the /me/stats/year body.
type yearStatsBody struct {
	TotalListeningSessions    int           `json:"totalListeningSessions"`
	TotalListeningTime        float64       `json:"totalListeningTime"`
	TotalBookListeningTime    float64       `json:"totalBookListeningTime"`
	TotalPodcastListeningTime float64       `json:"totalPodcastListeningTime"`
	TopAuthors                []namedTime   `json:"topAuthors"`
	TopGenres                 []genreTime   `json:"topGenres"`
	MostListenedNarrator      *namedTime    `json:"mostListenedNarrator"`
	MostListenedMonth         *monthTime    `json:"mostListenedMonth"`
	NumBooksFinished          int           `json:"numBooksFinished"`
	NumBooksListened          int           `json:"numBooksListened"`
	LongestAudiobookFinished  *finishedBook `json:"longestAudiobookFinished"`
	BooksWithCovers           []string      `json:"booksWithCovers"`
	FinishedBooksWithCovers   []string      `json:"finishedBooksWithCovers"`
}

type namedTime struct {
	Name string  `json:"name"`
	Time float64 `json:"time"`
}

type genreTime struct {
	Genre string  `json:"genre"`
	Time  float64 `json:"time"`
}

type monthTime struct {
	Month int     `json:"month"`
	Time  float64 `json:"time"`
}

type finishedBook struct {
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	Duration   float64 `json:"duration"`
	FinishedAt string  `json:"finishedAt"`
}

// yearStats builds the /me/stats/year body.
func yearStats(sessions []ABSPlaybackSession, finished []ProgressRow, items map[string]*models.MediaItem) yearStatsBody {
	hasCover := func(contentID string) bool {
		item := items[contentID]
		return item != nil && item.PosterPath != ""
	}
	out := yearStatsBody{
		TotalListeningSessions:  len(sessions),
		NumBooksFinished:        len(finished),
		TopAuthors:              []namedTime{},
		TopGenres:               []genreTime{},
		BooksWithCovers:         []string{},
		FinishedBooksWithCovers: []string{},
	}
	var longestDuration float64
	for _, row := range finished {
		item := items[row.ContentID]
		if item == nil {
			continue
		}
		if hasCover(row.ContentID) && !slices.Contains(out.FinishedBooksWithCovers, row.ContentID) && len(out.FinishedBooksWithCovers) < 5 {
			out.FinishedBooksWithCovers = append(out.FinishedBooksWithCovers, row.ContentID)
		}
		if row.DurationSeconds > longestDuration {
			longestDuration = row.DurationSeconds
			out.LongestAudiobookFinished = &finishedBook{
				ID: row.ContentID, Title: item.Title, Duration: math.Round(row.DurationSeconds),
				FinishedAt: row.UpdatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
			}
		}
	}

	var total float64
	authors, genres, narrators := newListeningTally(), newListeningTally(), newListeningTally()
	var months [12]*float64
	books := map[string]bool{}
	for _, s := range sessions {
		if hasCover(s.ContentID) && !slices.Contains(out.BooksWithCovers, s.ContentID) &&
			!slices.Contains(out.FinishedBooksWithCovers, s.ContentID) && len(out.BooksWithCovers) < 25 {
			out.BooksWithCovers = append(out.BooksWithCovers, s.ContentID)
		}
		listened := float64(s.TimeListeningSeconds)
		month := int(s.StartedAt.UTC().Month()) - 1
		if months[month] == nil {
			months[month] = new(float64)
		}
		*months[month] += listened
		total += listened
		item := sessionItem(s, items)
		if s.ContentID != "" {
			books[s.ContentID] = true
		}
		tallyPeopleAndGenres(item, listened, authors, narrators, genres)
	}
	out.TotalListeningTime = math.Round(total)
	out.TotalBookListeningTime = out.TotalListeningTime
	out.NumBooksListened = len(books)
	for _, e := range authors.top(3) {
		out.TopAuthors = append(out.TopAuthors, namedTime{Name: e.name, Time: math.Round(e.time)})
	}
	for _, e := range genres.top(3) {
		out.TopGenres = append(out.TopGenres, genreTime{Genre: e.name, Time: math.Round(e.time)})
	}
	if e, ok := narrators.most(); ok {
		out.MostListenedNarrator = &namedTime{Name: e.name, Time: math.Round(e.time)}
	}
	// The earliest month wins a tie, as Audiobookshelf walks months in order.
	for month, t := range months {
		if t != nil && (out.MostListenedMonth == nil || math.Round(*t) > out.MostListenedMonth.Time) {
			out.MostListenedMonth = &monthTime{Month: month, Time: math.Round(*t)}
		}
	}
	return out
}

// tallyPeopleAndGenres adds a session's listening to its book's authors,
// narrators and genres. Like Audiobookshelf it leaves out genres naming
// audiobooks themselves.
func tallyPeopleAndGenres(item *models.MediaItem, listened float64, authors, narrators, genres *listeningTally) {
	for _, p := range item.People {
		switch p.Kind {
		case models.PersonKindAuthor:
			authors.add(p.Name, listened)
		case models.PersonKindNarrator:
			narrators.add(p.Name, listened)
		}
	}
	for _, g := range item.Genres {
		if lower := strings.ToLower(g); g != "" && !strings.Contains(lower, "audiobook") && !strings.Contains(lower, "audio book") {
			genres.add(g, listened)
		}
	}
}

// listeningTally sums listening time per name, remembering the order names
// first appeared in.
type listeningTally struct {
	order []string
	time  map[string]float64
}

type tallyEntry struct {
	name string
	time float64
}

func newListeningTally() *listeningTally {
	return &listeningTally{time: map[string]float64{}}
}

func (t *listeningTally) add(name string, seconds float64) {
	if _, ok := t.time[name]; !ok {
		t.order = append(t.order, name)
	}
	t.time[name] += seconds
}

// top returns the n names with the most time, ties in first-seen order.
func (t *listeningTally) top(n int) []tallyEntry {
	out := make([]tallyEntry, 0, len(t.order))
	for _, name := range t.order {
		out = append(out, tallyEntry{name, t.time[name]})
	}
	slices.SortStableFunc(out, func(a, b tallyEntry) int { return cmp.Compare(b.time, a.time) })
	return out[:min(n, len(out))]
}

// most returns the name with the most time; the first seen wins a tie.
func (t *listeningTally) most() (tallyEntry, bool) {
	top := t.top(1)
	if len(top) == 0 {
		return tallyEntry{}, false
	}
	return top[0], true
}

// ---------------------------------------------------------------------------
// Progress — DELETE and episode-progress stub
// ---------------------------------------------------------------------------

// handleDeleteItemProgress — DELETE /api/me/progress/{id}
// Backs the ABS "Reset Progress" action (MeController.removeMediaProgress):
// clears the caller's progress row and answers 200 "OK", or 404 when the
// caller has none. The id is the mediaProgress id; a library item id is
// accepted too.
func (h *Handler) handleDeleteItemProgress(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	row, ok := h.requireProgressByID(w, r, a, chi.URLParam(r, "libraryItemId"))
	if !ok {
		return
	}
	contentID := row.ContentID
	if err := h.deps.ProgressStore.DeleteProgress(r.Context(), a.UserID, a.ProfileID, contentID); err != nil {
		slog.WarnContext(r.Context(), "abs delete progress failed", "component", "audiobooks", "err", err, "content", contentID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	h.emitUserUpdated(r.Context(), a)
	// Removing a finished book's progress un-finishes it.
	var finished *bool
	if row.IsFinished {
		finished = new(false)
	}
	h.publishUserState(r.Context(), a, []userStateChange{bookStateChange(contentID, finished)}, false)
	writeABSStatus(w, http.StatusOK)
}

// handleSetEpisodeProgress — PATCH /api/me/progress/{libraryItemId}/{episodeId}
// Podcast episode progress. Silo's Audiobookshelf libraries hold books, so
// the episode is not found, as Audiobookshelf answers for a book.
func (h *Handler) handleSetEpisodeProgress(w http.ResponseWriter, r *http.Request) {
	if a, ok := absAuthFrom(r); !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	writeABSText(w, http.StatusNotFound, "Episode not found")
}

// ---------------------------------------------------------------------------
// Ebooks — stub surface until ebook scanner lands
// ---------------------------------------------------------------------------

// handleEbookFile — GET /items/{id}/ebook/{fileid}
// Streams an ebook file (epub / pdf / mobi / cbz). silo's audiobook
// scanner does not yet enumerate ebook files; until it does this returns
// 404. The shape was intentionally chosen over 501 because the ABS web
// reader treats 404 as "no ebook available for this item" and degrades
// cleanly; 501 surfaces an alarming error banner.
// The route is enrolled in stream telemetry but attaches nothing: this handler
// unconditionally 404s, and a rejected request creates no logical activity. When
// it grows a real body, attach an abs transfer here — the wiring is already in
// place, only the Attach call and the *http.Request parameter are missing.
func (h *Handler) handleEbookFile(w http.ResponseWriter, _ *http.Request) {
	writeABSStatus(w, http.StatusNotFound)
}

// handleEbookStatus — PATCH /items/{id}/ebook/{fileid}/status
// Marks an ebook file as read/unread. silo has no ebook catalog yet;
// accept the request and return the empty status object so the client
// optimistic update succeeds.
func (h *Handler) handleEbookStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"libraryItemId":   chi.URLParam(r, "id"),
		"fileId":          chi.URLParam(r, "fileid"),
		"isSupplementary": false,
	})
}

// ---------------------------------------------------------------------------
// Podcast endpoints (the rest are in podcasts_handler.go)
// ---------------------------------------------------------------------------

// handleRecentEpisodes — GET /libraries/{libraryId}/recent-episodes
// Real ABS answers 404 for a book library, which every Silo library is.
func (h *Handler) handleRecentEpisodes(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.resolveLibrary(w, r); !ok {
		return
	}
	writeLibraryText(w, http.StatusNotFound, "Not Found")
}
