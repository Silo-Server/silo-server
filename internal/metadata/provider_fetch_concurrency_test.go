package metadata

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// fetchGate holds each call until need calls wait at once, which only
// happens when they run concurrently. Tests run in a synctest bubble, so a
// call made in turn times out at once instead of after a real wait, and the
// gate records it.
type fetchGate struct {
	need int

	mu       sync.Mutex
	arrived  int
	open     chan struct{}
	timedOut bool
}

func newFetchGate(need int) *fetchGate {
	return &fetchGate{need: need, open: make(chan struct{})}
}

func (g *fetchGate) wait() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.arrived++
	if g.arrived == g.need {
		close(g.open)
	}
	g.mu.Unlock()
	select {
	case <-g.open:
	case <-time.After(time.Minute):
		g.mu.Lock()
		g.timedOut = true
		g.mu.Unlock()
	}
}

func (g *fetchGate) check(t *testing.T, name string) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.timedOut || g.arrived != g.need {
		t.Errorf("%s calls: %d arrived, want %d in flight at once (timed out %v)", name, g.arrived, g.need, g.timedOut)
	}
}

// bubbleAfterIDEpoch moves a synctest bubble's clock, which starts in 2000,
// past the content ID epoch. Sleeping in a bubble takes no real time.
func bubbleAfterIDEpoch() {
	time.Sleep(time.Until(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))) //nolint:forbidigo // fake time in a synctest bubble
}

type fetchGates struct {
	search, images, seasons, episodes *fetchGate
}

// fanoutProvider is a remote provider whose calls wait on shared gates and
// then take delay, so a test controls the order the calls finish in.
type fanoutProvider struct {
	slug  string
	gates fetchGates
	delay time.Duration

	searchErr  error
	episodeErr map[int]error
	seasons    []int

	mu        sync.Mutex
	searchIDs []map[string]string
}

func (p *fanoutProvider) Slug() string { return p.slug }
func (p *fanoutProvider) Name() string { return p.slug }
func (p *fanoutProvider) finish(gate *fetchGate) {
	gate.wait()
	time.Sleep(p.delay) //nolint:forbidigo // fake time in a synctest bubble orders the calls' finish
}

func (p *fanoutProvider) Search(_ context.Context, q SearchQuery) ([]SearchResult, error) {
	p.mu.Lock()
	p.searchIDs = append(p.searchIDs, maps.Clone(q.ProviderIDs))
	p.mu.Unlock()
	p.finish(p.gates.search)
	if p.searchErr != nil {
		return nil, p.searchErr
	}
	return []SearchResult{{
		Name: "Heat", Year: 1995, Provider: p.slug,
		ProviderIDs: map[string]string{p.slug: fanoutIDs[p.slug]},
	}}, nil
}

func (p *fanoutProvider) GetMetadata(_ context.Context, req MetadataRequest) (*MetadataResult, error) {
	return &MetadataResult{
		HasMetadata: true,
		Title:       "Heat",
		Year:        1995,
		Overview:    p.slug + " overview",
		ProviderIDs: map[string]string{p.slug: req.ProviderIDs[p.slug]},
	}, nil
}

func (p *fanoutProvider) GetImages(context.Context, ImageRequest) ([]RemoteImage, error) {
	p.finish(p.gates.images)
	return []RemoteImage{{
		ProviderID: p.slug, URL: "https://img.example/" + p.slug + "/poster.jpg",
		Type: ImagePoster, Language: "en", Width: 1000, Height: 1500, Rating: 5,
	}}, nil
}

func (p *fanoutProvider) GetSeasons(context.Context, SeasonsRequest) ([]SeasonResult, error) {
	p.finish(p.gates.seasons)
	var seasons []SeasonResult
	for _, number := range p.seasons {
		seasons = append(seasons, SeasonResult{SeasonNumber: number, Title: fmt.Sprintf("%s season %d", p.slug, number)})
	}
	return seasons, nil
}

func (p *fanoutProvider) GetEpisodes(_ context.Context, req EpisodesRequest) ([]EpisodeResult, error) {
	p.finish(p.gates.episodes)
	if err := p.episodeErr[req.SeasonNumber]; err != nil {
		return nil, err
	}
	return []EpisodeResult{{
		SeasonNumber: req.SeasonNumber, EpisodeNumber: 1,
		Title:       fmt.Sprintf("%s S%02dE01", p.slug, req.SeasonNumber),
		ProviderIDs: map[string]string{p.slug: fmt.Sprintf("%d01", req.SeasonNumber)},
	}}, nil
}

const fanoutSeriesID = "series-fanout"

// fanoutIDs are the series' ids at each remote provider.
var fanoutIDs = map[string]string{"tmdb": "100", "tvdb": "200"}

func seedFanoutSeries(t *testing.T) *testHarness {
	t.Helper()
	h := newTestHarness()
	h.service.seasonRepo = newFakeSeasonRepo()
	h.service.episodeRepo = newFakeEpisodeRepo()
	h.itemRepo.items[fanoutSeriesID] = &models.MediaItem{
		ContentID:               fanoutSeriesID,
		Type:                    "series",
		Title:                   "Heat",
		TmdbID:                  "100",
		TvdbID:                  "200",
		Status:                  "matched",
		DefaultMetadataLanguage: "en",
	}
	return h
}

func refreshFanoutSeries(h *testHarness, chain []Provider) error {
	_, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
		ContentID:   fanoutSeriesID,
		ProviderIDs: map[string]string{"tmdb": "100", "tvdb": "200"},
		Language:    "en",
		Mode:        ModeManualRefresh,
	}, chain)
	return err
}

// A series refresh asks every image and season provider at once, then every
// (season, provider) episode fetch at once, and what it stores does not depend
// on the order the calls finish in.
func TestSeriesRefreshFetchesConcurrentlyAndFoldsInChainOrder(t *testing.T) {
	type stored struct {
		poster   string
		overview string
		seasons  []string
		episodes []string
	}
	run := func(t *testing.T, tmdbDelay, tvdbDelay time.Duration) stored {
		var got stored
		synctest.Test(t, func(t *testing.T) {
			bubbleAfterIDEpoch()
			gates := fetchGates{images: newFetchGate(2), seasons: newFetchGate(2), episodes: newFetchGate(6)}
			// Images and seasons share one fan-out: all four calls at once.
			gates.seasons = gates.images
			gates.images.need = 4
			tmdb := &fanoutProvider{slug: "tmdb", gates: gates, delay: tmdbDelay, seasons: []int{1, 2, 3}}
			tvdb := &fanoutProvider{slug: "tvdb", gates: gates, delay: tvdbDelay, seasons: []int{1, 2, 3}}
			h := seedFanoutSeries(t)

			if err := refreshFanoutSeries(h, []Provider{tmdb, tvdb}); err != nil {
				t.Fatalf("refresh: %v", err)
			}
			gates.images.check(t, "GetImages+GetSeasons")
			gates.episodes.check(t, "GetEpisodes")

			item := h.itemRepo.items[fanoutSeriesID]
			got.poster, got.overview = item.PosterPath, item.Overview
			seasons := h.service.seasonRepo.(*fakeSeasonRepo)
			seasons.mu.Lock()
			for _, season := range seasons.seasons {
				if season.SeriesID == fanoutSeriesID {
					got.seasons = append(got.seasons, fmt.Sprintf("%d:%s", season.SeasonNumber, season.Title))
				}
			}
			seasons.mu.Unlock()
			episodes := h.service.episodeRepo.(*fakeEpisodeRepo)
			episodes.mu.Lock()
			for _, episode := range episodes.episodes {
				if episode.SeriesID == fanoutSeriesID {
					got.episodes = append(got.episodes, fmt.Sprintf("S%02dE%02d:%s", episode.SeasonNumber, episode.EpisodeNumber, episode.Title))
				}
			}
			episodes.mu.Unlock()
			slices.Sort(got.seasons)
			slices.Sort(got.episodes)
		})
		return got
	}

	tmdbFirst := run(t, time.Millisecond, time.Second)
	tvdbFirst := run(t, time.Second, time.Millisecond)
	if len(tmdbFirst.episodes) != 3 || len(tmdbFirst.seasons) != 3 {
		t.Fatalf("stored seasons %v and episodes %v, want three of each", tmdbFirst.seasons, tmdbFirst.episodes)
	}
	if !strings.Contains(tmdbFirst.episodes[0], "tmdb") {
		t.Errorf("episodes = %v, want the first provider in the chain to number them", tmdbFirst.episodes)
	}
	if fmt.Sprint(tmdbFirst) != fmt.Sprint(tvdbFirst) {
		t.Fatalf("stored series depends on which provider answers first:\n tmdb first: %+v\n tvdb first: %+v", tmdbFirst, tvdbFirst)
	}
}
