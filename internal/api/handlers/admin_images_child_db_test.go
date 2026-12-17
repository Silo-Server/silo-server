package handlers

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

type childImageProbe struct {
	*metadata.MetadataService
	MatchFolderLookup
	beforeLookup func()
	request      string
}

func (p *childImageProbe) GetFolderIDForItem(context.Context, string) (int, error) {
	if p.beforeLookup != nil {
		p.beforeLookup()
	}
	return 1, nil
}

func (p *childImageProbe) FetchEpisodeImages(_ context.Context, ids map[string]string, _ string, _ int, season, number int, episodeIDs map[string]string) ([]metadata.RemoteImage, map[string]string, error) {
	p.request = fmt.Sprintf("%s S%dE%d tmdb=%s", ids["tvdb"], season, number, episodeIDs["tmdb"])
	return nil, nil, nil
}

func (p *childImageProbe) FetchSeasonImages(_ context.Context, ids map[string]string, _ string, _ int, season int) ([]metadata.RemoteImage, map[string]string, error) {
	p.request = fmt.Sprintf("%s S%d", ids["tvdb"], season)
	return nil, nil, nil
}

// The folder lookup sits between reading the child and loading the series IDs.
// Commit a correction there so the test exercises the race without a timer.
func TestAdminImagesCheckChildAgainstSeriesSnapshotDB(t *testing.T) {
	pool := matchTestPool(t)
	ctx := t.Context()
	series := fmt.Sprintf("artwork-%d", time.Now().UnixNano())
	season, episode := series+"-s1", series+"-s1e1"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	other := series + "-other"
	exec(`INSERT INTO media_items (content_id, type, title, tvdb_id)
	      VALUES ($1, 'series', 'Show', '100'), ($2, 'series', 'Other', '300')`, series, other)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1,$2)`, series, other)
	})
	seasons, episodes := catalog.NewSeasonRepository(pool), catalog.NewEpisodeRepository(pool)
	if err := seasons.Upsert(ctx, &models.Season{ContentID: season, SeriesID: series, SeasonNumber: 1}); err != nil {
		t.Fatal(err)
	}
	if err := episodes.Upsert(ctx, &models.Episode{ContentID: episode, SeriesID: series, SeasonID: season, SeasonNumber: 1, EpisodeNumber: 1, TmdbID: "123"}); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE episodes SET provider_season_number=2, provider_episode_number=3 WHERE content_id=$1`, episode)

	probe := &childImageProbe{MetadataService: metadata.NewMetadataService(nil, nil, nil, nil, nil,
		episodes, seasons, nil, catalog.NewFolderRepository(pool), nil, nil, nil, nil, nil)}
	h := NewAdminImageHandler(catalog.NewItemRepository(pool), seasons, episodes, probe, probe, nil, nil)
	check := func(id, want string, change func()) {
		t.Helper()
		probe.request, probe.beforeLookup = "", change
		view, err := h.GetAdminItemImages(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if probe.request != want {
			t.Errorf("provider request %q, want %q", probe.request, want)
		}
		if warned := view.ProviderErrors["chain"] != ""; warned != (change != nil) {
			t.Errorf("provider errors %v, want a warning only when the child changed", view.ProviderErrors)
		}
	}
	check(episode, "100 S2E3 tmdb=123", nil)
	check(episode, "", func() {
		exec(`WITH corrected AS (UPDATE media_items SET tvdb_id='200' WHERE content_id=$1)
		      UPDATE episodes SET tmdb_id='', provider_season_number=NULL, provider_episode_number=NULL WHERE content_id=$2`, series, episode)
	})
	check(episode, "200 S1E1 tmdb=", nil)
	check(episode, "", func() {
		exec(`UPDATE episodes SET provider_season_number=3, provider_episode_number=4 WHERE content_id=$1`, episode)
	})
	check(episode, "", func() {
		exec(`UPDATE episodes SET imdb_id='tt123' WHERE content_id=$1`, episode)
	})
	check(episode, "", func() {
		exec(`UPDATE episodes SET series_id=$2, season_id=NULL WHERE content_id=$1`, episode, other)
	})
	check(season, "200 S1", nil)
	check(season, "", func() { exec(`DELETE FROM seasons WHERE content_id=$1`, season) })
}
