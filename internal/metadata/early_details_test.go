package metadata

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/models"
)

// detailsClient answers GetMetadata from the IDs it is sent, after waiting at
// gate and then for delay, and records those IDs.
type detailsClient struct {
	fakePluginMetadataClient
	gate   *fetchGate
	delay  time.Duration
	answer func(ids map[string]string) (*pluginv1.MetadataItem, error)

	mu   sync.Mutex
	sent []map[string]string
}

func (c *detailsClient) GetMetadata(ctx context.Context, req *pluginv1.GetMetadataRequest) (*pluginv1.GetMetadataResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err() // as a gRPC client answers
	}
	ids := map[string]string{}
	for key, value := range req.GetProviderIds().AsMap() {
		ids[key] = fmt.Sprint(value)
	}
	c.mu.Lock()
	c.sent = append(c.sent, ids)
	c.mu.Unlock()
	c.gate.wait()
	time.Sleep(c.delay) //nolint:forbidigo // fake time in a synctest bubble orders the calls' finish
	item, err := c.answer(ids)
	return &pluginv1.GetMetadataResponse{Item: item}, err
}

// searchedClient also answers searches: with the title under the ID it was asked
// for (100 without one), or with an error for the TMDB IDs in rejects. It waits at
// searchGate once.
type searchedClient struct {
	*detailsClient
	searchGate *fetchGate
	searchOnce sync.Once
	rejects    map[string]error
}

func (c *searchedClient) Search(ctx context.Context, req *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	c.searchOnce.Do(c.searchGate.wait) // A failed search is tried in other ways.
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	id := "100"
	if asked := req.GetProviderIds().GetFields()["tmdb"].GetStringValue(); asked != "" {
		id = asked
	}
	if err := c.rejects[id]; err != nil {
		return nil, err
	}
	return &pluginv1.SearchMetadataResponse{Results: []*pluginv1.ProviderSearchResult{{ProviderId: id, Title: "Heat", Year: 1995}}}, nil
}

// MDBList is asked while TMDB fetches the details of a title it found, but with
// the effect it had when it was asked last: once per title, by an ID TMDB knows,
// and never without an advisory age it would have brought. Every other provider,
// and every other kind of run, still asks in turn.
func TestEnrichmentDetailsStartEarly(t *testing.T) {
	object := func(fields map[string]any) *structpb.Struct {
		value, err := structpb.NewStruct(fields)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	details := func(map[string]string) (*pluginv1.MetadataItem, error) {
		return &pluginv1.MetadataItem{Title: "Heat", Year: 1995, ContentRating: "R", ProviderIds: object(map[string]any{"tmdb": "100", "imdb": "tt0113277"})}, nil
	}
	// Like the real plugin, it asks by TMDB ID when it has one. Only that route
	// has the age.
	mdblist := func(sent map[string]string) (*pluginv1.MetadataItem, error) {
		item := &pluginv1.MetadataItem{ContentRating: "16"}
		if sent["tmdb"] == "100" {
			item.Metadata = object(map[string]any{"advisory_source": AdvisorySourceCommonSense, "advisory_age": 16})
		}
		return item, nil
	}
	timeout := func(map[string]string) (*pluginv1.MetadataItem, error) {
		return nil, status.Error(codes.DeadlineExceeded, "tmdb timeout")
	}
	type ids = map[string]string
	inTurn := []ids{{"tmdb": "100", "imdb": "tt0113277"}}

	for _, tc := range []struct {
		name     string
		provider string // instead of MDBList
		single   bool   // the plugin does not combine lookups
		refresh  bool
		answer   func(map[string]string) (*pluginv1.MetadataItem, error)
		delays   [2]time.Duration // of TMDB's details and of MDBList
		paused   bool             // MDBList's quota pause ends after the first lookup
		both     bool             // both calls must be in flight at once
		wantSent []ids            // to MDBList
		wantAge  int
	}{
		{name: "TMDB answers last", delays: [2]time.Duration{time.Second, 0}, both: true, wantSent: []ids{{"tmdb": "100"}}, wantAge: 16},
		{name: "MDBList answers last", delays: [2]time.Duration{0, time.Second}, both: true, wantSent: []ids{{"tmdb": "100"}}, wantAge: 16},
		{
			// It has the same declaration and may prefer the IMDb ID, which TMDB's
			// details bring.
			name: "another provider that combines lookups", provider: "ratings", wantSent: inTurn, wantAge: 16,
		},
		{name: "an MDBList that prefers the IMDb ID", single: true, wantSent: inTurn, wantAge: 16}, // 0.2.0
		{name: "a refresh", refresh: true, wantSent: inTurn, wantAge: 16},
		{
			name: "MDBList's quota pause ends", delays: [2]time.Duration{time.Second, 0},
			paused: true, wantSent: append([]ids{{"tmdb": "100"}}, inTurn...), wantAge: 16,
		},
		{name: "time runs out at TMDB", answer: timeout, delays: [2]time.Duration{time.Minute, 0}, wantSent: []ids{{"tmdb": "100"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bubbleAfterIDEpoch()
				first := &searchedClient{detailsClient: &detailsClient{answer: details, delay: tc.delays[0]}}
				if tc.answer != nil {
					first.answer = tc.answer
				}
				last := &detailsClient{answer: mdblist, delay: tc.delays[1]}
				if tc.paused {
					last.answer = func(map[string]string) (*pluginv1.MetadataItem, error) {
						last.answer = mdblist
						return nil, status.Error(codes.ResourceExhausted, "mdblist: request quota spent")
					}
				}
				if tc.both {
					first.gate = newFetchGate(2)
					last.gate = first.gate
				}
				chain := []Provider{newTestPluginProvider(t, "tmdb", first), newEnrichmentProvider(t, cmp.Or(tc.provider, "mdblist"), last)}
				if tc.single {
					chain[1].(*PluginProvider).bulkLookupLimit = 0
				}
				h := newTestHarness()
				req := ProcessRequest{Language: "en", Mode: ModeInitialMatch, Hints: &MatchHints{Title: "Heat", Year: 1995, Type: "movie"}}
				if tc.refresh {
					h.itemRepo.items["movie"] = &models.MediaItem{
						ContentID: "movie", Type: "movie", Title: "Heat", Year: 1995, Status: "matched", DefaultMetadataLanguage: "en", TmdbID: "100",
					}
					req = ProcessRequest{Language: "en", Mode: ModeManualRefresh, ContentID: "movie"}
				}

				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if _, err := h.service.ProcessWithProviders(ctx, req, chain); err != nil {
					t.Fatal(err)
				}
				if tc.both {
					first.gate.check(t, "GetMetadata")
				}
				if !slices.EqualFunc(last.sent, tc.wantSent, maps.Equal) {
					t.Errorf("MDBList was sent %v, want %v", last.sent, tc.wantSent)
				}
				checkStoredAge(t, h, tc.wantAge)
				for _, item := range h.itemRepo.items {
					if tc.wantAge > 0 && item.ContentRating != "R" {
						t.Errorf("stored content rating = %q, want the first provider's R", item.ContentRating)
					}
				}
			})
		})
	}
}

// newEnrichmentProvider is a lookup-only provider that combines lookups, with
// the lookup IDs MDBList declares.
func newEnrichmentProvider(t *testing.T, capabilityID string, client pluginMetadataClient) *PluginProvider {
	t.Helper()
	provider, err := NewPluginProviderFromCapability(2, capabilityID, "", []string{"imdb", "tmdb"}, false, nil, staticPluginClient{client})
	if err != nil {
		t.Fatal(err)
	}
	provider.bulkLookupLimit = 100
	return provider
}

func checkStoredAge(t *testing.T, h *testHarness, want int) {
	t.Helper()
	age := 0
	for _, item := range h.itemRepo.items {
		if item.AdvisoryAge != nil {
			age = *item.AdvisoryAge
		}
	}
	if age != want {
		t.Errorf("stored advisory age = %d, want %d", age, want)
	}
}

// TVDB names a title's IMDb ID, and TMDB's details reject the TMDB ID, which came
// from TVDB or from TMDB's own search. MDBList is asked once, by the ID that is left.
func TestRejectedTMDBIDIsNotAskedEarly(t *testing.T) {
	t.Run("named by TVDB", func(t *testing.T) { testRejectedTMDBID(t, false) })
	t.Run("found by TMDB", func(t *testing.T) { testRejectedTMDBID(t, true) })
}

func testRejectedTMDBID(t *testing.T, found bool) {
	synctest.Test(t, func(t *testing.T) {
		bubbleAfterIDEpoch()
		ids, err := structpb.NewStruct(map[string]any{"tmdb": "100", "imdb": "tt0113277"})
		if err != nil {
			t.Fatal(err)
		}
		tvdb := &crossReferencingClient{ids: ids}
		details := detailsClient{delay: time.Second, answer: func(map[string]string) (*pluginv1.MetadataItem, error) {
			return nil, status.Error(codes.NotFound, "tmdb: HTTP 404")
		}}
		var tmdb pluginMetadataClient = &rejectingClient{detailsClient: &details}
		hints := MatchHints{Title: "Heat", Year: 1995, Type: "movie", TvdbID: "200"}
		if found {
			hints.TvdbID = ""
			tmdb = &searchedClient{detailsClient: &details}
		}
		mdblist := &detailsClient{answer: func(map[string]string) (*pluginv1.MetadataItem, error) {
			return &pluginv1.MetadataItem{ContentRating: "16"}, nil
		}}
		if _, err := newTestHarness().service.ProcessWithProviders(context.Background(), ProcessRequest{
			Language: "en", Mode: ModeInitialMatch, Hints: &hints,
		}, []Provider{newTestPluginProvider(t, "tvdb", tvdb), newTestPluginProvider(t, "tmdb", tmdb), newEnrichmentProvider(t, "mdblist", mdblist)}); err != nil {
			t.Fatal(err)
		}
		if len(mdblist.sent) != 1 || mdblist.sent[0]["tmdb"] != "" || mdblist.sent[0]["imdb"] != "tt0113277" {
			t.Errorf("MDBList was sent %v, want one lookup by IMDb ID", mdblist.sent)
		}
	})
}

// crossReferencingClient is a TVDB that names a title's other IDs.
type crossReferencingClient struct {
	fakePluginMetadataClient
	ids *structpb.Struct
}

func (c *crossReferencingClient) Search(context.Context, *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	return &pluginv1.SearchMetadataResponse{Results: []*pluginv1.ProviderSearchResult{{ProviderId: "200", Title: "Heat", Year: 1995}}}, nil
}

func (c *crossReferencingClient) GetMetadata(context.Context, *pluginv1.GetMetadataRequest) (*pluginv1.GetMetadataResponse, error) {
	return &pluginv1.GetMetadataResponse{Item: &pluginv1.MetadataItem{ProviderId: "200", Title: "Heat", Year: 1995, ProviderIds: c.ids}}, nil
}

// rejectingClient is a TMDB whose search finds nothing.
type rejectingClient struct{ *detailsClient }

func (c *rejectingClient) Search(context.Context, *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	return &pluginv1.SearchMetadataResponse{}, nil
}

// A match whose only identity is the TMDB ID in its file name asks MDBList
// together with its search, and only once. When TMDB is down MDBList is still
// asked, as it was at its turn. With a second ID, or an NFO that names another
// film, TMDB may yet reject the ID and the match go on with the other one, so
// MDBList waits and is asked by the ID that is left.
func TestTaggedMatchAsksMDBListWithItsSearch(t *testing.T) {
	advisory, err := structpb.NewStruct(map[string]any{"advisory_source": AdvisorySourceCommonSense, "advisory_age": 16})
	if err != nil {
		t.Fatal(err)
	}
	dead := map[string]error{"404": status.Error(codes.NotFound, "tmdb: HTTP 404")}
	type ids = map[string]string
	for _, tc := range []struct {
		name     string
		hints    MatchHints
		nfo      ids
		rejects  map[string]error // by TMDB
		inTurn   bool
		wantSent []ids // to MDBList
		wantAge  int
	}{
		{name: "a match", hints: MatchHints{TmdbID: "100"}, wantSent: []ids{{"tmdb": "100"}}, wantAge: 16},
		{
			name: "TMDB is down", hints: MatchHints{TmdbID: "100"}, rejects: map[string]error{"100": status.Error(codes.Unavailable, "tmdb down")},
			wantSent: []ids{{"tmdb": "100"}},
		},
		{
			// This lookup is wasted. The match ends without an ID to look up with.
			name: "TMDB rejects the only ID", hints: MatchHints{TmdbID: "404"}, rejects: dead, wantSent: []ids{{"tmdb": "404"}},
		},
		{
			name: "the NFO agrees with the file name", hints: MatchHints{TmdbID: "100"}, nfo: ids{"tmdb": "100"},
			wantSent: []ids{{"tmdb": "100"}}, wantAge: 16,
		},
		{
			name: "TMDB rejects the NFO's ID, not the file name's", hints: MatchHints{TmdbID: "100"}, nfo: ids{"tmdb": "404"}, rejects: dead,
			inTurn: true, wantSent: []ids{{"tmdb": "100"}}, wantAge: 16,
		},
		{
			name: "TMDB rejects one of two IDs", hints: MatchHints{TmdbID: "404", ImdbID: "tt0113277"}, rejects: dead,
			inTurn: true, wantSent: []ids{{"imdb": "tt0113277"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bubbleAfterIDEpoch()
				var gate *fetchGate
				if !tc.inTurn {
					gate = newFetchGate(2)
				}
				tmdb := &searchedClient{searchGate: gate, rejects: tc.rejects, detailsClient: &detailsClient{answer: func(sent map[string]string) (*pluginv1.MetadataItem, error) {
					return &pluginv1.MetadataItem{ProviderId: sent["tmdb"], Title: "Heat", Year: 1995}, tc.rejects[sent["tmdb"]]
				}}}
				mdblist := &detailsClient{gate: gate, answer: func(map[string]string) (*pluginv1.MetadataItem, error) {
					return &pluginv1.MetadataItem{Metadata: advisory}, nil
				}}
				tc.hints.Title, tc.hints.Year, tc.hints.Type = "Heat", 1995, "movie"
				h := newTestHarness()
				if _, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{Hints: &tc.hints, Language: "en", Mode: ModeInitialMatch}, []Provider{
					&localHintStubProvider{hints: tc.nfo}, newTestPluginProvider(t, "tmdb", tmdb), newEnrichmentProvider(t, "mdblist", mdblist),
				}); err != nil {
					t.Fatalf("match: %v", err)
				}
				if gate != nil && gate.timedOut {
					t.Error("MDBList was not asked during the search")
				}
				if !slices.EqualFunc(mdblist.sent, tc.wantSent, maps.Equal) {
					t.Errorf("MDBList was sent %v, want %v", mdblist.sent, tc.wantSent)
				}
				checkStoredAge(t, h, tc.wantAge)
			})
		})
	}
}
