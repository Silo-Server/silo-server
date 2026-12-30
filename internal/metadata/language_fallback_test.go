package metadata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// languageTextProvider answers each request with the text it has in the
// requested language, recording the languages it was asked for.
type languageTextProvider struct {
	slug     string
	types    []string
	items    map[string]*MetadataResult
	seasons  map[string][]SeasonResult
	episodes map[string][]EpisodeResult
	failIn   string

	mu        sync.Mutex
	requested []string
}

func (p *languageTextProvider) Slug() string { return p.slug }
func (p *languageTextProvider) Name() string { return p.slug }
func (p *languageTextProvider) record(language string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requested = append(p.requested, language)
	if language == p.failIn {
		return errors.New("provider unavailable")
	}
	return nil
}

func (p *languageTextProvider) GetMetadata(_ context.Context, req MetadataRequest) (*MetadataResult, error) {
	if err := p.record(req.Language); err != nil {
		return nil, err
	}
	item := p.items[req.Language]
	if item == nil {
		return &MetadataResult{}, nil
	}
	cp := *item
	cp.HasMetadata = true
	return &cp, nil
}

func (p *languageTextProvider) GetSeasons(_ context.Context, req SeasonsRequest) ([]SeasonResult, error) {
	if err := p.record(req.Language); err != nil {
		return nil, err
	}
	return slices.Clone(p.seasons[req.Language]), nil
}

func (p *languageTextProvider) GetEpisodes(_ context.Context, req EpisodesRequest) ([]EpisodeResult, error) {
	if err := p.record(req.Language); err != nil {
		return nil, err
	}
	return slices.Clone(p.episodes[req.Language]), nil
}

// gatedFallbackProvider holds its English episode fetches at a gate, then for
// delay, so a test sees whether they run at once and controls which ends first.
type gatedFallbackProvider struct {
	*languageTextProvider
	gate  *fetchGate
	delay time.Duration
	err   error
	asked *[]string
}

func (p gatedFallbackProvider) GetEpisodes(ctx context.Context, req EpisodesRequest) ([]EpisodeResult, error) {
	if req.Language != "en" {
		return []EpisodeResult{{SeasonNumber: req.SeasonNumber, EpisodeNumber: 1}}, nil
	}
	if p.asked != nil {
		*p.asked = append(*p.asked, fmt.Sprintf("%s %d", p.slug, req.SeasonNumber))
	}
	p.gate.wait()
	time.Sleep(p.delay) //nolint:forbidigo // fake time in a synctest bubble orders the calls' finish
	if p.err != nil {
		return nil, p.err
	}
	return []EpisodeResult{{SeasonNumber: req.SeasonNumber, EpisodeNumber: 1, Title: fmt.Sprintf("%s %d", p.slug, req.SeasonNumber)}}, nil
}

// refreshFallbackSeries refreshes a series in a Swedish library, with English as
// the fallback, whose providers have three seasons and no Swedish episode text.
func refreshFallbackSeries(t *testing.T, reset bool, tmdb, tvdb gatedFallbackProvider) (*testHarness, error) {
	t.Helper()
	chain := []Provider{&tmdb, &tvdb}
	for slug, p := range map[string]*gatedFallbackProvider{"tmdb": &tmdb, "tvdb": &tvdb} {
		p.languageTextProvider = &languageTextProvider{
			slug: slug, types: []string{"series"},
			seasons: map[string][]SeasonResult{"sv": {{SeasonNumber: 1}, {SeasonNumber: 2}, {SeasonNumber: 3}}},
			items:   map[string]*MetadataResult{"sv": {Title: "Serie", ProviderIDs: map[string]string{slug: fanoutIDs[slug]}}},
		}
	}
	h := seedFanoutSeries(t)
	h.itemRepo.items[fanoutSeriesID].DefaultMetadataLanguage = "sv"
	h.service.SetFallbackLanguage("en")
	_, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
		ContentID: fanoutSeriesID, Language: "sv", Mode: ModeManualRefresh, resetToProvider: reset,
	}, chain)
	return h, err
}

// A series without text in its library's language asks every provider for every
// season in the fallback language at once. The first provider in the chain still
// names the episodes, whichever answers first.
func TestFallbackEpisodesAreFetchedAtOnceAndFoldedInChainOrder(t *testing.T) {
	for _, delays := range [][2]time.Duration{{time.Millisecond, time.Second}, {time.Second, time.Millisecond}} {
		synctest.Test(t, func(t *testing.T) {
			bubbleAfterIDEpoch()
			gate := newFetchGate(6)
			h, err := refreshFallbackSeries(t, false,
				gatedFallbackProvider{gate: gate, delay: delays[0]}, gatedFallbackProvider{gate: gate, delay: delays[1]})
			if err != nil {
				t.Fatalf("refresh: %v", err)
			}
			gate.check(t, "fallback GetEpisodes")
			for season := 1; season <= 3; season++ {
				episode, err := h.service.episodeRepo.GetBySeriesAndNumber(context.Background(), fanoutSeriesID, season, 1)
				if err != nil {
					t.Fatalf("load S%02dE01: %v", season, err)
				}
				if want := fmt.Sprintf("tmdb %d", season); episode.Title != want {
					t.Errorf("S%02dE01 title = %q with delays %v, want %q", season, episode.Title, delays, want)
				}
			}
		})
	}
}

// A reset empties what its providers don't send, so it stops at the first
// fallback lookup that isn't answered, without asking later ones.
func TestResetStopsAtTheFirstUnansweredFallbackEpisodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bubbleAfterIDEpoch()
		var asked []string
		_, err := refreshFallbackSeries(t, true, gatedFallbackProvider{asked: &asked},
			gatedFallbackProvider{asked: &asked, err: errors.New("tvdb down")})
		if err == nil || !strings.Contains(err.Error(), "tvdb down") {
			t.Fatalf("reset error = %v, want the failed tvdb lookup", err)
		}
		if want := []string{"tmdb 1", "tvdb 1"}; !slices.Equal(asked, want) {
			t.Fatalf("reset asked %v, want %v", asked, want)
		}
	})
}
