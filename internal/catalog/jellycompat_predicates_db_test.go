package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

type listingCountTracer struct {
	counts atomic.Int64
	// sent keeps each statement and its arguments, for EXPLAIN.
	sent []pgx.TraceQueryStartData
}

func (t *listingCountTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "SELECT COUNT(*)") {
		t.counts.Add(1)
	}
	t.sent = append(t.sent, data)
	return ctx
}

func (*listingCountTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestJellycompatPredicatesPostgres runs the actual count/page queries against
// synthetic catalog and profile state. Set SILO_TEST_DATABASE_URL to a migrated
// disposable database; every inserted row is removed on completion.
func TestJellycompatPredicatesPostgres(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	prefix := "jf-pred-" + uuid.NewString()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed fixture: %v", err)
		}
	}
	var userID, libraryID, disabledID int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id=$1`, userID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id=ANY($1)`, []int{libraryID, disabledID})
	})
	profiles := []string{uuid.NewString(), uuid.NewString()}
	for _, profile := range profiles {
		exec(`INSERT INTO user_profiles(id,user_id,name) VALUES($1,$2,'Synthetic profile')`, profile, userID)
	}
	for i := range 2 {
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id`, fmt.Sprintf("%s library%d", prefix, i)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			libraryID = id
		} else {
			disabledID = id
		}
	}
	favorite := func(id, profile string) {
		exec(`INSERT INTO user_favorites(user_id,profile_id,media_item_id,added_at) VALUES($1,$2,$3,NOW())`, userID, profile, id)
	}
	played := func(id, profile string) {
		exec(`INSERT INTO user_watch_progress(user_id,profile_id,media_item_id,position_seconds,duration_seconds,completed,updated_at) VALUES($1,$2,$3,100,100,true,NOW())`, userID, profile, id)
	}
	link := func(id string, library int) {
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id,first_seen_at) VALUES($1,$2,NOW())`, id, library)
	}
	var movieIDs []string
	for i := range 8 {
		id := fmt.Sprintf("%s-m%d", prefix, i)
		movieIDs = append(movieIDs, id)
		seedSortableItem(t, pool, id, fmt.Sprintf("Synthetic Movie %d", i), 2024)
		genre := "Drama"
		year := 2024
		if i == 3 {
			genre = "Comedy"
		}
		if i == 4 {
			year = 2023
		}
		exec(`UPDATE media_items SET genres=ARRAY[$2]::text[],year=$3,content_rating='PG',content_rating_age=8,status='matched' WHERE content_id=$1`, id, genre, year)
		link(id, libraryID)
		if i != 5 && i != 6 {
			favorite(id, profiles[0])
		}
		if i == 6 {
			favorite(id, profiles[1])
		}
		if i == 2 {
			played(id, profiles[0])
		}
		if i == 7 {
			link(id, disabledID)
		}
	}
	base := BrowseFilters{Type: "movie", ContentIDs: movieIDs, Genres: []string{"Drama"}, Years: []int{2024}, IsFavorite: true, IsPlayed: new(false), UserID: userID, ProfileID: profiles[0], LibraryIDs: []int{libraryID}, DisabledLibraryIDs: []int{disabledID}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}, Sort: "sort_title", Order: "asc", Limit: 1, Offset: 1}
	browse := NewBrowseRepository(pool)
	t.Run("played only binds every parameter", func(t *testing.T) {
		for _, completed := range []bool{true, false} {
			query := base
			query.IsFavorite = false
			query.IsPlayed = new(completed)
			query.Offset = 0
			result, err := browse.BrowsePage(ctx, query, true)
			if err != nil {
				t.Fatal(err)
			}
			want := 4
			if completed {
				want = 1
			}
			if result.Total != want || len(result.Items) != 1 {
				t.Fatalf("played=%v total=%d items=%v", completed, result.Total, orderedIDs(result.Items))
			}
		}
	})
	t.Run("movie intersections total and offset", func(t *testing.T) {
		result, err := browse.BrowsePage(ctx, base, true)
		if err != nil {
			t.Fatal(err)
		}
		if result.Total != 2 || len(result.Items) != 1 || result.Items[0].ContentID != movieIDs[1] {
			t.Fatalf("page total=%d ids=%v", result.Total, orderedIDs(result.Items))
		}
	})
	t.Run("movie profile isolation", func(t *testing.T) {
		q := base
		q.ProfileID = profiles[1]
		q.Offset = 0
		result, err := browse.BrowsePage(ctx, q, true)
		if err != nil {
			t.Fatal(err)
		}
		if result.Total != 1 || len(result.Items) != 1 || result.Items[0].ContentID != movieIDs[6] {
			t.Fatalf("profile total=%d ids=%v", result.Total, orderedIDs(result.Items))
		}
	})
	t.Run("movie denied library", func(t *testing.T) {
		q := base
		q.DisabledLibraryIDs = []int{libraryID}
		q.Offset = 0
		result, err := browse.BrowsePage(ctx, q, true)
		if err != nil {
			t.Fatal(err)
		}
		if result.Total != 0 || len(result.Items) != 0 {
			t.Fatalf("denied result: %+v", result)
		}
	})
	t.Run("subtitle facets merge playable tracks and ignore malformed sidecars", func(t *testing.T) {
		exec(`INSERT INTO media_files(content_id, media_folder_id, file_path, subtitle_tracks, external_subtitles, missing_since) VALUES
			($1, $2, $1 || '/both', '[{"language":"eng"}]', '[{"language":"EN"},{"language":"pt-br"}]', NULL),
			($1, $2, $1 || '/embedded', '[{"language":"fr"}]', '{}', NULL),
			($1, $2, $1 || '/sidecar', NULL, '[{"language":"zh-hant"},[{"language":"es"}],{}]', NULL),
			($1, $2, $1 || '/missing', '[{"language":"de"}]', '[]', now()),
			($1, $3, $1 || '/hidden', NULL, '[{"language":"it"}]', NULL)`, movieIDs[0], libraryID, disabledID)
		got, err := browse.ListSubtitleLanguages(ctx, BrowseFilters{
			ContentIDs: movieIDs[:1], LibraryIDs: []int{libraryID}, ScopeFacetFilesToAccess: true,
		})
		if err != nil || !slices.Equal(got, []string{"en", "fr", "pt-BR", "zh-Hant"}) {
			t.Fatalf("subtitle languages = %v, %v", got, err)
		}
	})
	t.Run("movie critic score sort and minimum", func(t *testing.T) {
		// Jellyfin sends MinCriticRating as a double; the stored score is a
		// whole percentage, and unrated movies stay last.
		exec(`UPDATE media_items SET rating_rt_critic=CASE content_id WHEN $1 THEN 92 WHEN $2 THEN 71 WHEN $3 THEN 70 WHEN $4 THEN 30 END WHERE content_id=ANY($5)`, movieIDs[0], movieIDs[1], movieIDs[2], movieIDs[3], movieIDs)
		defer exec(`UPDATE media_items SET rating_rt_critic=NULL WHERE content_id=ANY($1)`, movieIDs)
		q := BrowseFilters{Type: "movie", ContentIDs: movieIDs, Sort: BrowseSortRatingRTCritic, Order: BrowseOrderDescending, Limit: 10}
		result, err := browse.BrowsePage(ctx, q, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := orderedIDs(result.Items); len(got) != 8 || !slices.Equal(got[:4], []string{movieIDs[0], movieIDs[1], movieIDs[2], movieIDs[3]}) {
			t.Fatalf("critic order = %v, want m0 m1 m2 m3 then the unrated", got)
		}
		q.MinCriticRating = 70.5
		result, err = browse.BrowsePage(ctx, q, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := orderedIDs(result.Items); result.Total != 2 || !slices.Equal(got, []string{movieIDs[0], movieIDs[1]}) {
			t.Fatalf("minimum 70.5 total=%d ids=%v, want m0 and m1", result.Total, got)
		}
	})
	seriesID, otherSeries := prefix+"-series", prefix+"-other-series"
	for _, id := range []string{seriesID, otherSeries} {
		exec(`INSERT INTO media_items(content_id,type,title,genres,content_rating,content_rating_age) VALUES($1,'series','Synthetic Series',ARRAY['Drama'],'PG',8)`, id)
		link(id, libraryID)
	}
	seasonIDs := []string{prefix + "-season1", prefix + "-season2"}
	for i, id := range seasonIDs {
		if err := NewSeasonRepository(pool).Upsert(ctx, &models.Season{ContentID: id, SeriesID: seriesID, SeasonNumber: i + 1, Title: "Synthetic Season", MetadataSource: "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	var episodeIDs []string
	for i := range 6 {
		id := fmt.Sprintf("%s-e%d", prefix, i)
		episodeIDs = append(episodeIDs, id)
		series, season, number, year := seriesID, seasonIDs[0], 1, 2024
		if i >= 3 {
			season = seasonIDs[1]
			number = 2
		}
		if i == 3 {
			year = 2023
		}
		if i == 5 {
			series = otherSeries
			season = ""
			number = 1
		}
		exec(`INSERT INTO episodes(content_id,series_id,season_id,season_number,episode_number,title,air_date) VALUES($1,$2,NULLIF($3,''),$4,$5,$6,$7)`, id, series, season, number, i+1, fmt.Sprintf("Synthetic Episode %d", i), time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC))
		exec(`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at) VALUES($1,$2,NOW())`, id, libraryID)
		profile := profiles[0]
		if i == 4 {
			profile = profiles[1]
		}
		favorite(id, profile)
		if i == 2 {
			played(id, profiles[0])
		}
	}
	episodes := NewEpisodeRepository(pool)
	t.Run("available episode IDs are scoped and paged", func(t *testing.T) {
		metadataID := prefix + "-metadata-only"
		exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,9,99,'Metadata only')`, metadataID, seriesID)
		ids, err := episodes.ListAvailableIDsBySeriesPage(ctx, seriesID, 2, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != 2 || ids[0] != episodeIDs[2] || ids[1] != episodeIDs[3] {
			t.Fatalf("scoped ID page: %v", ids)
		}
		ids, err = episodes.ListAvailableIDsBySeriesPage(ctx, seriesID, 100, 4)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 || ids[0] != episodeIDs[4] {
			t.Fatalf("unavailable or foreign episode included: %v", ids)
		}
	})
	access := AccessFilter{AllowedLibraryIDs: []int{libraryID}, DisabledLibraryIDs: []int{disabledID}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}
	q := base
	q.ContentIDs = nil
	q.Sort = ""
	q.Order = ""
	q.Offset = 1
	t.Run("episode page preserves selected order", func(t *testing.T) {
		// Equal creation dates exercise the content-ID tie breaker, while the
		// earlier air date deliberately differs from the natural episode order.
		exec(`UPDATE episodes SET created_at=$2 WHERE series_id=$1`, seriesID, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
		for _, sort := range []string{"", BrowseSortTitle, BrowseSortReleaseDate, BrowseSortCreatedAt} {
			for _, descending := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/descending=%t", sort, descending), func(t *testing.T) {
					query := BrowseFilters{Sort: sort, Limit: 3, Offset: 1}
					want := []int{1, 2, 3}
					if sort == BrowseSortReleaseDate {
						want = []int{0, 1, 2}
					}
					if descending {
						query.Order = BrowseOrderDescending
						slices.Reverse(want)
					}
					items, total, err := episodes.BrowseEpisodes(ctx, seriesID, "", nil, "", query, access, true)
					if err != nil {
						t.Fatal(err)
					}
					if total != 5 || len(items) != len(want) {
						t.Fatalf("total=%d page length=%d", total, len(items))
					}
					for i, episode := range want {
						if items[i].ContentID != episodeIDs[episode] {
							t.Fatalf("page[%d]=%s want=%s", i, items[i].ContentID, episodeIDs[episode])
						}
					}
				})
			}
		}
	})
	t.Run("episode played only binds every parameter", func(t *testing.T) {
		for _, completed := range []bool{true, false} {
			query := q
			query.IsFavorite = false
			query.IsPlayed = new(completed)
			query.Offset = 0
			items, total, err := episodes.BrowseEpisodes(ctx, seriesID, seasonIDs[0], nil, "", query, access, true)
			if err != nil {
				t.Fatal(err)
			}
			want := 2
			if completed {
				want = 1
			}
			if total != want || len(items) != 1 {
				t.Fatalf("played=%v total=%d items=%v", completed, total, items)
			}
		}
	})
	t.Run("episodes across series", func(t *testing.T) {
		// A series sort title ahead of the other puts its episodes first; the
		// metadata-only episode has no library row and stays out.
		exec(`UPDATE media_items SET sort_title='A Synthetic Series' WHERE content_id=$1`, otherSeries)
		defer exec(`UPDATE media_items SET sort_title='' WHERE content_id=$1`, otherSeries)
		all := BrowseFilters{UserID: userID, ProfileID: profiles[0], LibraryID: libraryID, Limit: 10}
		items, total, err := episodes.BrowseEpisodes(ctx, "", "", nil, "", all, access, true)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{episodeIDs[5], episodeIDs[0], episodeIDs[1], episodeIDs[2], episodeIDs[3], episodeIDs[4]}
		got := make([]string, 0, len(items))
		for _, item := range items {
			got = append(got, item.ContentID)
		}
		if total != len(want) || !slices.Equal(got, want) {
			t.Fatalf("all-series page total=%d items=%v, want %v", total, got, want)
		}

		favorites := all
		favorites.IsFavorite = true
		favorites.Limit = 0
		items, total, err = episodes.BrowseEpisodes(ctx, "", "", nil, "", favorites, access, true)
		if err != nil {
			t.Fatal(err)
		}
		if total != 5 || len(items) != 0 {
			t.Fatalf("favorite count total=%d items=%d, want 5 and no page", total, len(items))
		}

		// A Jellyfin Ids list keeps only the named episodes; a series ID names
		// none of them.
		named := all
		named.ContentIDs = []string{episodeIDs[4], otherSeries, episodeIDs[1]}
		items, total, err = episodes.BrowseEpisodes(ctx, "", "", nil, "", named, access, true)
		if err != nil {
			t.Fatal(err)
		}
		got = got[:0]
		for _, item := range items {
			got = append(got, item.ContentID)
		}
		if want := []string{episodeIDs[1], episodeIDs[4]}; total != len(want) || !slices.Equal(got, want) {
			t.Fatalf("Ids page total=%d items=%v, want %v", total, got, want)
		}

		// The highest-rated episode leads a descending rating sort, and unrated
		// episodes stay last.
		exec(`UPDATE episodes SET rating_imdb=CASE content_id WHEN $1 THEN 8.0 WHEN $2 THEN 9.0 END WHERE content_id=ANY($3)`, episodeIDs[1], episodeIDs[3], episodeIDs)
		defer exec(`UPDATE episodes SET rating_imdb=NULL WHERE content_id=ANY($1)`, episodeIDs)
		rated := all
		rated.Sort, rated.Order = BrowseSortRatingIMDB, BrowseOrderDescending
		items, _, err = episodes.BrowseEpisodes(ctx, "", "", nil, "", rated, access, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != 6 || items[0].ContentID != episodeIDs[3] || items[1].ContentID != episodeIDs[1] {
			t.Fatalf("rating order = %v, want e3 then e1 first", items)
		}

		// Filters the series listing shares map onto episode and series columns.
		filtered := all
		filtered.MinPremiereDate = "2024-01-01"
		filtered.ExcludeContentIDs = []string{episodeIDs[0]}
		filtered.OfficialRatings = []string{"PG"}
		items, total, err = episodes.BrowseEpisodes(ctx, "", "", nil, "", filtered, access, true)
		if err != nil {
			t.Fatal(err)
		}
		if total != 4 || len(items) != 4 {
			t.Fatalf("filtered total=%d items=%d, want the four 2024 episodes other than e0", total, len(items))
		}

		// Episodes have no critic score, so a minimum one matches none.
		critic := all
		critic.MinCriticRating = 60
		if _, total, err = episodes.BrowseEpisodes(ctx, "", "", nil, "", critic, access, true); err != nil || total != 0 {
			t.Fatalf("critic minimum total=%d err=%v, want no episodes", total, err)
		}

		// An undated episode stays last in a descending year or date sort.
		exec(`UPDATE episodes SET air_date=NULL WHERE content_id=$1`, episodeIDs[0])
		defer exec(`UPDATE episodes SET air_date=$2 WHERE content_id=$1`, episodeIDs[0], time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
		for _, sort := range []string{BrowseSortYear, BrowseSortReleaseDate} {
			dated := all
			dated.Sort, dated.Order = sort, BrowseOrderDescending
			items, _, err = episodes.BrowseEpisodes(ctx, "", "", nil, "", dated, access, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 6 || items[5].ContentID != episodeIDs[0] {
				t.Fatalf("%s descending = %v, want the undated e0 last", sort, items)
			}
		}

		otherLibrary := all
		otherLibrary.LibraryID = disabledID
		if _, total, err = episodes.BrowseEpisodes(ctx, "", "", nil, "", otherLibrary, access, true); err != nil || total != 0 {
			t.Fatalf("other library total=%d err=%v, want 0", total, err)
		}
	})
	t.Run("episode parent numeric season count offset", func(t *testing.T) {
		items, total, err := episodes.BrowseEpisodes(ctx, seriesID, "", new(1), "", q, access, true)
		if err != nil {
			t.Fatal(err)
		}
		if total != 2 || len(items) != 1 || items[0].ContentID != episodeIDs[1] {
			t.Fatalf("episode page total=%d items=%v", total, items)
		}
	})
	t.Run("episode profile isolation", func(t *testing.T) {
		query := q
		query.ProfileID = profiles[1]
		query.Offset = 0
		items, total, err := episodes.BrowseEpisodes(ctx, seriesID, "", nil, "", query, access, true)
		if err != nil {
			t.Fatal(err)
		}
		if total != 1 || len(items) != 1 || items[0].ContentID != episodeIDs[4] {
			t.Fatalf("profile episode total=%d items=%v", total, items)
		}
	})
	t.Run("episode exact year", func(t *testing.T) {
		query := q
		query.Years = []int{2023}
		query.Offset = 0
		items, total, err := episodes.BrowseEpisodes(ctx, seriesID, "", nil, "", query, access, true)
		if err != nil {
			t.Fatal(err)
		}
		if total != 1 || len(items) != 1 || items[0].ContentID != episodeIDs[3] {
			t.Fatalf("year page total=%d items=%v", total, items)
		}
	})
	t.Run("episode disabled parent library", func(t *testing.T) {
		scope := access
		scope.DisabledLibraryIDs = []int{libraryID}
		items, total, err := episodes.BrowseEpisodes(ctx, seriesID, "", nil, "", q, scope, true)
		if err != nil {
			t.Fatal(err)
		}
		if total != 0 || len(items) != 0 {
			t.Fatalf("denied episodes total=%d items=%v", total, items)
		}
	})
	t.Run("optional listing totals skip count queries", func(t *testing.T) {
		tracer := &listingCountTracer{}
		cfg := pool.Config()
		cfg.ConnConfig.Tracer = tracer
		tracked, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tracked.Close)
		personID := time.Now().UnixNano()
		exec(`INSERT INTO people(id,name) VALUES($1,$2)`, personID, prefix)
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = pool.Exec(cleanup, `DELETE FROM item_people WHERE person_id=$1`, personID)
			_, _ = pool.Exec(cleanup, `DELETE FROM people WHERE id=$1`, personID)
		})
		exec(`INSERT INTO item_people(id,content_id,person_id,kind) VALUES($1,$2,$1,1)`, personID, movieIDs[0])
		// An unlisted episode shows only while a library holds its file.
		filed, fileless := prefix+"-unlisted-filed", prefix+"-unlisted"
		for i, id := range []string{filed, fileless} {
			exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title,air_date,unlisted) VALUES($1,$2,9,$3,'Unlisted','2025-01-01',true)`, id, seriesID, 100+i)
		}
		exec(`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at) VALUES($1,$2,NOW())`, filed, libraryID)
		for _, includeTotal := range []bool{true, false} {
			tracer.counts.Store(0)
			upcoming, total, err := NewEpisodeRepository(tracked).ListUpcoming(ctx, time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC), seriesID, "", libraryID, 1, 1, access, includeTotal)
			if err != nil {
				t.Fatal(err)
			}
			wantTotal, wantQueries := 0, int64(0)
			if includeTotal {
				wantTotal, wantQueries = 6, 1
			}
			if total != wantTotal || tracer.counts.Load() != wantQueries || len(upcoming) != 1 || upcoming[0].ContentID != episodeIDs[0] {
				t.Fatalf("upcoming includeTotal=%v total=%d counts=%d page=%v", includeTotal, total, tracer.counts.Load(), upcoming)
			}
			tracer.counts.Store(0)
			people, total, err := NewPersonRepository(tracked).SearchVisible(ctx, prefix, false, 1, 0, access, includeTotal)
			if err != nil {
				t.Fatal(err)
			}
			if includeTotal {
				wantTotal = 1
			}
			// A search never counts: its one match fills the page exactly.
			if total != wantTotal || tracer.counts.Load() != 0 || len(people) != 1 || people[0].ID != personID {
				t.Fatalf("persons includeTotal=%v total=%d counts=%d page=%v", includeTotal, total, tracer.counts.Load(), people)
			}
			tracer.counts.Store(0)
			page, total, err := NewEpisodeRepository(tracked).BrowseEpisodes(ctx, seriesID, seasonIDs[0], nil, "", q, access, includeTotal)
			if err != nil {
				t.Fatal(err)
			}
			if includeTotal {
				wantTotal = 2
			}
			if total != wantTotal || tracer.counts.Load() != wantQueries || len(page) != 1 || page[0].ContentID != episodeIDs[1] {
				t.Fatalf("composed episode page includeTotal=%v total=%d counts=%d page=%v", includeTotal, total, tracer.counts.Load(), page)
			}
		}
		tracer.sent = nil
		upcoming, _, err := NewEpisodeRepository(tracked).ListUpcoming(ctx, time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC), seriesID, "", libraryID, 10, 0, access, true)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, len(upcoming))
		for i, episode := range upcoming {
			got[i] = episode.ContentID
		}
		if want := []string{episodeIDs[3], episodeIDs[0], episodeIDs[1], episodeIDs[2], episodeIDs[4], filed}; !slices.Equal(got, want) {
			t.Fatalf("upcoming=%v want %v", got, want)
		}
		// With index scans off and fresh statistics, PostgreSQL hashes
		// episode_libraries for an unfenced EXISTS on this fixture.
		exec(`ANALYZE episode_libraries`)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL enable_indexscan = off; SET LOCAL enable_indexonlyscan = off; SET LOCAL enable_bitmapscan = off`); err != nil {
			t.Fatal(err)
		}
		// The count and the page sent above.
		if len(tracer.sent) != 2 {
			t.Fatalf("captured %d upcoming statements, want 2", len(tracer.sent))
		}
		for _, sent := range tracer.sent {
			if plan := explainText(t, tx, sent.SQL, sent.Args); !strings.Contains(plan, "episode_libraries") || strings.Contains(plan, "hashed SubPlan") {
				t.Fatalf("upcoming plans a hashed subplan or no episode_libraries lookup:\n%s", plan)
			}
		}
	})
	t.Run("date sorts across series walk a date index", func(t *testing.T) {
		tracer := &listingCountTracer{}
		cfg := pool.Config()
		cfg.ConnConfig.Tracer = tracer
		tracked, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tracked.Close)
		// One date for every episode leaves the whole order to the tie-breaks.
		exec(`DELETE FROM episodes WHERE series_id=$1 AND NOT content_id=ANY($2)`, seriesID, episodeIDs)
		exec(`UPDATE episodes SET created_at='2024-01-01', air_date='2024-01-01' WHERE content_id=ANY($1)`, episodeIDs)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		// A table this small is cheaper to scan and sort, which a server's
		// episodes are not.
		if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan=off; SET LOCAL enable_bitmapscan=off; SET LOCAL enable_sort=off"); err != nil {
			t.Fatal(err)
		}
		const added, aired = "idx_episodes_created_at_content", "idx_episodes_release_day"
		for _, tt := range []struct {
			name    string
			filters BrowseFilters
			walks   string // the index the page walks, if any
			from    string // the index condition the walk starts at
			want    []int
		}{
			{"oldest added", BrowseFilters{Sort: BrowseSortCreatedAt}, added, "", []int{0, 1, 2}},
			{"newest added", BrowseFilters{Sort: BrowseSortCreatedAt, Order: BrowseOrderDescending}, added, "", []int{5, 4, 3}},
			{"first aired", BrowseFilters{Sort: BrowseSortReleaseDate}, aired, "", []int{0, 1, 2}},
			{"last aired", BrowseFilters{Sort: BrowseSortReleaseDate, Order: BrowseOrderDescending}, aired, "", []int{4, 3, 5}},
			// Episodes announced after the date would otherwise use up the walk.
			{"last aired by a date", BrowseFilters{Sort: BrowseSortReleaseDate, Order: BrowseOrderDescending, MaxPremiereDate: "2024-01-01"}, aired, "(air_date <= '2024-01-01'::date)", []int{4, 3, 5}},
			{"first aired from a date", BrowseFilters{Sort: BrowseSortReleaseDate, MinPremiereDate: "2024-01-01"}, aired, "(air_date >= '2024-01-01'::date)", []int{0, 1, 2}},
			{"before any date", BrowseFilters{Sort: BrowseSortReleaseDate, MaxPremiereDate: "0000-12-31"}, "", "", nil},
			{"favorites", BrowseFilters{Sort: BrowseSortCreatedAt, IsFavorite: true}, "", "", []int{0, 1, 2}},
			{"started", BrowseFilters{Sort: BrowseSortCreatedAt, IsResumable: true}, "", "", nil},
			// A page past the walk sorts every match. Reading those in index order
			// instead would check every episode on the server one at a time.
			{"oldest past the walk", BrowseFilters{Sort: BrowseSortCreatedAt, Offset: episodeDateWalkListed}, "", "", nil},
			{"newest past the walk", BrowseFilters{Sort: BrowseSortCreatedAt, Order: BrowseOrderDescending, Offset: episodeDateWalkListed}, "", "", nil},
		} {
			tracer.sent = nil
			tt.filters.UserID, tt.filters.ProfileID, tt.filters.LibraryID, tt.filters.Limit = userID, profiles[0], libraryID, 3
			items, _, err := NewEpisodeRepository(tracked).BrowseEpisodes(ctx, "", "", nil, "", tt.filters, access, false)
			if err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}
			var got []int
			for _, item := range items {
				got = append(got, slices.Index(episodeIDs, item.ContentID))
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("%s = %v, want %v", tt.name, got, tt.want)
			}
			page := tracer.sent[len(tracer.sent)-1]
			plan := explainText(t, tx, page.SQL, page.Args)
			if tt.walks == "" {
				if !strings.Contains(plan, "Sort Key: e.") {
					t.Errorf("%s does not sort its matches:\n%s", tt.name, plan)
				}
			} else if !strings.Contains(plan, tt.walks) || !strings.Contains(plan, tt.from) {
				t.Errorf("%s does not walk %s from %q:\n%s", tt.name, tt.walks, tt.from, plan)
			}
		}
	})
}
