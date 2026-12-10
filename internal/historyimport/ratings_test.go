package historyimport

import (
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// An import adds the source's movie and series ratings only where the profile
// has none, keeps the source's rating time, counts what it added, and reports
// episode ratings in one warning instead of writing them.
func TestImportedRatingsKeepSiloRatingsPostgres(t *testing.T) {
	repo := limitsRepository(t)
	ctx := t.Context()
	if _, err := repo.pool.Exec(ctx, `CREATE TABLE user_ratings(user_id integer,profile_id text,media_item_id text,rating integer,rated_at timestamptz,
 PRIMARY KEY(user_id,profile_id,media_item_id));
 INSERT INTO user_ratings VALUES(1,'p','movie',3,'2020-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	queued, err := repo.EnqueueAdminRun(ctx, 1, AdminRunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	claimed, claim, err := repo.claimAdminRun(ctx)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	ratedAt := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	playedAt := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
	records := []Record{
		{ExternalID: "movie", Kind: KindMovie, IMDbID: "tt1234567", Rating: 8, NoWatchState: true},
		{ExternalID: "series", Kind: KindSeries, TVDBID: "9000", Rating: 10, RatedAt: &ratedAt, NoWatchState: true},
		{ExternalID: "episode", Kind: KindEpisode, SeriesTVDBID: "9000", SeasonNumber: 1, EpisodeNumber: 1, Played: true,
			DurationSeconds: 100, UpdatedAt: playedAt, LastPlayedAt: &playedAt, Rating: 6},
	}
	ratingsRepo := catalog.NewRatingsRepo(repo.pool)
	service := checkpointService(ctx, repo)
	service.SetRatingsWriter(ratingsRepo)
	service.executeRunWithClaim(claimed, &pagedProvider{records: records, stopAt: -1}, claim, true)

	got := runRow(t, repo, queued.ID)
	if got.Status != RunStatusCompleted || got.RatingsImported != 1 {
		t.Fatalf("run = %s ratings_imported=%d (%q), want completed with 1", got.Status, got.RatingsImported, got.ErrorMessage)
	}
	if !slices.Contains(got.Warnings, "skipped episode ratings (1)") {
		t.Fatalf("warnings = %v, want the episode rating counted", got.Warnings)
	}
	stored, err := ratingsRepo.ListAll(ctx, 1, "p")
	if err != nil {
		t.Fatal(err)
	}
	ratings := map[string]catalog.UserRating{}
	for _, rating := range stored {
		ratings[rating.MediaItemID] = rating
	}
	if len(ratings) != 2 || ratings["movie"].Score != 3 {
		t.Fatalf("ratings = %+v, want the profile's own movie rating kept and no episode rating", ratings)
	}
	if series := ratings["series"]; series.Score != 10 || !series.RatedAt.Equal(ratedAt) {
		t.Fatalf("series rating = %+v, want 10 rated at %v", series, ratedAt)
	}
}
