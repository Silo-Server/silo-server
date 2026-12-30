package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// Episode counts come from episode_catalog_entries while cursor pages list the
// general episode relation, so a smart collection's count must name exactly
// the episodes its pages show, under every rule and access limit the faster
// count supports.
func TestEpisodeCatalogCountsMatchCursorPagesPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	f := seedEpisodeCountLibrary(t, pool)
	library, disabled, id := f.library, f.disabled, f.id
	// Every other episode was just created, so only apple falls outside a
	// recent date-added window.
	if _, err := pool.Exec(ctx, `UPDATE episodes SET created_at = NOW() - INTERVAL '30 days' WHERE content_id = $1`, id("apple")); err != nil {
		t.Fatal(err)
	}

	viewer := AccessFilter{UserID: f.userID, ProfileID: f.profile, AllowedLibraryIDs: []int{library, disabled}}
	unwatched := []QueryRule{{Field: "watched", Op: "is", Value: false}}
	two := 2
	for _, tc := range []struct {
		name   string
		rules  []QueryRule
		limit  *int
		access func(AccessFilter) AccessFilter
		want   int
	}{
		{name: "unwatched", rules: unwatched, want: 6},
		{name: "watched", rules: []QueryRule{{Field: "watched", Op: "is", Value: true}}, want: 2},
		{name: "in progress", rules: []QueryRule{{Field: "in_progress", Op: "is", Value: true}}, want: 1},
		{name: "watched recently", rules: []QueryRule{{Field: "last_watched", Op: "in_last", Value: "30d"}}, want: 2},
		{name: "added recently", rules: []QueryRule{{Field: "added_at", Op: "in_last", Value: "14d"}}, want: 7},
		{name: "not added recently", rules: []QueryRule{{Field: "added_at", Op: "not_in_last", Value: "14d"}}, want: 1},
		{name: "genre", rules: []QueryRule{{Field: "genre", Op: "is", Value: "Comedy"}}, want: 5},
		{name: "item limit", limit: &two, want: 2},
		{name: "unwatched name prefix", rules: unwatched, access: func(a AccessFilter) AccessFilter { a.NamePrefix = "A"; return a }, want: 1},
		{name: "unwatched allowed items", rules: unwatched, access: func(a AccessFilter) AccessFilter {
			a.AllowedContentIDs = []string{id("apple"), id("eggplant"), id("fig")}
			return a
		}, want: 2},
		{name: "unwatched rating limit", rules: unwatched, access: func(a AccessFilter) AccessFilter {
			a.MaturityLimits = access.MaturityLimits{MaxContentRating: "TV-14"}
			return a
		}, want: 3},
		{name: "unwatched excluded tag", rules: unwatched, access: func(a AccessFilter) AccessFilter {
			a.MaturityLimits = access.MaturityLimits{ExcludedTags: []string{"gore"}}
			return a
		}, want: 3},
		{name: "unwatched disabled library", rules: unwatched, access: func(a AccessFilter) AccessFilter { a.DisabledLibraryIDs = []int{disabled}; return a }, want: 5},
		{name: "episodes excluded", rules: unwatched, access: func(a AccessFilter) AccessFilter { a.ExcludedMediaTypes = []string{"episode"}; return a }, want: 0},
		{name: "audio language", rules: []QueryRule{{Field: "audio_language", Op: "is", Value: "EN"}}, want: 1},
		{name: "padded audio language", rules: []QueryRule{{Field: "audio_language", Op: "is_not", Value: " en "}}, want: 8},
		{name: "spanned resolution", rules: []QueryRule{{Field: "resolution", Op: "is", Value: "720p"}}, want: 2},
		{name: "spanned resolution is not", rules: []QueryRule{{Field: "resolution", Op: "is_not", Value: "720p"}}, want: 6},
		{name: "ordinary resolution", rules: []QueryRule{{Field: "resolution", Op: "is", Value: "1080p"}}, want: 1},
		{name: "ordinary resolution is not", rules: []QueryRule{{Field: "resolution", Op: "is_not", Value: "1080p"}}, want: 7},
		{name: "spanned audio language", rules: []QueryRule{{Field: "audio_language", Op: "is", Value: "fr"}}, want: 2},
		{name: "spanned audio language is not", rules: []QueryRule{{Field: "audio_language", Op: "is_not", Value: "fr"}}, want: 6},
		{name: "spanned subtitle language", rules: []QueryRule{{Field: "subtitle_language", Op: "is", Value: "de"}}, want: 2},
		{name: "spanned subtitle language is not", rules: []QueryRule{{Field: "subtitle_language", Op: "is_not", Value: "de"}}, want: 6},
		{name: "spanned bitrate", rules: []QueryRule{{Field: "bitrate", Op: "gt", Value: 1500}}, want: 3},
		{name: "spanned hdr false", rules: []QueryRule{{Field: "hdr", Op: "is", Value: false}}, want: 2},
		{name: "spanned dolby vision false", rules: []QueryRule{{Field: "dolby_vision", Op: "is", Value: false}}, want: 2},
		{name: "type", rules: []QueryRule{{Field: "type", Op: "is", Value: "episode"}}, want: 8},
		{name: "mixed-case type", rules: []QueryRule{{Field: "type", Op: "is_not", Value: "Episode"}}, want: 8},
		// The renderer trims and ignores case: " APPLE " names alpha's apple.
		{name: "title", rules: []QueryRule{{Field: "title", Op: "is", Value: " APPLE "}}, want: 1},
		// A series' title is its content ID here. bravo's fig, grape and
		// apricot remain; charlie and the podcast never list.
		{name: "show title is not", rules: []QueryRule{{Field: "show_title", Op: "is_not", Value: id("alpha")}}, want: 3},
		// alpha's banana, date and eggplant: the user-state join and the
		// show-title join apply together.
		{name: "unwatched show title", rules: []QueryRule{
			{Field: "watched", Op: "is", Value: false},
			{Field: "show_title", Op: "is", Value: id("alpha")},
		}, want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := QueryDefinition{MediaScope: "episode", LibraryIDs: []int{library}, Limit: tc.limit, Match: "all"}
			if len(tc.rules) > 0 {
				def.Groups = []QueryGroup{{Match: "all", Rules: tc.rules}}
			}
			access := viewer
			if tc.access != nil {
				access = tc.access(access)
			}
			for _, sort := range []QuerySort{
				{Field: "added_at", Order: "desc"},
				{Field: "title", Order: "asc"},
				{Field: "release_date", Order: "desc"},
				{Field: "last_air_date", Order: "asc"},
			} {
				def.Sort = sort
				checkEpisodeCountPaths(t, &QueryExecutor{Pool: pool, Scope: "episode"}, def, access, tc.want)
			}
		})
	}
	t.Run("direct file keys", func(t *testing.T) { checkEpisodeFilePages(t, pool, f, viewer) })
	t.Run("file sort schema changes", func(t *testing.T) { checkEpisodeFileSchemaChanges(t, pool, f, viewer) })
	// Last, as it adds shows to the library the cases above count.
	t.Run("date-added page forms", func(t *testing.T) { checkDateAddedPageForms(t, pool, f, viewer) })
}

func checkEpisodeFileSchemaChanges(t *testing.T, pool *pgxpool.Pool, f episodeCountLibrary, viewer AccessFilter) {
	// Shadow the projection on one connection so the same prepared statements
	// see an old schema, an upgrade and a rollback without changing public.
	ctx := t.Context()
	cfg := pool.Config()
	cfg.MaxConns = 1
	reader, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	exec := func(sql string) {
		t.Helper()
		if _, err := reader.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TEMP VIEW episode_catalog_entries AS SELECT * FROM public.episode_catalog_entries")
	executor := &QueryExecutor{Pool: reader, Scope: "episode"}
	def := QueryDefinition{MediaScope: "episode", LibraryIDs: []int{f.library}}
	for _, change := range []string{
		"file_sort_override TO hidden",
		"hidden TO file_sort_override",
		"file_sort_override TO hidden",
	} {
		exec("ALTER VIEW pg_temp.episode_catalog_entries RENAME COLUMN " + change)
		for _, field := range []string{"bitrate", "resolution"} {
			def.Sort = QuerySort{Field: field, Order: "desc"}
			page, err := executor.PreviewCursorPage(ctx, def, viewer, 3, nil, true)
			if err != nil {
				t.Fatal(err)
			}
			if !page.TotalExact || page.Total != 8 {
				t.Fatalf("%s total = %d, exact = %t", field, page.Total, page.TotalExact)
			}
			if got := comparePagesWithGeneral(t, executor, def, viewer, 3); got != 8 {
				t.Fatalf("%s listed %d episodes, want 8", field, got)
			}
		}
	}
	// An unrelated projection error has the same SQLSTATE and must surface.
	exec("ALTER VIEW pg_temp.episode_catalog_entries RENAME COLUMN hidden TO file_sort_override")
	exec("ALTER VIEW pg_temp.episode_catalog_entries RENAME COLUMN sort_key TO hidden")
	if _, err := executor.PreviewCursorPage(ctx, def, viewer, 3, nil, false); err == nil {
		t.Fatal("missing sort_key was silently ignored")
	}
}

// A file spanning episodes 1–3 serves all three but ranks only the first.
// Changing a direct file under the span must refresh the cursor key even
// when the maxima over all serving files do not change.
func checkEpisodeFilePages(t *testing.T, pool *pgxpool.Pool, f episodeCountLibrary, viewer AccessFilter) {
	t.Helper()
	ctx := t.Context()
	id := f.id
	if _, err := pool.Exec(ctx, `UPDATE media_files SET bitrate=9000, resolution='UHD',
		multi_episode_start=1, multi_episode_end=3 WHERE episode_id=$1`, id("apple")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_files(episode_id,media_folder_id,file_path,bitrate,resolution,missing_since) VALUES
		($1,$4,$1||'-small',500,'720p',NULL),
		($1,$4,$1||'-direct',1000,'1080p',NULL),
		($1,$4,$1||'-missing',20000,'4320p',now()),
		($2,$4,$2||'-zero',0,'unknown',NULL),
		($3,$4,$3||'-tie',2000,'1080p',NULL),
		($3,$5,$3||'-other',30000,'4320p',NULL),
		($6,$4,$6||'-min',-2147483648,NULL,NULL),
		($7,$4,$7||'-max',2147483647,NULL,NULL)`,
		id("banana"), id("date"), id("apricot"), f.library, f.disabled, id("fig"), id("eggplant")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE episodes SET sort_title='Tie' WHERE content_id IN ($1,$2)`,
		id("banana"), id("apricot")); err != nil {
		t.Fatal(err)
	}
	// Only the direct maximum changes. The smallest file and the spanning
	// file still supply the serving minimum and maximum.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET bitrate=2000
		WHERE episode_id=$1 AND bitrate=1000`, id("banana")); err != nil {
		t.Fatal(err)
	}
	var direct, serving int
	if err := pool.QueryRow(ctx, `SELECT direct_bitrate, max_bitrate FROM episode_catalog_entries
		WHERE episode_id=$1 AND media_folder_id=$2`, id("banana"), f.library).Scan(&direct, &serving); err != nil {
		t.Fatal(err)
	}
	if direct != 2000 || serving != 9000 {
		t.Fatalf("banana direct and serving bitrates = %d, %d", direct, serving)
	}
	executor := &QueryExecutor{Pool: pool, Scope: "episode"}
	restricted := viewer
	restricted.MaturityLimits = access.MaturityLimits{MaxContentRating: "TV-14"}
	restricted.DisabledLibraryIDs = []int{f.disabled}
	for _, field := range []string{"bitrate", "resolution"} {
		for _, order := range []string{"desc", "asc"} {
			def := QueryDefinition{MediaScope: "episode", LibraryIDs: []int{f.library}, Sort: QuerySort{Field: field, Order: order}}
			if got := comparePagesWithGeneral(t, executor, def, viewer, 3); got != 8 {
				t.Fatalf("%s %s listed %d episodes, want 8", field, order, got)
			}
			def.Groups = []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "year", Op: "gte", Value: 0}}}}
			if got := comparePagesWithGeneral(t, executor, def, restricted, 2); got != 5 {
				t.Fatalf("restricted %s %s listed %d episodes, want 5", field, order, got)
			}
		}
	}
}

// seedDateAddedShows adds to f's library a show with NULL genres, also filed in
// the second library, and more shows than a shows-first page reads show by
// show. Each new show has one episode in f's library.
func seedDateAddedShows(t *testing.T, pool *pgxpool.Pool, f episodeCountLibrary, fillers int) {
	t.Helper()
	ctx := t.Context()
	id, delta, filler := f.id, f.id("delta"), f.id("filler-")
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'series',$1,'released',NULL)`, []any{delta}},
		{`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2),($1,$3)`, []any{delta, f.library, f.disabled}},
		{`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,1,'mango')`, []any{id("mango"), delta}},
		{`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at) VALUES($1,$2,'2026-01-01 00:00:00+00')`, []any{id("mango"), f.library}},
		{`INSERT INTO media_items(content_id,type,title,status,genres,content_rating,content_rating_age) SELECT $1::text || n, 'series', $1::text || n, 'released', ARRAY['Filler'], 'TV-PG', 10 FROM generate_series(1,$2::int) n`, []any{filler, fillers}},
		{`INSERT INTO media_item_libraries(content_id,media_folder_id) SELECT $1::text || n, $3::int FROM generate_series(1,$2::int) n`, []any{filler, fillers, f.library}},
		{`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) SELECT $1::text || n || '-e', $1::text || n, 1, 1, 'filler' FROM generate_series(1,$2::int) n`, []any{filler, fillers}},
		// One title and two timestamps, so pages break inside ties.
		{`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at) SELECT $1::text || n || '-e', $3::int, TIMESTAMPTZ '2026-01-01 00:00:00+00' + (n % 2) * INTERVAL '1 day' FROM generate_series(1,$2::int) n`, []any{filler, fillers, f.library}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
}

// checkDateAddedPageForms requires the date-added cursor pages, which take the
// shows-first or the single form, to give the rows and cursors of the general
// statement.
func checkDateAddedPageForms(t *testing.T, pool *pgxpool.Pool, f episodeCountLibrary, viewer AccessFilter) {
	t.Helper()
	id, fillers := f.id, episodeFewShows+1
	seedDateAddedShows(t, pool, f, fillers)
	// Eight episodes of alpha and bravo, delta's one and one per filler.
	all := 9 + fillers

	rule := func(field, op string, value any) QueryRule { return QueryRule{Field: field, Op: op, Value: value} }
	group := func(rules ...QueryRule) []QueryGroup { return []QueryGroup{{Match: "all", Rules: rules}} }
	hidden := func(a AccessFilter) AccessFilter { a.DisabledLibraryIDs = []int{f.disabled}; return a }
	rated := func(a AccessFilter) AccessFilter {
		a.MaturityLimits = access.MaturityLimits{MaxContentRating: "TV-14", ExcludedTags: []string{"gore"}}
		return a
	}
	executor := &QueryExecutor{Pool: pool, Scope: "episode"}
	for _, tc := range []struct {
		name   string
		match  string
		groups []QueryGroup
		access func(AccessFilter) AccessFilter
		want   int
	}{
		// Shows-first: more shows pass than episodeFewShows, or fewer.
		{name: "many shows", want: all},
		{name: "few shows", groups: group(rule("genre", "is", "Comedy")), want: 5},
		{name: "many shows, genre is not", groups: group(rule("genre", "is_not", "Comedy")), want: all - 5},
		{name: "few shows, genre is not", groups: group(rule("genre", "is_not", "Filler")), want: 9},
		{name: "many shows, disabled library", access: hidden, want: all - 2},
		{name: "few shows, disabled library", groups: group(rule("genre", "is", "Drama")), access: hidden, want: 2},
		{name: "many shows, maturity limits", access: rated, want: all - 4},
		{name: "few shows, maturity limits", groups: group(rule("genre", "is_not", "Filler")), access: rated, want: 5},
		{name: "every show field", groups: group(
			rule("studio", "is_not", "x"), rule("network", "is_not", "x"), rule("country", "is_not", "x"),
			rule("keyword", "is_not", "x"), rule("original_language", "is_not", "x"), rule("status", "is", "released"),
			rule("content_rating", "is_not", "TV-MA"), rule("show_title", "is_not", "x"),
		), want: all - 3},
		// Single: a test reads the episode.
		{name: "episode rule", groups: group(rule("title", "is_not", "apple")), want: all - 1},
		{name: "show or episode rules", match: "any", groups: []QueryGroup{
			{Match: "all", Rules: []QueryRule{rule("genre", "is", "Comedy")}},
			{Match: "all", Rules: []QueryRule{rule("title", "is", "fig")}},
		}, want: 6},
		{name: "allow-list, disabled library", access: func(a AccessFilter) AccessFilter {
			a = hidden(a)
			a.AllowedContentIDs = []string{id("apple"), id("apricot"), id("fig"), id("mango")}
			return a
		}, want: 2},
	} {
		for _, order := range []string{"desc", "asc"} {
			t.Run(tc.name+" "+order, func(t *testing.T) {
				def := QueryDefinition{
					MediaScope: "episode", LibraryIDs: []int{f.library}, Match: tc.match, Groups: tc.groups,
					Sort: QuerySort{Field: "added_at", Order: order},
				}
				access := viewer
				if tc.access != nil {
					access = tc.access(access)
				}
				if listed := comparePagesWithGeneral(t, executor, def, access, 7); listed != tc.want {
					t.Fatalf("date-added pages listed %d episodes, want %d", listed, tc.want)
				}
			})
		}
	}

	// More later episodes of a show that does not pass than a page walks: newest
	// first none of the fillers is within the walk, and oldest first the last
	// page meets only some of its rows there.
	later := id("later")
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'series',$1,'released',ARRAY['Later'])`, []any{later}},
		{`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, []any{later, f.library}},
		// No page reads what the row triggers keep, and they are slow.
		{`SET LOCAL session_replication_role = replica`, nil},
		{`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) SELECT $1::text || '-' || n, $1, 1, n, 'later' FROM generate_series(1,$2::int) n`, []any{later, episodeWalkRows + 10}},
		{`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at) SELECT content_id, $2::int, TIMESTAMPTZ '2026-02-01 00:00:00+00' + episode_number * INTERVAL '1 second' FROM episodes WHERE series_id = $1`, []any{later, f.library}},
		{`ANALYZE episodes, episode_libraries`, nil},
	} {
		if _, err := tx.Exec(t.Context(), stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, order := range []string{"desc", "asc"} {
		t.Run("many shows past the walk "+order, func(t *testing.T) {
			def := QueryDefinition{
				MediaScope: "episode", LibraryIDs: []int{f.library}, Match: "all", Groups: group(rule("genre", "is", "Filler")),
				Sort: QuerySort{Field: "added_at", Order: order},
			}
			if listed := comparePagesWithGeneral(t, executor, def, viewer, 7); listed != fillers {
				t.Fatalf("date-added pages listed %d episodes, want %d", listed, fillers)
			}
		})
	}
}

// comparePagesWithGeneral reads def's cursor pages to the end, requires each to
// hold the rows and next cursor of the general statement, which
// PreviewCursorIDs runs, and returns how many rows they listed.
func comparePagesWithGeneral(t *testing.T, executor *QueryExecutor, def QueryDefinition, access AccessFilter, limit int) int {
	t.Helper()
	ctx := t.Context()
	listed := 0
	var cursor *QueryCursor
	for {
		page, err := executor.PreviewCursorPage(ctx, def, access, limit, cursor, false)
		if err != nil {
			t.Fatal(err)
		}
		general, err := executor.PreviewCursorIDs(ctx, def, access, limit, cursor)
		if err != nil {
			t.Fatal(err)
		}
		if got := contentIDs(page.Items); !slices.Equal(got, general.IDs) || !reflect.DeepEqual(page.Next, general.Next) {
			t.Fatalf("%s page differs from the general query after %d rows: %v, want %v", def.Sort.Field, listed, got, general.IDs)
		}
		listed += len(page.Items)
		if !page.HasMore {
			return listed
		}
		cursor = page.Next
	}
}

// episodeCountLibrary is the library seedEpisodeCountLibrary builds.
type episodeCountLibrary struct {
	library, disabled, userID int
	profile                   string
	id                        func(title string) string
}

// seedEpisodeCountLibrary builds two series and a podcast in one library, one
// episode also in a second library, and a profile with watched, finished,
// half-watched, and hidden episodes.
func seedEpisodeCountLibrary(t *testing.T, pool *pgxpool.Pool) episodeCountLibrary {
	t.Helper()
	ctx := t.Context()
	prefix := fmt.Sprintf("episode-count-%d", time.Now().UnixNano())
	var library, disabled int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id`, prefix+"-disabled").Scan(&disabled); err != nil {
		t.Fatal(err)
	}
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	profile := "10000000-0000-4000-8000-000000000012"
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id=$1`, userID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{library, disabled})
	})
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles(id,user_id,name) VALUES($1,$2,'episode counts')`, profile, userID); err != nil {
		t.Fatal(err)
	}

	alpha, bravo, charlie, podcast := prefix+"-alpha", prefix+"-bravo", prefix+"-charlie", prefix+"-podcast"
	for _, parent := range []struct {
		id, kind, genre, rating string
		age, folder             int
	}{
		{alpha, "series", "Comedy", "TV-PG", 10, library},
		{bravo, "series", "Drama", "TV-MA", 17, library},
		// Filed only in the second library, which the viewer can open, so
		// its episode in the first library belongs to no page of it.
		{charlie, "series", "Drama", "TV-PG", 10, disabled},
		// Not a TV series: its episodes reach episode_catalog_entries but
		// never a catalog page.
		{podcast, "podcast", "Comedy", "TV-PG", 10, library},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,status,genres,content_rating,content_rating_age) VALUES($1,$2,$1,'released',ARRAY[$3],$4,$5)`, parent.id, parent.kind, parent.genre, parent.rating, parent.age); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, parent.id, parent.folder); err != nil {
			t.Fatal(err)
		}
	}
	// Only bravo carries the tag, so excluding it hides bravo's episodes.
	if _, err := pool.Exec(ctx, `UPDATE media_items SET custom_tags=ARRAY['gore'] WHERE content_id=$1`, bravo); err != nil {
		t.Fatal(err)
	}
	id := func(title string) string { return prefix + "-" + title }
	for i, episode := range []struct {
		series, title string
		alsoDisabled  bool
		// Air dates tie within and across series, and some are missing, so
		// the air-date sorts reach their tie-breakers and NULL ordering.
		airDate *string
	}{
		{alpha, "apple", false, new("2026-01-01")},
		{alpha, "banana", false, new("2026-01-01")},
		{alpha, "cherry", false, new("2026-02-01")},
		{alpha, "date", false, nil},
		{alpha, "eggplant", false, new("2026-02-01")},
		{bravo, "fig", false, new("2026-01-01")},
		{bravo, "grape", false, nil},
		{bravo, "apricot", true, new("2026-03-01")},
		{charlie, "kiwi", false, new("2026-01-01")},
		{podcast, "avocado", false, nil},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO episodes(content_id,series_id,season_number,episode_number,title,air_date) VALUES($1,$2,1,$3,$4,$5::date)`, id(episode.title), episode.series, i+1, episode.title, episode.airDate); err != nil {
			t.Fatal(err)
		}
		libraries := []int{library}
		if episode.alsoDisabled {
			libraries = append(libraries, disabled)
		}
		// Two timestamps alternate by row, so a date-added sort has ties:
		// page boundaries fall inside a tie, and one continuation crosses from
		// one timestamp to the other, which runs both the equality arm and the
		// strict arm of the cursor seek. Production writes ties too (the
		// item membership restore writes one NOW() per batch, scanner.go).
		firstSeen := "2026-01-01 00:00:00+00"
		if i%2 == 1 {
			firstSeen = "2026-01-02 00:00:00+00"
		}
		for _, folder := range libraries {
			if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at) VALUES($1,$2,$3::timestamptz)`, id(episode.title), folder, firstSeen); err != nil {
				t.Fatal(err)
			}
		}
	}
	// apple has an ordinary 1080p HDR/DV English file; fig's 720p French file
	// with a German sidecar subtitle spans fig (ep 6) and grape (ep 7).
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,hdr,bitrate,audio_tracks,video_tracks)
		VALUES($1,$2,$3,$4,'1080p',true,5000,'[{"language":"en"}]'::jsonb,'[{"dolby_vision":"Profile 8.1"}]'::jsonb)`,
		alpha, id("apple"), library, id("apple")+".mkv"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,hdr,bitrate,audio_tracks,external_subtitles,multi_episode_start,multi_episode_end)
		VALUES($1,$2,$3,$4,'720p',false,2000,'[{"language":"fr"}]'::jsonb,'[{"language":"de","path":"fig.srt"}]'::jsonb,6,7)`,
		bravo, id("fig"), library, id("fig")+".mkv"); err != nil {
		t.Fatal(err)
	}
	// apple is watched; cherry finished through progress; banana is half
	// watched; date was watched before the profile hid its history.
	for _, stmt := range []struct {
		sql  string
		item string
	}{
		{`INSERT INTO user_watch_history(id,user_id,profile_id,media_item_id,completed,watched_at) VALUES($1||'-h',$2,$3,$1,true,NOW() - INTERVAL '1 day')`, id("apple")},
		{`INSERT INTO user_watch_history(id,user_id,profile_id,media_item_id,completed,watched_at) VALUES($1||'-h',$2,$3,$1,true,NOW() - INTERVAL '2 days')`, id("date")},
		{`INSERT INTO user_history_hidden_items(user_id,profile_id,media_item_id,hidden_before) VALUES($2,$3,$1,NOW() - INTERVAL '1 day')`, id("date")},
		{`INSERT INTO user_watch_progress(user_id,profile_id,media_item_id,position_seconds,duration_seconds,completed) VALUES($2,$3,$1,0,1000,true)`, id("cherry")},
		{`INSERT INTO user_watch_progress(user_id,profile_id,media_item_id,position_seconds,duration_seconds,completed) VALUES($2,$3,$1,300,1000,false)`, id("banana")},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.item, userID, profile); err != nil {
			t.Fatal(err)
		}
	}
	return episodeCountLibrary{library: library, disabled: disabled, userID: userID, profile: profile, id: id}
}

// checkEpisodeCountPaths requires def's count and cursor total to equal the
// episodes its cursor pages list, and a jump to each of them to land on it.
func checkEpisodeCountPaths(t *testing.T, executor *QueryExecutor, def QueryDefinition, access AccessFilter, want int) {
	t.Helper()
	ctx := t.Context()
	if _, _, ok, err := executor.episodeCatalogCountQuery(def, access); err != nil || !ok {
		t.Fatalf("episode_catalog_entries count unavailable: ok=%v err=%v", ok, err)
	}
	count, err := executor.Count(ctx, def, access)
	if err != nil {
		t.Fatal(err)
	}

	var listed []string
	total := -1
	var cursor *QueryCursor
	for range 10 {
		page, err := executor.PreviewCursorPage(ctx, def, access, 3, cursor, cursor == nil)
		if err != nil {
			t.Fatal(err)
		}
		if cursor == nil {
			total = page.Total
		}
		for _, item := range page.Items {
			listed = append(listed, item.ContentID)
		}
		if !page.HasMore {
			break
		}
		cursor = page.Next
	}
	if count != want || len(listed) != want || total != want {
		t.Fatalf("sort %q: count = %d, cursor total = %d, cursor pages listed %d; want %d", def.Sort.Field, count, total, len(listed), want)
	}

	plan, err := executor.buildPreviewPagePlan(def, access, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	for index := 1; index < len(listed); index++ {
		if _, ok, err := executor.episodeCatalogSeek(ctx, def, access, plan, index-1); err != nil || !ok {
			t.Fatalf("sort %q: episode_catalog_entries seek to %d unavailable: ok=%v err=%v", def.Sort.Field, index, ok, err)
		}
		jump, err := executor.SeekCursor(ctx, def, access, index)
		if err != nil {
			t.Fatal(err)
		}
		page, err := executor.PreviewCursorPage(ctx, def, access, 1, jump, false)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, item := range page.Items {
			got = append(got, item.ContentID)
		}
		if len(got) != 1 || got[0] != listed[index] {
			t.Fatalf("sort %q: jump to %d listed %v, want %s", def.Sort.Field, index, got, listed[index])
		}
	}
}

type episodeFilePlan struct {
	Kind     string            `json:"Node Type"`
	Loops    float64           `json:"Actual Loops"`
	Rows     float64           `json:"Actual Rows"`
	Rejected float64           `json:"Rows Removed by Join Filter"`
	Children []episodeFilePlan `json:"Plans"`
}

// A materialized subplan can rescan its rows without rejecting any join pairs.
func (p episodeFilePlan) work() (comparisons, rescanned float64) {
	comparisons = p.Rejected * p.Loops
	if p.Kind == "Materialize" || p.Kind == "CTE Scan" {
		rescanned = p.Rows * max(0, p.Loops-1)
	}
	for _, child := range p.Children {
		joins, reads := child.work()
		comparisons += joins
		rescanned += reads
	}
	return comparisons, rescanned
}

// A page can skip a long prefix of titles rejected by a file rule.
// A nested-loop anti-join against all qualifying IDs compares every rejected
// title with the prefix again, even when the IDs were computed just once.
func TestEpisodeNegativeFileRulePagePostgres(t *testing.T) {
	ctx := t.Context()
	pool := newBatchEquivTestPool(t)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// Keep the real indexes. Start with one shared file per hundred episodes.
	if _, err := tx.Exec(ctx, `
		CREATE TEMP TABLE media_items (LIKE public.media_items INCLUDING ALL);
		CREATE TEMP TABLE media_item_libraries (LIKE public.media_item_libraries INCLUDING ALL);
		CREATE TEMP TABLE episodes (LIKE public.episodes INCLUDING ALL);
		CREATE TEMP TABLE episode_libraries (LIKE public.episode_libraries INCLUDING ALL);
		CREATE TEMP TABLE media_files (LIKE public.media_files INCLUDING ALL);
		CREATE TEMP TABLE episode_catalog_entries (LIKE public.episode_catalog_entries INCLUDING ALL);
		-- Keep the parent tables large enough for indexed access. With only
		-- 100 shows, deep pages rescan both parent tables for each result.
		INSERT INTO media_items(content_id,type,title,status)
			SELECT 'show-'||n,'series','Show '||n,'matched' FROM generate_series(0,1799) n;
		INSERT INTO media_item_libraries(content_id,media_folder_id) SELECT content_id,1 FROM media_items;
		INSERT INTO episodes(content_id,series_id,season_number,episode_number,title)
			SELECT lpad(n::text,5,'0'),'show-'||((n-1)/100),1,(n-1)%100+1,lpad(n::text,5,'0') FROM generate_series(1,10000) n;
		INSERT INTO episode_libraries(episode_id,media_folder_id) SELECT content_id,1 FROM episodes;
		INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,audio_tracks,multi_episode_start,multi_episode_end)
			SELECT series_id,content_id,1,'/'||content_id||'.mkv',CASE WHEN content_id <= '00400' THEN '720p' ELSE '1080p' END,
			       CASE WHEN content_id <= '09000' THEN '[{"language":"en"}]'::jsonb ELSE '[]'::jsonb END,
			       CASE WHEN episode_number=1 THEN 1 END, CASE WHEN episode_number=1 THEN 2 END
			FROM episodes WHERE episode_number<>2;
		-- Neither an unlinked file nor a match in another library excludes 401.
		INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution)
			VALUES ('show-4',NULL,1,'/unlinked.mkv','720p'),('show-4','00401',2,'/other.mkv','720p');
		INSERT INTO episode_catalog_entries(media_folder_id,episode_id,series_id,sort_key,title,added_at,episode_created_at,year)
			SELECT 1,content_id,series_id,content_id,title,now(),now(),2025 FROM episodes;
		ANALYZE episodes,episode_libraries,media_items,media_item_libraries,media_files,episode_catalog_entries;`); err != nil {
		t.Fatal(err)
	}
	executor := &QueryExecutor{Pool: pool, Scope: "episode"}
	access := AccessFilter{AllowedLibraryIDs: []int{1}}
	// Two ten-episode files per series leave 1,620 titles in the excluded
	// prefix that only the span check can reject.
	const longSpans = `
		DELETE FROM media_files mf USING episodes e
		WHERE mf.episode_id = e.content_id AND mf.media_folder_id = 1
		  AND e.episode_number BETWEEN 2 AND 20 AND e.episode_number <> 11;
		UPDATE media_files mf SET
			resolution = CASE WHEN e.content_id <= '09000' THEN '720p' ELSE '1080p' END,
			audio_tracks = CASE WHEN e.content_id > '01000' THEN '[{"language":"fr"}]'::jsonb ELSE '[]'::jsonb END,
			multi_episode_start = CASE WHEN e.episode_number IN (1, 11) THEN e.episode_number END,
			multi_episode_end = CASE WHEN e.episode_number IN (1, 11) THEN e.episode_number + 9 END
		FROM episodes e WHERE mf.episode_id = e.content_id AND mf.media_folder_id = 1;
		ANALYZE media_files;`
	negative := func(field, value string) QueryGroup {
		return QueryGroup{Match: "all", Rules: []QueryRule{{Field: field, Op: "is_not", Value: value}}}
	}
	frenchOrFuture := QueryGroup{Match: "any", Rules: []QueryRule{
		{Field: "audio_language", Op: "is", Value: "fr"},
		{Field: "year", Op: "gt", Value: 2026},
	}}
	for _, tc := range []struct {
		name, setup string
		group       QueryGroup
		excluded    int
		deep        bool
	}{
		{"resolution", "SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off", negative("resolution", "720p"), 400, false},
		{"audio_language", "SET LOCAL work_mem = '128kB'", negative("audio_language", "en"), 9000, false},
		{"long_spans", longSpans, negative("resolution", "720p"), 9000, true},
		{"match_any", longSpans + "SET LOCAL work_mem = '64kB'; SET LOCAL hash_mem_multiplier = 1", frenchOrFuture, 1000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read, err := tx.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = read.Rollback(context.Background()) }()
			if _, err := read.Exec(ctx, tc.setup); err != nil {
				t.Fatal(err)
			}
			def := QueryDefinition{
				MediaScope: "episode", LibraryIDs: []int{1}, Match: "all",
				Groups: []QueryGroup{tc.group},
				Sort:   QuerySort{Field: "title", Order: "asc"},
			}
			checkPage := func(label, query string, args []any, offset int) {
				t.Helper()
				var plans []struct{ Plan episodeFilePlan }
				if err := read.QueryRow(ctx, "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+query, args...).Scan(&plans); err != nil {
					t.Fatal(err)
				}
				// Even the shorter excluded prefix needs 400*399/2 comparisons
				// if the page searches from the start for each title.
				if joins, reads := plans[0].Plan.work(); joins > 20000 || reads > 20000 {
					t.Errorf("%s rejected %.0f join pairs and rescanned %.0f rows while skipping %d titles", label, joins, reads, tc.excluded)
					return
				}
				var ids []string
				if err := read.QueryRow(ctx, "SELECT ARRAY(SELECT id FROM ("+query+") page(id))", args...).Scan(&ids); err != nil {
					t.Fatal(err)
				}
				if want := min(61, 10000-tc.excluded-offset); len(ids) != want {
					t.Fatalf("%s returned %d IDs, want %d", label, len(ids), want)
				}
				for i, id := range ids {
					if want := fmt.Sprintf("%05d", tc.excluded+offset+i+1); id != want {
						t.Fatalf("%s row %d = %s, want %s", label, i, id, want)
					}
				}
			}
			q, ok, err := executor.episodeCatalogEntriesQuery(def, access)
			if err != nil || !ok {
				t.Fatalf("episode catalog query: ok=%v err=%v", ok, err)
			}
			query := fmt.Sprintf("SELECT ece.episode_id, ece.added_at %s%s %s %s LIMIT $%d",
				q.from, q.sortJoin, q.readWhere(61), q.orderBy, len(q.args)+1)
			checkPage("offset", query, append(q.args, 61), 0)
			if tc.deep {
				// Asking for 60 rows plus the next-page check at offset 960
				// crosses the threshold for unfenced parent checks.
				const offset = 960
				deep := fmt.Sprintf("SELECT ece.episode_id, ece.added_at %s%s %s %s LIMIT $%d OFFSET $%d",
					q.from, q.sortJoin, q.readWhere(offset+61), q.orderBy, len(q.args)+1, len(q.args)+2)
				checkPage("deep offset", deep, append(q.args, 61, offset), offset)
			}
			plan, _, _, err := executor.forCursorPage().prepareCursorPagePlan(ctx, def, access, 60, nil)
			if err != nil {
				t.Fatal(err)
			}
			cursorSQL, args, err := plan.cursorSQL(nil)
			if err != nil {
				t.Fatal(err)
			}
			checkPage("cursor", cursorSQL, args, 0)
		})
	}
}

// A nested loop is a valid plan for a small library. Even when PostgreSQL
// elects not to cache the inner side, it must not execute the direct and
// spanned file branches again for every candidate episode.
func checkEpisodeCursorFileScans(t *testing.T, executor *QueryExecutor, def QueryDefinition, access AccessFilter) {
	t.Helper()
	ctx := t.Context()
	plan, _, _, err := executor.forCursorPage().prepareCursorPagePlan(ctx, def, access, 20, nil)
	if err != nil {
		t.Fatal(err)
	}
	query, args, err := plan.cursorSQL(nil)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := executor.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_material = off; SET LOCAL enable_hashjoin = off; SET LOCAL enable_mergejoin = off`); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var check func(overlayPlanNode)
	check = func(node overlayPlanNode) {
		if node.NodeType == "Append" && node.Loops > 1 {
			t.Errorf("cursor read the file branches %.0f times for one page", node.Loops)
		}
		for _, child := range node.Children {
			check(child)
		}
	}
	check(decodeOverlayPlan(t, raw))
}

// Multi-episode files link to their first episode only, so every positive and
// negative file rule in QueryBuilder must see later spanned episodes too,
// across single-library, multi-library, unscoped, same-file, and match-any
// queries, while respecting library scope, missing files, ordinary episodes,
// and non-episode scopes.
func TestEpisodeMultiEpisodeFileRulesDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("multi-ep-rules-%d", time.Now().UnixNano())

	var libA, libB, libMovie int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id`, prefix+"-a").Scan(&libA); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id`, prefix+"-b").Scan(&libB); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, prefix+"-m").Scan(&libMovie); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		if _, err := pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%"); err != nil {
			t.Errorf("cleanup media_items: %v", err)
		}
		if _, err := pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{libA, libB, libMovie}); err != nil {
			t.Errorf("cleanup media_folders: %v", err)
		}
	})

	showID := prefix + "-show"
	movieID := prefix + "-movie"
	ep := func(n int) string { return fmt.Sprintf("%s-e%d", prefix, n) }

	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'series','Multi Ep Show','matched',ARRAY['Drama'])`, []any{showID}},
		{`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2),($1,$3)`, []any{showID, libA, libB}},
		{`INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'movie','Single 720p Film','matched',ARRAY['Drama'])`, []any{movieID}},
		{`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, []any{movieID, libMovie}},
		{`INSERT INTO media_files(content_id,media_folder_id,file_path,resolution,hdr,bitrate,audio_tracks) VALUES($1,$2,$3,'720p',false,2000,'[{"language":"fr"}]'::jsonb)`, []any{movieID, libMovie, "/" + movieID + ".mkv"}},
		// 8 episodes in libA; E2 is also present in libB with its own 1080p file.
		{`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title)
		  SELECT $1 || '-e' || n, $2, 1, n, 'Episode ' || n FROM generate_series(1,8) n`, []any{prefix, showID}},
		{`INSERT INTO episode_libraries(episode_id,media_folder_id)
		  SELECT $1 || '-e' || n, $2 FROM generate_series(1,8) n`, []any{prefix, libA}},
		{`INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2)`, []any{ep(2), libB}},
		// E1-E2: 720p non-HDR non-DV, 2000 kbps, fr audio, de sidecar sub (in libA).
		{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,hdr,bitrate,audio_tracks,external_subtitles,multi_episode_start,multi_episode_end)
		  VALUES($1,$2,$3,$4,'720p',false,2000,'[{"language":"fr"}]'::jsonb,'[{"language":"de","path":"s01e01-e02.srt"}]'::jsonb,1,2)`,
			[]any{showID, ep(1), libA, "/" + prefix + "/s01e01-e02.mkv"}},
		// E2 direct file in libB: 1080p HDR+DV, 6000 kbps, en audio, es embedded sub.
		{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,hdr,bitrate,audio_tracks,subtitle_tracks,video_tracks)
		  VALUES($1,$2,$3,$4,'1080p',true,6000,'[{"language":"en"}]'::jsonb,'[{"language":"es"}]'::jsonb,'[{"dolby_vision":"Profile 8.1"}]'::jsonb)`,
			[]any{showID, ep(2), libB, "/" + prefix + "/s01e02-libB.mkv"}},
		// E3-E4: 720p non-HDR non-DV, 2000 kbps, fr audio, de embedded sub (in libA only).
		{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,hdr,bitrate,audio_tracks,subtitle_tracks,multi_episode_start,multi_episode_end)
		  VALUES($1,$2,$3,$4,'720p',false,2000,'[{"language":"fr"}]'::jsonb,'[{"language":"de"}]'::jsonb,3,4)`,
			[]any{showID, ep(3), libA, "/" + prefix + "/s01e03-e04.mkv"}},
		// E5: ordinary 480p non-HDR non-DV, 800 kbps, en audio (in libA).
		{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,hdr,bitrate,audio_tracks)
		  VALUES($1,$2,$3,$4,'480p',false,800,'[{"language":"en"}]'::jsonb)`,
			[]any{showID, ep(5), libA, "/" + prefix + "/s01e05.mkv"}},
		// E6: ordinary 1080p HDR+DV, 5000 kbps, en audio (in libA).
		{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,hdr,bitrate,audio_tracks,video_tracks)
		  VALUES($1,$2,$3,$4,'1080p',true,5000,'[{"language":"en"}]'::jsonb,'[{"dolby_vision":"Profile 8.1"}]'::jsonb)`,
			[]any{showID, ep(6), libA, "/" + prefix + "/s01e06.mkv"}},
		// E7-E8: missing 720p multi-episode file in libA (must match neither positive nor exclude is_not).
		{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,hdr,bitrate,audio_tracks,multi_episode_start,multi_episode_end,missing_since)
		  VALUES($1,$2,$3,$4,'720p',false,2000,'[{"language":"fr"}]'::jsonb,7,8,NOW())`,
			[]any{showID, ep(7), libA, "/" + prefix + "/s01e07-e08-missing.mkv"}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	rule := func(field, op string, value any) QueryRule { return QueryRule{Field: field, Op: op, Value: value} }
	allGroup := func(rules ...QueryRule) []QueryGroup { return []QueryGroup{{Match: "all", Rules: rules}} }
	anyGroup := func(rules ...QueryRule) []QueryGroup { return []QueryGroup{{Match: "any", Rules: rules}} }
	epIDs := func(nums ...int) []string {
		out := make([]string, len(nums))
		for i, n := range nums {
			out[i] = ep(n)
		}
		return out
	}

	accessAll := AccessFilter{AllowedLibraryIDs: []int{libA, libB}}
	executor := &QueryExecutor{Pool: pool, Scope: "episode"}

	for _, tc := range []struct {
		name    string
		libs    []int
		match   string
		groups  []QueryGroup
		wantIDs []string
	}{
		// Single-library (libA): E1..E4 share 720p/fr/de/2000kbps/non-HDR/non-DV files;
		// E2's 1080p file in libB must not leak into libA.
		{name: "libA resolution is 720p", libs: []int{libA}, match: "all", groups: allGroup(rule("resolution", "is", "720p")), wantIDs: epIDs(1, 2, 3, 4)},
		{name: "libA resolution is_not 720p", libs: []int{libA}, match: "all", groups: allGroup(rule("resolution", "is_not", "720p")), wantIDs: epIDs(5, 6, 7, 8)},
		{name: "libA resolution is 1080p", libs: []int{libA}, match: "all", groups: allGroup(rule("resolution", "is", "1080p")), wantIDs: epIDs(6)},
		{name: "libA resolution is_not 1080p", libs: []int{libA}, match: "all", groups: allGroup(rule("resolution", "is_not", "1080p")), wantIDs: epIDs(1, 2, 3, 4, 5, 7, 8)},
		{name: "libA audio is fr", libs: []int{libA}, match: "all", groups: allGroup(rule("audio_language", "is", "fr")), wantIDs: epIDs(1, 2, 3, 4)},
		{name: "libA audio is_not fr", libs: []int{libA}, match: "all", groups: allGroup(rule("audio_language", "is_not", "fr")), wantIDs: epIDs(5, 6, 7, 8)},
		{name: "libA subtitle is de", libs: []int{libA}, match: "all", groups: allGroup(rule("subtitle_language", "is", "de")), wantIDs: epIDs(1, 2, 3, 4)},
		{name: "libA subtitle is_not de", libs: []int{libA}, match: "all", groups: allGroup(rule("subtitle_language", "is_not", "de")), wantIDs: epIDs(5, 6, 7, 8)},
		{name: "libA bitrate gt 1500", libs: []int{libA}, match: "all", groups: allGroup(rule("bitrate", "gt", 1500)), wantIDs: epIDs(1, 2, 3, 4, 6)},
		{name: "libA bitrate between", libs: []int{libA}, match: "all", groups: allGroup(rule("bitrate", "between", []any{1500, 3000})), wantIDs: epIDs(1, 2, 3, 4)},
		{name: "libA hdr true", libs: []int{libA}, match: "all", groups: allGroup(rule("hdr", "is", true)), wantIDs: epIDs(6)},
		{name: "libA hdr false", libs: []int{libA}, match: "all", groups: allGroup(rule("hdr", "is", false)), wantIDs: epIDs(1, 2, 3, 4, 5)},
		{name: "libA dolby_vision true", libs: []int{libA}, match: "all", groups: allGroup(rule("dolby_vision", "is", true)), wantIDs: epIDs(6)},
		{name: "libA dolby_vision false", libs: []int{libA}, match: "all", groups: allGroup(rule("dolby_vision", "is", false)), wantIDs: epIDs(1, 2, 3, 4, 5)},

		// Single-library (libB): libA's 720p multi-episode file must not match in libB.
		{name: "libB resolution is 720p", libs: []int{libB}, match: "all", groups: allGroup(rule("resolution", "is", "720p")), wantIDs: nil},
		{name: "libB resolution is_not 720p", libs: []int{libB}, match: "all", groups: allGroup(rule("resolution", "is_not", "720p")), wantIDs: epIDs(2)},
		{name: "libB resolution is 1080p", libs: []int{libB}, match: "all", groups: allGroup(rule("resolution", "is", "1080p")), wantIDs: epIDs(2)},

		// Unscoped across both libraries (general query for both Count and pages):
		// same-file conjunctions, OR groups, top-level OR, and negated rules in OR.
		{name: "unscoped resolution is 720p", match: "all", groups: allGroup(rule("resolution", "is", "720p")), wantIDs: epIDs(1, 2, 3, 4)},
		{name: "unscoped resolution is_not 720p", match: "all", groups: allGroup(rule("resolution", "is_not", "720p")), wantIDs: epIDs(5, 6, 7, 8)},
		{name: "unscoped resolution is 1080p", match: "all", groups: allGroup(rule("resolution", "is", "1080p")), wantIDs: epIDs(2, 6)},
		{name: "unscoped same-file mismatch", match: "all", groups: allGroup(rule("resolution", "is", "720p"), rule("audio_language", "is", "en")), wantIDs: nil},
		{name: "unscoped same-file match", match: "all", groups: allGroup(rule("resolution", "is", "720p"), rule("audio_language", "is", "fr")), wantIDs: epIDs(1, 2, 3, 4)},
		{name: "unscoped group OR", match: "all", groups: anyGroup(rule("audio_language", "is", "fr"), rule("resolution", "is", "1080p")), wantIDs: epIDs(1, 2, 3, 4, 6)},
		{name: "unscoped top-level OR", match: "any", groups: []QueryGroup{
			{Match: "all", Rules: []QueryRule{rule("resolution", "is", "720p")}},
			{Match: "all", Rules: []QueryRule{rule("resolution", "is", "480p")}},
		}, wantIDs: epIDs(1, 2, 3, 4, 5)},
		{name: "unscoped OR with negated file rule", match: "all", groups: anyGroup(rule("resolution", "is_not", "720p"), rule("audio_language", "is", "en")), wantIDs: epIDs(2, 5, 6, 7, 8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := QueryDefinition{
				MediaScope: "episode",
				LibraryIDs: tc.libs,
				Match:      tc.match,
				Groups:     tc.groups,
				Sort:       QuerySort{Field: "title", Order: "asc"},
			}
			count, err := executor.Count(ctx, def, accessAll)
			if err != nil {
				t.Fatalf("Count: %v", err)
			}
			page, err := executor.PreviewCursorPage(ctx, def, accessAll, 20, nil, true)
			if err != nil {
				t.Fatalf("PreviewCursorPage: %v", err)
			}
			got := contentIDs(page.Items)
			slices.Sort(got)
			want := slices.Clone(tc.wantIDs)
			slices.Sort(want)
			if count != len(want) || page.Total != len(want) || !slices.Equal(got, want) {
				t.Fatalf("count=%d page.Total=%d listed=%v; want %d (%v)", count, page.Total, got, len(want), want)
			}
		})
	}

	// Non-episode scopes (movie, series) stay unaffected.
	movieAccess := AccessFilter{AllowedLibraryIDs: []int{libMovie}}
	movieExec := &QueryExecutor{Pool: pool, Scope: "movie"}
	for _, tc := range []struct {
		op   string
		want []string
	}{
		{"is", []string{movieID}},
		{"is_not", nil},
	} {
		def := QueryDefinition{
			MediaScope: "movie",
			LibraryIDs: []int{libMovie},
			Match:      "all",
			Groups:     allGroup(rule("resolution", tc.op, "720p")),
		}
		page, err := movieExec.PreviewCursorPage(ctx, def, movieAccess, 20, nil, true)
		if err != nil {
			t.Fatalf("movie %s: %v", tc.op, err)
		}
		if got := contentIDs(page.Items); !slices.Equal(got, tc.want) {
			t.Fatalf("movie resolution %s = %v, want %v", tc.op, got, tc.want)
		}
	}
	seriesExec := &QueryExecutor{Pool: pool, Scope: "series"}
	for _, tc := range []struct {
		op   string
		want []string
	}{
		{"is", []string{showID}},
		{"is_not", nil},
	} {
		def := QueryDefinition{
			MediaScope: "series",
			LibraryIDs: []int{libA},
			Match:      "all",
			Groups:     allGroup(rule("resolution", tc.op, "720p")),
		}
		page, err := seriesExec.PreviewCursorPage(ctx, def, accessAll, 20, nil, true)
		if err != nil {
			t.Fatalf("series %s: %v", tc.op, err)
		}
		if got := contentIDs(page.Items); !slices.Equal(got, tc.want) {
			t.Fatalf("series resolution %s = %v, want %v", tc.op, got, tc.want)
		}
	}

	// SpannedEpisodeIDsSQL must match SpannedEpisodesSQL across normal,
	// alternate-order (file_season_number/file_episode_number), unlisted
	// scanner_fallback, and parked provider rows colliding with listed rows.
	t.Run("SpannedEpisodeIDsSQL matches SpannedEpisodesSQL", func(t *testing.T) {
		altShow := prefix + "-alt"
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'series','Alt Order Show','matched','{}'::text[])`, []any{altShow}},
			{`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, []any{altShow, libA}},
			// S02E01-E03 in file order: shown at S01E10 (first), S01E11 (listed covered),
			// parked provider row colliding with S02E02 (excluded), scanner_fallback unlisted S02E03 (included),
			// and S02E04 outside the range (excluded).
			{`INSERT INTO episodes(content_id,series_id,season_number,episode_number,file_season_number,file_episode_number,unlisted,metadata_source,title)
			  VALUES($1||'-f1',$1,1,10,2,1,false,'provider','First'),
			        ($1||'-f2',$1,1,11,2,2,false,'provider','Listed Second'),
			        ($1||'-parked',$1,9,99,2,2,true,'provider','Parked Collision'),
			        ($1||'-fallback',$1,2,3,2,3,true,'scanner_fallback','Fallback Third'),
			        ($1||'-f4',$1,2,4,2,4,false,'provider','Outside Range')`, []any{altShow}},
			{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,multi_episode_start,multi_episode_end)
			  VALUES($1,$1||'-f1',$2,'/'||$1||'/s02e01-e03.mkv','720p',1,3)`, []any{altShow, libA}},
		} {
			if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				t.Fatal(err)
			}
		}

		pred := "mf.media_folder_id = $1"
		readIDs := func(sql string) []string {
			rows, err := pool.Query(ctx, sql, libA)
			if err != nil {
				t.Fatalf("query %s: %v", sql, err)
			}
			defer rows.Close()
			var ids []string
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			slices.Sort(ids)
			return ids
		}
		got := readIDs("SELECT DISTINCT content_id FROM (" + SpannedEpisodeIDsSQL(pred) + ") s")
		want := readIDs("SELECT content_id FROM (" + SpannedEpisodesSQL(pred) + ") s")
		expected := []string{ep(2), ep(4), altShow + "-f2", altShow + "-fallback"}
		slices.Sort(expected)
		if !slices.Equal(got, want) || !slices.Equal(got, expected) {
			t.Fatalf("SpannedEpisodeIDsSQL = %v, SpannedEpisodesSQL = %v, want %v", got, want, expected)
		}

		// This anchor has a file but no library membership. Refreshing the
		// missing entry during BEFORE DELETE would update the row being deleted.
		if _, err := pool.Exec(ctx, `DELETE FROM episodes WHERE content_id = $1`, altShow+"-f1"); err != nil {
			t.Fatalf("delete anchor without membership: %v", err)
		}
	})

	// Alternate-order multi-episode parity: S02E01-E02 displayed as S01E10-E11
	// in absolute order must populate episode_catalog_entries via file numbering
	// so optimized single-library Count, PreviewPage, PreviewCursorPage, and
	// SeekCursor match QueryBuilder across positive and negative file rules,
	// while excluding unmapped (-1) and parked colliding episodes and staying
	// in sync when episode file numbering or unlisted state changes.
	t.Run("alternate order catalog entry parity", func(t *testing.T) {
		var altLib int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id`, prefix+"-alt-order").Scan(&altLib); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, altLib); err != nil {
				t.Errorf("cleanup altLib: %v", err)
			}
		})

		altOrderShow := prefix + "-abs"
		firstID := altOrderShow + "-first"
		nextID := altOrderShow + "-next"
		unmappedID := altOrderShow + "-unmapped"
		parkedID := altOrderShow + "-parked"
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'series','Absolute Order Show','matched',ARRAY['Drama'])`, []any{altOrderShow}},
			{`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, []any{altOrderShow, altLib}},
			{`INSERT INTO series_episode_orders(series_id,provider,file_order,layout) VALUES($1,'tvdb','tvdb','absolute')`, []any{altOrderShow}},
			// S02E01-E02 displayed as S01E10 and S01E11; unmapped sits at display S02E02
			// with file (-1,-1) so display numbering would have falsely spanned it;
			// parked is unlisted at file S02E02 colliding with listed nextID.
			{`INSERT INTO episodes(content_id,series_id,season_number,episode_number,file_season_number,file_episode_number,unlisted,metadata_source,title,air_date)
			  VALUES($1,$5,1,10,2,1,false,'provider','First','2026-01-01'),
			        ($2,$5,1,11,2,2,false,'provider','Next','2026-01-02'),
			        ($3,$5,2,2,-1,-1,false,'provider','Unmapped','2026-01-03'),
			        ($4,$5,9,99,2,2,true,'provider','A Parked','2026-01-04')`,
				[]any{firstID, nextID, unmappedID, parkedID, altOrderShow}},
			{`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at)
			  VALUES($1,$5,'2026-01-01 00:00:00+00'),
			        ($2,$5,'2026-01-02 00:00:00+00'),
			        ($3,$5,'2026-01-03 00:00:00+00'),
			        ($4,$5,'2026-01-04 00:00:00+00')`,
				[]any{firstID, nextID, unmappedID, parkedID, altLib}},
			{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,hdr,bitrate,audio_tracks,external_subtitles,multi_episode_start,multi_episode_end)
			  VALUES($1,$2,$3,$4,'720p',false,2000,'[{"language":"fr"}]'::jsonb,'[{"language":"de","path":"s02e01-e02.srt"}]'::jsonb,1,2)`,
				[]any{altOrderShow, firstID, altLib, "/" + altOrderShow + "/S02E01-E02.mkv"}},
		} {
			if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				t.Fatal(err)
			}
		}

		checkCodes := func(epID, want string) {
			t.Helper()
			var got string
			if err := pool.QueryRow(ctx, `SELECT resolution_codes::text FROM episode_catalog_entries WHERE episode_id = $1 AND media_folder_id = $2`, epID, altLib).Scan(&got); err != nil {
				t.Fatalf("entry %s: %v", epID, err)
			}
			if got != want {
				t.Fatalf("episode_catalog_entries(%s).resolution_codes = %s, want %s", epID, got, want)
			}
		}
		checkCodes(firstID, "{720p}")
		checkCodes(nextID, "{720p}")
		checkCodes(unmappedID, "{}")
		checkCodes(parkedID, "{}")

		altAccess := AccessFilter{AllowedLibraryIDs: []int{altLib}}
		altExec := &QueryExecutor{Pool: pool, Scope: "episode"}
		for _, tc := range []struct {
			name    string
			rule    QueryRule
			wantIDs []string
		}{
			{"resolution is 720p", rule("resolution", "is", "720p"), []string{firstID, nextID}},
			{"resolution is_not 720p", rule("resolution", "is_not", "720p"), []string{unmappedID, parkedID}},
			{"audio is fr", rule("audio_language", "is", "fr"), []string{firstID, nextID}},
			{"audio is_not fr", rule("audio_language", "is_not", "fr"), []string{unmappedID, parkedID}},
			{"subtitle is de", rule("subtitle_language", "is", "de"), []string{firstID, nextID}},
			{"subtitle is_not de", rule("subtitle_language", "is_not", "de"), []string{unmappedID, parkedID}},
			{"bitrate gt 1500", rule("bitrate", "gt", 1500), []string{firstID, nextID}},
			{"hdr false", rule("hdr", "is", false), []string{firstID, nextID}},
			{"dolby_vision false", rule("dolby_vision", "is", false), []string{firstID, nextID}},
		} {
			for _, sort := range []QuerySort{
				{Field: "title", Order: "asc"},
				{Field: "added_at", Order: "desc"},
				{Field: "release_date", Order: "desc"},
			} {
				def := QueryDefinition{
					MediaScope: "episode",
					LibraryIDs: []int{altLib},
					Match:      "all",
					Groups:     allGroup(tc.rule),
					Sort:       sort,
				}
				// Verify Count, PreviewCursorPage (total & items), and SeekCursor
				// all use episode_catalog_entries and agree.
				checkEpisodeCountPaths(t, altExec, def, altAccess, len(tc.wantIDs))
				// Verify offset PreviewPage (episode_catalog_entries) returns the exact same IDs.
				items, total, _, err := altExec.PreviewPage(ctx, def, altAccess, 20, 0, true)
				if err != nil {
					t.Fatalf("%s (%s) PreviewPage: %v", tc.name, sort.Field, err)
				}
				got := contentIDs(items)
				slices.Sort(got)
				want := slices.Clone(tc.wantIDs)
				slices.Sort(want)
				if total != len(want) || !slices.Equal(got, want) {
					t.Fatalf("%s (%s) PreviewPage total=%d items=%v; want %d (%v)", tc.name, sort.Field, total, got, len(want), want)
				}
			}
		}

		// A file writer can commit and have its marker consumed while the
		// listed rival's unlisting is still invisible. The parked episode then
		// inherits the file and wins the title tie on the very first page.
		for _, tc := range []struct {
			name      string
			contentID string
			missing   bool
		}{
			{"restore missing span", altOrderShow, true},
			{"restore span with mismatched content ID", showID, true},
			{"edit present span with mismatched content ID", showID, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = CASE WHEN $3 THEN NOW() END,
					content_id = $2, bitrate = 1000 WHERE episode_id = $1`, firstID, tc.contentID, tc.missing); err != nil {
					t.Fatal(err)
				}
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(context.Background()) }()
				if _, err := tx.Exec(ctx, `UPDATE episodes SET unlisted = true WHERE content_id = $1`, nextID); err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = NULL, bitrate = 2000 WHERE episode_id = $1`, firstID); err != nil {
					t.Fatal(err)
				}
				if err := altExec.reconcileEpisodeCatalogSpans(ctx, altLib); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}

				def := QueryDefinition{MediaScope: "episode", LibraryIDs: []int{altLib}, Sort: QuerySort{Field: "bitrate", Order: "desc"}}
				items, _, _, err := altExec.PreviewPage(ctx, def, altAccess, 1, 0, false)
				if err != nil {
					t.Fatal(err)
				}
				var cached, live string
				if err := pool.QueryRow(ctx, `SELECT COALESCE(max_bitrate::text, 'NULL'),
					COALESCE((SELECT MAX(bitrate)::text FROM episode_serving_files($1, $2)), 'NULL')
					FROM episode_catalog_entries WHERE episode_id = $1 AND media_folder_id = $2`, parkedID, altLib).Scan(&cached, &live); err != nil {
					t.Fatal(err)
				}
				if got := contentIDs(items); !slices.Equal(got, []string{parkedID}) || live != "2000" || cached != live {
					t.Errorf("first by bitrate = %v, cached = %v, live = %v, want %s at 2000", got, cached, live, parkedID)
				}
				if _, err := pool.Exec(ctx, `UPDATE episodes SET unlisted = false WHERE content_id = $1`, nextID); err != nil {
					t.Fatal(err)
				}
			})
		}
		if _, err := pool.Exec(ctx, `UPDATE media_files SET content_id = $2 WHERE episode_id = $1`, firstID, altOrderShow); err != nil {
			t.Fatal(err)
		}

		// A sorted preview must not wait for a series edit to release the
		// parked entry, or for another reader to finish clearing its marker.
		for _, field := range []string{"bitrate", "resolution"} {
			for _, lock := range []string{"entry", "marker"} {
				t.Run(field+" with locked "+lock, func(t *testing.T) {
					if _, err := pool.Exec(ctx, `UPDATE episodes SET unlisted = false WHERE content_id = $1`, nextID); err != nil {
						t.Fatal(err)
					}
					if err := altExec.reconcileEpisodeCatalogSpans(ctx, altLib); err != nil {
						t.Fatal(err)
					}
					checkCodes(parkedID, "{}")
					if _, err := pool.Exec(ctx, `UPDATE episodes SET unlisted = true WHERE content_id = $1`, nextID); err != nil {
						t.Fatal(err)
					}
					writer, err := pool.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = writer.Rollback(context.Background()) }()
					if lock == "entry" {
						_, err = writer.Exec(ctx, `UPDATE media_items SET year = 2001 WHERE content_id = $1`, altOrderShow)
					} else {
						_, err = writer.Exec(ctx, `SELECT 1 FROM episode_catalog_span_reconcile WHERE media_folder_id = $1 FOR UPDATE`, altLib)
					}
					if err != nil {
						t.Fatal(err)
					}
					preview := func(wantPending bool) {
						t.Helper()
						readCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
						defer cancel()
						def := QueryDefinition{MediaScope: "episode", LibraryIDs: []int{altLib}, Sort: QuerySort{Field: field, Order: "desc"}}
						items, total, more, err := altExec.PreviewPage(readCtx, def, altAccess, 1, 0, true)
						if err != nil || total != 4 || !more || !slices.Equal(contentIDs(items), []string{parkedID}) {
							t.Fatalf("first page = %v, total %d, more %t, err %v, want parked episode first of four", contentIDs(items), total, more, err)
						}
						var pending bool
						if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM episode_catalog_span_reconcile
							WHERE media_folder_id = $1)`, altLib).Scan(&pending); err != nil || pending != wantPending {
							t.Fatalf("pending = %t, want %t, err %v", pending, wantPending, err)
						}
					}
					preview(true)
					if err := writer.Rollback(ctx); err != nil {
						t.Fatal(err)
					}
					preview(false)
					checkCodes(parkedID, "{720p}")
				})
			}
		}

		// Trigger check: parking nextID (unlisted=true) removes the listed rival
		// at S02E02, so parkedID now inherits S02E01-E02 (enqueued asynchronously
		// so unlisted-only toggles never lock episode_catalog_entries before
		// parent media_items); moving nextID to file (-1,-1) drops nextID's
		// spanned coverage; restoring nextID drops parkedID's.
		if _, err := pool.Exec(ctx, `UPDATE episodes SET unlisted = true WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		if items, total, _, err := altExec.PreviewPage(ctx, QueryDefinition{
			MediaScope: "episode",
			LibraryIDs: []int{altLib},
			Match:      "all",
			Groups:     allGroup(rule("resolution", "is", "720p")),
			Sort:       QuerySort{Field: "resolution", Order: "desc"},
		}, altAccess, 10, 0, true); err != nil {
			t.Fatalf("preview after parking nextID: %v", err)
		} else if total != 3 || !slices.Contains(contentIDs(items), parkedID) {
			t.Fatalf("after parking nextID, 720p preview = total %d items %v; want parkedID %s included", total, contentIDs(items), parkedID)
		}
		checkCodes(parkedID, "{720p}")
		if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = -1, file_episode_number = -1 WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		checkCodes(nextID, "{}")
		if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = 2, file_episode_number = 2, unlisted = false WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		checkCodes(nextID, "{720p}")
		checkCodes(parkedID, "{}")

		// Transactional parity: overlapping shared-file restoration and episode
		// renumbering (in both commit orders) plus deleting the anchor episode
		// must leave Count, PreviewPage, and PreviewCursorPage aligned without
		// blocking the concurrent transaction.
		title720p := QueryDefinition{
			MediaScope: "episode",
			LibraryIDs: []int{altLib},
			Match:      "all",
			Groups:     allGroup(rule("resolution", "is", "720p")),
			Sort:       QuerySort{Field: "title", Order: "asc"},
		}
		check720pCount := func(step string, want int) {
			t.Helper()
			def := title720p
			count, err := altExec.Count(ctx, def, altAccess)
			if err != nil {
				t.Fatalf("%s Count: %v", step, err)
			}
			page, err := altExec.PreviewCursorPage(ctx, def, altAccess, 20, nil, true)
			if err != nil {
				t.Fatalf("%s PreviewCursorPage: %v", step, err)
			}
			items, total, _, err := altExec.PreviewPage(ctx, def, altAccess, 20, 0, true)
			if err != nil {
				t.Fatalf("%s PreviewPage: %v", step, err)
			}
			if count != want || page.Total != want || len(page.Items) != want || total != want || len(items) != want {
				t.Fatalf("%s: count=%d cursor=%d %v preview=%d %v; want %d", step, count, page.Total, contentIDs(page.Items), total, contentIDs(items), want)
			}
		}

		// Give nextID its own 1080p file so deleting the anchor leaves nextID
		// with a catalog entry that must drop 720p.
		if _, err := pool.Exec(ctx, `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,bitrate) VALUES($1,$2,$3,$4,'1080p',5000)`,
			altOrderShow, nextID, altLib, "/"+altOrderShow+"/other.mkv"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = NOW() WHERE episode_id = $1`, firstID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = 3 WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		check720pCount("outside range", 0)

		// Both transactions touch the parked sibling's entry at (2, 2).
		// Hold the restore open until the renumber is actually blocked by it.
		txP1, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = txP1.Rollback(context.Background()) }()
		if _, err := txP1.Exec(ctx, `UPDATE media_files SET missing_since = NULL WHERE episode_id = $1`, firstID); err != nil {
			t.Fatal(err)
		}
		txP2, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		p2PID := txP2.Conn().PgConn().PID()
		p2Done := make(chan error, 1)
		go func() {
			defer func() { _ = txP2.Rollback(context.Background()) }()
			if _, err := txP2.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
				p2Done <- err
				return
			}
			if _, err := txP2.Exec(ctx, `UPDATE episodes SET file_season_number = 2 WHERE content_id = $1`, nextID); err != nil {
				p2Done <- err
				return
			}
			p2Done <- txP2.Commit(ctx)
		}()
		if got := waitForLockWaiter(t, txP1, txP1.Conn().PgConn().PID()); got != p2PID {
			t.Fatalf("restore blocked session %d, want renumber session %d", got, p2PID)
		}
		if err := txP1.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-p2Done; err != nil {
			t.Fatalf("concurrent update with parked sibling: %v", err)
		}
		check720pCount("concurrent with parked sibling", 2)

		// Remove parkedID so firstID and nextID touch disjoint catalog entries
		// while open, exercising overlapping commits in both orders without
		// blocking the concurrent transaction.
		if _, err := pool.Exec(ctx, `DELETE FROM episodes WHERE content_id = $1`, parkedID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = NOW() WHERE episode_id = $1`, firstID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = 3 WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		check720pCount("outside range disjoint", 0)

		// Order 1: Tx1 restores shared file (open), Tx2 renumbers nextID into
		// range and commits under a 5s timeout, then Tx1 commits.
		tx1, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx1.Rollback(context.Background()) }()
		if _, err := tx1.Exec(ctx, `UPDATE media_files SET missing_since = NULL WHERE episode_id = $1`, firstID); err != nil {
			t.Fatal(err)
		}
		tx2, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx2.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
			_ = tx2.Rollback(context.Background())
			t.Fatal(err)
		}
		if _, err := tx2.Exec(ctx, `UPDATE episodes SET file_season_number = 2 WHERE content_id = $1`, nextID); err != nil {
			_ = tx2.Rollback(context.Background())
			t.Fatal(err)
		}
		if err := tx2.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := tx1.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		check720pCount("concurrent file restore then renumber", 2)

		// Order 2 (symmetric): Tx3 renumbers nextID into range (open), Tx4
		// restores shared file and commits under a 5s timeout, then Tx3 commits.
		if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = NOW() WHERE episode_id = $1`, firstID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = 3 WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		check720pCount("outside range symmetric", 0)
		tx3, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx3.Rollback(context.Background()) }()
		if _, err := tx3.Exec(ctx, `UPDATE episodes SET file_season_number = 2 WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		tx4, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx4.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
			_ = tx4.Rollback(context.Background())
			t.Fatal(err)
		}
		if _, err := tx4.Exec(ctx, `UPDATE media_files SET missing_since = NULL WHERE episode_id = $1`, firstID); err != nil {
			_ = tx4.Rollback(context.Background())
			t.Fatal(err)
		}
		if err := tx4.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := tx3.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		check720pCount("concurrent renumber then file restore", 2)

		// Concurrent renumber into span while another transaction shrinks the
		// series's only multi-episode file (leaving no multi-episode files in
		// the series at commit time): counts, offset pages, and cursor pages
		// must all agree at 1.
		if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = 3 WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		check720pCount("outside range before concurrent shrink", 1)
		tx5, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx5.Rollback(context.Background()) }()
		if _, err := tx5.Exec(ctx, `UPDATE episodes SET file_season_number = 2 WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		tx6, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx6.Exec(ctx, `SET LOCAL statement_timeout = '5s'`); err != nil {
			_ = tx6.Rollback(context.Background())
			t.Fatal(err)
		}
		if _, err := tx6.Exec(ctx, `UPDATE media_files SET multi_episode_end = 1 WHERE episode_id = $1`, firstID); err != nil {
			_ = tx6.Rollback(context.Background())
			t.Fatal(err)
		}
		if err := tx6.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := tx5.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		check720pCount("concurrent renumber while span shrunk", 1)

		// Deterministic overlapping COMMIT regression: use a test-only deferred
		// constraint trigger on the 750th filler episode waiting on TxB's
		// transaction advisory lock so TxA is guaranteed to stay mid-COMMIT
		// while TxB sees missing_since IS NOT NULL, renumbers nextID into the
		// span, and commits. Verify both file-rule counts/pages and live
		// resolution/bitrate descending preview sorts (including limit 1 offset 1).
		fillerShow := prefix + "-commit-filler"
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'series','Commit Filler','matched','{}'::text[])`, fillerShow); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, fillerShow, altLib); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE media_files SET multi_episode_end = 2 WHERE episode_id = $1`, firstID); err != nil {
			t.Fatal(err)
		}

		// Install a test-scoped deferred gate trigger on filler episode #750
		// that blocks COMMIT on a per-test advisory xact lock held by TxB.
		lockKey := int64(727400000) + int64(altLib)
		trigSuffix := fmt.Sprintf("%d_%d", altLib, time.Now().UnixNano()%1000000000)
		gateFunc := "test_7274_commit_gate_" + trigSuffix
		gateTrig := "trg_test_7274_commit_gate_" + trigSuffix
		t.Cleanup(func() {
			bg := context.Background()
			_, _ = pool.Exec(bg, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON public.episodes`, gateTrig))
			_, _ = pool.Exec(bg, fmt.Sprintf(`DROP FUNCTION IF EXISTS public.%s()`, gateFunc))
		})
		if _, err := pool.Exec(ctx, fmt.Sprintf(`
			CREATE FUNCTION public.%s() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				PERFORM pg_advisory_xact_lock(%d);
				RETURN NULL;
			END;
			$$`, gateFunc, lockKey)); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf(`
			CREATE CONSTRAINT TRIGGER %s
			AFTER INSERT ON public.episodes
			DEFERRABLE INITIALLY DEFERRED
			FOR EACH ROW
			WHEN (NEW.series_id = '%s' AND NEW.episode_number = 750)
			EXECUTE FUNCTION public.%s()`, gateTrig, fillerShow, gateFunc)); err != nil {
			t.Fatal(err)
		}

		runForcedCommitOverlap := func(t *testing.T, round int, restoreEp, renumberEp string) {
			t.Helper()
			txB, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = txB.Rollback(context.Background()) }()
			var pidB int
			if err := txB.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pidB); err != nil {
				t.Fatal(err)
			}
			if _, err := txB.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey); err != nil {
				t.Fatal(err)
			}

			txA, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var pidA int
			if err := txA.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pidA); err != nil {
				_ = txA.Rollback(context.Background())
				t.Fatal(err)
			}
			if _, err := txA.Exec(ctx, `UPDATE media_files SET missing_since = NULL WHERE episode_id = $1`, restoreEp); err != nil {
				_ = txA.Rollback(context.Background())
				t.Fatal(err)
			}
			if _, err := txA.Exec(ctx, `
				INSERT INTO episodes(content_id,series_id,season_number,episode_number,title)
				SELECT $1 || '-' || ($2::integer)::text || '-' || n, $3, $2::integer + 1, n, 'Filler ' || n
				FROM generate_series(1, 750) n`, fillerShow, round, fillerShow); err != nil {
				_ = txA.Rollback(context.Background())
				t.Fatal(err)
			}

			commitDone := make(chan error, 1)
			go func() {
				commitDone <- txA.Commit(ctx)
			}()

			// Deterministically wait until TxA is executing COMMIT and blocked
			// on TxB's advisory lock.
			deadline := time.Now().Add(5 * time.Second)
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				var waiting bool
				if err := pool.QueryRow(ctx, `
					SELECT EXISTS (
						SELECT 1
						FROM pg_stat_activity
						WHERE pid = $1
						  AND state = 'active'
						  AND query ILIKE 'commit%'
						  AND $2 = ANY(pg_blocking_pids(pid))
					)`, pidA, pidB).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("round %d: timed out waiting for TxA COMMIT to block on TxB", round)
				}
				select {
				case err := <-commitDone:
					t.Fatalf("round %d: TxA committed before blocking on TxB (err=%v)", round, err)
				case <-ctx.Done():
					t.Fatalf("round %d: context cancelled while waiting for TxA COMMIT: %v", round, ctx.Err())
				case <-ticker.C:
				}
			}

			// Verify TxB still sees the restored file as missing while TxA is in COMMIT.
			var stillMissing bool
			if err := txB.QueryRow(ctx, `SELECT missing_since IS NOT NULL FROM media_files WHERE episode_id = $1`, restoreEp).Scan(&stillMissing); err != nil {
				t.Fatal(err)
			}
			if !stillMissing {
				t.Fatalf("round %d: expected TxB to see missing_since IS NOT NULL while TxA is in COMMIT", round)
			}
			if _, err := txB.Exec(ctx, `UPDATE episodes SET file_season_number = 2 WHERE content_id = $1`, renumberEp); err != nil {
				t.Fatalf("round %d TxB renumber: %v", round, err)
			}
			// Verify TxA remained mid-COMMIT throughout TxB's update.
			var stillWaiting bool
			if err := pool.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM pg_stat_activity
					WHERE pid = $1
					  AND state = 'active'
					  AND query ILIKE 'commit%'
					  AND $2 = ANY(pg_blocking_pids(pid))
				)`, pidA, pidB).Scan(&stillWaiting); err != nil {
				t.Fatal(err)
			}
			if !stillWaiting {
				t.Fatalf("round %d: TxA left COMMIT before TxB finished its update", round)
			}
			if err := txB.Commit(ctx); err != nil {
				t.Fatalf("round %d TxB commit: %v", round, err)
			}
			if err := <-commitDone; err != nil {
				t.Fatalf("round %d TxA commit: %v", round, err)
			}
		}

		for round := range 3 {
			if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = NOW() WHERE episode_id = $1`, firstID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = 3 WHERE content_id = $1`, nextID); err != nil {
				t.Fatal(err)
			}
			check720pCount(fmt.Sprintf("overlap round %d reset", round), 0)
			runForcedCommitOverlap(t, round, firstID, nextID)
			if round == 0 {
				checkEpisodeCursorFileScans(t, altExec, title720p, altAccess)
			}
			check720pCount(fmt.Sprintf("overlap round %d committed", round), 2)
		}

		// Forced-overlap sorted preview regression: display S02E01-E02 with
		// shared 2160p/9000 file on First, direct 720p/2000 on Next, and
		// competing Middle at 1080p/5000. When TxB renumbers Next file_season
		// 3 -> 2 while TxA is mid-COMMIT restoring the shared 2160p/9000 file,
		// descending resolution and bitrate previews (with and without a
		// bitrate predicate, full page and limit 1 offset 1) must rank
		// First, Next, Middle instead of sorting by stale cached 720p/2000.
		var sortLib int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id`, prefix+"-sort-overlap").Scan(&sortLib); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, sortLib); err != nil {
				t.Errorf("cleanup sortLib: %v", err)
			}
		})
		sortShow := prefix + "-sort-show"
		sFirst := sortShow + "-first"
		sNext := sortShow + "-next"
		sMiddle := sortShow + "-middle"
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'series','Sort Overlap Show','matched',ARRAY['Drama'])`, []any{sortShow}},
			{`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, []any{sortShow, sortLib}},
			{`INSERT INTO episodes(content_id,series_id,season_number,episode_number,file_season_number,file_episode_number,title)
			  VALUES($1,$4,2,1,2,1,'First'),
			        ($2,$4,2,2,3,2,'Next'),
			        ($3,$4,2,3,2,3,'Middle')`, []any{sFirst, sNext, sMiddle, sortShow}},
			{`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at)
			  VALUES($1,$4,'2026-01-01 00:00:00+00'),
			        ($2,$4,'2026-01-02 00:00:00+00'),
			        ($3,$4,'2026-01-03 00:00:00+00')`, []any{sFirst, sNext, sMiddle, sortLib}},
			{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,bitrate,multi_episode_start,multi_episode_end,missing_since)
			  VALUES($1,$2,$3,$4,'2160p',9000,1,2,NOW())`, []any{sortShow, sFirst, sortLib, "/" + sortShow + "/S02E01-E02.mkv"}},
			{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,bitrate)
			  VALUES($1,$2,$3,$4,'720p',2000)`, []any{sortShow, sNext, sortLib, "/" + sortShow + "/next-720p.mkv"}},
			{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,bitrate)
			  VALUES($1,$2,$3,$4,'1080p',5000)`, []any{sortShow, sMiddle, sortLib, "/" + sortShow + "/middle-1080p.mkv"}},
		} {
			if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				t.Fatal(err)
			}
		}
		sortAccess := AccessFilter{AllowedLibraryIDs: []int{sortLib}}
		for round := range 3 {
			if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = NOW() WHERE episode_id = $1`, sFirst); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = 3 WHERE content_id = $1`, sNext); err != nil {
				t.Fatal(err)
			}
			runForcedCommitOverlap(t, 10+round, sFirst, sNext)

			for _, sortField := range []string{"resolution", "bitrate"} {
				for _, withPred := range []bool{false, true} {
					def := QueryDefinition{
						MediaScope: "episode",
						LibraryIDs: []int{sortLib},
						Match:      "all",
						Sort:       QuerySort{Field: sortField, Order: "desc"},
					}
					if withPred {
						def.Groups = allGroup(rule("bitrate", "gt", 1000))
					}
					// Exercise limit 1 offset 1 FIRST on round 1 so reconciliation
					// is verified on offset-only pages as well as full pages.
					if round == 1 {
						offItems, offTotal, offHasMore, err := altExec.PreviewPage(ctx, def, sortAccess, 1, 1, true)
						if err != nil {
							t.Fatalf("sort overlap round %d %s (pred=%v) limit 1 offset 1 first: %v", round, sortField, withPred, err)
						}
						if offTotal != 3 || !offHasMore || !slices.Equal(contentIDs(offItems), []string{sNext}) {
							t.Fatalf("sort overlap round %d %s (pred=%v) offset 1 first = total %d hasMore=%v %v, want 3 true [%s]", round, sortField, withPred, offTotal, offHasMore, contentIDs(offItems), sNext)
						}
					}
					items, total, _, err := altExec.PreviewPage(ctx, def, sortAccess, 10, 0, true)
					if err != nil {
						t.Fatalf("sort overlap round %d %s (pred=%v) full: %v", round, sortField, withPred, err)
					}
					wantOrder := []string{sFirst, sNext, sMiddle}
					if total != 3 || !slices.Equal(contentIDs(items), wantOrder) {
						t.Fatalf("sort overlap round %d %s (pred=%v) full = total %d %v, want 3 %v", round, sortField, withPred, total, contentIDs(items), wantOrder)
					}
					offItems, offTotal, offHasMore, err := altExec.PreviewPage(ctx, def, sortAccess, 1, 1, true)
					if err != nil {
						t.Fatalf("sort overlap round %d %s (pred=%v) limit 1 offset 1: %v", round, sortField, withPred, err)
					}
					if offTotal != 3 || !offHasMore || !slices.Equal(contentIDs(offItems), []string{sNext}) {
						t.Fatalf("sort overlap round %d %s (pred=%v) offset 1 = total %d hasMore=%v %v, want 3 true [%s]", round, sortField, withPred, offTotal, offHasMore, contentIDs(offItems), sNext)
					}
				}
			}
		}

		// Disappearing-coverage regression: TxA marks the shared 2160p/9000
		// file missing (or shrinks multi_episode_end to 1) while TxB moves
		// sNext into the span and commits, an intervening preview consumes
		// TxB's marker before TxA commits, and then TxA commits leaving no
		// present multi-episode span. Subsequent previews must still reconcile
		// sNext back to its live direct 720p/2000 so sMiddle outranks sNext.
		for _, disappearMode := range []string{"missing", "shrink"} {
			func() {
				if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = NULL, multi_episode_end = 2 WHERE episode_id = $1`, sFirst); err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = 3 WHERE content_id = $1`, sNext); err != nil {
					t.Fatal(err)
				}
				// Drain any setup markers first.
				if _, _, _, err := altExec.PreviewPage(ctx, QueryDefinition{
					MediaScope: "episode", LibraryIDs: []int{sortLib}, Match: "all",
					Sort: QuerySort{Field: "resolution", Order: "desc"},
				}, sortAccess, 10, 0, true); err != nil {
					t.Fatal(err)
				}

				txDisappear, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = txDisappear.Rollback(context.Background()) }()
				if disappearMode == "missing" {
					if _, err := txDisappear.Exec(ctx, `UPDATE media_files SET missing_since = NOW() WHERE episode_id = $1`, sFirst); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := txDisappear.Exec(ctx, `UPDATE media_files SET multi_episode_end = 1 WHERE episode_id = $1`, sFirst); err != nil {
						t.Fatal(err)
					}
				}

				// TxB moves sNext into span and commits while TxA is uncommitted.
				if _, err := pool.Exec(ctx, `UPDATE episodes SET file_season_number = 2 WHERE content_id = $1`, sNext); err != nil {
					t.Fatal(err)
				}
				// Intervening preview consumes TxB's marker BEFORE TxA commits.
				if _, _, _, err := altExec.PreviewPage(ctx, QueryDefinition{
					MediaScope: "episode", LibraryIDs: []int{sortLib}, Match: "all",
					Sort: QuerySort{Field: "resolution", Order: "desc"},
				}, sortAccess, 10, 0, true); err != nil {
					t.Fatal(err)
				}
				// Now TxA commits; no present multi-episode span remains.
				if err := txDisappear.Commit(ctx); err != nil {
					t.Fatal(err)
				}

				for _, sortField := range []string{"resolution", "bitrate"} {
					for _, withPred := range []bool{false, true} {
						def := QueryDefinition{
							MediaScope: "episode",
							LibraryIDs: []int{sortLib},
							Match:      "all",
							Sort:       QuerySort{Field: sortField, Order: "desc"},
						}
						if withPred {
							def.Groups = allGroup(rule("bitrate", "gt", 1000))
						}
						items, total, _, err := altExec.PreviewPage(ctx, def, sortAccess, 10, 0, true)
						if err != nil {
							t.Fatalf("disappear (%s) %s pred=%v full: %v", disappearMode, sortField, withPred, err)
						}
						var wantOrder []string
						if disappearMode == "missing" {
							if withPred {
								wantOrder = []string{sMiddle, sNext}
							} else {
								wantOrder = []string{sMiddle, sNext, sFirst}
							}
						} else {
							wantOrder = []string{sFirst, sMiddle, sNext}
						}
						if total != len(wantOrder) || !slices.Equal(contentIDs(items), wantOrder) {
							t.Fatalf("disappear (%s) %s pred=%v full = total %d %v, want %d %v", disappearMode, sortField, withPred, total, contentIDs(items), len(wantOrder), wantOrder)
						}
						offItems, offTotal, _, err := altExec.PreviewPage(ctx, def, sortAccess, 1, 1, true)
						if err != nil {
							t.Fatalf("disappear (%s) %s pred=%v offset 1: %v", disappearMode, sortField, withPred, err)
						}
						if offTotal != len(wantOrder) || !slices.Equal(contentIDs(offItems), []string{wantOrder[1]}) {
							t.Fatalf("disappear (%s) %s pred=%v offset 1 = total %d %v, want %d [%s]", disappearMode, sortField, withPred, offTotal, contentIDs(offItems), len(wantOrder), wantOrder[1])
						}
					}
				}
			}()
		}

		// Deadlock regression (40P01): a concurrent renumber updating episodes
		// in display order opposite ascending content_id order (epZ first, then
		// epA) while a preview reconciles span markers for both must not
		// deadlock because preview reconciliation refreshes one entry per tx.
		var dlLib int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('series',$1,true) RETURNING id`, prefix+"-dl-lib").Scan(&dlLib); err != nil {
			t.Fatal(err)
		}
		dlShow := prefix + "-dl-show"
		dlAnchor := dlShow + "-0-anchor"
		dlEpZ := dlShow + "-z-first-display"
		dlEpA := dlShow + "-a-second-display"
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO media_items(content_id,type,title,status,genres) VALUES($1,'series','Deadlock Show','matched',ARRAY['Drama'])`, []any{dlShow}},
			{`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, []any{dlShow, dlLib}},
			{`INSERT INTO episodes(content_id,series_id,season_number,episode_number,file_season_number,file_episode_number,title)
			  VALUES($1,$4,1,1,1,1,'Anchor'),
			        ($2,$4,1,2,1,2,'Display First (Z)'),
			        ($3,$4,1,3,1,3,'Display Second (A)')`, []any{dlAnchor, dlEpZ, dlEpA, dlShow}},
			{`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at)
			  VALUES($1,$4,NOW()),($2,$4,NOW()),($3,$4,NOW())`, []any{dlAnchor, dlEpZ, dlEpA, dlLib}},
			{`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution,bitrate,multi_episode_start,multi_episode_end)
			  VALUES($1,$2,$3,$4,'1080p',5000,1,3)`, []any{dlShow, dlAnchor, dlLib, "/" + dlShow + "/S01E01-E03.mkv"}},
		} {
			if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				t.Fatal(err)
			}
		}
		dlAccess := AccessFilter{AllowedLibraryIDs: []int{dlLib}}
		// Simulate stale cached values on both spanned episodes so preview
		// reconciliation genuinely enters the per-entry refresh loop (not
		// short-circuited by the stale-target filter).
		if _, err := pool.Exec(ctx, `UPDATE episode_catalog_entries SET max_bitrate = 1000 WHERE media_folder_id = $1 AND episode_id = ANY($2)`,
			dlLib, []string{dlEpA, dlEpZ}); err != nil {
			t.Fatal(err)
		}

		txRen, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = txRen.Rollback(context.Background()) }()
		var renPID int
		if err := txRen.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&renPID); err != nil {
			t.Fatal(err)
		}
		// Lock epZ's catalog entry first (display order, opposite content_id order).
		if _, err := txRen.Exec(ctx, `UPDATE episodes SET file_season_number = 2 WHERE content_id = $1`, dlEpZ); err != nil {
			t.Fatal(err)
		}
		prevDone := make(chan error, 1)
		go func() {
			_, _, _, err := altExec.PreviewPage(ctx, QueryDefinition{
				MediaScope: "episode", LibraryIDs: []int{dlLib}, Match: "all",
				Sort: QuerySort{Field: "resolution", Order: "desc"},
			}, dlAccess, 10, 0, true)
			prevDone <- err
		}()

		// Wait until preview reconciliation has refreshed epA and is waiting on
		// txRen's lock on epZ (in the old single-tx function, txRen updating
		// epA next immediately triggered 40P01).
		dlDeadline := time.Now().Add(5 * time.Second)
		dlTicker := time.NewTicker(5 * time.Millisecond)
		defer dlTicker.Stop()
	waitForLock:
		for {
			var blocked bool
			if err := pool.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM pg_stat_activity
					WHERE state = 'active'
					  AND $1 = ANY(pg_blocking_pids(pid))
				)`, renPID).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			if time.Now().After(dlDeadline) {
				t.Fatal("timed out waiting for preview reconciliation to block on txRen")
			}
			select {
			case err := <-prevDone:
				// The short lock timeout can expire between polls. The
				// first refresh must already have committed independently.
				var bitrate int
				if err != nil {
					t.Fatal(err)
				}
				if err := pool.QueryRow(ctx, "SELECT max_bitrate FROM episode_catalog_entries WHERE episode_id = $1", dlEpA).Scan(&bitrate); err != nil || bitrate != 5000 {
					t.Fatalf("first refresh before fallback = %d, err = %v", bitrate, err)
				}
				prevDone <- nil
				break waitForLock
			case <-ctx.Done():
				t.Fatalf("context cancelled waiting for preview block: %v", ctx.Err())
			case <-dlTicker.C:
			}
		}
		if _, err := txRen.Exec(ctx, `UPDATE episodes SET file_season_number = 2 WHERE content_id = $1`, dlEpA); err != nil {
			t.Fatalf("txRen second episode update deadlocked or failed: %v", err)
		}
		if err := txRen.Commit(ctx); err != nil {
			t.Fatalf("txRen commit: %v", err)
		}
		if err := <-prevDone; err != nil {
			t.Fatalf("concurrent preview reconciliation failed: %v", err)
		}

		// Cascading folder delete regression (23503): deleting a media_folder
		// containing a multi-episode file must not fail inserting a marker for
		// the disappearing folder.
		if _, err := pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, dlLib); err != nil {
			t.Fatalf("deleting media_folder with multi-episode file failed: %v", err)
		}
		var leftoverMarkers int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.episode_catalog_span_reconcile WHERE media_folder_id = $1`, dlLib).Scan(&leftoverMarkers); err != nil {
			t.Fatal(err)
		}
		if leftoverMarkers != 0 {
			t.Fatalf("expected 0 leftover reconcile markers for deleted folder %d, got %d", dlLib, leftoverMarkers)
		}

		// Ordinary listed metadata_source updates (e.g. awaiting_file ->
		// provider) and non-sort/non-span multi-episode file updates (e.g.
		// hdr flag) must enqueue 0 span-reconcile markers.
		if _, _, _, err := altExec.PreviewPage(ctx, QueryDefinition{
			MediaScope: "episode", LibraryIDs: []int{altLib}, Match: "all",
			Sort: QuerySort{Field: "resolution", Order: "desc"},
		}, altAccess, 10, 0, true); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE episodes SET metadata_source = 'awaiting_file' WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE episodes SET metadata_source = 'provider' WHERE content_id = $1`, nextID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE media_files SET hdr = true WHERE episode_id = $1`, firstID); err != nil {
			t.Fatal(err)
		}
		// Toggling a position with no other occupant and no spanning file
		// should not build a backlog for the first sorted page.
		for range 2 {
			if _, err := pool.Exec(ctx, `UPDATE episodes SET unlisted = NOT unlisted WHERE content_id = $1`, unmappedID); err != nil {
				t.Fatal(err)
			}
		}
		var ordinaryMarkers int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.episode_catalog_span_reconcile WHERE media_folder_id = $1`, altLib).Scan(&ordinaryMarkers); err != nil {
			t.Fatal(err)
		}
		if ordinaryMarkers != 0 {
			t.Fatalf("expected 0 markers after ordinary metadata, hdr and listing updates, got %d", ordinaryMarkers)
		}

		// Only the last 50 markers cover Next's stale resolution. A preview
		// must still put its 1080p file above First's 720p while the first
		// two batches are being cleared.
		if _, err := pool.Exec(ctx, `
			UPDATE episode_catalog_entries SET max_resolution_rank = NULL
			WHERE episode_id = $1 AND media_folder_id = $2`, nextID, altLib); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.episode_catalog_span_reconcile (media_folder_id, series_id, file_season, span_start, span_end)
			SELECT $1, $2, CASE WHEN n <= 200 THEN 99 ELSE 2 END, 2, 2
			FROM generate_series(1, 250) n ORDER BY n`, altLib, altOrderShow); err != nil {
			t.Fatal(err)
		}
		backlogSort := QueryDefinition{
			MediaScope: "episode", LibraryIDs: []int{altLib}, Match: "all",
			Sort: QuerySort{Field: "resolution", Order: "desc"},
		}
		canceledCtx, cancelNow := context.WithCancel(ctx)
		cancelNow()
		if _, _, _, err := altExec.PreviewPage(canceledCtx, backlogSort, altAccess, 1, 0, true); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled preview err = %v, want context.Canceled", err)
		}
		checkBacklog := func(pageCtx context.Context, ex *QueryExecutor, wantLeft int) {
			t.Helper()
			items, total, more, err := ex.PreviewPage(pageCtx, backlogSort, altAccess, 1, 0, true)
			if err != nil || total != 3 || !more || !slices.Equal(contentIDs(items), []string{nextID}) {
				t.Fatalf("preview = %v, total %d, more %t, err %v, want Next first of three", contentIDs(items), total, more, err)
			}
			var remaining int
			var stale bool
			if err := pool.QueryRow(ctx, `
				SELECT (SELECT count(*) FROM public.episode_catalog_span_reconcile WHERE media_folder_id = $1),
				       public.episode_catalog_entry_stale($2, $1)`, altLib, nextID).Scan(&remaining, &stale); err != nil {
				t.Fatal(err)
			}
			if remaining != wantLeft || stale != (wantLeft > 0) {
				t.Fatalf("remaining markers = %d, stale = %t, want %d, %t", remaining, stale, wantLeft, wantLeft > 0)
			}
		}
		checkBacklog(ctx, altExec, 150)
		checkBacklog(ctx, altExec, 50)

		// Exhaust the repair budget during a refresh. The caller still
		// needs time for live ordering, and the next request can finish.
		tracer := &stallSpanRefresh{}
		slowExec := &QueryExecutor{Pool: searchOptimizationPool(t, tracer), Scope: "episode"}
		slowCtx, cancelSlow := context.WithTimeout(ctx, 3*time.Second)
		defer cancelSlow()
		checkBacklog(slowCtx, slowExec, 50)
		if !tracer.seen {
			t.Fatal("preview did not try to refresh the stale entry")
		}
		checkBacklog(ctx, altExec, 0)

		// Verify deleting the anchor episode clears 720p from nextID's
		// episode_catalog_entries row as well as all query paths.
		if _, err := pool.Exec(ctx, `DELETE FROM episodes WHERE content_id = $1`, firstID); err != nil {
			t.Fatal(err)
		}
		checkCodes(nextID, "{1080p}")
		check720pCount("anchor episode deleted", 0)
	})
}
