package metadata

import (
	"context"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// requestRecordingProvider answers every metadata request with one movie and
// records the language and provider IDs of each request.
type requestRecordingProvider struct {
	mu       sync.Mutex
	requests []MetadataRequest
}

func (p *requestRecordingProvider) Slug() string       { return "capture" }
func (p *requestRecordingProvider) Name() string       { return "capture" }
func (p *requestRecordingProvider) ForTypes() []string { return []string{"movie"} }

func (p *requestRecordingProvider) GetMetadata(_ context.Context, req MetadataRequest) (*MetadataResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	req.ProviderIDs = maps.Clone(req.ProviderIDs)
	p.requests = append(p.requests, req)
	return &MetadataResult{HasMetadata: true, Title: "A Film", ProviderIDs: map[string]string{"tmdb": "200"}}, nil
}

// storingProviderIDRepo stores what ReplaceByContentID writes, so a later read
// sees it, as the database does.
type storingProviderIDRepo struct{ *fakeProviderIDRepo }

func (r storingProviderIDRepo) ReplaceByContentID(ctx context.Context, contentID string, providerIDs map[string]string) error {
	if err := r.fakeProviderIDRepo.ReplaceByContentID(ctx, contentID, providerIDs); err != nil {
		return err
	}
	var rows []*models.MediaItemProviderID
	for provider, id := range providerIDs {
		rows = append(rows, &models.MediaItemProviderID{ContentID: contentID, ItemType: "movie", Provider: provider, ProviderID: id})
	}
	r.set(contentID, rows...)
	return nil
}

// An Identify without a library (an admin split whose files span two
// libraries) runs once per metadata language of the item's libraries. The
// first pass corrects the match; the second must fetch with the corrected
// IDs, not write the previous match's IMDb ID back.
func TestIdentifyAcrossLibraryLanguagesKeepsTheCorrection(t *testing.T) {
	const contentID = "146000000000000100"
	h := newTestHarness()
	providerRepo := seedWrongMatch(t, h, contentID)
	h.service.providerIDRepo = storingProviderIDRepo{providerRepo}
	h.itemRepo.items[contentID].DefaultMetadataLanguage = "en"
	h.libraryRepo.setMetadataLanguages(contentID, []string{"en", "fr"}, nil)
	provider := &requestRecordingProvider{}
	h.service.chainCache = map[string]chainCacheEntry{}
	for _, level := range []string{"series", "movie"} {
		h.service.chainCache[chainCacheKeyForTest(0, level)] = chainCacheEntry{providers: []Provider{provider}, expiresAt: time.Now().Add(time.Hour)}
	}
	if _, err := h.service.Process(t.Context(), ProcessRequest{
		ContentID: contentID, ProviderIDs: map[string]string{"tmdb": "200"}, Mode: ModeIdentify,
	}); err != nil {
		t.Fatalf("Process: %v", err)
	}
	var languages []string
	for _, req := range provider.requests {
		languages = append(languages, req.Language)
		if req.ProviderIDs["imdb"] != "" {
			t.Errorf("%s pass fetched with the previous match's IMDb ID %q", req.Language, req.ProviderIDs["imdb"])
		}
	}
	if !slices.Equal(languages, []string{"en", "fr"}) {
		t.Errorf("fetched languages = %v, want [en fr]", languages)
	}
	assertIdentityIDs(t, h, providerRepo, contentID, "200", "")
}

// An admin's item refresh also runs once per library language. When a
// corrected NFO changes the match in the first pass, the second must not put
// the previous match's IMDb ID back.
func TestManualRefreshAcrossLibraryLanguagesKeepsTheNFOCorrection(t *testing.T) {
	const contentID = "146000000000000100"
	h := newTestHarness()
	providerRepo := seedWrongMatch(t, h, contentID)
	h.service.providerIDRepo = storingProviderIDRepo{providerRepo}
	h.itemRepo.items[contentID].DefaultMetadataLanguage = "en"
	h.libraryRepo.setMetadataLanguages(contentID, []string{"en", "fr"}, nil)
	nfo := &localHintStubProvider{hints: map[string]string{"tmdb": "200"}, metadata: &MetadataResult{HasMetadata: true, Title: "Right Film"}}
	remote := &remoteStubProvider{slug: "tmdb", metadata: &MetadataResult{HasMetadata: true, Title: "Right Film", Year: 2015, ProviderIDs: map[string]string{"tmdb": "200"}}}
	h.service.chainCache = map[string]chainCacheEntry{}
	for _, level := range []string{"series", "movie"} {
		h.service.chainCache[chainCacheKeyForTest(0, level)] = chainCacheEntry{providers: []Provider{nfo, remote}, expiresAt: time.Now().Add(time.Hour)}
	}
	if _, err := h.service.Process(t.Context(), ProcessRequest{ContentID: contentID, Mode: ModeManualRefresh}); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got := remote.lastMetadataIDs()["imdb"]; got != "" {
		t.Errorf("the second pass fetched with the previous match's IMDb ID %q", got)
	}
	assertIdentityIDs(t, h, providerRepo, contentID, "200", "")
}
