package catalog

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A season card in a home row, which a collection synced from an MDBList
// list of seasons puts there, shows the viewer's language from the season's
// own localization, and keeps the row's artwork.
func TestLocalizeSectionItemsLocalizesSeasonCardsDB(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	prefix := fmt.Sprintf("section-season-loc-%d", time.Now().UnixNano())
	series, season := prefix+"-series", prefix+"-s1"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres, default_metadata_language) VALUES ($1, 'series', 'Show', 'matched', '{}'::text[], 'en')`, []any{series}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if err := NewSeasonRepository(pool).Upsert(ctx, &models.Season{ContentID: season, SeriesID: series, SeasonNumber: 1,
		Title: "Season 1", Overview: "English overview", DefaultMetadataLanguage: "en", MetadataSource: "provider"}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO season_localizations (season_content_id, language, title, overview, poster_path, poster_source_path, poster_thumbhash) VALUES ($1, 'fr', 'Saison 1', 'Résumé français', 'fr-poster.jpg', '', '')`, []any{season}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	svc := NewDetailService(NewItemRepository(pool), NewEpisodeRepository(pool), NewSeasonRepository(pool), NewPersonRepository(pool), noFileVersions{})
	card := &models.MediaItem{ContentID: season, Type: "season", Title: "Season 1", Overview: "English overview", PosterPath: "row-poster.jpg"}

	localized, _, err := svc.LocalizeSectionItems(ctx, []*models.MediaItem{card}, AccessFilter{PresentationLanguage: "fr"})
	if err != nil {
		t.Fatal(err)
	}
	got := localized[0]
	if got.Title != "Saison 1" || got.Overview != "Résumé français" || got.PosterPath != "row-poster.jpg" {
		t.Fatalf("season card = %q / %q / poster %q, want Saison 1 / Résumé français / row-poster.jpg", got.Title, got.Overview, got.PosterPath)
	}
	if card.Title != "Season 1" {
		t.Fatalf("source card changed to %q", card.Title)
	}
}
