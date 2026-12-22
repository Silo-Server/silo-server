package abs

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// recentSessionsInStats is how many sessions /me/listening-stats lists.
const recentSessionsInStats = 10

// ListeningStatsSummary holds pre-aggregated listening stats for one profile so
// /me/listening-stats and /users/{id}/listening-stats do not load every
// historical session into memory.
type ListeningStatsSummary struct {
	TotalTime      float64
	Today          float64
	Items          map[string]float64
	Days           map[string]float64
	DayOfWeek      map[string]float64
	RecentSessions []ABSPlaybackSession
}

// ListeningStatsStore is an optional extension of ABSPlaybackSessionStore that
// aggregates listening stats in SQL.
type ListeningStatsStore interface {
	GetListeningStats(ctx context.Context, userID, profileID string, recentLimit int, now time.Time) (ListeningStatsSummary, error)
}

// handleListeningStats — GET /api/me/listening-stats
// ApiRouter.getUserListeningStatsHelpers over every session with listening:
// totalTime, items keyed by library item id, days keyed by date, dayOfWeek
// keyed by weekday name, today, and the ten most recent sessions.
func (h *Handler) handleListeningStats(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	body, err := h.buildListeningStats(r.Context(), a, h.absBaseURL(r))
	if err != nil {
		slog.ErrorContext(r.Context(), "abs listening stats failed", "component", "audiobooks", "err", err, "user", a.UserID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

func (h *Handler) buildListeningStats(ctx context.Context, a ctxAuth, baseURL string) (listeningStatsBody, error) {
	now := time.Now().UTC()
	if h.deps.PlaybackSessionStore == nil {
		return listeningStats(nil, map[string]*models.MediaItem{}, baseURL, now), nil
	}
	if agg, ok := h.deps.PlaybackSessionStore.(ListeningStatsStore); ok {
		summary, err := agg.GetListeningStats(ctx, a.UserID, a.ProfileID, recentSessionsInStats, now)
		if err != nil {
			return listeningStatsBody{}, err
		}
		lookup := make([]ABSPlaybackSession, 0, len(summary.Items)+len(summary.RecentSessions))
		for id := range summary.Items {
			lookup = append(lookup, ABSPlaybackSession{ContentID: id})
		}
		lookup = append(lookup, summary.RecentSessions...)
		items := h.sessionItems(ctx, a, lookup)
		return listeningStatsFromSummary(summary, items, baseURL), nil
	}
	sessions, _, err := h.deps.PlaybackSessionStore.ListListeningSessions(ctx, ListeningSessionQuery{UserID: a.UserID, ProfileID: a.ProfileID})
	if err != nil {
		return listeningStatsBody{}, err
	}
	items := h.sessionItems(ctx, a, sessions)
	return listeningStats(sessions, items, baseURL, now), nil
}

func listeningStatsFromSummary(summary ListeningStatsSummary, items map[string]*models.MediaItem, baseURL string) listeningStatsBody {
	out := listeningStatsBody{
		TotalTime:      summary.TotalTime,
		Today:          summary.Today,
		Items:          make(map[string]*itemListening, len(summary.Items)),
		Days:           summary.Days,
		DayOfWeek:      summary.DayOfWeek,
		RecentSessions: make([]playbackSessionJSON, 0, len(summary.RecentSessions)),
	}
	if out.Days == nil {
		out.Days = map[string]float64{}
	}
	if out.DayOfWeek == nil {
		out.DayOfWeek = map[string]float64{}
	}
	for id, listened := range summary.Items {
		out.Items[id] = &itemListening{
			ID:            id,
			TimeListening: listened,
			MediaMetadata: sessionMediaMetadata(sessionItem(ABSPlaybackSession{ContentID: id}, items)),
		}
	}
	for _, s := range summary.RecentSessions {
		out.RecentSessions = append(out.RecentSessions, sessionJSON(s, items[s.ContentID], baseURL))
	}
	return out
}

// itemListening is one book's entry in /me/listening-stats items.
type itemListening struct {
	ID            string          `json:"id"`
	TimeListening float64         `json:"timeListening"`
	MediaMetadata sessionMetadata `json:"mediaMetadata"`
}

// listeningStatsBody is the /me/listening-stats body.
type listeningStatsBody struct {
	TotalTime      float64                   `json:"totalTime"`
	Items          map[string]*itemListening `json:"items"`
	Days           map[string]float64        `json:"days"`
	DayOfWeek      map[string]float64        `json:"dayOfWeek"`
	Today          float64                   `json:"today"`
	RecentSessions []playbackSessionJSON     `json:"recentSessions"`
}

// listeningStats builds the /me/listening-stats body from sessions ordered
// most recently updated first.
func listeningStats(sessions []ABSPlaybackSession, items map[string]*models.MediaItem, baseURL string, now time.Time) listeningStatsBody {
	today := now.UTC().Format(time.DateOnly)
	out := listeningStatsBody{
		Items:          map[string]*itemListening{},
		Days:           map[string]float64{},
		DayOfWeek:      map[string]float64{},
		RecentSessions: make([]playbackSessionJSON, 0, min(len(sessions), recentSessionsInStats)),
	}
	for i, s := range sessions {
		listened := float64(s.TimeListeningSeconds)
		day := sessionDay(s)
		out.DayOfWeek[day.Weekday().String()] += listened
		if listened > 0 {
			date := day.Format(time.DateOnly)
			out.Days[date] += listened
			if date == today {
				out.Today += listened
			}
		}
		if stat, ok := out.Items[s.ContentID]; ok {
			stat.TimeListening += listened
		} else {
			out.Items[s.ContentID] = &itemListening{
				ID:            s.ContentID,
				TimeListening: listened,
				MediaMetadata: sessionMediaMetadata(sessionItem(s, items)),
			}
		}
		out.TotalTime += listened
		if i < recentSessionsInStats {
			out.RecentSessions = append(out.RecentSessions, sessionJSON(s, items[s.ContentID], baseURL))
		}
	}
	return out
}

// handleListeningSessions — GET /api/me/listening-sessions
// MeController.getListeningSessions: the caller's sessions with listening,
// most recently updated first, paged by itemsPerPage (default 10) and page
// (from 0), in a {total, numPages, page, itemsPerPage, sessions} envelope.
func (h *Handler) handleListeningSessions(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	h.writeListeningSessions(w, r, a, "")
}

// handleItemListeningSessions — GET /api/me/item/listening-sessions/{libraryItemId}[/{episodeId}]
// MeController.getItemListeningSessions: the listening sessions of one book,
// paged like /me/listening-sessions. A book has no episodes, so the episode
// form lists the book's sessions too, as Audiobookshelf does. A book the
// caller cannot see is 404.
func (h *Handler) handleItemListeningSessions(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	contentID := chi.URLParam(r, "libraryItemId")
	item, err := h.visibleAudiobook(r.Context(), a, contentID)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "lookup item", err)
		return
	}
	if item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	h.writeListeningSessions(w, r, a, contentID)
}

func (h *Handler) writeListeningSessions(w http.ResponseWriter, r *http.Request, a ctxAuth, contentID string) {
	itemsPerPage, page := readListeningPage(r)
	var sessions []ABSPlaybackSession
	total := 0
	if h.deps.PlaybackSessionStore != nil && page >= 0 {
		offset, okOffset := pageOffset(page, itemsPerPage)
		limit := itemsPerPage
		if !okOffset {
			limit, offset = 1, math.MaxInt32
		}
		var err error
		sessions, total, err = h.deps.PlaybackSessionStore.ListListeningSessions(r.Context(), ListeningSessionQuery{
			UserID: a.UserID, ProfileID: a.ProfileID, ContentID: contentID,
			Limit: limit, Offset: offset,
		})
		if err != nil {
			slog.ErrorContext(r.Context(), "abs listening sessions failed", "component", "audiobooks", "err", err, "user", a.UserID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		if !okOffset {
			sessions = nil
		}
	}
	items := h.sessionItems(r.Context(), a, sessions)
	baseURL := h.absBaseURL(r)
	out := make([]playbackSessionJSON, 0, len(sessions))
	for _, s := range sessions {
		out = append(out, sessionJSON(s, items[s.ContentID], baseURL))
	}
	writeJSON(w, http.StatusOK, listeningSessionsPage{
		Total:        total,
		NumPages:     pageCount(total, itemsPerPage),
		Page:         page,
		ItemsPerPage: itemsPerPage,
		Sessions:     out,
	})
}

// listeningSessionsPage is a page of listening sessions.
type listeningSessionsPage struct {
	Total        int                   `json:"total"`
	NumPages     int                   `json:"numPages"`
	Page         int                   `json:"page"`
	ItemsPerPage int                   `json:"itemsPerPage"`
	Sessions     []playbackSessionJSON `json:"sessions"`
}

// readListeningPage reads Audiobookshelf's session paging: itemsPerPage
// (10 when absent, invalid or not positive, capped at 1000) and page (0 when
// absent or invalid, clamped to int32 bounds). A negative page lists nothing.
func readListeningPage(r *http.Request) (itemsPerPage, page int) {
	itemsPerPage = 10
	if n, err := strconv.Atoi(r.URL.Query().Get("itemsPerPage")); err == nil && n > 0 {
		itemsPerPage = min(n, 1000)
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil {
		page = min(max(n, -1), math.MaxInt32)
	}
	return itemsPerPage, page
}

// handleListeningSessionDetail — GET /me/listening-sessions/{sid}
// Silo's single-session read: the caller's session as
// PlaybackSession.toJSON.
func (h *Handler) handleListeningSessionDetail(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if h.deps.PlaybackSessionStore == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	sess, err := h.deps.PlaybackSessionStore.GetPlaybackSession(r.Context(), chi.URLParam(r, "sid"))
	if err != nil || !sameABSPrincipal(a, sess.UserID, sess.ProfileID) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	items := h.sessionItems(r.Context(), a, []ABSPlaybackSession{sess})
	writeJSON(w, http.StatusOK, sessionJSON(sess, items[sess.ContentID], h.absBaseURL(r)))
}

// sessionItems loads the books of sessions the caller can see. It is best
// effort: a failed or refused lookup leaves a book out, and its sessions are
// described from a stub.
func (h *Handler) sessionItems(ctx context.Context, a ctxAuth, sessions []ABSPlaybackSession) map[string]*models.MediaItem {
	if len(sessions) == 0 {
		return map[string]*models.MediaItem{}
	}
	access, err := h.accessFilterForAuth(ctx, a)
	if err != nil {
		slog.DebugContext(ctx, "abs listening sessions: resolve access failed", "component", "audiobooks", "user", a.UserID, "err", err)
		return map[string]*models.MediaItem{}
	}
	ids := make([]string, 0, len(sessions))
	seen := map[string]bool{}
	for _, s := range sessions {
		if !seen[s.ContentID] {
			seen[s.ContentID] = true
			ids = append(ids, s.ContentID)
		}
	}
	items, err := h.deps.MediaStore.GetAudiobooksByIDs(ctx, ids, access)
	if err != nil || items == nil {
		if err != nil {
			slog.DebugContext(ctx, "abs listening sessions: hydrate media items failed", "component", "audiobooks", "user", a.UserID, "err", err)
		}
		return map[string]*models.MediaItem{}
	}
	return items
}

// sessionItem is the book a session played, or a stub naming it when the
// book could not be loaded.
func sessionItem(s ABSPlaybackSession, items map[string]*models.MediaItem) *models.MediaItem {
	if item := items[s.ContentID]; item != nil {
		return item
	}
	return &models.MediaItem{ContentID: s.ContentID}
}

// sessionMetadata is a session's mediaMetadata: the book's metadata as
// Book.oldMetadataToJSON returns it, without the expanded keys (authorName,
// seriesName, ...) a library item's metadata adds.
type sessionMetadata struct {
	Title         any `json:"title"`
	Subtitle      any `json:"subtitle"`
	Authors       any `json:"authors"`
	Narrators     any `json:"narrators"`
	Series        any `json:"series"`
	Genres        any `json:"genres"`
	PublishedYear any `json:"publishedYear"`
	PublishedDate any `json:"publishedDate"`
	Publisher     any `json:"publisher"`
	Description   any `json:"description"`
	ISBN          any `json:"isbn"`
	ASIN          any `json:"asin"`
	Language      any `json:"language"`
	Explicit      any `json:"explicit"`
	Abridged      any `json:"abridged"`
}

// sessionMediaMetadata is a session's mediaMetadata for a book: the
// metadata a library item carries, narrowed to the session's keys.
func sessionMediaMetadata(item *models.MediaItem) sessionMetadata {
	var out sessionMetadata
	raw, err := json.Marshal(buildSiloPlayMediaMetadata(item))
	if err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

// playbackSessionJSON is Audiobookshelf's PlaybackSession.toJSON.
type playbackSessionJSON struct {
	ID            string          `json:"id"`
	UserID        string          `json:"userId"`
	LibraryID     *string         `json:"libraryId"`
	LibraryItemID string          `json:"libraryItemId"`
	BookID        string          `json:"bookId"`
	EpisodeID     *string         `json:"episodeId"`
	MediaType     string          `json:"mediaType"`
	MediaMetadata sessionMetadata `json:"mediaMetadata"`
	Chapters      []ChapterABS    `json:"chapters"`
	DisplayTitle  string          `json:"displayTitle"`
	DisplayAuthor string          `json:"displayAuthor"`
	CoverPath     any             `json:"coverPath"`
	Duration      float64         `json:"duration"`
	PlayMethod    int             `json:"playMethod"`
	MediaPlayer   *string         `json:"mediaPlayer"`
	DeviceInfo    json.RawMessage `json:"deviceInfo"`
	ServerVersion string          `json:"serverVersion"`
	Date          string          `json:"date"`
	DayOfWeek     string          `json:"dayOfWeek"`
	TimeListening int             `json:"timeListening"`
	StartTime     float64         `json:"startTime"`
	CurrentTime   float64         `json:"currentTime"`
	StartedAt     int64           `json:"startedAt"`
	UpdatedAt     int64           `json:"updatedAt"`
}

// sessionDay is the UTC time (matching serverSettings.timeZone) a session's
// date and dayOfWeek name: its start, or for a session a client synced as a
// local session, its last update, as Audiobookshelf's syncLocalSession dates
// one by its updatedAt.
func sessionDay(s ABSPlaybackSession) time.Time {
	if s.ReportOnly && !s.LastSyncAt.IsZero() {
		return s.LastSyncAt.UTC()
	}
	return s.StartedAt.UTC()
}

// sessionJSON is the PlaybackSession.toJSON of a session row. item may be
// nil (deleted, or access revoked): the session is then described from a
// stub, with every key present. Stored sessions carry no chapters, as in
// Audiobookshelf; empty stored fields (rows from before Silo stored them)
// are null.
func sessionJSON(s ABSPlaybackSession, item *models.MediaItem, baseURL string) playbackSessionJSON {
	if item == nil {
		item = &models.MediaItem{ContentID: s.ContentID}
	}
	displayAuthor, _ := buildSiloPlayMediaMetadata(item)["authorName"].(string)
	day := sessionDay(s)
	updatedAt := s.LastSyncAt
	if updatedAt.IsZero() {
		updatedAt = s.StartedAt
	}
	out := playbackSessionJSON{
		ID:            s.ID,
		UserID:        s.UserID,
		LibraryItemID: s.ContentID,
		BookID:        s.ContentID,
		MediaType:     LibraryMediaType,
		MediaMetadata: sessionMediaMetadata(item),
		Chapters:      []ChapterABS{},
		DisplayTitle:  item.Title,
		DisplayAuthor: displayAuthor,
		CoverPath:     baseURL + "/api/items/" + s.ContentID + "/cover",
		Duration:      s.DurationSeconds,
		PlayMethod:    s.PlayMethod,
		DeviceInfo:    s.DeviceInfo,
		ServerVersion: ServerVersion,
		Date:          day.Format(time.DateOnly),
		DayOfWeek:     day.Weekday().String(),
		TimeListening: s.TimeListeningSeconds,
		StartTime:     s.StartTimeSeconds,
		CurrentTime:   s.CurrentPositionSeconds,
		StartedAt:     s.StartedAt.UnixMilli(),
		UpdatedAt:     updatedAt.UnixMilli(),
	}
	if s.LibraryID != "" {
		out.LibraryID = &s.LibraryID
	}
	if s.MediaPlayer != "" {
		out.MediaPlayer = &s.MediaPlayer
	}
	return out
}
