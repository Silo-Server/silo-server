package catalog

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Search returns what a viewer typing the query is looking for, on the cursor
// and offset paths alike. A typo match must contain every word of the query,
// and a title starting with the query ranks above one that merely contains it.
func TestSearchRelevancePostgres(t *testing.T) {
	pool := searchOptimizationPool(t, nil)
	ctx := t.Context()
	library, id := seedSearchRelevanceFixture(t, pool)
	places := []string{"good-place", "hiding-place", "dark-place", "secret-place", "palace", "place-in-the-sun"}

	repo := NewItemRepository(pool)
	filter := AccessFilter{AllowedLibraryIDs: []int{library}}
	search := func(t *testing.T, query string) []string {
		t.Helper()
		page, err := repo.SearchCursorPage(ctx, query, nil, 50, nil, filter, true)
		if err != nil {
			t.Fatal(err)
		}
		items, _, err := repo.Search(ctx, query, nil, 50, 0, filter)
		if err != nil {
			t.Fatal(err)
		}
		cursor, offset := contentIDsFromMediaItems(page.Items), contentIDsFromMediaItems(items)
		if !slices.Equal(cursor, offset) {
			t.Fatalf("cursor results %v differ from offset results %v", cursor, offset)
		}
		return cursor
	}
	ids := func(names ...string) []string {
		out := make([]string, len(names))
		for i, name := range names {
			out[i] = id(name)
		}
		return out
	}

	t.Run("typo matches need every word", func(t *testing.T) {
		// No title contains "godd". The Good Place matches every word within
		// one typo each; each "The ... Place" title lacks "god".
		if got := search(t, "the godd place"); !slices.Equal(got, ids("good-place", "mystic")) &&
			!slices.Equal(got, ids("mystic", "good-place")) {
			t.Fatalf("results = %v, want only The Good Place and the alias matching every word", got)
		}
	})
	t.Run("typo matches beside exact hits need every word", func(t *testing.T) {
		got := search(t, "the god place")
		if !slices.Equal(got, ids("mystic", "good-place")) {
			t.Fatalf("results = %v, want the alias hit, then The Good Place", got)
		}
	})
	t.Run("typo matches check the alias with every word", func(t *testing.T) {
		got := search(t, "lantrn harbor")
		if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(ids("lantern-harbor", "harbor-tales")))) {
			t.Fatalf("results = %v, want Lantern Harbor and the item whose long alias has every word", got)
		}
	})
	t.Run("typo matches complete the last word", func(t *testing.T) {
		// "Ravens' Big" and "Ravening" are not "ravens g" with typos, and The
		// Raven's Nest has no word starting with "g".
		if got := search(t, "ravens g"); !slices.Equal(got, ids("ravens-gateway", "ravens-gate")) {
			t.Fatalf("results = %v, want only the titles with a word starting with g", got)
		}
		if got := search(t, "ravens gate"); !slices.Equal(got, ids("ravens-gate", "ravens-gateway")) {
			t.Fatalf("results = %v, want the whole word before the longer one", got)
		}
	})
	t.Run("relaxes only when no title has every word", func(t *testing.T) {
		// "hidden" is three edits from "hiding", so no title has every word;
		// the titles matching "the" and "place" remain.
		got := search(t, "the hidden place")
		if !slices.Contains(got, id("hiding-place")) {
			t.Fatalf("relaxed results = %v, want The Hiding Place among them", got)
		}
		for _, contentID := range got {
			if !slices.Contains(ids(places...), contentID) && contentID != id("mystic") {
				t.Fatalf("relaxed results = %v, include %s, which lacks \"place\"", got, contentID)
			}
		}
	})
	t.Run("leading titles rank above containing titles", func(t *testing.T) {
		got := search(t, "the godfather")
		if len(got) != 6 || got[0] != id("godfather") ||
			!slices.Equal(slices.Sorted(slices.Values(got[1:4])), slices.Sorted(slices.Values(ids("godfather-2", "godfather-buck", "cupids")))) {
			t.Fatalf("results = %v, want The Godfather, then the titles starting with it, then the titles containing it", got)
		}
		if slices.Index(got, id("godfather-buck")) > slices.Index(got, id("cupids")) {
			t.Fatalf("results = %v, want the three-word title before the four-word alias", got)
		}
	})
	t.Run("pages match one page", func(t *testing.T) {
		// "The Godfather Part II" and the four-word alias tie at rank 1/5,
		// which a real rank could not carry across a page boundary.
		for _, query := range []string{"the godfather", "star wars", "the god place", "dexter"} {
			if got, want := searchPages(t, repo, query, filter), search(t, query); !slices.Equal(got, want) {
				t.Fatalf("%q one row per page = %v, want %v", query, got, want)
			}
		}
	})
	t.Run("diacritics do not change matches", func(t *testing.T) {
		shoguns := ids("shogun", "shogun-assassin")
		for query, want := range map[string][]string{
			"shogun":      shoguns,
			"Shōgun":      shoguns,
			"SHŌGUN":      shoguns,
			"shog":        shoguns,
			"pokemon":     ids("pokemon", "pokemon-ascii"),
			"pokémon":     ids("pokemon", "pokemon-ascii"),
			"œuvre wilde": ids("wilde", "wilde-ascii"),
		} {
			if got := search(t, query); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
				t.Errorf("%q results = %v, want %v", query, got, want)
			}
		}
	})
	t.Run("episodes rank below series and movies", func(t *testing.T) {
		// Dexter's pilot carries the show's exact title.
		got := search(t, "dexter")
		if !slices.Equal(got, ids("dexter", "dexter-new-blood", "dexter-pilot")) {
			t.Fatalf("results = %v, want both series, then the episode", got)
		}
	})
	t.Run("repeated words do not outrank shorter titles", func(t *testing.T) {
		got := search(t, "star wars")
		if !slices.Equal(got, ids("star-wars", "star-wars-rebels", "clone-wars", "star-wars-twice")) {
			t.Fatalf("results = %v, want exact, then the shorter leading title, then the rest", got)
		}
	})
}

// searchPages collects a search one result per cursor page.
func searchPages(t *testing.T, repo *ItemRepository, query string, filter AccessFilter) []string {
	t.Helper()
	var ids []string
	var after *SearchCursor
	for range 50 {
		page, err := repo.SearchCursorPage(t.Context(), query, nil, 1, after, filter, false)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, contentIDsFromMediaItems(page.Items)...)
		if page.Next == nil {
			return ids
		}
		after = page.Next
	}
	t.Fatalf("%q did not finish paging", query)
	return nil
}

// seedSearchRelevanceFixture adds the titles TestSearchRelevancePostgres
// searches to a new library and returns it with the fixture's content ID for a
// name.
func seedSearchRelevanceFixture(t *testing.T, pool *pgxpool.Pool) (int, func(string) string) {
	t.Helper()
	ctx := t.Context()
	prefix := fmt.Sprintf("search-relevance-%d", time.Now().UnixNano())
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movie',$1,true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, library)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	id := func(name string) string { return prefix + "-" + name }
	addAlias := func(name, title string) {
		t.Helper()
		exec(`INSERT INTO media_item_aliases(content_id,title,kind,provider) VALUES($1,$2,'alternate','fixture')`, id(name), title)
	}
	for _, item := range []struct{ name, kind, title, alias string }{
		{"good-place", "series", "The Good Place", ""},
		{"hiding-place", "movie", "The Hiding Place", ""},
		{"dark-place", "movie", "The Dark Place", ""},
		{"secret-place", "movie", "The Secret Place", ""},
		{"palace", "movie", "The Palace", ""},
		{"place-in-the-sun", "movie", "A Place in the Sun", ""},
		{"god-plant", "movie", "The God Plant", ""},
		// Every word of "the god place" appears in this alias, so the item is
		// an exact FTS hit for the misspelled query.
		{"mystic", "movie", "Mystic Land", "Kunlun Kingdom: The God's Secret Place"},
		{"godfather", "movie", "The Godfather", ""},
		{"godfather-2", "movie", "The Godfather Part II", ""},
		{"godfather-buck", "movie", "The Godfather Buck", ""},
		// The repeated "the" gives this alias two covers of "the godfather".
		{"cupids", "movie", "Cauliflower Cupids", "The Godfather & the Lady"},
		{"godfather-comedy", "movie", "Paul Mooney: The Godfather of Comedy", ""},
		{"godfather-coda", "movie", "Mario Puzo's The Godfather, Coda: The Death of Michael Corleone", ""},
		{"star-wars", "movie", "Star Wars", ""},
		{"star-wars-rebels", "series", "Star Wars Rebels", ""},
		{"clone-wars", "movie", "Star Wars: The Clone Wars", ""},
		{"star-wars-twice", "movie", "From Star Wars to Star Wars", ""},
		{"lantern-harbor", "movie", "Lantern Harbor", ""},
		{"harbor-tales", "movie", "Northern Lights", "Tales from the Lantern Keeper's Distant Northern Harbor"},
		{"shogun", "series", "Shōgun", ""},
		{"shogun-assassin", "movie", "Shogun Assassin", ""},
		// A decomposed title (e + U+0301), as some file systems store names.
		{"pokemon", "movie", "Poke\u0301mon Detective", ""},
		{"pokemon-ascii", "movie", "Pokemon Detective Origins", ""},
		{"wilde", "movie", "Dorian Gray", "Le Portrait de Dorian Gray: Œuvre de Wilde"},
		{"wilde-ascii", "movie", "Oeuvre of Wilde", ""},
		{"ravens-gate", "series", "The Raven's Gate", ""},
		{"ravens-gateway", "movie", "Raven's Gateway", ""},
		{"ravening", "movie", "Ravening", ""},
		{"ravens-nest", "movie", "The Raven's Nest", ""},
		{"ravens-big", "audiobook", "The Nine Ravens' Big Audiobook", ""},
		{"dexter", "series", "Dexter", ""},
		{"dexter-new-blood", "series", "Dexter: New Blood", ""},
	} {
		exec(`INSERT INTO media_items(content_id,type,title,year) VALUES($1,$2,$3,2000)`, id(item.name), item.kind, item.title)
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, id(item.name), library)
		if item.alias != "" {
			addAlias(item.name, item.alias)
		}
	}
	// By whole-query similarity to "lantrn harbor", these short aliases outrank
	// the item's long alias, the only one with both words.
	for _, alias := range []string{"Harbor", "The Harbor", "Old Harbor", "Harbor Days"} {
		addAlias("harbor-tales", alias)
	}
	exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,1,'Dexter')`, id("dexter-pilot"), id("dexter"))
	exec(`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at) VALUES($1,$2,NOW())`, id("dexter-pilot"), library)
	return library, id
}

// TestSearchTextFoldMatchesGoPostgres keeps the Go query fold and
// public.fold_search_diacritics alike: a query token that folds differently
// from the stored title never matches it.
func TestSearchTextFoldMatchesGoPostgres(t *testing.T) {
	pool := searchOptimizationPool(t, nil)
	inputs := []string{"Shōgun", "Poke\u0301mon", "Straße ẞ", "Æon Flux", "Œuvre", "Łódź", "Smørrebrød", "Đà Nẵng", "İstanbul", "한국어", "がぎぐ", "Йога", "Ζωή", "plain ASCII"}
	for _, block := range [][2]rune{{0xc0, 0x24f}, {0x300, 0x3ff}, {0x400, 0x4ff}, {0x1e00, 0x1fff}} {
		for r := block[0]; r <= block[1]; r++ {
			inputs = append(inputs, "x"+string(r)+"y")
		}
	}
	var got []string
	if err := pool.QueryRow(t.Context(), `SELECT array_agg(public.fold_search_diacritics(s) ORDER BY ord)
		FROM unnest($1::text[]) WITH ORDINALITY AS u(s, ord)`, inputs).Scan(&got); err != nil {
		t.Fatal(err)
	}
	for i, input := range inputs {
		if want := foldSearchDiacritics(input); got[i] != want {
			t.Errorf("fold_search_diacritics(%q) = %q, Go folds it to %q", input, got[i], want)
		}
	}
}

// seedRankingWindowExtras adds the candidates TestRankingWindowIDsMatchCursorPagesDB
// needs beside the search fixture: "hidden", a movie in a second library, and
// "edition-1" and "edition-2", two ebook editions of one work in library.
func seedRankingWindowExtras(t *testing.T, pool *pgxpool.Pool, library int, id func(string) string) {
	t.Helper()
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var hiddenLibrary int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movie',$1,true) RETURNING id`, id("hidden-library")).Scan(&hiddenLibrary); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM literary_works WHERE work_id=$1`, id("work"))
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, hiddenLibrary)
	})
	exec(`INSERT INTO media_items(content_id,type,title,year) VALUES($1,'movie','Hidden Harbor',2000)`, id("hidden"))
	exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, id("hidden"), hiddenLibrary)
	exec(`INSERT INTO literary_works(work_id,canonical_title,normalized_title) VALUES($1,'Harbor Lights','harbor lights')`, id("work"))
	for _, name := range []string{"edition-1", "edition-2"} {
		exec(`INSERT INTO media_items(content_id,type,title,year) VALUES($1,'ebook','Harbor Lights',2000)`, id(name))
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, id(name), library)
		exec(`INSERT INTO literary_work_items(work_id,content_id,format_type,link_source) VALUES($1,$2,'ebook','manual')`, id("work"), id(name))
	}
}

// TestRankingWindowIDsMatchCursorPagesDB keeps the id-only read behind
// filterRankingWindow (PreviewCursorIDs) in step with PreviewCursorPage: the
// same ids in the same order with the same continuation cursors, across sorts,
// scopes, work grouping, and access, on one page and across many. Both reads
// share one executor, so filterRankingWindow's ids are also checked against
// the expected window: a relevance sort keeps the provider's order, work
// grouping keeps the first-ranked edition of a work, and a rule group drops a
// candidate from a library the caller cannot open.
func TestRankingWindowIDsMatchCursorPagesDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	library, id := seedSearchRelevanceFixture(t, pool)
	seedRankingWindowExtras(t, pool, library, id)
	ctx := t.Context()
	window := []string{"dexter-pilot", "godfather", "edition-2", "good-place", "palace", "godfather-2", "hidden", "dexter", "star-wars", "shogun", "missing", "dark-place", "edition-1", "star-wars-rebels", "dexter-new-blood"}
	var ids []string
	for _, name := range window {
		ids = append(ids, id(name))
	}
	// expect returns the window's ids in provider order without the
	// nonexistent candidate and the names in drop.
	expect := func(drop ...string) []string {
		var out []string
		for _, name := range window {
			if name != "missing" && !slices.Contains(drop, name) {
				out = append(out, id(name))
			}
		}
		return out
	}
	p := &MeilisearchSearchProvider{itemRepo: NewItemRepository(pool)}
	sorted := func(field, order string) QueryDefinition {
		return QueryDefinition{Sort: QuerySort{Field: field, Order: order}}
	}
	inLibrary := sorted(defaultSortField, "desc")
	inLibrary.LibraryIDs = []int{library}
	harbor := QueryDefinition{Groups: []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "title", Op: "contains", Value: "Harbor"}}}}}
	allowed := AccessFilter{AllowedLibraryIDs: []int{library}}
	notMovies := []string{"dexter-pilot", "edition-1", "edition-2", "good-place", "dexter", "shogun", "star-wars-rebels", "dexter-new-blood"}
	for _, tc := range []struct {
		name string
		req  CatalogSearchRequest
		// want is in order for a relevance sort and a set otherwise.
		want []string
	}{
		{"relevance", CatalogSearchRequest{}, expect()},
		{"relevance grouped by work", CatalogSearchRequest{GroupByWork: true}, expect("edition-1")},
		// Rule groups apply the caller's access inside the window.
		{"relevance with a rule in one allowed library", CatalogSearchRequest{Definition: harbor, Access: allowed}, []string{id("edition-2"), id("edition-1")}},
		{"title descending", CatalogSearchRequest{Definition: sorted(querySortTitle, "desc")}, expect()},
		{"year", CatalogSearchRequest{Definition: sorted(querySortYear, querySortAsc)}, expect()},
		{"movie scope", CatalogSearchRequest{Definition: QueryDefinition{MediaScope: "movie"}}, expect(notMovies...)},
		// Without rule groups the window keeps every candidate: the
		// Meilisearch filter, page hydration, and the seek boundary apply
		// access instead.
		{"date added in one allowed library", CatalogSearchRequest{Definition: inLibrary, Access: allowed}, expect()},
	} {
		got, err := p.filterRankingWindow(ctx, tc.req, ids)
		if err != nil {
			t.Fatalf("%s: filterRankingWindow: %v", tc.name, err)
		}
		if tc.req.Definition.Sort.Field == "" {
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s: filterRankingWindow = %v, want %v", tc.name, got, tc.want)
			}
		} else if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(tc.want))) {
			t.Errorf("%s: filterRankingWindow = %v, want the ids %v", tc.name, got, tc.want)
		}
		executor, def, access, err := p.rankingWindowExecutor(tc.req, ids)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for _, limit := range []int{2, cursorPageMax} {
			var pageIDs, idIDs []string
			var pageNext, idNext []*QueryCursor
			for after := (*QueryCursor)(nil); ; {
				page, err := executor.PreviewCursorPage(ctx, def, access, limit, after, false)
				if err != nil {
					t.Fatalf("%s/%d: PreviewCursorPage: %v", tc.name, limit, err)
				}
				for _, item := range page.Items {
					pageIDs = append(pageIDs, item.ContentID)
				}
				if pageNext = append(pageNext, page.Next); !page.HasMore {
					break
				}
				after = page.Next
			}
			for after := (*QueryCursor)(nil); ; {
				page, err := executor.PreviewCursorIDs(ctx, def, access, limit, after)
				if err != nil {
					t.Fatalf("%s/%d: PreviewCursorIDs: %v", tc.name, limit, err)
				}
				idIDs = append(idIDs, page.IDs...)
				if idNext = append(idNext, page.Next); !page.HasMore {
					break
				}
				after = page.Next
			}
			if len(pageIDs) < 2 {
				t.Fatalf("%s/%d: fixture matched %d ids; the comparison needs a real window", tc.name, limit, len(pageIDs))
			}
			if !slices.Equal(idIDs, pageIDs) {
				t.Errorf("%s/%d: ids = %v, want %v", tc.name, limit, idIDs, pageIDs)
			}
			if !reflect.DeepEqual(idNext, pageNext) {
				t.Errorf("%s/%d: continuation cursors differ", tc.name, limit)
			}
		}
	}
}
