package sections

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// Rows look titles and episodes up by content ID with one statement for every
// list length, so a new length never prepares new SQL, and a list longer than
// the 65,535 parameters Postgres binds still answers: a personal collection
// rail sends every member.
func TestContentIDLookupsKeepOneStatementPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse test database url: %v", err)
	}
	tracer := &nextUpStatementTracer{}
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "id-lookup-" + uuid.NewString()[:8] + "-"
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})
	// The second movie and episode are in the library but never asked for.
	movie, series, episode := prefix+"movie", prefix+"series", prefix+"episode"
	for _, item := range [][2]string{{movie, "movie"}, {prefix + "other-movie", "movie"}, {series, "series"}} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, $2, $1, 'matched')`, item[0], item[1]); err != nil {
			t.Fatalf("seed item: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, item[0], library, time.Now()); err != nil {
			t.Fatalf("seed membership: %v", err)
		}
	}
	for i, id := range []string{episode, prefix + "other-episode"} {
		if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, rating_imdb) VALUES ($1, $2, 1, $3, 'Episode', '', 0, 0)`, id, series, i+1); err != nil {
			t.Fatalf("seed episode: %v", err)
		}
	}

	fetcher := NewFetcher(pool)
	statements := map[string][]string{}
	for _, missing := range []int{0, 70_000} {
		ids := []string{movie, episode}
		for i := range missing {
			ids = append(ids, fmt.Sprintf("%smissing-%05d", prefix, i))
		}
		tracer.take()
		items, err := fetcher.fetchItemsByContentIDs(ctx, ids, &library, nil, catalog.AccessFilter{})
		if err != nil || !slices.Equal(contentIDs(items), []string{movie}) {
			t.Fatalf("items by %d IDs = %v, %v; want the movie", len(ids), contentIDs(items), err)
		}
		statements["items"] = append(statements["items"], tracer.take()...)
		episodes, _, err := fetcher.fetchEpisodeTargetsByContentIDs(ctx, ids, &library, nil, catalog.AccessFilter{})
		if err != nil || !slices.Equal(contentIDs(episodes), []string{episode}) {
			t.Fatalf("episodes by %d IDs = %v, %v; want the episode", len(ids), contentIDs(episodes), err)
		}
		statements["episodes"] = append(statements["episodes"], tracer.take()...)
	}
	for lookup, sql := range statements {
		if len(sql) != 2 || sql[0] != sql[1] {
			t.Errorf("%s lookups ran %q; want one statement, the same for 2 and 70,002 IDs", lookup, sql)
		}
	}
}

// An episode card needs a version the viewer may play: under a 1080p ceiling a
// Continue Watching or Next Up card for a 4K-only episode would not start, so
// the lookup leaves it out. Without a ceiling the episode still makes a card.
func TestEpisodeCardsSkipEpisodesAboveQualityCeilingPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "ceiling-cards-" + uuid.NewString()[:8] + "-"
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, library)
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	series, fullHD, uhd := prefix+"series", prefix+"e1", prefix+"e2"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', $1, 'matched')`, series)
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, now())`, series, library)
	for i, ep := range []struct{ id, resolution string }{{fullHD, "1080p"}, {uhd, "2160p"}} {
		exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, rating_imdb) VALUES ($1, $2, 1, $3, 'Episode', '', 0, 0)`, ep.id, series, i+1)
		exec(`INSERT INTO media_files (episode_id, media_folder_id, file_path, resolution) VALUES ($1, $2, $3, $4)`, ep.id, library, "/"+ep.id, ep.resolution)
	}

	fetcher := NewFetcher(pool)
	for _, tc := range []struct {
		ceiling string
		want    []string
	}{{"", []string{fullHD, uhd}}, {"1080p", []string{fullHD}}} {
		items, _, err := fetcher.fetchEpisodeTargetsByContentIDs(ctx, []string{fullHD, uhd}, nil, nil, catalog.AccessFilter{MaxPlaybackQuality: tc.ceiling})
		if err != nil {
			t.Fatal(err)
		}
		got := contentIDs(items)
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("ceiling %q: episode cards = %v, want %v", tc.ceiling, got, tc.want)
		}
	}
}

// itemRecordCounter counts the full title records a pool's reads return.
type itemRecordCounter struct{ records int }

type itemRecordQueryKey struct{}

func (*itemRecordCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, itemRecordQueryKey{}, strings.Contains(data.SQL, "mi.backdrop_thumbhash"))
}

func (c *itemRecordCounter) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if full, _ := ctx.Value(itemRecordQueryKey{}).(bool); full {
		c.records += int(data.CommandTag.RowsAffected())
	}
}

// listRowsFixture is a viewer whose Watchlist, Favorites and a manual
// collection hold the same five titles. IDs and titles sort differently from
// the list, and its first title is in a library the viewer cannot open.
type listRowsFixture struct {
	pool            *pgxpool.Pool
	records         *itemRecordCounter
	fetcher         *Fetcher
	store           userstore.UserStore
	prefix, profile string
	userID, library int
	collection      string
}

// listRowTitles are the fixture's titles in list order.
var listRowTitles = []string{"e", "d", "a", "c", "b"}

var listRowsAdded = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func newListRowsFixture(t *testing.T) *listRowsFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	f := &listRowsFixture{records: &itemRecordCounter{}, prefix: "list-rows-" + uuid.NewString()[:8] + "-"}
	f.profile = f.prefix + "profile"
	config.ConnConfig.Tracer = f.records
	if f.pool, err = pgxpool.NewWithConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.pool.Close)

	var closed int
	if err := f.pool.QueryRow(ctx, `WITH u AS (INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id),
		o AS (INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1 || 'open', true) RETURNING id),
		c AS (INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1 || 'closed', true) RETURNING id)
		SELECT u.id, o.id, c.id FROM u, o, c`, f.prefix).Scan(&f.userID, &f.library, &closed); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `DELETE FROM user_collection_revisions WHERE user_id = $1`, f.userID)
		_, _ = f.pool.Exec(bg, `DELETE FROM users WHERE id = $1`, f.userID)
		_, _ = f.pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, f.prefix+"%")
		_, _ = f.pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, f.prefix+"%")
		_, _ = f.pool.Exec(bg, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{f.library, closed})
	})
	provider := pgstore.NewPostgresProvider(f.pool)
	if f.store, err = provider.ForUser(ctx, f.userID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateProfile(ctx, userstore.Profile{ID: f.profile, Name: "Lists"}); err != nil {
		t.Fatal(err)
	}
	for i, name := range listRowTitles {
		id, at, kind, library := f.prefix+name, listRowsAdded.Add(-time.Duration(i)*time.Hour), "movie", f.library
		switch name {
		case "e":
			library = closed
		case "a":
			kind = "series"
		}
		f.exec(t, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, $2, $1, 'matched')`, id, kind)
		f.exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
		if _, err := f.store.AddFavoriteAt(ctx, f.profile, id, at); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.AddToWatchlistAt(ctx, f.profile, id, at); err != nil {
			t.Fatal(err)
		}
	}
	f.collection = f.addCollection(t, "")
	f.fetcher = NewFetcher(f.pool)
	f.fetcher.StoreProvider = provider
	return f
}

func (f *listRowsFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// addCollection creates a manual collection of the fixture's titles and
// returns the config of a row that shows it.
func (f *listRowsFixture) addCollection(t *testing.T, displayQuery string) string {
	t.Helper()
	collection, err := f.store.CreateCollection(t.Context(), userstore.CreateCollectionInput{
		CreatorProfileID: f.profile, Name: "Manual", CollectionType: "manual", DisplayQueryDefinition: displayQuery,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range listRowTitles {
		if err := f.store.AddCollectionItem(t.Context(), collection.ID, f.prefix+name, i); err != nil {
			t.Fatal(err)
		}
	}
	return string(mustJSON(t, SectionCollectionConfig{UserCollectionID: collection.ID}))
}

// expect loads a row of two and checks its cards and total. It returns how
// many full title records that read.
func (f *listRowsFixture) expect(t *testing.T, kind SectionType, config, want string, total int) int {
	t.Helper()
	f.records.records = 0
	access := catalog.AccessFilter{UserID: f.userID, ProfileID: f.profile, AllowedLibraryIDs: []int{f.library}}
	row, err := f.fetcher.FetchOne(t.Context(), ResolvedSection{SectionType: kind, ItemLimit: 2, Config: []byte(config)}, nil, nil, f.userID, f.profile, access)
	if err != nil {
		t.Fatalf("%s %s: %v", kind, config, err)
	}
	got := strings.ReplaceAll(strings.Join(contentIDs(row.Items), " "), f.prefix, "")
	if got != want || row.TotalCount != total {
		t.Errorf("%s %s: row = %q of %d, want %q of %d", kind, config, got, row.TotalCount, want, total)
	}
	return f.records.records
}

// A Watchlist, Favorites or manual collection row in list order reads only its
// own cards in full, however long the list. A title the viewer cannot open
// takes no card and is not in the total.
func TestListOrderRowsReadOnlyTheirCardsPostgres(t *testing.T) {
	f := newListRowsFixture(t)
	for _, tc := range []struct {
		kind         SectionType
		config       string
		want         string
		total, reads int
	}{
		{SectionWatchlist, `{}`, "d a", 4, 2},
		{SectionFavorites, `{}`, "d a", 4, 2},
		{SectionCollection, f.collection, "d a", 4, 2},
		{SectionFavorites, `{"filter_type":"movie"}`, "d c", 3, 2},
		{SectionFavorites, `{"sort":"added_at","order":"asc"}`, "b c", 4, 2},
		// A sort by the titles' own fields needs every title.
		{SectionFavorites, `{"sort":"title","order":"asc"}`, "a b", 4, 4},
	} {
		if reads := f.expect(t, tc.kind, tc.config, tc.want, tc.total); reads != tc.reads {
			t.Errorf("%s %s: read %d full records, want %d", tc.kind, tc.config, reads, tc.reads)
		}
	}
}

// Two rows can't be cut to their first listed titles however long the list: a
// collection that picks what it shows, and one of episodes, which aren't titles.
func TestListRowsThatNeedTheWholeListPostgres(t *testing.T) {
	f := newListRowsFixture(t)
	unwatched := f.addCollection(t, `{"match":"all","groups":[{"match":"all","rules":[{"field":"watched","op":"is","value":false}]}]}`)
	f.exec(t, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed) VALUES ($1, $2, $3, TRUE)`, f.userID, f.profile, f.prefix+"d")
	f.expect(t, SectionCollection, unwatched, "a c", 3)

	episode := f.prefix + "ep"
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, rating_imdb) VALUES ($1, $2, 1, 1, 'Episode', '', 0, 0)`, episode, f.prefix+"a")
	f.exec(t, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, episode, f.library)
	if _, err := f.store.AddFavoriteAt(t.Context(), f.profile, episode, listRowsAdded.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.expect(t, SectionFavorites, `{"media_scope":"episode"}`, "ep", 1)
}
