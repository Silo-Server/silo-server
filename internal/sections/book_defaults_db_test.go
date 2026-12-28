package sections

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

func rowTitles(rows []*PageSection) []string {
	titles := make([]string, len(rows))
	for i, row := range rows {
		titles[i] = row.Title
		if row.TitleKey == "" {
			titles[i] += " (no key)"
		}
	}
	return titles
}

// A books library starts with one row of each kind, named after its format while it
// has only one, and Home has a Continue row for each format of any library.
func TestDefaultRowsOfBooksLibraries(t *testing.T) {
	library := 7
	for _, tc := range []struct {
		formats       []string
		library, home []string
	}{
		{[]string{"audiobook"},
			[]string{"Continue Listening", "Next in Your Series", "Recently Added Audiobooks", "Recently Released Audiobooks", "Recommended for You", "Random Picks"},
			[]string{"Continue Watching", "Continue Listening", "Trending This Week"}},
		{[]string{"ebook"},
			[]string{"Continue Reading", "Next in Your Series", "Recently Added Ebooks", "Recently Released Ebooks", "Recommended for You", "Random Picks"},
			[]string{"Continue Watching", "Continue Reading", "Trending This Week"}},
		{[]string{"audiobook", "ebook"},
			[]string{"Continue Listening", "Continue Reading", "Next in Your Series", "Recently Added Books", "Recently Released Books", "Recommended for You", "Random Picks"},
			[]string{"Continue Watching", "Continue Listening", "Continue Reading", "Trending This Week"}},
	} {
		if got := rowTitles(DefaultLibrarySectionsForType(&library, "books", tc.formats)); !slices.Equal(got, tc.library) {
			t.Errorf("%v: library rows = %q, want %q", tc.formats, got, tc.library)
		}
		home := rowTitles(DefaultHomeSections([]*models.MediaFolder{{ID: 1, Type: "movies"}, {ID: library, Type: "books", BookFormats: tc.formats}}))
		if got := home[:len(tc.home)]; !slices.Equal(got, tc.home) {
			t.Errorf("%v: Home starts with %q, want %q", tc.formats, got, tc.home)
		}
	}
}

// A stored Home gets the Continue row of a new book format after the ones it has,
// once. Skips unless SILO_TEST_DATABASE_URL is set.
func TestStoredHomeGetsContinueRowsOfBooksDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	// Home belongs to the whole server, so nothing here is committed.
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(t.Context(), `DELETE FROM page_sections WHERE scope = 'home'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `INSERT INTO page_sections (id, scope, position, section_type, title, item_limit, config, enabled) VALUES
		('home-books-1', 'home', 0, 'continue_watching', 'Continue Watching', 20, '{"continue_type":"watching"}', true),
		('home-books-2', 'home', 1, 'recently_added', 'New Films', 20, '{}', true)`); err != nil {
		t.Fatal(err)
	}
	repo, ctx := &Repository{}, context.WithValue(t.Context(), sectionTransactionKey{}, tx)
	for _, step := range []struct {
		format string
		want   []string
	}{
		{"ebook", []string{"Continue Watching", "Continue Reading", "New Films"}},
		{"audiobook", []string{"Continue Watching", "Continue Reading", "Continue Listening", "New Films"}},
		{"ebook", []string{"Continue Watching", "Continue Reading", "Continue Listening", "New Films"}},
	} {
		if err := repo.ensureHomeContinueSection(ctx, step.format); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.Query(t.Context(), `SELECT title FROM page_sections WHERE scope = 'home' ORDER BY position`)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || !slices.Equal(got, step.want) {
			t.Fatalf("after a library with %ss, Home is %q, %v; want %q", step.format, got, err, step.want)
		}
	}
}
