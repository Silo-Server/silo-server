package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
)

// One title sits on three Home rows: one over each library that holds it and
// one over both. With versions limited to the library, each row's card carries
// the badge of the file its title page lists.
func TestHomeRowsBadgeATitleFromTheirOwnLibraryDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	movie := fmt.Sprintf("home-badges-%d", time.Now().UnixNano())
	var movies, discs int
	t.Cleanup(func() {
		// The files go with their library.
		if _, err := pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{movies, discs}); err != nil {
			t.Error(err)
		}
	})
	for resolution, id := range map[string]*int{"1080p": &movies, "480p": &discs} {
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled)
			VALUES ('movies', $1, TRUE) RETURNING id`, movie+resolution).Scan(id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(t.Context(), `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution)
			VALUES ($1, $2, $3, $4)`, movie, *id, "/"+movie+"/"+resolution+".mkv", resolution); err != nil {
			t.Fatal(err)
		}
	}

	row := func(id string, libraries ...int) sections.SectionWithItems {
		config, err := json.Marshal(map[string]any{"filter_library_ids": libraries})
		if err != nil {
			t.Fatal(err)
		}
		return sections.SectionWithItems{
			ResolvedSection: sections.ResolvedSection{ID: id, SectionType: sections.SectionRecentlyAdded, Config: config},
			Items:           []*models.MediaItem{{ContentID: movie, Type: "movie", Title: "Movie"}},
		}
	}
	handler := &SectionHandler{fetcher: sections.NewFetcher(pool)}
	for _, tc := range []struct {
		scoped bool
		want   map[string]string
	}{
		{true, map[string]string{"movies": "1080p", "discs": "480p", "both": "1080p"}},
		{false, map[string]string{"movies": "1080p", "discs": "1080p", "both": "1080p"}},
	} {
		rows := []sections.SectionWithItems{row("movies", movies), row("discs", discs), row("both", movies, discs)}
		built := handler.buildSections(t.Context(), rows, nil, SectionViewer{ScopeBadgesToLibrary: tc.scoped}).Sections
		if len(built) != len(rows) {
			t.Fatalf("scoped %t: %d rows, want %d", tc.scoped, len(built), len(rows))
		}
		for _, section := range built {
			badge := section.Items[0].OverlaySummary
			if badge == nil || badge.Resolution != tc.want[section.ID] {
				t.Errorf("scoped %t, row %s: badge %+v, want %s", tc.scoped, section.ID, badge, tc.want[section.ID])
			}
		}
	}
}
