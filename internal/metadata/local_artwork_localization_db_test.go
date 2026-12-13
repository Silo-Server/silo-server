package metadata

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A localized season row takes no local artwork: a local source goes to the
// source column of the base season, which the row never reads. So another
// library's write in a language that is not the canonical one cannot replace the
// poster a season's localized row holds with its own local one.
func selectionSeasonLocalization(t *testing.T) {
	f := newSelectionFixture(t)
	ctx := context.Background()
	localizations := catalog.NewSeasonLocalizationRepository(f.pool)
	f.service.seasonLocalizationRepo = localizations

	series := fmt.Sprintf("series-tvdb-%d", 900_000_000+f.nonce)
	season := series + "-season-1"
	if err := f.items.Upsert(ctx, &models.MediaItem{
		ContentID: series, Type: "series", Title: "Show", Status: "matched", TvdbID: strconv.FormatInt(900_000_000+f.nonce, 10),
		DefaultMetadataLanguage: "en",
		Studios:                 []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
	}); err != nil {
		t.Fatalf("seed the show: %v", err)
	}
	f.seeded = append(f.seeded, series)
	ownedByB := "file://" + f.b.file("season01-poster.jpg")
	if err := catalog.NewSeasonRepository(f.pool).Upsert(ctx, &models.Season{
		ContentID: season, SeriesID: series, SeasonNumber: 1, Title: "Season 1", DefaultMetadataLanguage: "en",
		MetadataSource: "provider", PosterPath: cachedPath(season, "poster"), PosterSourcePath: ownedByB,
	}); err != nil {
		t.Fatalf("seed the season: %v", err)
	}
	if err := localizations.Upsert(ctx, &models.SeasonLocalization{
		SeasonContentID: season, Language: "fr", Title: "Saison 1",
		PosterPath: cachedPath(season, "poster"), PosterSourcePath: ownedByB,
	}); err != nil {
		t.Fatalf("seed the localized season: %v", err)
	}
	stored, err := f.items.GetByID(ctx, series)
	if err != nil {
		t.Fatalf("load the show: %v", err)
	}

	// Library A's write in French: its own local poster and no remote one.
	_, _, err = f.service.persistSeasonAndEpisodeRows(ctx, stored, nil, "en", "fr",
		[]SeasonResult{{SeasonNumber: 1, Title: "Saison 1", PosterPath: "file://" + f.a.file("season01-poster.jpg")}},
		nil, MergeReplaceUnlocked)
	if err != nil {
		t.Fatalf("persist the French season: %v", err)
	}
	loc, err := localizations.Get(ctx, season, "fr")
	if err != nil {
		t.Fatalf("load the localized season: %v", err)
	}
	if got := fileOfSource(loc.PosterSourcePath); got != f.b.file("season01-poster.jpg") {
		t.Errorf("localized poster source = %q, want B's %q kept", got, f.b.file("season01-poster.jpg"))
	}
	if loc.PosterPath != cachedPath(season, "poster") {
		t.Errorf("localized poster path = %q, want the cached copy %q kept", loc.PosterPath, cachedPath(season, "poster"))
	}
}
