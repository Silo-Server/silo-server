package catalog

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// seriesPlays is a library of one film and five three-episode shows, and the
// profile that watched them. Titles go by the names seedSeriesPlays gives them.
type seriesPlays struct {
	t       *testing.T
	pool    *pgxpool.Pool
	prefix  string
	library int
	viewer  AccessFilter
}

// seedSeriesPlays leaves the profile with every episode of binged finished,
// both available episodes of sampled finished, cleared marked unwatched, never
// untouched, and stale and film part way through.
func seedSeriesPlays(t *testing.T) seriesPlays {
	t.Helper()
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("series-plays-%d", time.Now().UnixNano())
	s := seriesPlays{t: t, pool: pool, prefix: prefix}
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1, true) RETURNING id`, prefix).Scan(&s.library); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, s.library)
	})
	s.viewer = AccessFilter{AllowedLibraryIDs: []int{s.library}, UserID: userID, ProfileID: s.id("profile")}
	batchEquivExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, s.viewer.ProfileID, userID)
	s.addTitle("film", "movie")
	for _, show := range []string{"binged", "cleared", "never", "sampled", "stale"} {
		s.addTitle(show, "series")
		for n := 1; n <= 3; n++ {
			// The third episode of sampled has lost its file.
			s.addEpisode(show, fmt.Sprintf("%s-e%d", show, n), n, show != "sampled" || n < 3)
		}
	}
	// Three episodes once each: three plays.
	for _, episode := range []string{"binged-e1", "binged-e2", "binged-e3"} {
		s.play(episode, "2 hours")
	}
	// Three plays, two of them in history: the first episode's completed
	// progress row is the latest play its history rows record, while the
	// second's history was removed before it was finished again.
	s.play("sampled-e1", "3 days")
	s.play("sampled-e1", "2 hours")
	s.progress("sampled-e1", 0, true)
	s.play("sampled-e2", "3 days")
	s.hide("sampled-e2", "2 days")
	s.progress("sampled-e2", 0, true)
	s.progress("sampled-e3", 600, false)
	// Marked unwatched after three plays and a resume point.
	for _, episode := range []string{"cleared-e1", "cleared-e2", "cleared-e3"} {
		s.play(episode, "2 hours")
		s.hide(episode, "1 hour")
	}
	s.progress("cleared-e1", 600, false)
	// Last finished an episode two years ago; part way through the next one.
	s.play("stale-e1", "2 years")
	s.progress("stale-e2", 600, false)
	s.play("film", "2 hours")
	s.progress("film", 600, false)
	return s
}

// id is a title's content ID. A provider ID is one already.
func (s seriesPlays) id(name string) string {
	if strings.Contains(name, "-tvdb-") {
		return name
	}
	return s.prefix + "-" + name
}

func (s seriesPlays) addTitle(name, itemType string) {
	batchEquivExec(s.t, s.pool, `INSERT INTO media_items (content_id, type, title, genres, year, tmdb_vote_average, tmdb_vote_count) VALUES ($1, $2, $3, '{}', 2000, 8.5, 1000)`, s.id(name), itemType, name)
	batchEquivExec(s.t, s.pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, s.id(name), s.library)
}

func (s seriesPlays) addEpisode(show, name string, number int, available bool) {
	batchEquivExec(s.t, s.pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, $3, 'Episode')`, s.id(name), s.id(show), number)
	if available {
		batchEquivExec(s.t, s.pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, s.id(name), s.library)
	}
}

// addAnchoredShows adds two part-watched shows whose episode IDs embed their
// show's provider ID, as a matched show's do. The profile finished one of the
// first show's four available episodes, hid another and is part way through a
// third; its fifth, finished, has no file. The second show has two episodes,
// and the finished one still carries the first show's ID.
func (s seriesPlays) addAnchoredShows() (first, second string) {
	number := time.Now().UnixNano()
	anchor, other := fmt.Sprintf("tvdb-%d", number), fmt.Sprintf("tvdb-%d", number+1)
	first, second = "series-"+anchor, "series-"+other
	s.t.Cleanup(func() {
		batchEquivExec(s.t, s.pool, `DELETE FROM media_items WHERE content_id IN ($1, $2)`, first, second)
	})
	s.addTitle(first, "series")
	s.addTitle(second, "series")
	episode := func(show string, number int) string { return fmt.Sprintf("episode-%s-1-%d", show, number) }
	for n := 1; n <= 5; n++ {
		s.addEpisode(first, episode(anchor, n), n, n < 5)
	}
	s.addEpisode(second, episode(other, 1), 1, true)
	s.addEpisode(second, episode(anchor, 9), 9, true)
	s.play(episode(anchor, 1), "2 hours")
	s.play(episode(anchor, 2), "2 hours")
	s.hide(episode(anchor, 2), "1 hour")
	s.progress(episode(anchor, 3), 600, false)
	s.progress(episode(anchor, 5), 0, true)
	s.play(episode(anchor, 9), "2 hours")
	return first, second
}

// play records a finished play that long ago.
func (s seriesPlays) play(name, ago string) {
	batchEquivExec(s.t, s.pool, `INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed) VALUES ($1, $2, $3, $4, NOW() - $5::text::interval, TRUE)`,
		s.id("play-"+name+"-"+ago), s.viewer.UserID, s.viewer.ProfileID, s.id(name), ago)
}

// hide marks a title unwatched that long ago.
func (s seriesPlays) hide(name, ago string) {
	batchEquivExec(s.t, s.pool, `INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before) VALUES ($1, $2, $3, NOW() - $4::text::interval)`,
		s.viewer.UserID, s.viewer.ProfileID, s.id(name), ago)
}

// progress stores a two-hour-old position in a title of 3000 seconds.
func (s seriesPlays) progress(name string, position int, completed bool) {
	batchEquivExec(s.t, s.pool, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES ($1, $2, $3, $4, 3000, $5, NOW() - INTERVAL '2 hours')`,
		s.viewer.UserID, s.viewer.ProfileID, s.id(name), position, completed)
}

// resolver resolves catalog requests for the profile.
func (s seriesPlays) resolver() *CatalogResolver {
	return NewCatalogResolver(NewBrowseRepository(s.pool), NewItemRepository(s.pool)).
		WithUserStoreProvider(postgresCatalogStateProvider{})
}

// check compares the listed items with want by name, in order.
func (s seriesPlays) check(what string, items []*models.MediaItem, err error, want ...string) {
	s.t.Helper()
	got := make([]string, 0, len(items))
	for _, item := range items {
		got = append(got, strings.TrimPrefix(item.ContentID, s.prefix+"-"))
	}
	if err != nil {
		s.t.Errorf("%s: %v", what, err)
	} else if !slices.Equal(got, want) {
		s.t.Errorf("%s = %v, want %v", what, got, want)
	}
}

// TestSeriesCreditedWithEpisodePlaysDB checks the queries that judge a series
// by plays and resume points stored under its episodes: Hidden Gems, Forgotten
// Favorites, the plays sort and the in_progress rule.
func TestSeriesCreditedWithEpisodePlaysDB(t *testing.T) {
	s := seedSeriesPlays(t)
	ctx := context.Background()

	// Every title rates the same, so the rows list by content ID.
	discovery := NewDiscoveryRepository(s.pool)
	gems := UnplayedFilter{MinRating: 7.5, MinVotes: 100, MaxPlays: 2, Limit: 10, UserID: s.viewer.UserID, ProfileID: s.viewer.ProfileID, LibraryID: &s.library, Filter: s.viewer}
	items, err := discovery.ListUnplayedHighRated(ctx, gems)
	s.check("hidden gems, two plays allowed", items, err, "cleared", "film", "never", "sampled", "stale")
	gems.MaxPlays = 0
	items, err = discovery.ListUnplayedHighRated(ctx, gems)
	s.check("hidden gems, never played", items, err, "cleared", "never")
	items, err = discovery.ListForgottenFavorites(ctx, ForgottenFavoritesFilter{LookbackDays: 365, MinVotes: 100, Limit: 10, UserID: s.viewer.UserID, ProfileID: s.viewer.ProfileID, LibraryID: &s.library, Filter: s.viewer})
	s.check("forgotten favorites", items, err, "cleared", "never", "stale")

	resolver := s.resolver()
	browse := func(def QueryDefinition) ([]*models.MediaItem, error) {
		def.LibraryIDs = []int{s.library}
		result, err := resolver.Resolve(ctx, CatalogRequest{Source: CatalogSourceQuery, Query: def, Limit: 10}, s.viewer)
		if err != nil {
			return nil, err
		}
		return result.Items, nil
	}
	// binged and sampled tie on three plays, and film and stale on one; ties
	// list by title.
	items, err = browse(QueryDefinition{Sort: QuerySort{Field: "plays", Order: "desc"}})
	s.check("plays, most first", items, err, "binged", "sampled", "film", "stale", "cleared", "never")
	items, err = browse(QueryDefinition{Sort: QuerySort{Field: "plays", Order: "asc"}})
	s.check("plays, fewest first", items, err, "film", "stale", "binged", "sampled", "cleared", "never")

	inProgress := func(value bool) QueryDefinition {
		return QueryDefinition{
			Groups: []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "in_progress", Op: "is", Value: value}}}},
			Sort:   QuerySort{Field: "title", Order: "asc"},
		}
	}
	items, err = browse(inProgress(true))
	s.check("in progress", items, err, "film", "stale")
	items, err = browse(inProgress(false))
	s.check("not in progress", items, err, "binged", "cleared", "never", "sampled")
	either := inProgress(true)
	either.Groups[0].Match = "any"
	either.Groups[0].Rules = append(either.Groups[0].Rules, QueryRule{Field: "title", Op: "is", Value: "never"})
	items, err = browse(either)
	s.check("in progress or titled never", items, err, "film", "never", "stale")
	movies := inProgress(true)
	movies.MediaScope = "movie"
	items, err = browse(movies)
	s.check("movies in progress", items, err, "film")
}

// TestSeriesSortedByWatchedShareDB checks that the progress sort orders a
// series by the watched share of its available episodes, the number its card
// shows, and lists finished and untouched titles last in both directions.
func TestSeriesSortedByWatchedShareDB(t *testing.T) {
	s := seedSeriesPlays(t)
	ctx := context.Background()
	resolver := s.resolver()
	// Pages hold one title, so each cursor carries a share like 1/3 and the
	// pages cross into the titles without progress. shares collects the
	// cursors' shares; the last page has none.
	byProgress := func(order string) (items []*models.MediaItem, shares map[string]float64) {
		t.Helper()
		request := CatalogRequest{
			Source: CatalogSourceQuery, Limit: 1, CursorPaging: true,
			Query: QueryDefinition{LibraryIDs: []int{s.library}, Sort: QuerySort{Field: "progress", Order: order}},
		}
		shares = map[string]float64{}
		for range 10 {
			page, err := resolver.Resolve(ctx, request, s.viewer)
			if err != nil {
				t.Fatalf("progress %s: %v", order, err)
			}
			items = append(items, page.Items...)
			if page.Next == nil {
				break
			}
			if value := page.Next.Keys[0].Value; value != nil {
				if shares[page.Items[0].ContentID], err = strconv.ParseFloat(*value, 64); err != nil {
					t.Fatal(err)
				}
			}
			request.After = page.Next
		}
		return items, shares
	}

	// stale watched one episode of three, and film stopped at 600 of 3000.
	items, _ := byProgress("desc")
	s.check("furthest first", items, nil, "stale", "film", "binged", "cleared", "never", "sampled")
	items, _ = byProgress("asc")
	s.check("least far first", items, nil, "film", "stale", "binged", "cleared", "never", "sampled")

	// A show with no episode finished yet is started, at 0.
	s.progress("never-e1", 600, false)
	items, _ = byProgress("asc")
	s.check("least far first, never started", items, nil, "never", "film", "stale", "binged", "cleared", "sampled")
	// The shows above have generated episode IDs. A card counts a matched
	// show's episodes by ID range instead, so matched shows are checked too.
	first, second := s.addAnchoredShows()
	items, sorted := byProgress("desc")
	s.check("furthest first, with matched shows", items, nil, second, "stale", first, "film", "never", "binged", "cleared", "sampled")

	store, err := pgstore.NewPostgresProvider(s.pool).ForUser(ctx, s.viewer.UserID)
	if err != nil {
		t.Fatal(err)
	}
	shows := []string{s.id("binged"), s.id("cleared"), s.id("never"), s.id("sampled"), s.id("stale"), first, second}
	counts, err := store.(*pgstore.PostgresUserStore).SeriesEpisodeWatchCounts(ctx, s.viewer.ProfileID, shows)
	if err != nil {
		t.Fatal(err)
	}
	cards := map[string]float64{}
	for show, count := range counts {
		if share, started := count.ProgressRatio(); started {
			cards[show] = share
		}
	}
	delete(sorted, s.id("film"))
	if !maps.Equal(cards, sorted) {
		t.Errorf("cards show %v, but the sort orders by %v", cards, sorted)
	}
}
