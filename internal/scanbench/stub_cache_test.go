package scanbench

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/time/rate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// A request the stand-in remembers and the real plugin doesn't makes every
// repeated scan look almost free.
func TestStubRemembersOnlyWhatThePluginsDo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "providers.jsonl")
	var catalog []byte
	for _, title := range []stubTitle{
		{Kind: kindMovie, Title: "Paper Harbor", Year: 1999, TMDB: 1},
		{Kind: kindSeries, Title: "Quiet Orchard", Year: 2001, TMDB: 2, TVDB: 3, Foreign: true, Seasons: []int{2, 2}},
	} {
		line, err := json.Marshal(title)
		if err != nil {
			t.Fatal(err)
		}
		catalog = append(append(catalog, line...), '\n')
	}
	if err := os.WriteFile(path, catalog, 0o600); err != nil {
		t.Fatal(err)
	}
	for slug, want := range map[string]struct{ once, again map[string]int64 }{
		// Of the second numbers, one detail and TMDB's episodes are what the
		// provider doesn't have. No plugin remembers that.
		providerTMDB: {map[string]int64{"search": 2, "find": 1, "detail": 3, "episodes": 2, "season-images": 1},
			map[string]int64{"search": 2, "find": 1, "detail": 1, "episodes": 1, "season-images": 1}},
		providerTVDB: {map[string]int64{"search": 1, "find": 1, "detail": 2, "episodes": 2, "season-images": 1, "season-translation": 2},
			map[string]int64{"search": 1, "find": 1, "detail": 1, "season-images": 1, "season-translation": 2}},
	} {
		s := &stubServer{slug: slug}
		config, err := structpb.NewStruct(map[string]any{"slug": slug, "catalog": path})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.configure(t.Context(), []*pluginv1.ConfigEntry{{Key: stubConfigKey, Value: config}}); err != nil {
			t.Fatal(err)
		}
		before := make(map[string]int64)
		asked := func() map[string]int64 {
			t.Helper()
			series, season := stringsStruct(map[string]string{"imdb": "tt00000002", slug: map[string]string{providerTMDB: "2", providerTVDB: "3"}[slug]}), int32(1)
			_, errMovie := s.Search(t.Context(), &pluginv1.SearchMetadataRequest{ItemType: kindMovie, Query: "Paper Harbor", Year: 1999})
			_, errSeries := s.Search(t.Context(), &pluginv1.SearchMetadataRequest{ItemType: kindSeries, Query: "Quiet Orchard", Year: 2001})
			_, errFind := s.Search(t.Context(), &pluginv1.SearchMetadataRequest{ItemType: kindSeries, ProviderIds: stringsStruct(map[string]string{"imdb": "tt00000002"})})
			var errDetail error
			if slug == providerTMDB {
				_, errDetail = s.GetMetadata(t.Context(), &pluginv1.GetMetadataRequest{ItemType: kindMovie, ProviderId: "1"})
			}
			_, errSeasons := s.GetSeasons(t.Context(), &pluginv1.GetSeasonsRequest{ProviderIds: series})
			_, errEpisodes := s.GetEpisodes(t.Context(), &pluginv1.GetEpisodesRequest{ProviderIds: series, SeasonNumber: season})
			_, errImages := s.GetImages(t.Context(), &pluginv1.GetImagesRequest{ItemType: kindSeries, ProviderIds: series, SeasonNumber: &season})
			for _, err := range []error{errMovie, errSeries, errFind, errDetail, errSeasons, errEpisodes, errImages} {
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.GetMetadata(t.Context(), &pluginv1.GetMetadataRequest{ItemType: kindSeries, ProviderId: "404"}); status.Code(err) != codes.NotFound {
				t.Errorf("%s: an unknown ID gave %v", slug, err)
			}
			_, _ = s.GetEpisodes(t.Context(), &pluginv1.GetEpisodesRequest{ProviderIds: series, SeasonNumber: 9})
			now := make(map[string]int64)
			for kind, n := range s.counts {
				now[kind] = n.Load()
			}
			sent := stubStats{Upstream: now}.minus(stubStats{Upstream: before}).Upstream
			before = now
			return sent
		}
		if got := asked(); !maps.Equal(got, want.once) {
			t.Errorf("%s: sent %v, want %v", slug, got, want.once)
		}
		if got := asked(); !maps.Equal(got, want.again) {
			t.Errorf("%s, a second time: sent %v, want %v", slug, got, want.again)
		}
		s.forget()
		if got := asked(); !maps.Equal(got, want.once) {
			t.Errorf("%s, after forgetting: sent %v, want %v", slug, got, want.once)
		}
	}
}

// Match workers of two libraries can wait for the same series. Cancelling one
// scan must not fail the other's match.
func TestStubSharedRequestOutlivesItsFirstCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &stubServer{slug: providerTMDB, limiter: rate.NewLimiter(rate.Inf, 1), counts: make(map[string]*atomic.Int64),
			cfg: stubConfig{Timing: ProviderTiming{Median: time.Second}}}
		s.forget()
		title := &stubTitle{Kind: kindMovie, TMDB: 1}
		first, cancel := context.WithCancel(t.Context())
		gaveUp, answered := make(chan error, 1), make(chan error, 1)
		go func() { gaveUp <- s.detail(first, title) }()
		synctest.Wait()
		go func() { answered <- s.detail(t.Context(), title) }()
		synctest.Wait()
		cancel()
		if err := <-gaveUp; !errors.Is(err, context.Canceled) {
			t.Errorf("the canceled caller got %v", err)
		}
		if err := <-answered; err != nil {
			t.Errorf("the other caller got %v", err)
		}
	})
}

func TestReplyCacheLimits(t *testing.T) {
	start := time.Now()
	cache := &replyCache{entries: 3, bytes: 100}
	cache.keep("a", 10, start)
	cache.keep("b", 10, start.Add(time.Minute))
	cache.keep("c", 10, start.Add(2*time.Minute))
	held := func(now time.Time) string {
		var out string
		for _, key := range []string{"a", "b", "c", "d", "e"} {
			if cache.has(key, now) {
				out += key
			}
		}
		return out
	}
	if got := held(start.Add(replyTTL)); got != "bc" {
		t.Errorf("after five minutes: %q, want bc", got)
	}
	cache.keep("d", 10, start.Add(3*time.Minute))
	if got := held(start.Add(3 * time.Minute)); got != "bcd" {
		t.Errorf("a fourth reply: %q, want bcd", got)
	}
	cache.keep("e", 85, start.Add(4*time.Minute))
	if got := held(start.Add(4 * time.Minute)); got != "de" {
		t.Errorf("a large reply: %q, want de", got)
	}
}
