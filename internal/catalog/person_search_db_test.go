package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

// TestJellyfinPersonReadsMatchNativeVisibilityPostgres pins the Jellyfin
// person reads (SearchVisibleWithOptions, SearchVisible, EnsureAccessible) to
// the native person-detail rule (GetVisible) on one fixture: an episode credit
// counts when the viewer can see the parent series, and hidden-library,
// rating-limited and disabled-library people stay hidden. The Jellyfin reads
// count only video credits, so an ebook-only author is the one person native
// detail shows and they do not.
func TestJellyfinPersonReadsMatchNativeVisibilityPostgres(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	prefix := "person-jf-" + uuid.NewString()
	baseID := time.Now().UnixNano()
	const (
		movieCast = iota
		seriesCast
		guestStar
		hiddenLibraryOnly
		aboveLimitOnly
		matureGuestStar
		visibleAndHidden
		ebookAuthor
		orphanGuestStar
		peopleCount
	)
	ids := make([]int64, peopleCount)
	var movies, tv, hidden int
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DELETE FROM item_people WHERE person_id = ANY($1)`, ids)
		_, _ = pool.Exec(cleanup, `DELETE FROM people WHERE id = ANY($1)`, ids)
		_, _ = pool.Exec(cleanup, `DELETE FROM episodes WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{movies, tv, hidden})
	})
	for _, library := range []struct {
		kind string
		id   *int
	}{{"movies", &movies}, {"tv", &tv}, {"movies", &hidden}} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES($1,$2,true) RETURNING id`, library.kind, prefix).Scan(library.id); err != nil {
			t.Fatal(err)
		}
	}
	item := func(suffix, itemType, rating string, libraries ...int) string {
		t.Helper()
		contentID := prefix + "-" + suffix
		exec(`INSERT INTO media_items(content_id,type,title,content_rating,content_rating_age) VALUES($1,$2,'Synthetic title',$3,$4)`, contentID, itemType, rating, access.StoredRating(rating))
		for _, library := range libraries {
			exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, contentID, library)
		}
		return contentID
	}
	episode := func(suffix, seriesID string, libraries ...int) string {
		t.Helper()
		contentID := item(suffix, "episode", "", libraries...)
		if seriesID != "" {
			exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title) VALUES($1,$2,1,1,'Synthetic episode')`, contentID, seriesID)
		}
		return contentID
	}
	movie := item("movie", "movie", "PG", movies)
	matureMovie := item("mature-movie", "movie", "R", movies)
	hiddenMovie := item("hidden-movie", "movie", "PG", hidden)
	series := item("series", "series", "TV-PG", tv)
	matureSeries := item("mature-series", "series", "TV-MA", tv)
	// The guest star's episode carries its own movies-library membership, which
	// must not count: an episode credit belongs to its series' libraries.
	guestEpisode := episode("episode", series, movies)
	matureEpisode := episode("mature-episode", matureSeries)
	orphanEpisode := episode("orphan-episode", "", tv)
	ebook := item("ebook", "ebook", "", movies)
	credits := map[int][]string{
		movieCast:         {movie},
		seriesCast:        {series},
		guestStar:         {guestEpisode},
		hiddenLibraryOnly: {hiddenMovie},
		aboveLimitOnly:    {matureMovie},
		matureGuestStar:   {matureEpisode},
		visibleAndHidden:  {movie, hiddenMovie},
		ebookAuthor:       {ebook},
		orphanGuestStar:   {orphanEpisode},
	}
	creditID := baseID
	for i := range ids {
		ids[i] = baseID + int64(i)
		exec(`INSERT INTO people(id,name) VALUES($1,$2)`, ids[i], fmt.Sprintf("%c %s", 'A'+i, prefix))
		for _, contentID := range credits[i] {
			exec(`INSERT INTO item_people(id,content_id,person_id,kind) VALUES($1,$2,$3,1)`, creditID, contentID, ids[i])
			creditID++
		}
	}
	people := func(indexes ...int) []int64 {
		out := []int64{}
		for _, i := range indexes {
			out = append(out, ids[i])
		}
		return out
	}

	repo := NewPersonRepository(pool)
	search := func(opts PersonSearchOptions) []int64 {
		t.Helper()
		opts.Term, opts.Limit, opts.IncludeTotal = prefix, 100, true
		found, total, err := repo.SearchVisibleWithOptions(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]int64, len(found))
		for i, p := range found {
			got[i] = p.ID
		}
		if total != len(got) {
			t.Fatalf("%+v: total %d for %d people", opts, total, len(got))
		}
		return got
	}
	ceiling := access.MaturityLimits{MaxContentRating: "PG-13"}
	for _, tc := range []struct {
		name   string
		filter AccessFilter
		want   []int64
	}{
		{"admin", AccessFilter{}, people(movieCast, seriesCast, guestStar, hiddenLibraryOnly, aboveLimitOnly, matureGuestStar, visibleAndHidden)},
		{"allowed libraries", AccessFilter{AllowedLibraryIDs: []int{movies, tv}}, people(movieCast, seriesCast, guestStar, aboveLimitOnly, matureGuestStar, visibleAndHidden)},
		{"disabled library", AccessFilter{DisabledLibraryIDs: []int{hidden}}, people(movieCast, seriesCast, guestStar, aboveLimitOnly, matureGuestStar, visibleAndHidden)},
		{"rating limit", AccessFilter{AllowedLibraryIDs: []int{movies, tv}, MaturityLimits: ceiling}, people(movieCast, seriesCast, guestStar, visibleAndHidden)},
		{"no libraries", AccessFilter{AllowedLibraryIDs: []int{}}, people()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := search(PersonSearchOptions{Filter: tc.filter}); !slices.Equal(got, tc.want) {
				t.Fatalf("Jellyfin people = %v, want %v", got, tc.want)
			}
			listed := make(map[int64]bool, len(tc.want))
			for _, id := range tc.want {
				listed[id] = true
			}
			for i, id := range ids {
				native, nativeErr := repo.GetVisible(ctx, id, tc.filter)
				if nativeErr != nil && !errors.Is(nativeErr, pgx.ErrNoRows) {
					t.Fatal(nativeErr)
				}
				// Only the ebook author's credit lies outside the Jellyfin reads.
				if nativeVisible := nativeErr == nil && native.ID == id; nativeVisible != listed[id] && i != ebookAuthor {
					t.Fatalf("person %d: native detail visible=%v, Jellyfin people listed=%v", i, nativeVisible, listed[id])
				}
				err := repo.EnsureAccessible(ctx, id, tc.filter)
				if (err == nil) != listed[id] || err != nil && !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("person %d: EnsureAccessible = %v, listed %v", i, err, listed[id])
				}
				byName, _, err := repo.SearchVisible(ctx, fmt.Sprintf("%c %s", 'A'+i, prefix), true, 1, 0, tc.filter, false)
				if err != nil || (len(byName) == 1) != listed[id] {
					t.Fatalf("person %d: exact name lookup %+v, %v; listed %v", i, byName, err, listed[id])
				}
			}
			if _, err := repo.GetVisible(ctx, ids[ebookAuthor], tc.filter); tc.name == "admin" && err != nil {
				t.Fatalf("native detail hides the ebook author from an admin: %v", err)
			}
		})
	}

	restricted := AccessFilter{AllowedLibraryIDs: []int{movies, tv}, MaturityLimits: ceiling}
	for _, tc := range []struct {
		name string
		opts PersonSearchOptions
		want []int64
	}{
		{"tv library holds series cast and guest stars", PersonSearchOptions{LibraryID: tv}, people(seriesCast, guestStar, matureGuestStar)},
		{"movies library ignores the episode's own membership", PersonSearchOptions{LibraryID: movies}, people(movieCast, aboveLimitOnly, visibleAndHidden)},
		{"series holds its guest stars", PersonSearchOptions{ContentID: series}, people(seriesCast, guestStar)},
		{"episode holds its own credits", PersonSearchOptions{ContentID: guestEpisode}, people(guestStar)},
		{"movie", PersonSearchOptions{ContentID: movie}, people(movieCast, visibleAndHidden)},
		{"hidden movie for admin", PersonSearchOptions{ContentID: hiddenMovie}, people(hiddenLibraryOnly, visibleAndHidden)},
		{"rating limit within the tv library", PersonSearchOptions{LibraryID: tv, Filter: restricted}, people(seriesCast, guestStar)},
		{"rating limit on a mature series", PersonSearchOptions{ContentID: matureSeries, Filter: restricted}, people()},
		{"hidden library under an allowlist", PersonSearchOptions{LibraryID: hidden, Filter: restricted}, people()},
		{"hidden movie under an allowlist", PersonSearchOptions{ContentID: hiddenMovie, Filter: restricted}, people()},
		{"name bound", PersonSearchOptions{NameStartsWith: "c", Filter: restricted}, people(guestStar)},
		{"name range", PersonSearchOptions{NameStartsWithOrGreater: "b", NameLessThan: "d", Filter: restricted}, people(seriesCast, guestStar)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := search(tc.opts); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("search pages walk person IDs, each page in name order", func(t *testing.T) {
		// The first three IDs now sort as B, C, Z. The first page must
		// drop C (the extra ID), keeping B and Z in that order.
		exec(`UPDATE people SET name = $2 WHERE id = $1`, ids[movieCast], "Z "+prefix)
		defer exec(`UPDATE people SET name = $2 WHERE id = $1`, ids[movieCast], "A "+prefix)
		// A page with more matches after it reports one more than it
		// reached, so a client asks for the next page; the full last page
		// and the empty page after it are exact.
		for _, tc := range []struct {
			offset, total int
			want          []int64
		}{
			{0, 3, people(seriesCast, movieCast)},
			{2, 4, people(guestStar, visibleAndHidden)},
			{4, 4, people()},
		} {
			page, total, err := repo.SearchVisibleWithOptions(ctx, PersonSearchOptions{Term: prefix, Limit: 2, Offset: tc.offset, Filter: restricted, IncludeTotal: true})
			if err != nil {
				t.Fatal(err)
			}
			got := []int64{}
			for _, p := range page {
				got = append(got, p.ID)
			}
			if total != tc.total || !slices.Equal(got, tc.want) {
				t.Fatalf("offset %d: page %+v, total %d", tc.offset, page, total)
			}
		}
	})
	t.Run("a one-letter term matches the start of a word", func(t *testing.T) {
		// Every fixture name holds an "e" in "person", but only the person
		// lettered E has a word starting with it.
		filter := AccessFilter{AllowedLibraryIDs: []int{movies, tv}}
		page, total, err := repo.SearchVisibleWithOptions(ctx, PersonSearchOptions{Term: "e", Limit: 20, Filter: filter, IncludeTotal: true})
		if err != nil {
			t.Fatal(err)
		}
		if total != 1 || len(page) != 1 || page[0].ID != ids[aboveLimitOnly] {
			t.Fatalf("page %+v, total %d", page, total)
		}
	})
	t.Run("a two-character Chinese or Korean term still matches inside a name", func(t *testing.T) {
		// These names run together, so the given name follows the family
		// name with no space before it.
		filter := AccessFilter{AllowedLibraryIDs: []int{movies, tv}}
		for i, tc := range []struct{ name, term string }{{"王小明", "小明"}, {"김민수", "민수"}} {
			personID := baseID + 500 + int64(i)
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM item_people WHERE person_id = $1`, personID)
				_, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE id = $1`, personID)
			})
			exec(`INSERT INTO people(id,name) VALUES($1,$2)`, personID, tc.name)
			exec(`INSERT INTO item_people(id,content_id,person_id,kind) VALUES($1,$2,$1,1)`, personID, movie)
			page, _, err := repo.SearchVisibleWithOptions(ctx, PersonSearchOptions{Term: tc.term, Limit: 20, Filter: filter})
			if err != nil {
				t.Fatal(err)
			}
			if len(page) != 1 || page[0].ID != personID {
				t.Fatalf("%s: page %+v", tc.term, page)
			}
		}
	})
	t.Run("a search inside one item counts exactly", func(t *testing.T) {
		// Both the count and the page need to work without a description cache.
		cfg := pool.Config()
		cfg.ConnConfig.DescriptionCacheCapacity = 0
		uncached, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer uncached.Close()
		page, total, err := NewPersonRepository(uncached).SearchVisibleWithOptions(ctx, PersonSearchOptions{Term: prefix, ContentID: movie, Limit: 1, Offset: 1, IncludeTotal: true})
		if err != nil {
			t.Fatal(err)
		}
		if total != 2 || len(page) != 1 || page[0].ID != ids[visibleAndHidden] {
			t.Fatalf("page %+v, total %d", page, total)
		}
	})
	t.Run("search terms match literal punctuation", func(t *testing.T) {
		literalName := `Actor %_ _ a_c A\B`
		otherName := "Actor Garcia Aab AB"
		exec("UPDATE people SET name = $1 WHERE id = $2", literalName, ids[movieCast])
		exec("UPDATE people SET name = $1 WHERE id = $2", otherName, ids[visibleAndHidden])

		for _, term := range []string{"%", "_", "%_", "a_c", `a\b`} {
			for _, contentID := range []string{"", movie} {
				page, total, err := repo.SearchVisibleWithOptions(ctx, PersonSearchOptions{
					Term: term, LibraryID: movies, ContentID: contentID, Limit: 20, IncludeTotal: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				names := make([]string, 0, len(page))
				for _, person := range page {
					names = append(names, person.Name)
				}
				scope := "library"
				if contentID != "" {
					scope = "item"
				}
				if total != 1 || !slices.Equal(names, []string{literalName}) {
					t.Errorf("%s search %q returned %q (total %d), want [%q] (total 1)", scope, term, names, total, literalName)
				} else {
					t.Logf("%s search %q returned %q (total %d)", scope, term, names, total)
				}
			}
		}
	})
}

// TestPersonSearchForgivesAccentsAndTyposPostgres searches invented names as a
// person would misspell them. A name typed right must not bring in its
// neighbors, and someone the viewer cannot see must neither appear nor hold
// back the people they can.
func TestPersonSearchForgivesAccentsAndTyposPostgres(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	prefix := "person-typo-" + uuid.NewString()
	baseID := time.Now().UnixNano()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var visible, hidden int
	names := map[int64]string{}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM people WHERE id = ANY($1)`, slices.Collect(maps.Keys(names)))
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{visible, hidden})
	})
	for _, library := range []*int{&visible, &hidden} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, prefix).Scan(library); err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			contentID := fmt.Sprintf("%s-%d-%d", prefix, *library, i)
			exec(`INSERT INTO media_items(content_id,type,title) VALUES($1,'movie','Synthetic title')`, contentID)
			exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, contentID, *library)
		}
	}
	for i, person := range []struct {
		name    string
		library int
		credits int
	}{
		{"Penélope Quorvane", visible, 1},
		{"Penelope Quorvane-Ild", visible, 2},
		{"Tobin Harksel", visible, 1},
		{"Idrin Ulba", visible, 1},
		{"Marlo Di Vennick", visible, 1},
		{"Leandro DiKoprio", visible, 1},
		{"Quill Schorvenegger", visible, 1},
		{"Émmet Storna", visible, 1},
		{"Emmet Storne", visible, 3},
		{"Ingmar Veltrust", visible, 1},
		{"Ingmar Veltrusk", hidden, 3},
		{"Osric Plomvane", hidden, 1},
		{"ก้อง Dravenholt", visible, 1},
		{"Robrechd Vane", visible, 1},
		{"Robrecht Ansel", hidden, 3},
		{"Robrécht Ild", hidden, 1},
		{"Róbrecht", hidden, 1},
		{"Abel Vaq", hidden, 1},
		{"Váq", hidden, 1},
	} {
		id := baseID + int64(i)*10
		names[id] = person.name
		exec(`INSERT INTO people(id,name) VALUES($1,$2)`, id, person.name)
		for credit := range person.credits {
			exec(`INSERT INTO item_people(id,content_id,person_id,kind) VALUES($1,$2,$3,1)`, id+int64(credit), fmt.Sprintf("%s-%d-%d", prefix, person.library, credit), id)
		}
	}

	// More namesakes without a visible credit than the search ranks.
	for i := range int64(maxRankedPersonMatches + 1) {
		names[baseID+1000+i] = "Robrecht"
	}
	exec(`INSERT INTO people(id,name) SELECT id, 'Robrecht Vaq ' || id FROM generate_series($1::bigint, $2::bigint) id`, baseID+1000, baseID+1000+maxRankedPersonMatches)

	repo := NewPersonRepository(pool)
	viewer := AccessFilter{AllowedLibraryIDs: []int{visible}}
	for _, tc := range []struct {
		name, query string
		filter      AccessFilter
		want        []string
	}{
		{"accents left out", "penelope quorvane", viewer, []string{"Penélope Quorvane", "Penelope Quorvane-Ild"}},
		{"accents typed", "penélope quorvane", viewer, []string{"Penélope Quorvane", "Penelope Quorvane-Ild"}},
		{"letters swapped", "tobin hakrsel", viewer, []string{"Tobin Harksel"}},
		{"letter added", "tobin harkssel", viewer, []string{"Tobin Harksel"}},
		{"short word beside a partial one", "mrlo d vennick", viewer, nil},
		{"letter left out", "tobin hrksel", viewer, []string{"Tobin Harksel"}},
		{"first letter wrong", "dobin harksel", viewer, []string{"Tobin Harksel"}},
		{"short word beside a right one", "idrin uba", viewer, []string{"Idrin Ulba"}},
		{"short word beside a wrong one", "idrn uba", viewer, nil},
		{"space left out", "marlo divennick", viewer, []string{"Marlo Di Vennick"}},
		{"space added", "leandro di koprio", viewer, []string{"Leandro DiKoprio"}},
		{"two typos in a long word", "quill schorvennger", viewer, []string{"Quill Schorvenegger"}},
		{"swap and another typo in a long word", "leandro dikorpia", viewer, []string{"Leandro DiKoprio"}},
		{"name with Thai tone marks", "ก้อง dravenhlot", viewer, []string{"ก้อง Dravenholt"}},
		{"last name alone", "schorvenneger", viewer, []string{"Quill Schorvenegger"}},
		{"most credits first, whatever the accents", "émmet stornx", viewer, []string{"Emmet Storne", "Émmet Storna"}},
		{"typed right", "emmet storne", viewer, []string{"Emmet Storne"}},
		{"words in another order", "stornx emmet", viewer, nil},
		{"nonsense", "zxqvw krtplm", viewer, nil},
		{"hidden person", "osric plomvaen", viewer, nil},
		{"hidden person for an admin", "osric plomvaen", AccessFilter{}, []string{"Osric Plomvane"}},
		{"hidden person typed right", "ingmar veltrusk", viewer, []string{"Ingmar Veltrust"}},
		{"many hidden people typed right", "robrecht", viewer, []string{"Robrechd Vane"}},
		{"accents typed in a broad query", "robrécht", AccessFilter{}, []string{"Robrécht Ild", "Róbrecht", "Robrecht Ansel"}},
		{"exact name with an accent in a broad query", "robrecht", AccessFilter{}, []string{"Róbrecht", "Robrecht Ansel", "Robrécht Ild"}},
		{"exact name with an accent in a short broad query", "vaq", AccessFilter{}, []string{"Váq", "Abel Vaq"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			native, err := repo.SearchScoped(ctx, tc.query, 20, "video", tc.filter)
			if err != nil {
				t.Fatal(err)
			}
			jellyfin, total, err := repo.SearchVisibleWithOptions(ctx, PersonSearchOptions{Term: tc.query, Limit: 20, Filter: tc.filter, IncludeTotal: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := personNames(native); !slices.Equal(got, tc.want) {
				t.Errorf("people search found %q, want %q", got, tc.want)
			}
			// The Jellyfin search first looks for the name as typed.
			if got := personNames(jellyfin); total != len(got) || len(got) > 0 != (len(tc.want) > 0) || len(got) > 0 && !slices.Contains(tc.want, got[0]) {
				t.Errorf("Jellyfin search found %q (total %d), want from %q", got, total, tc.want)
			}
		})
	}

	t.Run("Jellyfin pages through typo matches", func(t *testing.T) {
		for _, tc := range []struct {
			offset    int
			withTotal bool
			want      []string
			total     int
		}{
			{0, true, []string{"Emmet Storne"}, 2},
			{1, true, []string{"Émmet Storna"}, 2},
			{2, true, nil, 2},
			{0, false, []string{"Emmet Storne"}, 0},
			{math.MaxInt, true, nil, math.MaxInt},
		} {
			page, total, err := repo.SearchVisibleWithOptions(ctx, PersonSearchOptions{Term: "emmet stornx", Limit: 1, Offset: tc.offset, Filter: viewer, IncludeTotal: tc.withTotal})
			if err != nil {
				t.Fatal(err)
			}
			if got := personNames(page); !slices.Equal(got, tc.want) || total != tc.total {
				t.Errorf("offset %d: page %q, total %d; want %q, total %d", tc.offset, got, total, tc.want, tc.total)
			}
		}
	})
}

func personNames(people []models.Person) []string {
	var names []string
	for _, person := range people {
		names = append(names, person.Name)
	}
	return names
}
