package migrations

import (
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// A server with ebooks gets Continue Reading on its stored Home after the other
// Continue rows, unless it has one or has no ebooks.
func TestHomeContinueReadingPostgres(t *testing.T) {
	conn := migratedContentIDFamilyConn(t)
	migration, err := FS.ReadFile("sql/20261224091924_add_home_continue_reading.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, _ := strings.Cut(string(migration), "-- +goose Down")
	const watching, listening, films = `(0, 'continue_watching', 'Watching', '{"continue_type":"watching"}')`, `(1, 'continue_watching', 'Listening', '{"continue_type":"listening"}')`, `(2, 'recently_added', 'Films', '{}')`
	for name, tc := range map[string]struct {
		formats string
		home    []string
		want    []string
	}{
		"ebooks":           {"{ebook}", []string{watching, listening, films}, []string{"Watching", "Listening", "Continue Reading", "Films"}},
		"no ebooks":        {"{audiobook}", []string{watching, listening, films}, []string{"Watching", "Listening", "Films"}},
		"a row of its own": {"{ebook}", []string{watching, `(1, 'continue_watching', 'My books', '{"media_scope":"ebook"}')`, films}, []string{"Watching", "My books", "Films"}},
		"no Continue row":  {"{audiobook,ebook}", []string{films}, []string{"Continue Reading", "Films"}},
		"no stored Home":   {"{ebook}", nil, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			// Home belongs to the whole server, so nothing here is committed.
			tx, err := conn.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(t.Context()) }()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := tx.Exec(t.Context(), sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`DELETE FROM page_sections WHERE scope = 'home'`)
			exec(`UPDATE media_folders SET book_formats = '{audiobook}' WHERE type = 'books'`)
			exec(`INSERT INTO media_folders (type, name, book_formats) VALUES ('books', 'reading-row-test', $1)`, tc.formats)
			for _, row := range tc.home {
				exec(`INSERT INTO page_sections (id, scope, position, section_type, title, config, item_limit, enabled)
					SELECT gen_random_uuid()::text, 'home', position, section_type, title, config::jsonb, 20, true FROM (VALUES ` + row + `) v(position, section_type, title, config)`)
			}
			exec(up)
			exec(down) // The rows stay, with what an admin changed in them.
			exec(up)   // A second run finds the row.
			rows, err := tx.Query(t.Context(), `SELECT title FROM page_sections WHERE scope = 'home' ORDER BY position`)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("Home = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
