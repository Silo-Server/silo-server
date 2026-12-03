package abs

import (
	"cmp"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
)

// statsSize is one media type's totals in /stats/server.
type statsSize struct {
	TotalSize     int64 `json:"totalSize"`
	NumItems      int   `json:"numItems"`
	NumAudioFiles int   `json:"numAudioFiles"`
}

// handleServerStats — GET /api/stats/server (admin)
// StatsController.getServerStats: the server's audiobooks and their present
// files. Silo serves no podcasts.
func (h *Handler) handleServerStats(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	st, err := h.deps.Admin.ServerStats(r.Context())
	if err != nil {
		adminFailed(w, r, "server stats", err)
		return
	}
	books := statsSize{TotalSize: st.TotalSize, NumItems: st.NumItems, NumAudioFiles: st.NumAudioFiles}
	writeJSON(w, http.StatusOK, map[string]statsSize{"books": books, keyPodcasts: {}, "total": books})
}

// serverYearStatsBody is adminStats.getStatsForYear.
type serverYearStatsBody struct {
	NumListeningSessions    int         `json:"numListeningSessions"`
	NumBooksAdded           int         `json:"numBooksAdded"`
	NumAuthorsAdded         int         `json:"numAuthorsAdded"`
	TotalBooksAddedSize     int64       `json:"totalBooksAddedSize"`
	TotalBooksAddedDuration float64     `json:"totalBooksAddedDuration"`
	BooksAddedWithCovers    []string    `json:"booksAddedWithCovers"`
	TotalBooksSize          int64       `json:"totalBooksSize"`
	TotalBooksDuration      float64     `json:"totalBooksDuration"`
	TotalListeningTime      float64     `json:"totalListeningTime"`
	NumBooks                int         `json:"numBooks"`
	TopAuthors              []namedTime `json:"topAuthors"`
	TopNarrators            []namedTime `json:"topNarrators"`
	TopGenres               []genreTime `json:"topGenres"`
}

// handleServerYearStats — GET /api/stats/year/{year} (admin)
// StatsController.getAdminStatsForYear: listening on the whole server in
// the year, the books and authors added in it, and the totals of every book
// added by its end. A year outside 2000-9999 is 400.
func (h *Handler) handleServerYearStats(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	year, err := strconv.Atoi(chi.URLParam(r, "year"))
	if err != nil || year < 2000 || year > 9999 {
		writeABSText(w, http.StatusBadRequest, "Invalid year")
		return
	}
	from := time.Date(year, time.January, 1, 0, 0, 0, 0, time.Local)
	st, err := h.deps.Admin.YearStats(r.Context(), from, from.AddDate(1, 0, 0))
	if err != nil {
		adminFailed(w, r, "year stats", err)
		return
	}
	out := serverYearStatsBody{
		NumListeningSessions:    st.NumListeningSessions,
		NumBooksAdded:           st.BooksAdded,
		NumAuthorsAdded:         st.AuthorsAdded,
		TotalBooksAddedSize:     st.BooksAddedSize,
		TotalBooksAddedDuration: math.Round(st.BooksAddedDuration),
		BooksAddedWithCovers:    st.BooksAddedWithCovers,
		TotalBooksSize:          st.TotalBooksSize,
		TotalBooksDuration:      st.TotalBooksDuration,
		TotalListeningTime:      st.TotalListeningTime,
		NumBooks:                st.TotalBooks,
		TopAuthors:              []namedTime{},
		TopNarrators:            []namedTime{},
		TopGenres:               []genreTime{},
	}
	if out.BooksAddedWithCovers == nil {
		out.BooksAddedWithCovers = []string{}
	}
	// Most listened books first, so a tie between names goes to the one
	// heard in the larger book, deterministically.
	ids := make([]string, 0, len(st.Listening))
	for id := range st.Listening {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(cmp.Compare(st.Listening[b], st.Listening[a]), cmp.Compare(a, b))
	})
	sessions := make([]ABSPlaybackSession, 0, len(ids))
	for _, id := range ids {
		sessions = append(sessions, ABSPlaybackSession{ContentID: id})
	}
	items := h.allSessionItems(r.Context(), sessions)
	authors, narrators, genres := newListeningTally(), newListeningTally(), newListeningTally()
	for _, id := range ids {
		tallyPeopleAndGenres(sessionItem(ABSPlaybackSession{ContentID: id}, items), st.Listening[id], authors, narrators, genres)
	}
	for _, e := range authors.top(3) {
		out.TopAuthors = append(out.TopAuthors, namedTime{Name: e.name, Time: math.Round(e.time)})
	}
	for _, e := range narrators.top(3) {
		out.TopNarrators = append(out.TopNarrators, namedTime{Name: e.name, Time: math.Round(e.time)})
	}
	for _, e := range genres.top(3) {
		out.TopGenres = append(out.TopGenres, genreTime{Genre: e.name, Time: math.Round(e.time)})
	}
	writeJSON(w, http.StatusOK, out)
}
