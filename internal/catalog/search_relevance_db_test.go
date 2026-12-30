package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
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
	t.Run("a whole title word breaks a tie with an alias prefix", func(t *testing.T) {
		// The sort title and the alias both match in the second of three
		// words. Five hits keep even a one-row page on the FTS path.
		want := ids("blue-river", "amber", "umber-riverstone", "verdant-riverboat", "winter-riverbed")
		if got := search(t, "river"); !slices.Equal(got, want) {
			t.Errorf("results = %v, want %v", got, want)
		}
		// Without item types, the first page takes its own path, which skips
		// episodes. Later pages must continue from its cursor.
		for _, itemTypes := range [][]string{{"movie"}, nil} {
			if got := searchPages(t, repo, "river", itemTypes, filter); !slices.Equal(got, want) {
				t.Errorf("one row per page of types %v = %v, want %v", itemTypes, got, want)
			}
		}
	})
	t.Run("pages match one page", func(t *testing.T) {
		// "The Godfather Part II" and the four-word alias tie at rank 1/5,
		// which a real rank could not carry across a page boundary.
		for _, query := range []string{"the godfather", "star wars", "the god place", "dexter"} {
			if got, want := searchPages(t, repo, query, nil, filter), search(t, query); !slices.Equal(got, want) {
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
	t.Run("a lone three-letter word matches as a complete word", func(t *testing.T) {
		episodes := ids("bts-finale", "bts-pilot", "bts-special")
		for _, tc := range []struct {
			query string
			types []string
			want  []string
		}{
			{"BTS", nil, append(ids("bts", "bts-year", "bts-live", "break-the-silence", "road-to-bts", "btsx-alias"), episodes...)},
			// One library and only episodes: the first page comes from the
			// exact-title tier, a later one from the general query.
			{"BTS", []string{"episode"}, episodes},
			{"bt", nil, nil},
			// "The" alone would match a quarter of a catalog.
			{"the", nil, ids("the")},
		} {
			page, err := repo.SearchCursorPage(ctx, tc.query, tc.types, 1, nil, filter, true)
			if err != nil {
				t.Fatal(err)
			}
			if got := searchPages(t, repo, tc.query, tc.types, filter); !slices.Equal(got, tc.want) || page.Total != len(tc.want) {
				t.Errorf("%q in %v = %v with total %d, want %v", tc.query, tc.types, got, page.Total, tc.want)
			}
		}
	})
}

// searchPages collects a search one result per cursor page.
func searchPages(t *testing.T, repo *ItemRepository, query string, itemTypes []string, filter AccessFilter) []string {
	t.Helper()
	var ids []string
	var after *SearchCursor
	for range 50 {
		page, err := repo.SearchCursorPage(t.Context(), query, itemTypes, 1, after, filter, false)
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
		{"the", "movie", "The", ""},
		{"bts", "movie", "BTS", ""},
		{"bts-year", "movie", "BTS (2000)", ""},
		{"bts-live", "movie", "BTS Comeback Live", ""},
		{"break-the-silence", "movie", "Break Silence", "BTS Break the Silence: The Movie"},
		{"road-to-bts", "movie", "Road to BTS", ""},
		{"btsx", "movie", "BTSX Files", ""},
		{"btsx-alias", "movie", "BTSX", "Another Road to BTS"},
		{"amber", "movie", "Amber Skies", "A Riverboat (2001)"},
		{"blue-river", "movie", "The Blue River Story", ""},
		{"umber-riverstone", "movie", "Umber Riverstone Road", ""},
		{"verdant-riverboat", "movie", "Verdant Riverboat Dawn", ""},
		{"winter-riverbed", "movie", "Winter Riverbed Song", ""},
	} {
		exec(`INSERT INTO media_items(content_id,type,title,year) VALUES($1,$2,$3,2000)`, id(item.name), item.kind, item.title)
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, id(item.name), library)
		if item.alias != "" {
			addAlias(item.name, item.alias)
		}
	}
	exec(`UPDATE media_items SET sort_title = 'blue river story' WHERE content_id = $1`, id("blue-river"))
	// By whole-query similarity to "lantrn harbor", these short aliases outrank
	// the item's long alias, the only one with both words.
	for _, alias := range []string{"Harbor", "The Harbor", "Old Harbor", "Harbor Days"} {
		addAlias("harbor-tales", alias)
	}
	for i, episode := range []struct{ name, series, title string }{
		{"dexter-pilot", "dexter", "Dexter"},
		{"bts-pilot", "shogun", "BTS"},
		{"bts-finale", "shogun", "BTS"},
		{"bts-special", "shogun", "BTS Special"},
	} {
		exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,$3,$4)`, id(episode.name), id(episode.series), i+1, episode.title)
		exec(`INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at) VALUES($1,$2,NOW())`, id(episode.name), library)
	}
	return library, id
}

// TestSearchNamePrefixNarrowsTextSearchDB checks that name_prefix keeps
// exactly the titles the same search lists under that letter without it, "#"
// included, over every page. Each case applies the prefix in a different place:
// the ranked rows, the sorted query, the typo matches, work groups, and
// Meilisearch's ranking window. A rule must leave it out of the matching.
func TestSearchNamePrefixNarrowsTextSearchDB(t *testing.T) {
	pool := searchOptimizationPool(t, nil)
	marker := fmt.Sprintf("search-letter-%d", time.Now().UnixNano())
	var library int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders(type,name,enabled) VALUES('mixed',$1,true) RETURNING id`, marker).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, marker+"%")
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id=$1`, library)
	})
	var hits []meilisearchSearchHit
	add := func(kind, title, sortTitle, overview string) string {
		id := fmt.Sprintf("%s-%d", marker, len(hits))
		hits = append(hits, meilisearchSearchHit{ContentID: id})
		batchEquivExec(t, pool, `INSERT INTO media_items(content_id,type,title,sort_title,overview,genres,year) VALUES($1,$2,$3,$4,$5,'{Drama}',2001)`, id, kind, title, sortTitle, overview)
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, id, library)
		return id
	}
	// Five title hits keep a search off the typo path. "A" has that many, so
	// its total comes from the count query; every other letter has fewer.
	titles := []string{"Aurora Zephyr 1", "Aurora Zephyr 2", "Aurora Zephyr 3", "Aurora Zephyr 4", "Aurora Zephyr 5"}
	for _, title := range titles {
		add("movie", title, "", "")
	}
	add("movie", "1999 Zephyr", "", "")
	series := add("series", "The Zephyr", "Dawn", "")
	// Title hits suppress this overview match on PostgreSQL, so no letter may
	// bring it back. Meilisearch ranks it.
	add("movie", "Quiet Harbor", "", "zephyr zephyr zephyr")
	episode := marker + "-episode"
	hits = append(hits, meilisearchSearchHit{ContentID: episode})
	batchEquivExec(t, pool, `INSERT INTO episodes(content_id,series_id,season_number,episode_number,title,sort_title) VALUES($1,$2,1,1,'Begins Zephyr','Fable')`, episode, series)
	batchEquivExec(t, pool, `INSERT INTO episode_libraries(episode_id,media_folder_id,first_seen_at) VALUES($1,$2,NOW())`, episode, library)

	response, err := json.Marshal(meilisearchSearchResponse{Hits: hits})
	if err != nil {
		t.Fatal(err)
	}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/settings"):
			_, _ = w.Write([]byte(`{"pagination":{"maxTotalHits":1000}}`))
		case r.URL.Path == "/multi-search":
			_, _ = fmt.Fprintf(w, `{"results":[%s,%s]}`, response, response)
		default:
			_, _ = w.Write(response)
		}
	}))
	t.Cleanup(index.Close)
	provider, err := NewMeilisearchSearchProvider(NewItemRepository(pool), nil, nil, MeilisearchProviderConfig{URL: index.URL})
	if err != nil {
		t.Fatal(err)
	}
	provider.stateRepo = fakeMeilisearchIndexStateStore{state: SearchIndexState{
		ActiveIndexUID: "letters",
		SchemaVersion:  catalogSearchMeilisearchSchemaVersion(provider.config.Embedder, provider.config.IndexTypes, false, false),
	}}
	postgres := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool))
	meilisearch := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).WithSearchProvider(provider)

	matches := append([]string{"1999 Zephyr", "Dawn", "Fable"}, titles...)
	// Typo matching reads media items only, never episodes.
	typoMatches := append([]string{"1999 Zephyr", "Dawn"}, titles...)
	access := AccessFilter{AllowedLibraryIDs: []int{library}}
	for _, tc := range []struct {
		name, query string
		resolver    *CatalogResolver
		grouped     bool
		want        []string
	}{
		{name: "relevance", query: "q=zephyr", resolver: postgres, want: matches},
		{name: "title order", query: "q=zephyr&sort=title", resolver: postgres, want: matches},
		{name: "genre rule", query: "q=zephyr&genre=Drama", resolver: postgres, want: matches},
		{name: "grouped by work", query: "q=zephyr", resolver: postgres, grouped: true, want: matches},
		{name: "unfinished word", query: "q=aurora+ze", resolver: postgres, want: titles},
		{name: "exact title", query: "q=the+zephyr", resolver: postgres, want: []string{"Dawn"}},
		{name: "typo", query: "q=zephir", resolver: postgres, want: typoMatches},
		{name: "Meilisearch", query: "q=zephyr", resolver: meilisearch, want: append([]string{"Quiet Harbor"}, matches...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The empty prefix lists the whole search. "B" and "T" start raw
			// titles that file under their sort title instead.
			for _, prefix := range []string{"", "a", "b", "f", "q", "t", "#"} {
				values, err := url.ParseQuery(tc.query)
				if err != nil {
					t.Fatal(err)
				}
				req, err := ParseCatalogRequest(values)
				if err != nil {
					t.Fatal(err)
				}
				req.NamePrefix, req.GroupByWork = prefix, tc.grouped
				want := []string{}
				for _, key := range tc.want {
					if prefix == "" || letterOf(key) == strings.ToUpper(prefix) {
						want = append(want, key)
					}
				}
				slices.Sort(want)
				if got := slices.Sorted(slices.Values(orderedTitleKeys(t, tc.resolver, req, access))); !slices.Equal(got, want) {
					t.Errorf("name_prefix=%q listed %q, want %q", prefix, got, want)
				}
				req.CursorPaging, req.Limit = true, 1
				page, err := tc.resolver.Resolve(t.Context(), req, access)
				if err != nil {
					t.Fatal(err)
				}
				if page.TotalExact && page.Total != len(want) {
					t.Errorf("name_prefix=%q total = %d, want %d", prefix, page.Total, len(want))
				}
			}
		})
	}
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
