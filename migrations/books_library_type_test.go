package migrations

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/librarykind"
)

// Every spelling the server accepted for an audiobook or ebook library becomes
// a books library that holds only that format, and nothing else about it
// changes. Other libraries keep their type. The server's own conversion, which
// imports and restores of older data use, must agree.
func TestBooksLibraryTypeConversionPostgres(t *testing.T) {
	conn := migratedContentIDFamilyConn(t)
	migration, err := FS.ReadFile("sql/20261223232253_add_books_library_type.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, _ := strings.Cut(string(migration), "-- +goose Down")

	// The database already has the migration, so undo it, seed what an older
	// server stored, and apply it again. Nothing is committed.
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(t.Context()) })
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(down)

	spellings := []string{
		"audiobooks", "audiobook", "AudioBooks", " Audiobooks ", "\taudiobook\n", "\u00a0AUDIOBOOKS\u3000",
		"ebooks", "ebook", "Ebooks", " eBook ", "\u2003ebooks",
		"movies", "TV", "mixed", "manga", "podcasts", "comics", "my audiobooks",
	}
	ids := make([]int64, len(spellings))
	for i, spelling := range spellings {
		if err := tx.QueryRow(t.Context(), `
			INSERT INTO media_folders (type, name, enabled, sort_order, metadata_language, realtime_monitoring)
			VALUES ($1, $2, false, 7, 'de', false) RETURNING id`, spelling, fmt.Sprintf("Library %d", i)).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	const everythingElse = `SELECT string_agg((to_jsonb(f) - 'type' - 'book_formats')::text, ',' ORDER BY id) FROM media_folders f WHERE id = ANY($1)`
	var before, after string
	if err := tx.QueryRow(t.Context(), everythingElse, ids).Scan(&before); err != nil {
		t.Fatal(err)
	}
	exec(up)
	if err := tx.QueryRow(t.Context(), everythingElse, ids).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Errorf("the conversion changed more than the type:\nbefore %s\nafter  %s", before, after)
	}

	for i, spelling := range spellings {
		var gotType string
		var gotFormats []string
		if err := tx.QueryRow(t.Context(), `SELECT type, book_formats FROM media_folders WHERE id = $1`, ids[i]).Scan(&gotType, &gotFormats); err != nil {
			t.Fatal(err)
		}
		wantType, wantFormats := spelling, librarykind.AllFormats()
		switch lower := strings.ToLower(strings.TrimSpace(spelling)); {
		case strings.HasPrefix(lower, "audiobook"):
			wantType, wantFormats = "books", []string{"audiobook"}
		case strings.HasPrefix(lower, "ebook"):
			wantType, wantFormats = "books", []string{"ebook"}
		}
		if gotType != wantType || !slices.Equal(gotFormats, wantFormats) {
			t.Errorf("%q became %q %v, want %q %v", spelling, gotType, gotFormats, wantType, wantFormats)
		}
		if codeType, codeFormats := librarykind.Current(spelling, nil); codeType != wantType || wantType == "books" && !slices.Equal(codeFormats, wantFormats) {
			t.Errorf("librarykind.Current(%q) = %q %v, want %q %v", spelling, codeType, codeFormats, wantType, wantFormats)
		}
	}
}
