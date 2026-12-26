package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
)

// A count splits an OR of file rules into alternatives. It must equal the
// count of the whole OR for every viewer and item limit, and every file rule
// must reach PostgreSQL as a join it can plan, not as a subplan of the OR. A
// page that lists its matches first must hold the titles of the whole OR's, in
// the same order.
func TestSplitCountsMatchTheWholeOrDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("split-count-%d", time.Now().UnixNano())
	const profile = "10000000-0000-4000-8000-000000000021"

	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	libraries := make([]int, 3)
	for i := range libraries {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1, true) RETURNING id`, fmt.Sprintf("%s-%d", prefix, i)).Scan(&libraries[i]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = ANY($1)`, libraries)
	})
	batchEquivExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, profile, userID)

	// 48 titles vary each property on its own cycle, so the rules overlap in
	// many combinations: titles without a language, a rating or a file, files
	// missing from disk, and titles in two libraries.
	batchEquivExec(t, pool, `
		INSERT INTO media_items (content_id, type, title, genres, status, original_language, rating_tmdb, content_rating, content_rating_age)
		SELECT $1 || '-' || i, CASE WHEN i % 4 = 0 THEN 'series' ELSE 'movie' END, 'Title ' || i,
			CASE WHEN i % 2 = 0 THEN '{Comedy}'::text[] ELSE '{}' END, 'matched',
			(ARRAY['te', 'en', '', 'en', 'fr'])[1 + i % 5], CASE WHEN i % 3 > 0 THEN i % 10 END,
			CASE WHEN i % 7 = 0 THEN 'R' ELSE 'PG' END, CASE WHEN i % 7 = 0 THEN 17 ELSE 8 END
		FROM generate_series(1, 48) i`, prefix)
	batchEquivExec(t, pool, `
		INSERT INTO media_item_libraries (content_id, media_folder_id)
		SELECT $1 || '-' || i, l FROM generate_series(1, 48) i, unnest($2::int[]) WITH ORDINALITY AS lib(l, n)
		WHERE n = 1 + i % 3 OR (n = 2 AND i % 6 = 0)`, prefix, libraries)
	batchEquivExec(t, pool, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT $1 || '-' || i || '-e' || e, $1 || '-' || i, 1, e, 'Episode ' || e
		FROM generate_series(4, 48, 4) i, generate_series(1, 3) e`, prefix)
	batchEquivExec(t, pool, `
		INSERT INTO episode_libraries (episode_id, media_folder_id)
		SELECT e.content_id, mil.media_folder_id FROM episodes e JOIN media_item_libraries mil ON mil.content_id = e.series_id
		WHERE e.series_id LIKE $1 || '-%'`, prefix)
	// Two files a movie and one an episode. Movies numbered 7, 17, 27 and 37
	// have none.
	batchEquivExec(t, pool, `
		INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution, hdr, bitrate, audio_tracks, external_subtitles, video_tracks, missing_since)
		SELECT f.content_id, f.episode_id, f.folder, '/' || $1 || '/' || f.n || '.mkv',
			(ARRAY['1080p', '4K', NULL])[1 + n % 3], n % 4 = 0, n * 100,
			CASE WHEN n % 5 <> 0 THEN jsonb_build_array(jsonb_build_object('language', (ARRAY['te', 'en', 'fr'])[1 + n % 3])) END,
			CASE WHEN n % 7 = 0 THEN '[{"language":"TE","path":"a.srt"}]'::jsonb END,
			CASE WHEN n % 6 = 0 THEN '[{"dolby_vision":"Profile 8.1"}]'::jsonb END,
			CASE WHEN n % 9 = 0 THEN NOW() END
		FROM (
			SELECT content_id, episode_id, folder, row_number() OVER (ORDER BY content_id, episode_id, copy) AS n FROM (
				SELECT mi.content_id, NULL::text AS episode_id, (SELECT max(media_folder_id) FROM media_item_libraries WHERE content_id = mi.content_id) AS folder, copy
				FROM media_items mi, generate_series(1, 2) copy
				WHERE mi.content_id LIKE $1 || '-%' AND mi.type = 'movie' AND mi.content_id NOT LIKE '%7'
				UNION ALL
				SELECT e.series_id, e.content_id, (SELECT max(media_folder_id) FROM episode_libraries WHERE episode_id = e.content_id), 1
				FROM episodes e WHERE e.series_id LIKE $1 || '-%'
			) placed
		) f`, prefix)
	// A title with Telugu audio on one file and Dolby Vision on the other, for
	// a group that needs both on one file.
	batchEquivExec(t, pool, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, audio_tracks, video_tracks)
		VALUES ($1 || '-47', $2, '/' || $1 || '/47-te.mkv', '[{"language":"te"}]', NULL),
		       ($1 || '-47', $2, '/' || $1 || '/47-dv.mkv', '[{"language":"en"}]', '[{"dolby_vision":"Profile 8.1"}]')`, prefix, libraries[2])
	// 12 books, each with an audiobook that has the languages and an ebook. A book has
	// no file of its own: its editions' files decide.
	batchEquivExec(t, pool, `
		INSERT INTO media_items (content_id, type, title, genres, status, original_language, rating_tmdb, content_rating, content_rating_age)
		SELECT $1 || '-b' || i || edition.suffix, edition.type, 'Title ' || i, CASE WHEN i % 2 = 0 THEN '{Comedy}'::text[] ELSE '{}' END, 'matched',
			(ARRAY['te', 'en', 'fr'])[1 + i % 3], i % 10, CASE WHEN i % 5 = 0 THEN 'R' ELSE 'PG' END, CASE WHEN i % 5 = 0 THEN 17 ELSE 8 END
		FROM generate_series(1, 12) i, (VALUES ('', 'book'), ('-a', 'audiobook'), ('-e', 'ebook')) edition(suffix, type)`, prefix)
	batchEquivExec(t, pool, `
		INSERT INTO book_editions (edition_content_id, work_content_id, link_source, shown_order)
		SELECT $1 || '-b' || i || edition.suffix, $1 || '-b' || i, 'manual', edition.shown_order
		FROM generate_series(1, 12) i, (VALUES ('-a', 1), ('-e', 2)) edition(suffix, shown_order)`, prefix)
	batchEquivExec(t, pool, `
		INSERT INTO media_item_libraries (content_id, media_folder_id)
		SELECT $1 || '-b' || i || suffix, ($2::int[])[1 + i % 3] FROM generate_series(1, 12) i, unnest('{-a,-e}'::text[]) suffix`, prefix, libraries)
	batchEquivExec(t, pool, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, audio_tracks)
		SELECT $1 || '-b' || i || suffix, ($2::int[])[1 + i % 3], '/' || $1 || '/b' || i || suffix,
			CASE WHEN suffix = '-a' THEN jsonb_build_array(jsonb_build_object('language', (ARRAY['te', 'en'])[1 + i % 2])) END
		FROM generate_series(1, 12) i, unnest('{-a,-e}'::text[]) suffix`, prefix, libraries)
	batchEquivExec(t, pool, `
		INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed)
		SELECT content_id || '-h', $2, $3, content_id, NOW() - INTERVAL '1 day', TRUE
		FROM media_items WHERE content_id LIKE $1 || '-%' AND type = 'movie' AND original_language = 'fr'`, prefix, userID, profile)

	rule := func(field, op string, value any) QueryRule { return QueryRule{Field: field, Op: op, Value: value} }
	original, audio := rule("original_language", "is", "te"), rule("audio_language", "is", "te")
	subtitle, vision := rule("subtitle_language", "is", "te"), rule("dolby_vision", "is", true)
	comedy, watched := rule("genre", "is", "Comedy"), rule("watched", "is", true)
	either := func(rules ...QueryRule) QueryGroup { return QueryGroup{Match: "any", Rules: rules} }
	both := func(rules ...QueryRule) QueryGroup { return QueryGroup{Match: "all", Rules: rules} }

	definitions := []struct {
		name, scope, match string
		groups             []QueryGroup
		// perTitle marks a definition that keeps a lookup per title by
		// design: a second OR, or a rule about the viewer.
		perTitle bool
		// unlisted marks a definition whose page never lists its matches: no
		// index holds them, or an alternative is about the viewer.
		unlisted bool
	}{
		{"original or audio", "", "any", []QueryGroup{either(original, audio)}, false, false},
		{"three languages, match all outside", "movie", "all", []QueryGroup{either(original, audio, subtitle)}, false, false},
		{"file rules only", "series", "any", []QueryGroup{either(audio, vision, subtitle)}, false, false},
		{"negated file rule", "", "any", []QueryGroup{either(original, rule("audio_language", "is_not", "en"))}, false, true},
		{"same-file group with unindexed rules", "", "any", []QueryGroup{both(audio, rule("resolution", "is", "1080p"), rule("bitrate", "gt", 500)), both(comedy)}, false, false},
		{"every rule in its own group", "", "any", []QueryGroup{both(original), both(audio), both(rule("rating_tmdb", "gt", 7)), {Match: "all"}}, false, false},
		{"same-file group or other groups", "", "any", []QueryGroup{both(audio, vision), both(original, comedy), either(comedy, subtitle)}, false, false},
		{"or beside required groups", "", "all", []QueryGroup{both(comedy), either(original, audio)}, false, false},
		{"two ors", "", "all", []QueryGroup{either(original, audio), either(comedy, vision)}, true, false},
		{"viewer rules", "", "any", []QueryGroup{either(watched, audio, rule("last_watched", "in_last", "7d"))}, true, true},
		{"viewer rule beside an or", "movie", "all", []QueryGroup{either(original, audio), both(rule("watched", "is", false))}, true, false},
		{"episode file rules", "episode", "any", []QueryGroup{either(audio, subtitle)}, false, false},
		{"books", "book", "any", []QueryGroup{either(original, audio)}, true, false},
		{"audiobooks", "audiobook", "all", []QueryGroup{either(original, audio), both(comedy)}, true, false},
	}
	// These stay whole: no index lists the files that decide one alternative,
	// so a split would read every file.
	for name, group := range map[string]QueryGroup{
		"resolution":                     either(audio, rule("resolution", "is", "4k")),
		"no Dolby Vision":                either(audio, rule("dolby_vision", "is", false)),
		"language past the index's size": either(comedy, rule("subtitle_language", "is", strings.Repeat("a", maxIndexedLanguageBytes+1))),
	} {
		if split := countAlternatives(QueryDefinition{Match: "all", Groups: []QueryGroup{group}}, ""); split != nil {
			t.Errorf("%s: split into %d counts", name, len(split))
		}
	}
	negated := []QueryGroup{both(comedy), both(rule("audio_language", "is_not", "te"), rule("hdr", "is", true))}
	if split := countAlternatives(QueryDefinition{Match: "any", Groups: negated}, ""); split != nil {
		t.Errorf("negated language beside HDR: split into %d counts", len(split))
	}

	viewer := AccessFilter{UserID: userID, ProfileID: profile}
	restricted := func(change func(*AccessFilter)) AccessFilter {
		filter := viewer
		change(&filter)
		return filter
	}
	viewers := map[string]AccessFilter{
		"libraries":        restricted(func(f *AccessFilter) { f.AllowedLibraryIDs = libraries }),
		"one library":      restricted(func(f *AccessFilter) { f.AllowedLibraryIDs = libraries[:1] }),
		"disabled library": restricted(func(f *AccessFilter) { f.DisabledLibraryIDs = libraries[1:2] }),
		"rating": restricted(func(f *AccessFilter) {
			f.AllowedLibraryIDs = libraries
			f.MaturityLimits = access.MaturityLimits{MaxContentRating: "PG"}
		}),
	}

	// One snapshot, so another test's rows cannot land between two counts.
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, tc := range definitions {
		for viewerName, filter := range viewers {
			for _, limit := range []int{DefaultSmartCollectionItemLimit, 3} {
				def := QueryDefinition{MediaScope: tc.scope, Match: tc.match, Groups: tc.groups, Limit: &limit}
				executor := &QueryExecutor{}
				name := fmt.Sprintf("%s, %s, limit %d", tc.name, viewerName, limit)
				whole, err := executor.buildPreviewPagePlan(def, filter, 1, 0)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				whole.maxResults = limit
				wholeSQL, wholeArgs := whole.countSQL()
				splitSQL, splitArgs, err := executor.buildCountQuery(def, filter)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if tc.scope != "episode" && splitSQL == wholeSQL {
					t.Fatalf("%s: the count kept the OR whole", name)
				}
				var want, got int
				if err := tx.QueryRow(ctx, wholeSQL, wholeArgs...).Scan(&want); err != nil {
					t.Fatalf("%s: whole count: %v", name, err)
				}
				if err := tx.QueryRow(ctx, splitSQL, splitArgs...).Scan(&got); err != nil {
					t.Fatalf("%s: split count: %v", name, err)
				}
				if got != want {
					t.Errorf("%s: count = %d, want %d", name, got, want)
				}
				// The page of a section brings a source with arguments of its own.
				section := &QueryExecutor{SourceWhere: "$1::text IS NOT NULL", SourceOrderOnly: true, SourceArgs: []any{"seed"}}
				list, listArgs, err := section.listMatchesSQL(def, filter, false)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if (list == "") != tc.unlisted {
					t.Fatalf("%s: list = %q", name, list)
				}
				if list != "" {
					wantIDs, gotIDs := pageIDs(t, tx, section, def, filter), pageIDs(t, tx, section.withListedMatches(list, listArgs), def, filter)
					if !slices.Equal(gotIDs, wantIDs) {
						t.Errorf("%s: listed page = %v, want %v", name, gotIDs, wantIDs)
					}
				}
				if viewerName != "libraries" || limit == 3 {
					continue
				}
				if want == 0 {
					t.Errorf("%s: matches nothing, so it compares nothing", name)
				}
				if plan := explainText(t, tx, splitSQL, splitArgs); !tc.perTitle && strings.Contains(plan, "SubPlan") {
					t.Errorf("%s: a file rule runs outside a join:\n%s", name, plan)
				}
			}
		}
	}
}

// A page lists its matches first only where that reads less. Listing a language
// that is common in the viewer's libraries is slower than the page alone.
func TestOnlyRareMatchesAreListedDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	prefix := fmt.Sprintf("listed-%d", time.Now().UnixNano())
	libraries := make([]int, 4)
	for i := range libraries {
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1, true) RETURNING id`, fmt.Sprintf("%s-%d", prefix, i)).Scan(&libraries[i]); err != nil {
			t.Fatal(err)
		}
	}
	films, fewFilms, french, shows := libraries[:1], libraries[1:2], libraries[2:3], libraries[3]
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = ANY($1)`, libraries)
	})
	// 200 films, a library of 250 more that holds the only 200 in French, all
	// comedies, and 1,550 episodes of one show, 1,200 of them in German, each
	// with a file. Three films are in a small library as well, and five files are
	// in Volapük.
	batchEquivExec(t, pool, `
		INSERT INTO media_items (content_id, type, title, original_language, genres, status)
		SELECT $1 || '-' || i, CASE WHEN i <= 450 THEN 'movie' ELSE 'series' END, 'Title ' || i,
			CASE WHEN i BETWEEN 201 AND 400 THEN 'fr' ELSE 'en' END, CASE WHEN i BETWEEN 201 AND 400 THEN '{Comedy}'::text[] ELSE '{}' END, 'matched'
		FROM generate_series(1, 451) i`, prefix)
	batchEquivExec(t, pool, `
		INSERT INTO media_item_libraries (content_id, media_folder_id)
		SELECT $1 || '-' || i, ($2::int[])[CASE WHEN i <= 200 THEN 1 WHEN i <= 450 THEN 3 ELSE 4 END] FROM generate_series(1, 451) i UNION ALL
		SELECT $1 || '-' || i, ($2::int[])[2] FROM generate_series(1, 3) i`, prefix, libraries)
	batchEquivExec(t, pool, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT $1 || '-451-e' || i, $1 || '-451', 1, i, 'Episode ' || i FROM generate_series(1, 1550) i`, prefix)
	batchEquivExec(t, pool, `
		INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, audio_tracks)
		SELECT f.content_id, f.episode_id, f.folder, '/' || f.folder || '/' || COALESCE(f.episode_id, f.content_id) || '.mkv',
			jsonb_build_array(jsonb_build_object('language', CASE WHEN f.n % 400 = 0 THEN 'vo' WHEN f.n BETWEEN 201 AND 400 THEN 'fr' WHEN f.n BETWEEN 501 AND 1700 THEN 'de' ELSE 'en' END))
		FROM (
			SELECT content_id, NULL AS episode_id, media_folder_id AS folder, substring(content_id, '[0-9]+$')::int AS n
			FROM media_item_libraries WHERE content_id LIKE $1 || '-%' AND media_folder_id <> $2
			UNION ALL
			SELECT series_id, content_id, $2, 450 + episode_number FROM episodes WHERE series_id = $1 || '-451'
		) f`, prefix, shows)
	// PostgreSQL takes a table it never analyzed, such as an empty
	// manga_chapters or book_editions, to hold hundreds of rows.
	batchEquivExec(t, pool, `ANALYZE media_items, media_item_libraries, media_files, manga_chapters, book_editions`)

	rule := func(field, value string) QueryRule { return QueryRule{Field: field, Op: "is", Value: value} }
	for name, tc := range map[string]struct {
		scope     string
		rules     []QueryRule
		libraries []int
		skipped   int
		want      bool
	}{
		"rare language":                     {"movie", []QueryRule{rule("audio_language", "tlh")}, films, 0, true},
		"rare language, small library":      {"movie", []QueryRule{rule("audio_language", "tlh")}, fewFilms, 0, false},
		"common language":                   {"movie", []QueryRule{rule("audio_language", "en")}, films, 0, false},
		"language of most of one library":   {"movie", []QueryRule{rule("audio_language", "fr")}, french, 0, false},
		"language of many films, few files": {"movie", []QueryRule{rule("audio_language", "fr")}, nil, 0, false},
		"rules that match the same films":   {"movie", []QueryRule{rule("original_language", "fr"), rule("genre", "Comedy")}, french, 0, false},
		"rare language, deep jump":          {"episode", []QueryRule{rule("audio_language", "tlh")}, nil, 1500, true},
		"common language, deep jump":        {"episode", []QueryRule{rule("audio_language", "de")}, nil, 1500, false},
	} {
		def := QueryDefinition{MediaScope: tc.scope, Match: "any", LibraryIDs: tc.libraries, Groups: []QueryGroup{
			{Match: "all", Rules: []QueryRule{rule("audio_language", "vo")}}, {Match: "all", Rules: tc.rules},
		}}
		executor, err := (&QueryExecutor{Pool: pool}).listingMatches(t.Context(), def, AccessFilter{}, 21, tc.skipped)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := executor.SourceCTE != ""; got != tc.want {
			t.Errorf("%s: page lists its matches = %t, want %t", name, got, tc.want)
		}
	}
}

// Splitting repeats a definition's required rules and libraries per
// alternative, so a definition that fits PostgreSQL's parameter limit whole
// must not stop fitting it split.
func TestSplitCountFitsTheParameterLimit(t *testing.T) {
	either := QueryGroup{Match: "any"}
	for range maxCountFileAlternatives {
		either.Rules = append(either.Rules, QueryRule{Field: "audio_language", Op: "is", Value: "te"})
	}
	def := QueryDefinition{Match: "all", Groups: []QueryGroup{either}, LibraryIDs: make([]int, 100)}
	for i := range def.LibraryIDs {
		def.LibraryIDs[i] = i + 1
	}
	for range 50 {
		def.Groups = append(def.Groups, QueryGroup{Match: "all", Rules: []QueryRule{{Field: "audio_language", Op: "is_not", Value: "en"}}})
	}
	_, args, err := (&QueryExecutor{}).buildCountQuery(def, AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) > maxStatementArgs {
		t.Fatalf("count binds %d parameters", len(args))
	}
}

// One large definition must not push the counts batched with it past the
// parameter limit, and every count stays in exactly one batch.
func TestCollectionCountBatchesFitTheParameterLimit(t *testing.T) {
	var queries []collectionCountStatement
	for i, args := range []int{1, 40000, 40000, 1, 1, 65534, 1, 1, 1, 1, 1, 1} {
		queries = append(queries, collectionCountStatement{id: fmt.Sprint(i), args: make([]any, args)})
	}
	var ids []string
	for _, batch := range collectionCountBatches(queries) {
		total := 0
		for _, q := range batch {
			ids = append(ids, q.id)
			total += len(q.args) + 1
		}
		if total > maxStatementArgs || len(batch) > 3 {
			t.Errorf("a batch holds %d counts and %d parameters", len(batch), total)
		}
	}
	if got := strings.Join(ids, " "); got != "0 1 2 3 4 5 6 7 8 9 10 11" {
		t.Errorf("batched counts = %s", got)
	}
}

// pageIDs reads the page of def's titles that holds all of the test's.
func pageIDs(t *testing.T, tx pgx.Tx, executor *QueryExecutor, def QueryDefinition, filter AccessFilter) []string {
	t.Helper()
	plan, err := executor.buildPreviewPagePlan(def, filter, 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	sql, args := plan.idPageSQL()
	rows, err := tx.Query(t.Context(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func explainText(t *testing.T, tx pgx.Tx, sql string, args []any) string {
	t.Helper()
	rows, err := tx.Query(t.Context(), "EXPLAIN (COSTS OFF) "+sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}
