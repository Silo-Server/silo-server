package sections

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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

// The page of a library that gets its second format shows that one too, and one that
// loses a format is named after the other again. What an admin made of a row stays.
// Skips unless SILO_TEST_DATABASE_URL is set.
func TestLibraryRowsFollowItsFormatsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	library := seedScopeLibrary(t, pool, "row-formats-", "books")
	r := NewRepository(pool)
	audiobooks, both, ebooks := []string{"audiobook"}, []string{"audiobook", "ebook"}, []string{"ebook"}
	if err := r.SeedDefaults(t.Context(), "library", &library, DefaultLibrarySectionsForType(&library, "books", audiobooks)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE page_sections SET title = 'New to hear' WHERE library_id = $1 AND section_type = 'recently_released'`, library); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		was, is []string
		want    []string
	}{
		{audiobooks, both, []string{"Continue Listening", "Continue Reading", "Next in Your Series", "Recently Added Books", "New to hear (no key)", "Recommended for You", "Random Picks"}},
		{both, both, []string{"Continue Listening", "Continue Reading", "Next in Your Series", "Recently Added Books", "New to hear (no key)", "Recommended for You", "Random Picks"}},
		{both, ebooks, []string{"Continue Listening", "Continue Reading", "Next in Your Series", "Recently Added Ebooks", "New to hear (no key)", "Recommended for You", "Random Picks"}},
	} {
		if err := r.FollowBookFormats(t.Context(), library, step.was, step.is); err != nil {
			t.Fatal(err)
		}
		rows, err := r.ListByScope(t.Context(), "library", &library)
		if err != nil {
			t.Fatal(err)
		}
		if got := rowTitles(rows); !slices.Equal(got, step.want) {
			t.Errorf("from %v to %v, the rows are %q, want %q", step.was, step.is, got, step.want)
		}
		scopes := map[SectionType]string{}
		for _, row := range rows {
			scopes[row.SectionType] = ParseConfigFilters(row.Config).MediaScope
		}
		scope := map[int]string{1: step.is[0], 2: ""}[len(step.is)]
		if scopes[SectionRandom] != scope || scopes[SectionRecentlyAdded] != scope || scopes[SectionRecentlyReleased] != "audiobook" {
			t.Errorf("from %v to %v, the rows keep to %v, want %q but for the one an admin renamed", step.was, step.is, scopes, scope)
		}
	}
}
