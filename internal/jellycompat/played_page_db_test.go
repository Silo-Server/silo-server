package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestPlayedPagesSkipOnlyVisibleTitlesDB pages a restricted profile's watched
// list and compares the pages, joined, with the titles it may see. PostgreSQL
// skips StartIndex rows and counts the total, so a hidden title that counted
// would repeat or drop titles at a page boundary and tell the profile how much
// is hidden from it. Hidden and unfinished titles sit between visible ones.
// Titles 0 to 2 were played last but written first, and each half shares its
// times, so play date, write time and ID each give a different order.
func TestPlayedPagesSkipOnlyVisibleTitlesDB(t *testing.T) {
	pool, suffix := jellyfin12CompatPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("jf-played-%d-", suffix)

	var userID, shownLib, hiddenLib int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, '', 'user') RETURNING id`, prefix+"user", prefix+"user@example.test").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	for name, id := range map[string]*int{"shown": &shownLib, "hidden": &hiddenLib} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1, TRUE) RETURNING id`, prefix+name).Scan(id); err != nil {
			t.Fatalf("seed library: %v", err)
		}
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{shownLib, hiddenLib})
	})
	stores := pgstore.NewPostgresProvider(pool)
	store, err := stores.ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "profile-1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}

	early := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	late := early.Add(time.Hour)
	title := func(id, kind string, library, age int, tags ...string) {
		jellyfin12Exec(t, pool, `INSERT INTO media_items (content_id, type, title, sort_title, content_rating, content_rating_age, custom_tags) VALUES ($1, $2, $1, $1, 'PG', $3, COALESCE($4::text[], '{}'))`, id, kind, age, tags)
		jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
	}
	watch := func(id string, completed bool, playedAt, writtenAt time.Time) {
		if err := store.SetProgressAt(ctx, "profile-1", id, 60, 600, completed, writtenAt); err != nil {
			t.Fatalf("watch %s: %v", id, err)
		}
		jellyfin12Exec(t, pool, `UPDATE user_watch_progress SET event_at = $3 WHERE user_id = $1 AND media_item_id = $2`, userID, id, playedAt)
	}
	seasons, episodes := catalog.NewSeasonRepository(pool), catalog.NewEpisodeRepository(pool)
	var movies, shows, both []string // oldest play first
	for _, i := range []int{3, 4, 5, 0, 1, 2} {
		playedAt, writtenAt := early, late
		if i < 3 {
			playedAt, writtenAt = late, early
		}
		id := func(kind string) string { return fmt.Sprintf("%s%d-%s", prefix, i, kind) }
		title(id("movie"), "movie", shownLib, 12)
		title(id("adult"), "movie", shownLib, 18)
		title(id("tagged"), "movie", shownLib, 12, "excluded")
		title(id("other-library"), "movie", hiddenLib, 12)
		title(id("book"), "audiobook", shownLib, 12)
		title(id("erased"), "movie", shownLib, 12)
		title(id("unfinished"), "movie", shownLib, 12)
		for _, kind := range []string{"movie", "adult", "tagged", "other-library", "book", "erased", "deleted", "unfinished"} {
			watch(id(kind), kind != "unfinished", playedAt, writtenAt)
		}
		jellyfin12Exec(t, pool, `INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before) VALUES ($1, 'profile-1', $2, now())`, userID, id("erased"))
		movies = append(movies, id("movie"))
		for kind, age := range map[string]int{"show": 12, "adult-show": 18} {
			title(id(kind), "series", shownLib, age)
			if err := seasons.Upsert(ctx, &models.Season{ContentID: id(kind) + "-s1", SeriesID: id(kind), SeasonNumber: 1, Title: "Season 1"}); err != nil {
				t.Fatal(err)
			}
			episode := id(kind) + "-e1"
			if err := episodes.Upsert(ctx, &models.Episode{ContentID: episode, SeriesID: id(kind), SeasonID: id(kind) + "-s1", SeasonNumber: 1, EpisodeNumber: 1, Title: episode}); err != nil {
				t.Fatal(err)
			}
			watch(episode, true, playedAt, writtenAt)
			if age == 12 {
				shows = append(shows, episode)
			}
		}
		both = append(both, id("movie"), id("show")+"-e1")
	}

	viewer := func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{AllowedLibraryIDs: []int{shownLib}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13", ExcludedTags: []string{"excluded"}}}
	}
	codec := NewResourceIDCodec()
	browse := catalog.NewBrowseRepository(pool)
	h := &ItemsHandler{
		content:       &directContentService{browseRepo: browse, accessFilter: compatAccessFilterResolver(viewer)},
		userData:      &directUserDataService{storeProvider: stores},
		storeProvider: stores,
		codec:         codec,
		mapper:        newMapper(codec, &config.Config{}),
		browseRepo:    browse,
		accessFilter:  compatAccessFilterResolver(viewer),
	}

	page := func(t *testing.T, params string) queryResultDTO {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/Items?Recursive=true&IsPlayed=true"+params, nil)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{StreamAppUserID: userID, ProfileID: "profile-1"}))
		rec := httptest.NewRecorder()
		h.HandleItems(rec, req)
		var result queryResultDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &result); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: status %d: %s", params, rec.Code, rec.Body.String())
		}
		return result
	}

	newestFirst := slices.Clone(both)
	slices.Reverse(newestFirst)
	inLibrary := func(id int) string { return "&ParentId=" + codec.EncodeIntID(EncodedIDLibrary, int64(id)) }
	for _, tc := range []struct {
		name, query string
		want        []string
	}{
		{"newest first", "&SortBy=DatePlayed&SortOrder=Descending&IncludeItemTypes=Movie,Episode", newestFirst},
		{"oldest first", "&SortBy=DatePlayed&SortOrder=Ascending", both},
		{"write order", "", both},
		{"movies", "&SortBy=DatePlayed&SortOrder=Ascending&IncludeItemTypes=Movie", movies},
		{"episodes of a library", "&SortBy=DatePlayed&SortOrder=Ascending&IncludeItemTypes=Episode" + inLibrary(shownLib), shows},
		{"closed library", inLibrary(hiddenLib), nil},
	} {
		for _, wantsTotal := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, total %v", tc.name, wantsTotal), func(t *testing.T) {
				total := 0
				if wantsTotal {
					total = len(tc.want)
				}
				var got []string
				const limit = 5
				for start := 0; start <= len(tc.want); start += limit {
					result := page(t, fmt.Sprintf("&Limit=%d&StartIndex=%d&EnableTotalRecordCount=%v%s", limit, start, wantsTotal, tc.query))
					if result.TotalRecordCount != total {
						t.Fatalf("StartIndex %d: total %d, want %d", start, result.TotalRecordCount, total)
					}
					got = append(got, dtoNames(result.Items)...)
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("pages hold %v, want %v", got, tc.want)
				}
			})
		}
	}
	if result := page(t, "&Limit=0"); len(result.Items) != 0 || result.TotalRecordCount != len(both) {
		t.Fatalf("Limit=0: %d items, total %d; want only the total %d", len(result.Items), result.TotalRecordCount, len(both))
	}

	// Without Limit the reply holds every visible title, past the default page
	// size: Watcharr and JellyPlex-Watched never ask for a second page (#6193).
	// A filter Silo ignores would match too much, so it keeps the default page.
	const more = 30
	jellyfin12Exec(t, pool, `INSERT INTO media_items (content_id, type, title, sort_title, content_rating, content_rating_age) SELECT $1 || 'more-' || i, 'movie', 'More', 'More', 'PG', 12 FROM generate_series(1, $2::int) i`, prefix, more)
	jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT $1 || 'more-' || i, $2 FROM generate_series(1, $3::int) i`, prefix, shownLib, more)
	jellyfin12Exec(t, pool, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed) SELECT $1, 'profile-1', $2 || 'more-' || i, 0, 600, TRUE FROM generate_series(1, $3::int) i`, userID, prefix, more)
	for query, want := range map[string]int{
		"":                        len(both) + more,
		"&StartIndex=3":           len(both) + more - 3,
		"&IncludeItemTypes=Movie": len(movies) + more,
		"&SortBy=DatePlayed" + inLibrary(shownLib): len(both) + more,
		"&HasThemeSong=true":                       24,
	} {
		if result := page(t, query); len(result.Items) != want {
			t.Errorf("without Limit, %q: %d items, want %d", query, len(result.Items), want)
		}
	}

	// Even an unrestricted library listing must skip fileless titles kept
	// solely so native playback history can identify them.
	h.accessFilter = nil
	jellyfin12Exec(t, pool, `DELETE FROM media_item_libraries WHERE media_folder_id=ANY($1)`, []int{shownLib, hiddenLib})
	if result := page(t, "&Limit=5"); len(result.Items) != 0 || result.TotalRecordCount != 0 {
		t.Fatalf("after removal: %d items, total %d, want an empty library listing", len(result.Items), result.TotalRecordCount)
	}
}
