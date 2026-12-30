package catalog

import (
	"context"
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
	// apple has an English audio track and fig a French one.
	for _, file := range []struct{ series, title, language string }{{alpha, "apple", "en"}, {bravo, "fig", "fr"}} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,audio_tracks) VALUES($1,$2,$3,$4,jsonb_build_array(jsonb_build_object('language',$5::text)))`, file.series, id(file.title), library, id(file.title)+".mkv", file.language); err != nil {
			t.Fatal(err)
		}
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
