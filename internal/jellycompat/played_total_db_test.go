package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// playedCountCalls counts the played list's count statements, so the test
// knows the total came from the count and not from walking the history.
type playedCountCalls struct {
	*directUserDataService
	counts int
}

func (c *playedCountCalls) CountPlayedProgress(ctx context.Context, session *Session, types []string, libraryID *int, visible userstore.ItemSQLPredicate) (int, bool, error) {
	c.counts++
	return c.directUserDataService.CountPlayedProgress(ctx, session, types, libraryID, visible)
}

// playedTotalHistory is a profile's seeded watch history and the libraries
// it spans.
type playedTotalHistory struct {
	userID                             int
	shownMovies, shows, hiddenLibrary  int
	visibleTotal, existingTotal, shown int // shown: visible movies
}

// seedPlayedTotalHistory stores a profile whose completed history spans
// several scan batches, with rows the restricted viewer (shownMovies and
// shows, up to PG-13) cannot see spread through it in both play and write
// order: movies over the ceiling or in hiddenLibrary, episodes of a series
// there or over the ceiling, and rows whose title no longer exists. Rows
// hidden from history and unfinished rows are not listed at all.
func seedPlayedTotalHistory(t *testing.T, pool *pgxpool.Pool, prefix string) playedTotalHistory {
	t.Helper()
	ctx := context.Background()
	var history playedTotalHistory
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, '', 'user') RETURNING id`, prefix+"user", prefix+"user@example.test").Scan(&history.userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	libraries := []*int{&history.shownMovies, &history.shows, &history.hiddenLibrary}
	for i, library := range libraries {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`, fmt.Sprintf("%slibrary-%d", prefix, i)).Scan(library); err != nil {
			t.Fatalf("seed library: %v", err)
		}
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, history.userID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{history.shownMovies, history.shows, history.hiddenLibrary})
	})
	store, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, history.userID)
	if err != nil {
		t.Fatalf("ForUser: %v", err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "profile-1", Name: "Viewer"}); err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	type watched struct {
		id              string
		visible, exists bool
		state           string
	}
	var rows []watched
	addItem := func(id, kind string, library, ratingAge int) {
		jellyfin12Exec(t, pool, `INSERT INTO media_items (content_id, type, title, sort_title, content_rating, content_rating_age) VALUES ($1, $2, $1, $1, 'PG', $3)`, id, kind, ratingAge)
		jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
	}
	movies := func(name string, n, library, ratingAge int, visible bool, state string) {
		for i := range n {
			id := fmt.Sprintf("%smovie-%s-%d", prefix, name, i)
			addItem(id, "movie", library, ratingAge)
			rows = append(rows, watched{id: id, visible: visible, exists: true, state: state})
		}
	}
	seasons, episodeRepo := catalog.NewSeasonRepository(pool), catalog.NewEpisodeRepository(pool)
	episodes := func(name string, n, library, ratingAge int, visible bool) {
		series := prefix + "series-" + name
		addItem(series, "series", library, ratingAge)
		if err := seasons.Upsert(ctx, &models.Season{ContentID: series + "-season", SeriesID: series, SeasonNumber: 1, Title: "Season 1"}); err != nil {
			t.Fatalf("seed season: %v", err)
		}
		for i := range n {
			id := fmt.Sprintf("%s-episode-%d", series, i)
			if err := episodeRepo.Upsert(ctx, &models.Episode{ContentID: id, SeriesID: series, SeasonID: series + "-season", SeasonNumber: 1, EpisodeNumber: i + 1, Title: id}); err != nil {
				t.Fatalf("seed episode: %v", err)
			}
			rows = append(rows, watched{id: id, visible: visible, exists: true, state: "completed"})
		}
	}
	history.shown = 60
	movies("shown", history.shown, history.shownMovies, 12, true, "completed")
	movies("adult", 12, history.shownMovies, 18, false, "completed")
	movies("other-library", 15, history.hiddenLibrary, 12, false, "completed")
	movies("hidden-history", 5, history.shownMovies, 12, false, "hidden")
	movies("in-progress", 4, history.shownMovies, 12, false, "in_progress")
	episodes("shown", 30, history.shows, 12, true)
	episodes("other-library", 10, history.hiddenLibrary, 12, false)
	episodes("adult", 6, history.shows, 18, false)
	for i := range 8 {
		rows = append(rows, watched{id: fmt.Sprintf("%sgone-%d", prefix, i), state: "completed"})
	}

	// Distinct, shuffled play and write times spread the hidden rows through
	// every batch in both orders.
	random := rand.New(rand.NewPCG(1, 2))
	playOrder, writeOrder := random.Perm(len(rows)), random.Perm(len(rows))
	base := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	for i, row := range rows {
		updatedAt := base.Add(time.Duration(writeOrder[i]) * time.Minute)
		eventAt := base.Add(-time.Duration(playOrder[i]) * time.Hour)
		completed, position := row.state != "in_progress", 0.0
		if !completed {
			position = 60
		}
		jellyfin12Exec(t, pool, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, event_at) VALUES ($1, 'profile-1', $2, $3, 600, $4, $5, $6)`,
			history.userID, row.id, position, completed, updatedAt, eventAt)
		if row.state == "hidden" {
			jellyfin12Exec(t, pool, `INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before) VALUES ($1, 'profile-1', $2, $3)`, history.userID, row.id, updatedAt.Add(time.Minute))
		}
		if row.state == "completed" && row.visible {
			history.visibleTotal++
		}
		if row.state == "completed" && row.exists {
			history.existingTotal++
		}
	}
	return history
}

// TestPlayedListTotalMatchesFullWalkDB: once a watched list's page is full,
// TotalRecordCount comes from one count statement instead of hydrating the
// rest of the history, and it must equal what hydrating every row counted:
// only rows the viewer can see, so a restricted profile's total never counts
// a title in a library it cannot open, one over its rating ceiling, an
// episode of such a series, or a row whose title no longer exists. Pages,
// deep ones included, must hold the same rows as the full walk returns.
func TestPlayedListTotalMatchesFullWalkDB(t *testing.T) {
	pool, suffix := jellyfin12CompatPool(t)
	history := seedPlayedTotalHistory(t, pool, fmt.Sprintf("jf-played-total-%d-", suffix))

	viewer := func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{AllowedLibraryIDs: []int{history.shownMovies, history.shows}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}
	}
	codec := NewResourceIDCodec()
	browse := catalog.NewBrowseRepository(pool)
	userData := &directUserDataService{storeProvider: pgstore.NewPostgresProvider(pool)}
	counted := &playedCountCalls{directUserDataService: userData}
	h := &ItemsHandler{
		content:    &directContentService{browseRepo: browse, accessFilter: viewer},
		userData:   counted,
		codec:      codec,
		mapper:     newMapper(codec, &config.Config{}),
		browseRepo: browse,
	}
	// walk is the same handler without the count: it hydrates the whole
	// history to total it, as every request did before.
	walk := *h
	walk.userData = struct {
		UserDataService
		playedByDateLister
	}{userData, userData}

	session := &Session{StreamAppUserID: history.userID, ProfileID: "profile-1"}
	page := func(t *testing.T, h *ItemsHandler, query string) ([]string, int) {
		t.Helper()
		req := httptest.NewRequest("GET", "/Items?Recursive=true&Filters=IsPlayed&IsPlayed=true"+query, nil)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, session))
		rec := httptest.NewRecorder()
		h.HandleItems(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: status %d: %s", query, rec.Code, rec.Body.String())
		}
		var result queryResultDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatalf("%s: decode: %v", query, err)
		}
		names := make([]string, 0, len(result.Items))
		for _, item := range result.Items {
			names = append(names, item.Name)
		}
		return names, result.TotalRecordCount
	}

	inLibrary := func(id int) string { return "&ParentId=" + codec.EncodeIntID(EncodedIDLibrary, int64(id)) }
	both := "&IncludeItemTypes=Movie,Episode&SortBy=DatePlayed"
	for _, tc := range []struct {
		name         string
		unrestricted bool
		query        string
		wantTotal    int
		wantCount    bool // the page fills before the history ends
	}{
		{name: "first page", query: both + "&SortOrder=Descending&Limit=5", wantTotal: history.visibleTotal, wantCount: true},
		{name: "deep page", query: both + "&SortOrder=Descending&StartIndex=50&Limit=5", wantTotal: history.visibleTotal, wantCount: true},
		{name: "ascending", query: both + "&SortOrder=Ascending&StartIndex=7&Limit=5", wantTotal: history.visibleTotal, wantCount: true},
		{name: "movies only", query: "&IncludeItemTypes=Movie&SortBy=DatePlayed&Limit=5", wantTotal: history.shown, wantCount: true},
		{name: "no type filter, write order", query: "&Limit=5", wantTotal: history.visibleTotal, wantCount: true},
		{name: "one library", query: inLibrary(history.shownMovies) + "&SortBy=DatePlayed&Limit=5", wantTotal: history.shown, wantCount: true},
		{name: "closed library", query: inLibrary(history.hiddenLibrary) + "&IncludeItemTypes=Movie&SortBy=DatePlayed&Limit=0", wantTotal: 0, wantCount: true},
		{name: "episodes only, total only", query: "&IncludeItemTypes=Episode&SortBy=DatePlayed&Limit=0", wantTotal: 30, wantCount: true},
		{name: "total only", query: both + "&Limit=0", wantTotal: history.visibleTotal, wantCount: true},
		{name: "past the end", query: both + "&StartIndex=" + strconv.Itoa(history.visibleTotal) + "&Limit=5", wantTotal: history.visibleTotal},
		{name: "unrestricted", unrestricted: true, query: "&SortBy=DatePlayed&StartIndex=40&Limit=5", wantTotal: history.existingTotal, wantCount: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.accessFilter, walk.accessFilter = viewer, viewer
			if tc.unrestricted {
				h.accessFilter, walk.accessFilter = nil, nil
			}
			counted.counts = 0
			names, total := page(t, h, tc.query)
			wantNames, walkedTotal := page(t, &walk, tc.query)
			if !slices.Equal(names, wantNames) || total != walkedTotal {
				t.Fatalf("got %v (total %d), the full walk returns %v (total %d)", names, total, wantNames, walkedTotal)
			}
			if total != tc.wantTotal {
				t.Fatalf("total %d, want %d", total, tc.wantTotal)
			}
			if (counted.counts > 0) != tc.wantCount {
				t.Fatalf("count statements = %d, want them: %v", counted.counts, tc.wantCount)
			}
		})
	}
}
