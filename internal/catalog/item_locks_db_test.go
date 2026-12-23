package catalog

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

// providerItem is a series with every lockable field filled by a provider.
func providerItem(contentID string) *models.MediaItem {
	return &models.MediaItem{
		ContentID: contentID, Type: "series", Status: "matched", DefaultMetadataLanguage: "en",
		Title: "Provider", SortTitle: "provider", OriginalTitle: "Provider original",
		Overview: "Provider overview", Tagline: "Provider tagline",
		OverviewLanguage: "fr", TaglineLanguage: "fr",
		Year: 2001, Runtime: 100, ContentRating: "PG",
		Genres: []string{"Drama"}, Studios: []string{"Provider studio"}, Networks: []string{"Provider network"},
		Countries: []string{"US"}, Keywords: []string{"provider"},
		RatingIMDB: new(7.2), RatingTMDB: new(7.5), RatingRTCritic: new(90), RatingRTAudience: new(85),
		ReleaseDate: new("2001-01-01"), DigitalReleaseDate: new("2001-02-01"), PhysicalReleaseDate: new("2001-03-01"),
		FirstAirDate: new("2001-01-02"), LastAirDate: new("2001-01-03"),
		AirTime: new("20:00"), AirTimezone: new("America/New_York"),
	}
}

// lockedEdit changes and locks every field an admin can edit.
func lockedEdit() *MetadataUpdate {
	locks := []int{
		fieldNameLocked, fieldOverviewLocked, fieldGenresLocked, fieldStudiosLocked, fieldRatingLocked, fieldRuntimeLocked,
		fieldTagsLocked, fieldContentRatingLocked, fieldAirScheduleLocked, fieldReleaseDatesLocked,
	}
	return &MetadataUpdate{
		Title: new("Edited"), SortTitle: new("edited"), OriginalTitle: new("Edited original"),
		Overview: new("Edited overview"), Tagline: new("Edited tagline"),
		Year: new(1999), Runtime: new(55), ContentRating: new("R"),
		Genres: new([]string{"Comedy"}), Studios: new([]string{"Edited"}), Networks: new([]string{"Edited"}), Countries: new([]string{"deu"}),
		RatingTMDB: new(5.5), RatingRTCritic: new(40), RatingRTAudience: new(45),
		ReleaseDate: new("1999-01-01"), FirstAirDate: new("1999-01-02"), LastAirDate: new("1999-01-03"),
		AirTime: new("18:00"), AirTimezone: new("Europe/Berlin"),
		Clear: []string{columnRatingIMDB}, LockedFields: &locks,
	}
}

// A refresh writes an item with whatever it read earlier. An edit an admin
// saved and locked after that read must survive the write, for every lockable
// field and the values kept beside it: the rating's age and the per-source
// ratings. Countries are stored as codes when the edit saves, since no refresh
// rewrites them under the lock. Once the locks are gone the same write applies.
func TestItemLockedFieldsSurviveUpsertDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	items, ratings := NewItemRepository(pool), NewRatingSourceRepository(pool)
	contentID := fmt.Sprintf("item-locks-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})
	storedAge := func(rating string) string {
		age := access.StoredRating(rating)
		if age == nil {
			t.Fatalf("rating %q has no age", rating)
		}
		return strconv.Itoa(*age)
	}

	if err := items.Upsert(ctx, providerItem(contentID)); err != nil {
		t.Fatal(err)
	}
	sources := []models.ItemRatingSource{
		{ContentID: contentID, Source: models.RatingSourceIMDB, Score: 72, Provider: "provider"},
		{ContentID: contentID, Source: models.RatingSourceTMDB, Score: 75, Provider: "provider"},
	}
	if err := ratings.Upsert(ctx, contentID, sources, true); err != nil {
		t.Fatal(err)
	}
	read, err := items.GetByID(ctx, contentID)
	if err != nil {
		t.Fatal(err)
	}

	// The edit commits between the refresh's read above and its write below.
	if err := items.UpdateMetadata(ctx, contentID, lockedEdit()); err != nil {
		t.Fatal(err)
	}
	// Lockable, but no edit writes them: they change here to show the lock holds them.
	if _, err := pool.Exec(ctx, `
		UPDATE media_items SET keywords = '{edited}', digital_release_date = '1999-02-01', physical_release_date = '1999-03-01'
		WHERE content_id = $1`, contentID); err != nil {
		t.Fatal(err)
	}

	// The refresh read the item in English and rewrites it in German.
	read.DefaultMetadataLanguage = "de"
	if err := items.Upsert(ctx, read); err != nil {
		t.Fatal(err)
	}
	if err := ratings.Upsert(ctx, contentID, sources, true); err != nil {
		t.Fatal(err)
	}
	if err := ratings.Replace(ctx, contentID, sources[:1]); err != nil {
		t.Fatal(err)
	}
	assertColumns(t, pool, artworkItemsTable, contentID, map[string]string{
		"title": "Edited", "sort_title": "edited", "original_title": "Edited original",
		"overview": "Edited overview", "tagline": "Edited tagline", "default_metadata_language": "en",
		"overview_language": "en", "tagline_language": "en",
		"year": "1999", "runtime": "55", "content_rating": "R", "content_rating_age": storedAge("R"),
		"genres": "{Comedy}", "studios": "{Edited}", "networks": "{Edited}", "countries": "{DE}", "keywords": "{edited}",
		"rating_imdb": "NULL", "rating_tmdb": "5.5", "rating_rt_critic": "40", "rating_rt_audience": "45",
		"release_date": "1999-01-01", "digital_release_date": "1999-02-01", "physical_release_date": "1999-03-01",
		"first_air_date": "1999-01-02", "last_air_date": "1999-01-03", "air_time": "18:00", "air_timezone": "Europe/Berlin",
	})
	assertRatingSources(t, pool, contentID, models.RatingSourceTMDB)

	// The derived values still follow a locked field the refresh did read: the
	// age of its rating, and the zone inferred for its air time.
	if _, err := pool.Exec(ctx, `UPDATE media_items SET content_rating_age = NULL, air_timezone = NULL WHERE content_id = $1`, contentID); err != nil {
		t.Fatal(err)
	}
	current, err := items.GetByID(ctx, contentID)
	if err != nil {
		t.Fatal(err)
	}
	current.AirTimezone = new("America/Chicago")
	if err := items.Upsert(ctx, current); err != nil {
		t.Fatal(err)
	}
	assertColumns(t, pool, artworkItemsTable, contentID, map[string]string{
		"content_rating_age": storedAge("R"), "air_timezone": "America/Chicago",
	})

	// A reset clears the locks before it writes, so the write applies.
	if err := items.UpdateMetadata(ctx, contentID, &MetadataUpdate{LockedFields: &[]int{}}); err != nil {
		t.Fatal(err)
	}
	if err := items.Upsert(ctx, read); err != nil {
		t.Fatal(err)
	}
	if err := ratings.Replace(ctx, contentID, sources[:1]); err != nil {
		t.Fatal(err)
	}
	assertColumns(t, pool, artworkItemsTable, contentID, map[string]string{
		"title": "Provider", "overview": "Provider overview", "default_metadata_language": "de", "year": "2001",
		"runtime": "100", "genres": "{Drama}", "content_rating": "PG", "content_rating_age": storedAge("PG"),
		"rating_imdb": "7.2", "release_date": "2001-01-01", "air_timezone": "America/New_York",
	})
	assertRatingSources(t, pool, contentID, models.RatingSourceIMDB)
}

// With only the texts locked the row still takes a new language, so the locked
// overview and tagline have to say they are in the old one.
func TestItemLockedTextKeepsItsLanguageDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := t.Context()
	items := NewItemRepository(pool)
	item := providerItem(fmt.Sprintf("item-text-language-%d", time.Now().UnixNano()))
	item.OverviewLanguage, item.TaglineLanguage = "", ""
	if err := items.Upsert(ctx, item); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = items.Delete(context.Background(), item.ContentID) })
	if err := items.UpdateMetadata(ctx, item.ContentID, &MetadataUpdate{LockedFields: &[]int{fieldOverviewLocked}}); err != nil {
		t.Fatal(err)
	}
	item.DefaultMetadataLanguage = "sk"
	if err := items.Upsert(ctx, item); err != nil {
		t.Fatal(err)
	}
	got, err := items.GetByID(ctx, item.ContentID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DefaultMetadataLanguage != "sk" || got.OverviewTextLanguage() != "en" || got.TaglineTextLanguage() != "en" {
		t.Errorf("row %q with overview in %q and tagline in %q, want a Slovak row with English text",
			got.DefaultMetadataLanguage, got.OverviewTextLanguage(), got.TaglineTextLanguage())
	}
}
