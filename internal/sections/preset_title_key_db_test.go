package sections

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A row that shows a gallery preset's name must carry the preset's key
// however it got the name, or translated clients show it in English (#5440).
// Switching a row to another preset is a rename, which clears a stored key.
func TestPresetNamedRowsCarryThePresetKeyDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repo := NewRepository(pool)
	row, err := repo.Create(t.Context(), &PageSection{Scope: scopeHome, SectionType: SectionTrendingOnServer,
		Title: "Trending This Week", ItemLimit: 20, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Delete(context.Background(), row.ID) })
	for _, tc := range []struct{ title, want string }{
		{"Trending This Week", "home.section.trendingThisWeek"},
		{"Trending This Month", "home.recipe.tr30d.name"},
		{"What we watch", ""},
		{"Watchlist", ""}, // another type's preset
	} {
		row.Title = tc.title
		if err := repo.Update(t.Context(), row); err != nil {
			t.Fatal(err)
		}
		listed, err := repo.ListByScope(t.Context(), scopeHome, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range listed {
			if s.ID == row.ID && s.TitleKey != tc.want {
				t.Errorf("row titled %q has title key %q, want %q", tc.title, s.TitleKey, tc.want)
			}
		}
	}
}
