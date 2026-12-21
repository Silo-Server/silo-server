package catalog

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
)

type countingCardImageResolver struct {
	batchCalls  int
	singleCalls int
}

func (r *countingCardImageResolver) ResolveImageURL(_ context.Context, path, _ string) string {
	r.singleCalls++
	return "single:" + path
}

func (r *countingCardImageResolver) ResolveImageURLs(_ context.Context, paths []string, variant string) map[string]string {
	r.batchCalls++
	out := make(map[string]string, len(paths))
	for _, p := range paths {
		out[p] = "batch:" + variant + ":" + p
	}
	return out
}

func TestDetailServiceGetItemCardsByIDsDB(t *testing.T) {
	ctx := t.Context()
	pool := newTestPool(t)

	prefix := fmt.Sprintf("cards-batch-%d", time.Now().UnixNano())
	movieID, hiddenMovieID := prefix+"-movie", prefix+"-hidden"
	seriesID, seasonID, epID := prefix+"-series", prefix+"-s1", prefix+"-s1e1"
	var visLib, hidLib int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('mixed',$1) RETURNING id`, prefix+"-vis").Scan(&visLib); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, prefix+"-hid").Scan(&hidLib); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM episode_libraries WHERE episode_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM seasons WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_item_libraries WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN ($1,$2)`, visLib, hidLib)
	})

	for _, row := range []struct {
		id, kind string
		lib      int
	}{
		{movieID, "movie", visLib},
		{seriesID, "series", visLib},
		{hiddenMovieID, "movie", hidLib},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,genres,default_metadata_language,poster_path) VALUES($1,$2,'T','{}','en',$3)`, row.id, row.kind, "p/"+row.id+".jpg"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, row.id, row.lib); err != nil {
			t.Fatal(err)
		}
	}
	seasons := NewSeasonRepository(pool)
	episodes := NewEpisodeRepository(pool)
	if err := seasons.Upsert(ctx, &models.Season{ContentID: seasonID, SeriesID: seriesID, SeasonNumber: 1, Title: "Season 1", PosterPath: "p/s1.jpg", DefaultMetadataLanguage: "en"}); err != nil {
		t.Fatal(err)
	}
	if err := episodes.Upsert(ctx, &models.Episode{ContentID: epID, SeriesID: seriesID, SeasonID: seasonID, SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot", StillPath: "s/e1/original.jpg", DefaultMetadataLanguage: "en"}); err != nil {
		t.Fatal(err)
	}

	untitledID := prefix + "-s1e2"
	if err := episodes.Upsert(ctx, &models.Episode{ContentID: untitledID, SeriesID: seriesID, SeasonID: seasonID, SeasonNumber: 1, EpisodeNumber: 2, Title: "   ", DefaultMetadataLanguage: "en"}); err != nil {
		t.Fatal(err)
	}

	svc := NewDetailService(NewItemRepository(pool), episodes, seasons, nil, nil)
	svc.seasonLocRepo = NewSeasonLocalizationRepository(pool)
	svc.episodeLocRepo = NewEpisodeLocalizationRepository(pool)
	if err := svc.seasonLocRepo.Upsert(ctx, &models.SeasonLocalization{SeasonContentID: seasonID, Language: "fr", Title: "Saison 1", PosterPath: "p/s1-fr.jpg"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.episodeLocRepo.Upsert(ctx, &models.EpisodeLocalization{EpisodeContentID: epID, Language: "fr", Title: "Pilote", Overview: "Résumé"}); err != nil {
		t.Fatal(err)
	}
	resolver := &countingCardImageResolver{}
	svc.SetImageResolver(resolver)

	cards, err := svc.GetCatalogBatchCardsByIDs(ctx, []string{movieID, seriesID, seasonID, epID, untitledID, hiddenMovieID}, AccessFilter{
		AllowedLibraryIDs:    []int{visLib},
		PresentationLanguage: "fr",
		ImageWidths:          imagesize.Widths{Poster: 1100, Still: 250},
	})
	if err != nil {
		t.Fatalf("GetItemCardsByIDs: %v", err)
	}
	for _, want := range []string{movieID, seriesID, seasonID, epID, untitledID} {
		if cards[want] == nil {
			t.Fatalf("missing card for %s", want)
		}
	}
	if cards[hiddenMovieID] != nil {
		t.Fatalf("hidden movie should not be returned")
	}
	if cards[seasonID].Type != "season" || cards[seasonID].SeriesID != seriesID {
		t.Fatalf("season card = %+v", cards[seasonID])
	}
	if cards[epID].Type != "episode" || cards[epID].SeriesID != seriesID {
		t.Fatalf("episode card = %+v", cards[epID])
	}
	if got := cards[epID].PosterURL; !strings.HasSuffix(got, "s/e1/w1280.jpg") {
		t.Errorf("episode poster for 1100px = %q, want the 1280px still", got)
	}
	if cards[seasonID].Title != "Saison 1" || !strings.HasSuffix(cards[seasonID].PosterURL, "p/s1-fr.jpg") || cards[epID].Title != "Pilote" || cards[epID].Overview != "Résumé" {
		t.Errorf("localized season/episode = %q %q %q %q", cards[seasonID].Title, cards[seasonID].PosterURL, cards[epID].Title, cards[epID].Overview)
	}
	if got := cards[untitledID].Title; got != "Episode 2" {
		t.Errorf("untitled episode card = %q, want Episode 2", got)
	}
	if resolver.singleCalls != 0 {
		t.Fatalf("single image presign calls = %d, want 0 (must batch)", resolver.singleCalls)
	}
	if resolver.batchCalls == 0 {
		t.Fatal("expected batched image presign calls")
	}
}
