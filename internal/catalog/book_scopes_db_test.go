package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Smart collections, Home rows and saved filters from before books existed keep
// working without a rewrite. Each definition here is one that may be stored, and
// lists books by their editions: for a viewer without limits, and for a child who
// may see only the ebook of "guarded". What hides in an edition the child may not
// see must not find the book for them, or place it in a list, except that they
// finished it: that is their own history.
func TestStoredDefinitionsListBooksDB(t *testing.T) {
	pool := collectionSortTestPool(t)
	marker := fmt.Sprintf("stored%d", time.Now().UnixNano())
	prefix := marker + "-"
	libraries, userID := seedStoredDefinitionItems(t, pool, prefix)
	resolver := NewCatalogResolver(NewBrowseRepository(pool), NewItemRepository(pool)).WithUserStoreProvider(postgresCatalogStateProvider{})

	anyone := AccessFilter{UserID: userID, ProfileID: "reader"}
	child := anyone
	child.MaxContentRating = "PG-13"

	for _, tc := range []struct {
		// stored is the definition without its libraries. A leading "row " marks
		// the older form of a Home row's config.
		stored string
		// The books and other items it lists, in any order unless it sorts.
		// "none" is no item. childSees is the same as anyone's when empty.
		want, childSees string
	}{
		// Formats, as a scope and as a rule.
		{stored: `{"media_scope":"audiobook"}`, want: "both guarded heard loose-audio", childSees: "both heard loose-audio"},
		{stored: `{"media_scope":"ebook"}`, want: "both guarded loose-ebook read"},
		{stored: `{"media_scope":"book"}`, want: "both guarded heard loose-audio loose-ebook read"},
		{stored: `row {"filter_type":"audiobook"}`, want: "both guarded heard loose-audio", childSees: "both heard loose-audio"},
		{stored: `row {"filter_type":"ebook"}`, want: "both guarded loose-ebook read"},
		{stored: rule("type", "is", `"audiobook"`), want: "both guarded heard loose-audio", childSees: "both heard loose-audio"},
		{stored: rule("type", "is", `"ebook"`), want: "both guarded loose-ebook read"},
		{stored: rule("type", "is", `"book"`), want: "both guarded heard loose-audio loose-ebook read"},
		{stored: rule("type", "is", `"movie"`), want: "film"},
		{stored: rule("type", "is_not", `"audiobook"`), want: "film loose-ebook read", childSees: "film guarded loose-ebook read"},
		{stored: rule("type", "is_not", `"movie"`), want: "both guarded heard loose-audio loose-ebook read"},
		// Two rules about formats are a test each.
		{stored: formats("", "is", "audiobook", "is", "ebook"), want: "both guarded", childSees: "both"},
		{stored: formats("", "is", "ebook", "is", "audiobook"), want: "both guarded", childSees: "both"},
		{stored: formats("audiobook", "is", "audiobook", "is", "ebook"), want: "both guarded", childSees: "both"},
		{stored: formats("ebook", "is", "book", "is_not", "audiobook"), want: "loose-ebook read", childSees: "guarded loose-ebook read"},
		{stored: formats("", "is", "audiobook", "is_not", "ebook"), want: "heard loose-audio"},
		{stored: `{"groups":[{"match":"all","rules":[{"field":"type","op":"is","value":"ebook"},{"field":"type","op":"is","value":"audiobook"},{"field":"bitrate","op":"gte","value":130}]}]}`, want: "guarded", childSees: "none"},
		{stored: `{"media_scope":"video"}`, want: "film"},

		// People and series, which a book has of its own.
		{stored: rule("author", "is", `"Ann"`), want: "both loose-ebook read"},
		{stored: scoped("audiobook", "narrator", "is", `"Nat"`), want: "heard loose-audio"},
		{stored: scoped("audiobook", "narrator", "is_not", `"Nat"`), want: "both guarded", childSees: "both"},
		{stored: rule("narrator", "is", `"Nat"`), want: "heard loose-audio"},
		// Without a scope, an ebook that has no book yet is still found by
		// anything but its series.
		{stored: rule("series", "is", `"saga"`), want: "both loose-audio"},
		{stored: scoped("audiobook", "series", "is", `"Saga"`), want: "both loose-audio"},
		{stored: scoped("ebook", "series", "is", `"Saga"`), want: "both loose-ebook"},
		{stored: scoped("ebook", "series", "is_not", `"Saga"`), want: "guarded read"},

		// Files and length, which only editions have.
		{stored: rule("audio_language", "is", `"en"`), want: "both film guarded loose-audio", childSees: "both film loose-audio"},
		{stored: rule("audio_language", "is_not", `"en"`), want: "heard loose-ebook read", childSees: "guarded heard loose-ebook read"},
		// Counted per rule, and a book that both rules find once.
		{stored: `{"groups":[{"match":"any","rules":[{"field":"audio_language","op":"is","value":"en"},{"field":"author","op":"is","value":"Ann"}]}]}`,
			want: "both film guarded loose-audio loose-ebook read", childSees: "both film loose-audio loose-ebook read"},
		{stored: scoped("audiobook", "audio_language", "is", `"de"`), want: "heard"},
		{stored: scoped("ebook", "audio_language", "is", `"en"`), want: "none"},
		{stored: scoped("ebook", "runtime", "gte", `1`), want: "none"},
		{stored: scoped("audiobook", "bitrate", "gte", `100`), want: "both guarded loose-audio", childSees: "both loose-audio"},
		{stored: scoped("audiobook", "bitrate", "between", `[50,130]`), want: "both guarded heard", childSees: "both heard"},
		{stored: `{"media_scope":"audiobook","groups":[{"match":"all","rules":[{"field":"audio_language","op":"is","value":"en"},{"field":"bitrate","op":"gt","value":200}]}]}`, want: "loose-audio"},
		{stored: rule("hdr", "is", `false`), want: "both film guarded heard loose-audio", childSees: "both film heard loose-audio"},
		{stored: rule("resolution", "is", `"2160p"`), want: "film"},
		{stored: scoped("audiobook", "runtime", "gte", `300`), want: "both guarded heard", childSees: "both heard"},
		{stored: scoped("audiobook", "runtime", "lt", `400`), want: "heard loose-audio"},
		{stored: rule("runtime", "between", `[90,400]`), want: "film heard loose-audio"},
		{stored: rule("runtime", "gte", `249.5`), want: "both film guarded heard", childSees: "both film heard"},
		{stored: rule("runtime", "gt", `250`), want: "both guarded heard", childSees: "both heard"},
		{stored: rule("runtime", "gte", `300.5`), want: "both guarded", childSees: "both"},
		{stored: rule("runtime", "lte", `299.5`), want: "film loose-audio"},
		{stored: rule("runtime", "lt", `300`), want: "film loose-audio"},
		{stored: rule("runtime", "between", `[299.5,599.5]`), want: "heard"},

		// What the profile did, with any edition.
		{stored: rule("watched", "is", `true`), want: "both film guarded heard loose-ebook"},
		{stored: rule("watched", "is", `false`), want: "loose-audio read"},
		{stored: scoped("audiobook", "watched", "is", `true`), want: "both guarded heard", childSees: "both heard"},
		{stored: scoped("audiobook", "watched", "is", `false`), want: "loose-audio"},
		{stored: scoped("ebook", "watched", "is", `false`), want: "read"},
		{stored: rule("in_progress", "is", `true`), want: "both loose-audio read"},
		{stored: rule("in_progress", "is", `false`), want: "film guarded heard loose-ebook"},
		{stored: scoped("audiobook", "in_progress", "is", `true`), want: "both loose-audio"},
		{stored: scoped("ebook", "in_progress", "is", `false`), want: "guarded loose-ebook"},
		{stored: rule("last_watched", "gt", `"2026-02-10"`), want: "film guarded heard"},
		{stored: scoped("audiobook", "last_watched", "lt", `"2026-02-10"`), want: "both loose-audio"},
		{stored: rule("favorited", "is", `true`), want: "both loose-audio"},
		{stored: scoped("ebook", "in_watchlist", "is", `true`), want: "read"},

		// Sorts. Books without a value come last, by title.
		{stored: sorted("audiobook", "author", "asc"), want: "both heard guarded loose-audio", childSees: "both heard loose-audio"},
		{stored: sorted("audiobook", "narrator", "asc"), want: "heard loose-audio both guarded", childSees: "heard loose-audio both"},
		{stored: sorted("book", "series", "asc"), want: "both loose-ebook loose-audio guarded heard read"},
		{stored: sorted("", "series", "desc"), want: "both loose-audio film guarded heard loose-ebook read"},
		{stored: sorted("audiobook", "runtime", "desc"), want: "guarded both heard loose-audio", childSees: "both heard loose-audio"},
		{stored: sorted("", "runtime", "desc"), want: "guarded both heard film loose-audio loose-ebook read", childSees: "both heard film loose-audio guarded loose-ebook read"},
		{stored: sorted("audiobook", "bitrate", "desc"), want: "loose-audio guarded both heard", childSees: "loose-audio both heard"},
		{stored: sorted("", "bitrate", "desc"), want: "film loose-audio guarded both heard loose-ebook read", childSees: "film loose-audio both heard guarded loose-ebook read"},
		{stored: sorted("book", "progress", "desc"), want: "both read loose-audio guarded heard loose-ebook"},
		{stored: sorted("", "progress", "desc"), want: "both read loose-audio film guarded heard loose-ebook"},
		{stored: sorted("book", "date_viewed", "desc"), want: "guarded heard both loose-ebook loose-audio read"},
		{stored: sorted("", "date_viewed", "asc"), want: "both heard film guarded loose-audio loose-ebook read"},
		{stored: sorted("book", "plays", "desc"), want: "heard both guarded loose-ebook loose-audio read"},
		{stored: sorted("", "plays", "desc"), want: "heard both film guarded loose-audio loose-ebook read"},
		{stored: sorted("audiobook", "added_at", "asc"), want: "both heard guarded loose-audio", childSees: "both heard loose-audio"},
		{stored: sorted("ebook", "title", "desc"), want: "read loose-ebook guarded both"},
	} {
		t.Run(tc.stored, func(t *testing.T) {
			t.Parallel()
			def := parseStoredDefinition(t, tc.stored)
			def.LibraryIDs = libraries
			for name, filter := range map[string]AccessFilter{"anyone": anyone, "child": child} {
				want := strings.Fields(tc.want)
				if name == "child" && tc.childSees != "" {
					want = strings.Fields(tc.childSees)
				}
				if slices.Equal(want, []string{"none"}) {
					want = nil
				}
				check := func(how, search string, def QueryDefinition) {
					t.Helper()
					got, total := walkStoredDefinition(t, resolver, search, def, filter)
					for i := range got {
						got[i] = strings.TrimPrefix(got[i], prefix)
					}
					if !strings.Contains(tc.stored, `"sort"`) {
						slices.Sort(got)
					}
					if !slices.Equal(got, want) || total != len(want) {
						t.Errorf("%s, %s: listed %v, counted %d, want %v", name, how, got, total, want)
					}
				}
				check("as stored", "", def)
				// A list keeps to the items there were when it was opened: the first
				// two books, here.
				early := time.Date(2026, 1, 1, 2, 30, 0, 0, time.UTC)
				listed, total := walkCatalogRequest(t, resolver, CatalogRequest{Source: CatalogSourceQuery, Query: def, SnapshotAt: &early, CursorPaging: true, Limit: 3}, filter)
				if total != len(listed) || total > 2 {
					t.Errorf("%s, opened early: listed %v, counted %d", name, listed, total)
				}
				// Every title has the marker, so a search for it lists the same.
				check("in a search", marker, def)
				if len(def.Groups) == 1 && len(def.Groups[0].Rules) == 1 {
					// Beside a rule that matches nothing, a rule takes another form.
					either := def
					either.Groups = []QueryGroup{{Match: "any", Rules: []QueryRule{def.Groups[0].Rules[0], {Field: "title", Op: "is", Value: "no such title"}}}}
					check("in a match-any group", "", either)
				}
			}
		})
	}
}

func rule(field, op, value string) string {
	return scoped("", field, op, value)
}

func scoped(scope, field, op, value string) string {
	return fmt.Sprintf(`{"media_scope":%q,"match":"all","groups":[{"match":"all","rules":[{"field":%q,"op":%q,"value":%s}]}]}`, scope, field, op, value)
}

func formats(scope, op, value, otherOp, other string) string {
	return fmt.Sprintf(`{"media_scope":%q,"groups":[{"match":"all","rules":[{"field":"type","op":%q,"value":%q},{"field":"type","op":%q,"value":%q}]}]}`, scope, op, value, otherOp, other)
}

func sorted(scope, field, order string) string {
	return fmt.Sprintf(`{"media_scope":%q,"sort":{"field":%q,"order":%q}}`, scope, field, order)
}

func parseStoredDefinition(t *testing.T, stored string) QueryDefinition {
	t.Helper()
	if row, isRow := strings.CutPrefix(stored, "row "); isRow {
		def, err := NormalizeLegacySectionFilter(json.RawMessage(row))
		if err != nil {
			t.Fatal(err)
		}
		return def
	}
	def, err := ParseCatalogCollectionQueryDefinition([]byte(stored))
	if err != nil {
		t.Fatal(err)
	}
	return def
}

// walkStoredDefinition pages through a definition three items at a time, as a
// search for search when set, and returns what it listed and the total it gave.
func walkStoredDefinition(t *testing.T, resolver *CatalogResolver, search string, def QueryDefinition, filter AccessFilter) ([]string, int) {
	t.Helper()
	return walkCatalogRequest(t, resolver, CatalogRequest{Source: CatalogSourceQuery, SearchQuery: search, Query: def, CursorPaging: true, Limit: 3}, filter)
}

func walkCatalogRequest(t *testing.T, resolver *CatalogResolver, req CatalogRequest, filter AccessFilter) ([]string, int) {
	t.Helper()
	var ids []string
	total := 0
	for first := true; first || req.After != nil; first = false {
		page, err := resolver.Resolve(t.Context(), req, filter)
		if err != nil {
			t.Fatal(err)
		}
		if first {
			total = page.Total
		}
		ids = append(ids, contentIDsFromMediaItems(page.Items)...)
		req.After, req.SkipTotal = page.Next, true
	}
	return ids, total
}

// seedStoredDefinitionItems adds a movie, four books and two editions without a
// book, with the state of one profile, and returns their libraries and the user.
func seedStoredDefinitionItems(t *testing.T, pool *pgxpool.Pool, prefix string) ([]int, int) {
	t.Helper()
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		for _, sql := range []string{
			`DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, `DELETE FROM media_folders WHERE name LIKE $1 || '%'`,
			`DELETE FROM users WHERE username = $1`,
		} {
			_, _ = pool.Exec(context.Background(), sql, prefix)
		}
	})
	folder := func(kind string) (id int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`, kind, prefix+kind).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	books, movies := folder("books"), folder("movies")
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ($1, '', 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ('reader', $1, 'reader')`, userID)

	added := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	item := func(name, kind string, age, runtime int) {
		t.Helper()
		added = added.Add(time.Hour)
		library := books
		if kind == "movie" {
			library = movies
		}
		var rating *int
		if age > 0 {
			rating = &age
		}
		exec(`INSERT INTO media_items (content_id, type, title, content_rating_age, runtime, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			prefix+name, kind, name+" "+strings.TrimSuffix(prefix, "-"), rating, runtime, added)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, prefix+name, library, added)
	}
	edition := func(name, book, kind string, age, runtime int) {
		t.Helper()
		item(name, kind, age, runtime)
		exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'manual')`, prefix+name, prefix+book)
		exec(`UPDATE media_items w SET created_at = e.created_at FROM media_items e WHERE w.content_id = $1 AND e.content_id = $2 AND w.created_at > e.created_at`, prefix+book, prefix+name)
	}
	file := func(name, language string, bitrate int, resolution *string, hdr bool) {
		t.Helper()
		exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, bitrate, resolution, hdr, audio_tracks)
			SELECT $1, media_folder_id, $1, $2, $3, $4, jsonb_build_array(jsonb_build_object('language', $5::text))
			FROM media_item_libraries WHERE content_id = $1`, prefix+name, bitrate, resolution, hdr, language)
	}
	for _, book := range []string{"both", "heard", "read", "guarded"} {
		item(book, "book", 0, 0)
	}
	edition("both-audio", "both", "audiobook", 8, 600)
	edition("both-ebook", "both", "ebook", 8, 0)
	edition("heard-audio", "heard", "audiobook", 8, 300)
	edition("read-ebook", "read", "ebook", 8, 0)
	edition("guarded-audio", "guarded", "audiobook", 17, 900)
	edition("guarded-ebook", "guarded", "ebook", 8, 0)
	item("loose-audio", "audiobook", 8, 100)
	item("loose-ebook", "ebook", 8, 0)
	item("film", "movie", 8, 250)

	uhd := "2160p"
	file("both-audio", "en", 128, nil, false)
	file("heard-audio", "de", 64, nil, false)
	file("guarded-audio", "en", 130, nil, false)
	file("loose-audio", "en", 320, nil, false)
	file("film", "en", 9000, &uhd, false)

	exec(`INSERT INTO book_series (content_id, series_name, series_index) VALUES ($1 || 'both', 'Saga', 1)`, prefix)
	exec(`INSERT INTO audiobook_series (content_id, series_name, series_index) VALUES ($1 || 'both-audio', 'Saga', 1), ($1 || 'loose-audio', 'Saga', 3)`, prefix)
	exec(`INSERT INTO ebook_series (content_id, series_name, series_index) VALUES ($1 || 'loose-ebook', 'Saga', 2)`, prefix)
	personID := time.Now().UnixNano()
	credit := func(person string, kind models.PersonKind, items ...string) {
		t.Helper()
		personID += 1000
		exec(`INSERT INTO people (id, name) VALUES ($1, $2)`, personID, person)
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE name = $1`, person) })
		for i, name := range items {
			exec(`INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $3, $4)`, personID+int64(i), prefix+name, personID, int(kind))
		}
	}
	// A book has the author of its editions and all of their narrators.
	credit("Ann", models.PersonKindAuthor, "both", "both-audio", "both-ebook", "read", "read-ebook", "loose-ebook")
	credit("Bob", models.PersonKindAuthor, "heard", "heard-audio")
	credit("Nat", models.PersonKindNarrator, "heard", "heard-audio", "loose-audio")

	watched := func(name, at string) {
		t.Helper()
		exec(`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, completed) VALUES ($1, $2, 'reader', $3, $4, true)`, prefix+name+at, userID, prefix+name, at)
	}
	listened := func(name, at string, position, duration float64, completed bool) {
		t.Helper()
		exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES ($1, 'reader', $2, $3, $4, $5, $6)`,
			userID, prefix+name, position, duration, completed, at)
	}
	reading := func(name, at string, progress float64) {
		t.Helper()
		exec(`WITH file AS (
				INSERT INTO media_files (content_id, media_folder_id, file_path) VALUES ($2, $5, $2) RETURNING id
			)
			INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
			SELECT $1, 'reader', $2, id, '', $3, $4 FROM file`, userID, prefix+name, progress, at, books)
	}
	// Read to the end, and half way through listening.
	reading("both-ebook", "2026-02-01", 1)
	listened("both-audio", "2026-02-02", 500, 1000, false)
	watched("heard-audio", "2026-02-11")
	watched("heard-audio", "2026-02-12")
	reading("read-ebook", "2026-02-03", 0.3)
	// Finished only in the edition that the child may not see.
	listened("guarded-audio", "2026-02-20", 0, 1000, true)
	listened("loose-audio", "2026-02-05", 100, 1000, false)
	reading("loose-ebook", "2026-01-15", 1)
	watched("film", "2026-02-15")

	exec(`INSERT INTO user_favorites (user_id, profile_id, media_item_id) VALUES ($1, 'reader', $2 || 'both'), ($1, 'reader', $2 || 'loose-audio')`, userID, prefix)
	exec(`INSERT INTO user_watchlist (user_id, profile_id, media_item_id) VALUES ($1, 'reader', $2 || 'read')`, userID, prefix)
	exec(`ANALYZE media_items, media_item_libraries, book_editions, item_people, people, media_files`)
	return []int{books, movies}, userID
}

// A restore reads the smart collections of a backup that may be older than the
// tables of books. A query that names one fails there, and the restore then drops
// what the collection allowed.
func TestTitlesOfAnOldBackupNeedNoBookTables(t *testing.T) {
	limit := 5
	for name, def := range map[string]QueryDefinition{
		"no scope": {}, "limited": {Limit: &limit},
		"by format": {Groups: []QueryGroup{{Rules: []QueryRule{{Field: "type", Op: "is_not", Value: "audiobook"}}}}},
	} {
		read := &refusedQuery{}
		_, err := (&QueryExecutor{InlineRulePredicates: true}).MatchTitleIDsWith(t.Context(), read, def, AccessFilter{}, 100)
		if !errors.Is(err, errRefusedQuery) || strings.Contains(read.sql, "book_") {
			t.Errorf("%s: %v, reading %s", name, err, read.sql)
		}
	}
}

var errRefusedQuery = errors.New("refused")

// refusedQuery keeps the statement it is asked for and answers nothing.
type refusedQuery struct{ sql string }

func (q *refusedQuery) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	q.sql = sql
	return nil, errRefusedQuery
}

func (q *refusedQuery) QueryRow(context.Context, string, ...any) pgx.Row { return nil }
