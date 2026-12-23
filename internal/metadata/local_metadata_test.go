package metadata

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
)

// Stored durable ids are protected: the NFO's id set replaces only the
// unprotected (tag-derived) ids.
func TestInitialMatch_NFOIDsKeepProtectedStoredIDs(t *testing.T) {
	t.Parallel()
	h := newTestHarness()

	nfo := &localHintStubProvider{
		hints:    map[string]string{"tmdb": "222"},
		metadata: &MetadataResult{HasMetadata: true, Title: "Right Movie"},
	}
	remote := &remoteStubProvider{
		slug:     "tmdb",
		metadata: &MetadataResult{HasMetadata: true, Title: "Right Movie", ProviderIDs: map[string]string{"tmdb": "222"}},
	}

	_, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
		Hints:       &MatchHints{Title: "Right Movie", Year: 2020, Type: "movie", ImdbID: "tt0000111"},
		ProviderIDs: map[string]string{"tvdb": "555"},
		Language:    "en",
		Mode:        ModeInitialMatch,
	}, []Provider{nfo, remote})
	if err != nil {
		t.Fatalf("ProcessWithProviders: %v", err)
	}
	ids := remote.lastMetadataIDs()
	if ids["tmdb"] != "222" || ids["tvdb"] != "555" || ids["imdb"] != "" {
		t.Errorf("remote GetMetadata ids = %v, want NFO tmdb 222, protected tvdb 555, tag imdb dropped", ids)
	}
}

// unreadableNFOStub is a local provider whose NFO exists but cannot be read,
// as during a dropped network mount. Like the real provider, it gives no
// identity hints and reports the read error from Search and GetMetadata.
type unreadableNFOStub struct {
	*localHintStubProvider
}

var errUnreadableNFO = fmt.Errorf("%w: /media/Film (2001)/movie.nfo: input/output error", ErrLocalMetadataUnavailable)

func (p unreadableNFOStub) IdentityHints(context.Context, SearchQuery) map[string]string { return nil }

func (p unreadableNFOStub) Search(context.Context, SearchQuery) ([]SearchResult, error) {
	return nil, errUnreadableNFO
}

func (p unreadableNFOStub) GetMetadata(context.Context, MetadataRequest) (*MetadataResult, error) {
	return nil, errUnreadableNFO
}

func seedNFOFilledMovie(t *testing.T, h *testHarness) {
	t.Helper()
	seedMovieItem(t, h, "movie-tmdb-194", "Le Fabuleux Destin d'Amélie Poulain", 2001)
	item := h.itemRepo.items["movie-tmdb-194"]
	item.TmdbID = "194"
	item.Overview = "NFO plot"
}

// A manual refresh replaces unlocked fields. When the NFO cannot be read it
// must stop instead of letting remote values overwrite what the NFO set.
func TestManualRefresh_UnreadableNFOKeepsStoredValues(t *testing.T) {
	t.Parallel()
	h := newTestHarness()
	seedNFOFilledMovie(t, h)

	remote := &remoteStubProvider{
		slug:     "tmdb",
		metadata: &MetadataResult{HasMetadata: true, Title: "Amélie", Overview: "TMDB plot", ProviderIDs: map[string]string{"tmdb": "194"}},
	}
	_, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
		ContentID: "movie-tmdb-194",
		Language:  "en",
		Mode:      ModeManualRefresh,
	}, []Provider{unreadableNFOStub{&localHintStubProvider{}}, remote})
	if !errors.Is(err, ErrLocalMetadataUnavailable) {
		t.Fatalf("ProcessWithProviders() error = %v, want ErrLocalMetadataUnavailable", err)
	}
	item := h.itemRepo.items["movie-tmdb-194"]
	if item.Title != "Le Fabuleux Destin d'Amélie Poulain" || item.Overview != "NFO plot" {
		t.Errorf("stored item = %q / %q, want the NFO values kept", item.Title, item.Overview)
	}
}

// imageCountingRemote is a remote provider that counts artwork fetches.
type imageCountingRemote struct {
	*remoteStubProvider
	imageCalls atomic.Int32
}

func (p *imageCountingRemote) GetImages(context.Context, ImageRequest) ([]RemoteImage, error) {
	p.imageCalls.Add(1)
	return nil, nil
}

// An initial match whose NFO cannot be read waits for it: a title match found
// meanwhile is not committed, since the NFO may name a different title, and
// the outcome is transient so the match queue retries. The decision is made
// before the artwork and child phases, so a retry costs no remote fetches
// it would discard.
func TestInitialMatch_UnreadableNFODefersTheMatch(t *testing.T) {
	t.Parallel()
	h := newTestHarness()

	remote := &imageCountingRemote{remoteStubProvider: &remoteStubProvider{
		slug: "tmdb",
		searchResults: []SearchResult{{
			Name: "Fixture Latin1", Year: 2001, Provider: "tmdb", ProviderIDs: map[string]string{"tmdb": "111"},
		}},
		metadata: &MetadataResult{HasMetadata: true, Title: "Fixture Latin1", Year: 2001, ProviderIDs: map[string]string{"tmdb": "111"}},
	}}
	result, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
		Hints:    &MatchHints{Title: "Fixture Latin1", Year: 2001, Type: "movie"},
		Language: "en",
		Mode:     ModeInitialMatch,
	}, []Provider{unreadableNFOStub{&localHintStubProvider{}}, remote})
	if err != nil {
		t.Fatalf("ProcessWithProviders: %v", err)
	}
	if result == nil || result.Updated || result.Decision == nil || result.Decision.Outcome != MatchOutcomeProviderTransient {
		t.Fatalf("result = %#v, want a transient decision and nothing persisted", result)
	}
	if calls := remote.imageCalls.Load(); calls != 0 {
		t.Errorf("artwork fetched %d times for a deferred match, want 0", calls)
	}
	if hasTransientMatchError([]error{fmt.Errorf("nfo: %w", ErrLocalMetadataUnavailable)}) != true {
		t.Errorf("an unreadable local sidecar must classify as transient")
	}
}

// transientRemote fails every call as an unreachable provider does.
type transientRemote struct{ slug string }

func (p transientRemote) Slug() string { return p.slug }
func (p transientRemote) Name() string { return p.slug }
func (p transientRemote) Search(context.Context, SearchQuery) ([]SearchResult, error) {
	return nil, errors.New(p.slug + ": request timeout")
}
func (p transientRemote) GetMetadata(context.Context, MetadataRequest) (*MetadataResult, error) {
	return nil, errors.New(p.slug + ": request timeout")
}
