package handlers

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/sections"
)

// TestAdminSectionFromPresetKeysItsTitleDB: a row the section builder adds
// from the Watchlist preset, keeping the preset's name, is stored with the
// name's catalog key, so translated clients show it translated; a row given
// its own title is stored without one (#5440). Both create paths do this:
// one row, and the bulk create's Home row.
func TestAdminSectionFromPresetKeysItsTitleDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repo := sections.NewRepository(pool)
	h := NewSectionHandler(repo, nil)
	for _, tc := range []struct{ title, want string }{
		{"Watchlist", "home.recipe.watchlistDefault.name"},
		{"Saved for later", ""},
	} {
		created, err := h.CreateAdminSection(t.Context(), AdminSectionCreate{Scope: "home", SectionType: "watchlist",
			Title: tc.title, ItemLimit: 10, Config: json.RawMessage(`{}`), Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Delete(context.Background(), created.ID) })
		var key string
		if err := pool.QueryRow(t.Context(), `SELECT title_key FROM page_sections WHERE id = $1`, created.ID).Scan(&key); err != nil {
			t.Fatal(err)
		}
		if key != tc.want {
			t.Errorf("row titled %q: stored title_key %q, want %q", tc.title, key, tc.want)
		}

		// The bulk create returns only a count, so its row is the one id
		// that wasn't there before it.
		var existing []string
		if err := pool.QueryRow(t.Context(), `SELECT COALESCE(array_agg(id), '{}') FROM page_sections`).Scan(&existing); err != nil {
			t.Fatal(err)
		}
		if _, err := h.BulkCreateAdminSections(t.Context(), AdminSectionBulkCreate{Scope: "home", SectionType: "watchlist",
			Title: tc.title, ItemLimit: 10, Config: json.RawMessage(`{}`), Enabled: true}); err != nil {
			t.Fatal(err)
		}
		var id string
		if err := pool.QueryRow(t.Context(), `SELECT id, title_key FROM page_sections
			WHERE scope = 'home' AND section_type = 'watchlist' AND title = $1 AND NOT (id = ANY($2))`,
			tc.title, existing).Scan(&id, &key); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Delete(context.Background(), id) })
		if key != tc.want {
			t.Errorf("bulk row titled %q: stored title_key %q, want %q", tc.title, key, tc.want)
		}
	}
}
