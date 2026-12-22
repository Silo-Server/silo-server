package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// TestOriginalLanguagesDB checks that viewers with limited libraries or
// content get exactly the languages of the titles they can see.
func TestOriginalLanguagesDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("languages-%d-", time.Now().UnixNano())
	libraries := map[string]int{}
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE name LIKE $1`, prefix+"%")
	})
	for _, name := range []string{"main", "small", "adult", "empty"} {
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, prefix+name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		libraries[name] = id
	}
	add := func(language, rating, library string, titles int) {
		t.Helper()
		id := prefix + language + "-" + library + "-"
		age, _ := access.AgeForCeiling(rating)
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, original_language, content_rating, content_rating_age, overview)
			SELECT $1 || n, 'movie', $1 || n, $2, $3, $4, repeat(md5(n::text), 30) FROM generate_series(1, $5::int) n`, id, prefix+language, rating, age, titles)
		if library != "" {
			batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id)
				SELECT content_id, $2 FROM media_items WHERE content_id LIKE $1`, id+"%", libraries[library])
		}
	}
	add("en", "PG", "main", 60)
	add("en", "PG", "small", 1)
	add("en ", "PG", "small", 1) // Stored with a stray space, suggested once.
	add("ja", "PG", "small", 1)
	add("fr", "R", "main", 2)
	add("sv", "PG", "adult", 2)
	add("de", "PG", "", 1)
	batchEquivExec(t, pool, `VACUUM (ANALYZE) media_items, media_item_libraries`)

	repo := NewBrowseRepository(pool)
	for name, tc := range map[string]struct {
		filters BrowseFilters
		want    []string
	}{
		"every library":          {BrowseFilters{}, []string{"en", "fr", "ja", "sv"}},
		"allowed library":        {BrowseFilters{LibraryIDs: []int{libraries["main"]}}, []string{"en", "fr"}},
		"small allowed library":  {BrowseFilters{LibraryIDs: []int{libraries["small"]}}, []string{"en", "ja"}},
		"empty allowed library":  {BrowseFilters{LibraryIDs: []int{libraries["empty"]}}, nil},
		"no allowed library":     {BrowseFilters{LibraryIDs: []int{}}, nil},
		"hidden library":         {BrowseFilters{DisabledLibraryIDs: []int{libraries["adult"]}}, []string{"en", "fr", "ja"}},
		"hidden main library":    {BrowseFilters{DisabledLibraryIDs: []int{libraries["main"]}}, []string{"en", "ja", "sv"}},
		"content limit":          {BrowseFilters{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}, []string{"en", "ja", "sv"}},
		"content limit, library": {BrowseFilters{LibraryIDs: []int{libraries["main"]}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}, []string{"en"}},
	} {
		listed, err := repo.ListOriginalLanguages(ctx, tc.filters)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got []string
		for _, language := range listed {
			if code, ok := strings.CutPrefix(language, prefix); ok {
				got = append(got, code)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: languages = %v, want %v", name, got, tc.want)
		}
	}
}

// statementRecorder keeps the statements a pool sends.
type statementRecorder struct{ sent []pgx.TraceQueryStartData }

func (r *statementRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.sent = append(r.sent, data)
	return ctx
}

func (*statementRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestOriginalLanguagesCostDB pins what ListOriginalLanguages reads for each
// kind of viewer against listing the languages of every title they can see:
// far less for a viewer who can see most of the catalog, no more for one who
// can see little of it, and little more where the search by language fails.
func TestOriginalLanguagesCostDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	recorder := &statementRecorder{}
	config := pool.Config()
	config.MaxConns = 1
	config.ConnConfig.Tracer = recorder
	recorded, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(recorded.Close)

	prefix := fmt.Sprintf("language-cost-%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		batchEquivExec(t, pool, `DELETE FROM media_folders WHERE name LIKE $1`, prefix+"%")
	})
	// Half the titles are English and the rest share 30 languages. Every title
	// in one of those is rated R, and all others PG-13.
	batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, original_language, content_rating, content_rating_age, overview)
		SELECT $1 || n, 'movie', 't', CASE WHEN n % 2 = 0 THEN 'en' ELSE 'l' || n % 60 END, 'PG-13', 13, repeat(md5(n::text), 25) FROM generate_series(1, 20000) n`, prefix)
	batchEquivExec(t, pool, `UPDATE media_items SET content_rating = 'R', content_rating_age = 17 WHERE content_id LIKE $1 AND original_language = 'l33'`, prefix+"%")
	libraries := map[string]int{}
	for name, titles := range map[string]string{
		"main":  `TRUE`,
		"kids":  `n % 25 = 0 OR n % 1000 = 1`,
		"few":   `n IN (4, 7, 11, 100, 5000)`,
		"anime": `original_language = 'l31'`,
		// The search checks the first titles of a language, and gives up
		// after five languages without a match. This library has the last
		// title of one of those five, and of the last language.
		"english": `original_language = 'en' OR n IN (19931, 19979)`,
	} {
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, prefix+name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		libraries[name] = id
		batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id)
			SELECT content_id, $2 FROM (SELECT content_id, original_language, substr(content_id, length($1) + 1)::int AS n FROM media_items WHERE content_id LIKE $1 || '%') titles
			WHERE `+titles, prefix, id)
	}
	batchEquivExec(t, pool, `VACUUM (ANALYZE) media_items, media_item_libraries`)

	pages := func(list func(*BrowseRepository) ([]string, error)) (read int, languages []string) {
		t.Helper()
		recorder.sent = nil
		languages, err := list(NewBrowseRepository(recorded))
		if err != nil {
			t.Fatal(err)
		}
		for _, statement := range recorder.sent {
			if strings.HasPrefix(statement.SQL, "EXPLAIN ") {
				continue // It reads no title.
			}
			var raw []byte
			if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+statement.SQL, statement.Args...).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var plan []struct {
				Plan struct {
					Hit  int `json:"Shared Hit Blocks"`
					Read int `json:"Shared Read Blocks"`
				}
			}
			if err := json.Unmarshal(raw, &plan); err != nil {
				t.Fatal(err)
			}
			read += plan[0].Plan.Hit + plan[0].Plan.Read
		}
		return read, languages
	}
	for name, tc := range map[string]struct {
		filters BrowseFilters
		// ListOriginalLanguages may read this share of what the listing reads,
		// and this many pages besides.
		share float64
		extra int
		// hidden is a language of which the viewer can see no title.
		hidden string
	}{
		"every library":                  {BrowseFilters{}, 0.2, 0, ""},
		"main library":                   {BrowseFilters{LibraryIDs: []int{libraries["main"]}}, 0.2, 0, ""},
		"kids library hidden":            {BrowseFilters{DisabledLibraryIDs: []int{libraries["kids"]}}, 0.2, 0, ""},
		"kids library":                   {BrowseFilters{LibraryIDs: []int{libraries["kids"]}}, 1, 10, ""},
		"library of 5 titles":            {BrowseFilters{LibraryIDs: []int{libraries["few"]}}, 1, 10, ""},
		"main library hidden":            {BrowseFilters{DisabledLibraryIDs: []int{libraries["main"]}}, 1, 10, ""},
		"content limit no title meets":   {BrowseFilters{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}, 1, 10, ""},
		"content limit hides language":   {BrowseFilters{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}, 0.5, 0, "l33"},
		"library with a language hidden": {BrowseFilters{DisabledLibraryIDs: []int{libraries["anime"]}}, 0.5, 0, "l31"},
		"large library in one language":  {BrowseFilters{LibraryIDs: []int{libraries["english"]}}, 1, 600, ""},
	} {
		listing, want := pages(func(r *BrowseRepository) ([]string, error) {
			return r.listDistinctScalarColumn(ctx, "original_language", tc.filters)
		})
		read, got := pages(func(r *BrowseRepository) ([]string, error) { return r.ListOriginalLanguages(ctx, tc.filters) })
		t.Logf("%-30s listing reads %6d pages, ListOriginalLanguages %6d", name, listing, read)
		if !slices.Equal(got, want) {
			t.Errorf("%s: languages = %v, want %v", name, got, want)
		}
		if tc.hidden != "" && slices.Contains(got, tc.hidden) {
			t.Errorf("%s: languages = %v, which has %s, though the viewer can see no title in it", name, got, tc.hidden)
		}
		if limit := int(tc.share*float64(listing)) + tc.extra; read > limit {
			t.Errorf("%s: read %d pages, want at most %d; the listing reads %d", name, read, limit, listing)
		}
	}
}
