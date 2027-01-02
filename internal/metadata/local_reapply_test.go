package metadata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// peopleItemRepo adds stored credits to the fake item repo.
type peopleItemRepo struct {
	*fakeItemRepo
	people []models.ItemPerson
	err    error
}

func (r *peopleItemRepo) GetPeople(context.Context, string) ([]models.ItemPerson, error) {
	return r.people, r.err
}

func TestEnrichLocalPeopleKeepsStoredCreditDetails(t *testing.T) {
	stored := models.ItemPerson{Person: models.Person{Name: "Jane Doe", TmdbID: "42", PhotoPath: "tmdb/people/42.webp"}, Kind: models.PersonKindActor, Character: "Hero"}
	repo := &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), people: []models.ItemPerson{stored}}
	s := &MetadataService{itemRepo: repo}

	people := []models.ItemPerson{
		{Person: models.Person{Name: "Jane Doe"}, Kind: models.PersonKindActor},
		{Person: models.Person{Name: "New Face"}, Kind: models.PersonKindActor, Character: "Sidekick"},
	}
	if err := s.enrichLocalPeople(context.Background(), "movie-1", people); err != nil {
		t.Fatalf("enrichLocalPeople: %v", err)
	}

	if people[0].TmdbID != "42" || people[0].PhotoPath != "tmdb/people/42.webp" || people[0].Character != "Hero" {
		t.Fatalf("matched credit = %+v, want the stored IDs, photo and character", people[0])
	}
	if people[1].TmdbID != "" || people[1].Character != "Sidekick" {
		t.Fatalf("unmatched credit = %+v, want it unchanged", people[1])
	}
}

func TestEnrichLocalPeopleMatchesByDistinctPerson(t *testing.T) {
	credit := func(name, tmdbID, photo string) models.ItemPerson {
		return models.ItemPerson{Person: models.Person{Name: name, TmdbID: tmdbID, PhotoPath: photo}, Kind: models.PersonKindActor}
	}
	repo := &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), people: []models.ItemPerson{
		credit("Jane Doe", "42", "jane"),
		credit("Chris Evans", "16828", "first"),
		credit("Chris Evans", "123456", "second"),
	}}
	s := &MetadataService{itemRepo: repo}

	people := []models.ItemPerson{credit("J. Doe", "42", ""), credit("Chris Evans", "", "")}
	if err := s.enrichLocalPeople(context.Background(), "movie-1", people); err != nil {
		t.Fatalf("enrichLocalPeople: %v", err)
	}

	if people[0].PhotoPath != "jane" {
		t.Errorf("credit matched by ID = %+v, want the stored photo", people[0])
	}
	if people[1].TmdbID != "" || people[1].PhotoPath != "" {
		t.Errorf("name-only credit of two stored namesakes = %+v, want it unchanged", people[1])
	}
}

func TestEnrichLocalPeopleFailsWhenStoredCreditsCannotLoad(t *testing.T) {
	repo := &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), err: errors.New("database unavailable")}
	s := &MetadataService{itemRepo: repo}
	people := []models.ItemPerson{{Person: models.Person{Name: "Jane Doe"}, Kind: models.PersonKindActor}}
	if err := s.enrichLocalPeople(context.Background(), "movie-1", people); err == nil {
		t.Fatal("enrichLocalPeople succeeded without the stored credits, want an error")
	}
}

func TestPersistSeasonAndEpisodeRowsPreservesSeasonAirDate(t *testing.T) {
	const seriesID = "series-7275"
	service, _, seasonRepo, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
	series := &models.MediaItem{ContentID: seriesID, Type: "series", TvdbID: "7275"}

	season1Date := time.Date(2020, 1, 15, 0, 0, 0, 0, time.UTC)
	season1ID, err := deriveSeasonContentID(seriesID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := seasonRepo.Upsert(context.Background(), &models.Season{
		ContentID:               season1ID,
		SeriesID:                seriesID,
		SeasonNumber:            1,
		Title:                   "Season 1",
		Overview:                "Stored season overview",
		DefaultMetadataLanguage: "en",
		AirDate:                 &season1Date,
		MetadataSource:          "provider",
	}); err != nil {
		t.Fatal(err)
	}

	ep1ID, err := deriveEpisodeContentID(seriesID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := episodeRepo.Upsert(context.Background(), &models.Episode{
		ContentID:               ep1ID,
		SeriesID:                seriesID,
		SeasonID:                season1ID,
		SeasonNumber:            1,
		EpisodeNumber:           1,
		Title:                   "Pilot",
		Overview:                "Original plot",
		DefaultMetadataLanguage: "en",
		MetadataSource:          "provider",
	}); err != nil {
		t.Fatal(err)
	}

	// Episode-only local reapply (Phase 2 implicit season) must keep the stored season air date.
	if _, _, err := service.persistSeasonAndEpisodeRows(
		context.Background(), series, map[string]string{"tvdb": "7275"}, "en", "en",
		nil,
		[]EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot", Overview: "Updated plot"}},
		MergeReplaceUnlocked,
	); err != nil {
		t.Fatalf("episode-only persistSeasonAndEpisodeRows: %v", err)
	}

	gotSeason, err := seasonRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1)
	if err != nil {
		t.Fatalf("load season 1: %v", err)
	}
	if gotSeason.AirDate == nil || !gotSeason.AirDate.Equal(season1Date) {
		t.Fatalf("season 1 AirDate after episode-only reapply = %v, want %s", gotSeason.AirDate, season1Date.Format(time.DateOnly))
	}
	if gotSeason.Title != "Season 1" || gotSeason.Overview != "Stored season overview" {
		t.Fatalf("season 1 text = (%q, %q), want stored title and overview", gotSeason.Title, gotSeason.Overview)
	}
	gotEp, err := episodeRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1, 1)
	if err != nil {
		t.Fatalf("load episode 1: %v", err)
	}
	if gotEp.Overview != "Updated plot" {
		t.Fatalf("episode 1 Overview = %q, want %q", gotEp.Overview, "Updated plot")
	}

	// Non-canonical second language pass without an air date must keep the stored air date.
	if _, _, err := service.persistSeasonAndEpisodeRows(
		context.Background(), series, map[string]string{"tvdb": "7275"}, "en", "fr",
		[]SeasonResult{{SeasonNumber: 1, Title: "Saison 1"}},
		nil,
		MergeReplaceUnlocked,
	); err != nil {
		t.Fatalf("second-language empty air date persistSeasonAndEpisodeRows: %v", err)
	}
	gotSeason, err = seasonRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1)
	if err != nil {
		t.Fatalf("load season 1 after fr pass: %v", err)
	}
	if gotSeason.AirDate == nil || !gotSeason.AirDate.Equal(season1Date) {
		t.Fatalf("season 1 AirDate after second-language pass without date = %v, want %s", gotSeason.AirDate, season1Date.Format(time.DateOnly))
	}

	// Non-canonical second language pass with a supplied date correction applies under MergeReplaceUnlocked.
	correctedDate := time.Date(2020, 2, 1, 0, 0, 0, 0, time.UTC)
	if _, _, err := service.persistSeasonAndEpisodeRows(
		context.Background(), series, map[string]string{"tvdb": "7275"}, "en", "fr",
		[]SeasonResult{{SeasonNumber: 1, Title: "Saison 1", AirDate: "2020-02-01"}},
		nil,
		MergeReplaceUnlocked,
	); err != nil {
		t.Fatalf("second-language differing air date persistSeasonAndEpisodeRows: %v", err)
	}
	gotSeason, err = seasonRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1)
	if err != nil {
		t.Fatalf("load season 1 after fr pass with date: %v", err)
	}
	if gotSeason.AirDate == nil || !gotSeason.AirDate.Equal(correctedDate) {
		t.Fatalf("season 1 AirDate after second-language correction = %v, want %s", gotSeason.AirDate, correctedDate.Format(time.DateOnly))
	}

	// Non-canonical second language pass under MergeFillEmpty keeps an existing date.
	if _, _, err := service.persistSeasonAndEpisodeRows(
		context.Background(), series, map[string]string{"tvdb": "7275"}, "en", "fr",
		[]SeasonResult{{SeasonNumber: 1, Title: "Saison 1", AirDate: "2020-03-01"}},
		nil,
		MergeFillEmpty,
	); err != nil {
		t.Fatalf("second-language fill-empty persistSeasonAndEpisodeRows: %v", err)
	}
	gotSeason, err = seasonRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1)
	if err != nil {
		t.Fatalf("load season 1 after fr fill-empty pass: %v", err)
	}
	if gotSeason.AirDate == nil || !gotSeason.AirDate.Equal(correctedDate) {
		t.Fatalf("season 1 AirDate after second-language fill-empty pass = %v, want %s", gotSeason.AirDate, correctedDate.Format(time.DateOnly))
	}

	// Intentional canonical season edit with a new air date must update the stored date.
	updatedDate := time.Date(2021, 6, 1, 0, 0, 0, 0, time.UTC)
	if _, _, err := service.persistSeasonAndEpisodeRows(
		context.Background(), series, map[string]string{"tvdb": "7275"}, "en", "en",
		[]SeasonResult{{SeasonNumber: 1, Title: "Season 1", AirDate: "2021-06-01"}},
		nil,
		MergeReplaceUnlocked,
	); err != nil {
		t.Fatalf("canonical season air date update: %v", err)
	}
	gotSeason, err = seasonRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1)
	if err != nil {
		t.Fatalf("load season 1 after canonical air date update: %v", err)
	}
	if gotSeason.AirDate == nil || !gotSeason.AirDate.Equal(updatedDate) {
		t.Fatalf("season 1 AirDate after canonical update = %v, want %s", gotSeason.AirDate, updatedDate.Format(time.DateOnly))
	}

	// Canonical season edit without an air date must keep the updated date.
	if _, _, err := service.persistSeasonAndEpisodeRows(
		context.Background(), series, map[string]string{"tvdb": "7275"}, "en", "en",
		[]SeasonResult{{SeasonNumber: 1, Title: "Season 1", Overview: "Edited season overview"}},
		nil,
		MergeReplaceUnlocked,
	); err != nil {
		t.Fatalf("canonical season overview update without air date: %v", err)
	}
	gotSeason, err = seasonRepo.GetBySeriesAndNumber(context.Background(), seriesID, 1)
	if err != nil {
		t.Fatalf("load season 1 after overview update: %v", err)
	}
	if gotSeason.AirDate == nil || !gotSeason.AirDate.Equal(updatedDate) {
		t.Fatalf("season 1 AirDate after overview-only update = %v, want %s", gotSeason.AirDate, updatedDate.Format(time.DateOnly))
	}
	if gotSeason.Overview != "Edited season overview" {
		t.Fatalf("season 1 Overview = %q, want %q", gotSeason.Overview, "Edited season overview")
	}

	// A season with no stored air date stays nil across an episode-only write.
	season2ID, err := deriveSeasonContentID(seriesID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := seasonRepo.Upsert(context.Background(), &models.Season{
		ContentID:               season2ID,
		SeriesID:                seriesID,
		SeasonNumber:            2,
		Title:                   "Season 2",
		DefaultMetadataLanguage: "en",
		MetadataSource:          "provider",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.persistSeasonAndEpisodeRows(
		context.Background(), series, map[string]string{"tvdb": "7275"}, "en", "en",
		nil,
		[]EpisodeResult{{SeasonNumber: 2, EpisodeNumber: 1, Title: "Season 2 Premiere"}},
		MergeReplaceUnlocked,
	); err != nil {
		t.Fatalf("season 2 episode-only persistSeasonAndEpisodeRows: %v", err)
	}
	gotSeason2, err := seasonRepo.GetBySeriesAndNumber(context.Background(), seriesID, 2)
	if err != nil {
		t.Fatalf("load season 2: %v", err)
	}
	if gotSeason2.AirDate != nil {
		t.Fatalf("season 2 AirDate = %v, want nil", gotSeason2.AirDate)
	}
}

// People without an ID share one row per name. Once an NFO names an actor's own
// ID, that row's photo may be another actor's, and it would block the actor's own.
func TestEnrichLocalPeopleLeavesSharedPhotoOfNamesake(t *testing.T) {
	stored := models.ItemPerson{
		Person: models.Person{Name: "Alex", PhotoPath: "people/7.webp", PhotoSourcePath: "file:///media/other/.actors/alex.jpg", PhotoThumbhash: "other"},
		Kind:   models.PersonKindActor, Character: "Hero",
	}
	enrich := func(stored models.ItemPerson) models.ItemPerson {
		t.Helper()
		s := &MetadataService{itemRepo: &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), people: []models.ItemPerson{stored}}}
		people := []models.ItemPerson{{Person: models.Person{Name: "Alex", TmdbID: "42"}, Kind: models.PersonKindActor}}
		if err := s.enrichLocalPeople(t.Context(), "movie-1", people); err != nil {
			t.Fatal(err)
		}
		return people[0]
	}

	if got := enrich(stored); got.PhotoPath != "" || got.PhotoSourcePath != "" || got.PhotoThumbhash != "" || got.Character != "Hero" {
		t.Errorf("newly identified actor = %+v, want the title's role and no shared photo", got)
	}
	// A stored credit with an ID of its own is one person, so the title's only
	// Alex is still them.
	stored.ImdbID = "nm0000042"
	if got := enrich(stored); got.PhotoPath != stored.PhotoPath || got.ImdbID != stored.ImdbID {
		t.Errorf("actor identified by another provider = %+v, want the stored photo and ID", got)
	}
}
