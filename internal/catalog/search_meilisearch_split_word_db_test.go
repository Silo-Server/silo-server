package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMeilisearchSplitWordPathsDB(t *testing.T) {
	prefix := fmt.Sprintf("split-word-%d-", time.Now().UnixNano())
	exact, split, people, meaning := prefix+"exact", prefix+"split", prefix+"people", prefix+"meaning"
	repo, library := seedSplitWordSearchItems(t, prefix, map[string]string{
		exact: "Bladerunner", split: "Blade-Runner", people: "People match", meaning: "Meaning match",
	})
	var mu sync.Mutex
	var limits []int
	serverURL := splitWordMeilisearchServer(t, exact, split, people, meaning, func(limit int) {
		mu.Lock()
		limits = append(limits, limit)
		mu.Unlock()
	})
	p, err := NewMeilisearchSearchProvider(repo, nil, nil, MeilisearchProviderConfig{
		URL: serverURL, IndexTypes: []string{"movie"}, SemanticEnabled: true, SemanticRatio: 0.5,
	})
	if err != nil {
		t.Fatal(err)
	}
	state := SearchIndexState{
		ActiveIndexUID: "split", SettingsFingerprint: catalogSearchMeilisearchSettingsFingerprint,
		SchemaVersion: catalogSearchMeilisearchSchemaVersion(p.config.Embedder, p.config.IndexTypes, true, false),
	}
	p.stateRepo = fakeMeilisearchIndexStateStore{state: state}

	for _, tc := range []struct {
		name          string
		cursor        bool
		settingsStale bool
		hybrid        bool
		pageSize      int
		offset        int
		want          []string
		wantMore      bool
	}{
		{name: "offset", pageSize: 10, want: []string{exact, split, people}},
		{name: "offset page skips exact hit", pageSize: 1, offset: 1, want: []string{split}, wantMore: true},
		{name: "cursor", cursor: true, pageSize: 10, want: []string{exact, split, people}},
		{name: "cursor without people query", cursor: true, settingsStale: true, pageSize: 10, want: []string{exact, split}},
		{name: "hybrid", hybrid: true, pageSize: 10, want: []string{exact, split, people, meaning}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mu.Lock()
			limits = nil
			mu.Unlock()
			testState := state
			if tc.settingsStale {
				testState.SettingsFingerprint = ""
			}
			p.stateRepo = fakeMeilisearchIndexStateStore{state: testState}
			p.invalidateIndexState()
			req := CatalogSearchRequest{Query: "Bladerunner", ItemTypes: []string{"movie"},
				Offset: tc.offset, Limit: tc.pageSize, CursorPaging: tc.cursor, Access: AccessFilter{AllowedLibraryIDs: []int{library}}}
			var got *CatalogSearchResult
			var err error
			if tc.hybrid {
				// The public policy embeds at least two terms. Supply a vector at
				// the scan entry point to exercise an eligible query with hybrid on.
				base := p.buildMeilisearchKeywordSearchRequest(req)
				base.Hybrid = &meilisearchHybridRequest{Embedder: p.config.Embedder, SemanticRatio: 0.5}
				base.Vector = []float32{1}
				got, err = p.scanMeilisearch(ctx, req, state.ActiveIndexUID, base, "")
			} else {
				got, err = p.Search(ctx, req)
			}
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, item := range got.Items {
				ids = append(ids, item.ContentID)
			}
			if tc.hybrid {
				if got.Mode != searchModeHybrid {
					t.Fatalf("search mode = %s, want hybrid", got.Mode)
				}
				// Hybrid may move the meaning hit ahead of keyword hits.
				slices.Sort(ids)
				slices.Sort(tc.want)
			}
			if !slices.Equal(ids, tc.want) || got.HasMore != tc.wantMore || got.SemanticUsed != tc.hybrid || got.Provider != SearchProviderMeilisearch {
				t.Fatalf("search returned IDs %v, more=%t, semantic=%t, provider=%s; want %v, more=%t, semantic=%t with Meilisearch",
					ids, got.HasMore, got.SemanticUsed, got.Provider, tc.want, tc.wantMore, tc.hybrid)
			}
			if !tc.cursor && !tc.hybrid {
				mu.Lock()
				defer mu.Unlock()
				first := 2 * (tc.pageSize + tc.offset + 1)
				backfill := first + meilisearchSearchBatchSize
				if want := []int{first, backfill, 2 * backfill, 4 * backfill, 8 * backfill, meilisearchCandidateScanCap}; !slices.Equal(limits, want) {
					t.Fatalf("title query limits = %v, want %v through the skipped-typo batches and candidate cap", limits, want)
				}
			}
		})
	}
}

func seedSplitWordSearchItems(t *testing.T, prefix string, titles map[string]string) (*ItemRepository, int) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	var library int
	if err := pool.QueryRow(ctx, "INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id", prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), "DELETE FROM media_items WHERE content_id LIKE $1", prefix+"%")
		_, _ = pool.Exec(context.WithoutCancel(ctx), "DELETE FROM media_folders WHERE id=$1", library)
	})
	for id, title := range titles {
		if _, err := pool.Exec(ctx, "INSERT INTO media_items(content_id,type,title,status) VALUES($1,'movie',$2,'matched')", id, title); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)", id, library); err != nil {
			t.Fatal(err)
		}
	}

	return NewItemRepository(pool), library
}

func splitWordMeilisearchServer(t *testing.T, exact, split, people, meaning string, recordLimit func(int)) string {
	t.Helper()
	hit := func(id string, typos int) meilisearchSearchHit {
		return meilisearchSearchHit{ContentID: id, RankingScore: 1 - 0.1*float64(typos), RankingScoreDetails: &meilisearchRankingScoreDetails{
			Words: &meilisearchWordsDetail{MatchingWords: 1, MaxMatchingWords: 1},
			Typo:  &meilisearchTypoDetail{TypoCount: typos},
		}}
	}
	splitHit := hit(split, 1)
	splitHit.Title = "Blade-Runner"
	splitHit.MatchesPosition.Title = []meilisearchMatchPosition{{Length: len(splitHit.Title)}}
	titleHits := make([]meilisearchSearchHit, meilisearchCandidateScanCap)
	titleHits[0] = hit(exact, 0)
	for i := 1; i < len(titleHits); i++ {
		titleHits[i] = hit(fmt.Sprintf("typo-%d", i), 1)
	}
	titleHits[len(titleHits)-1] = splitHit

	response := func(req meilisearchSearchRequest) meilisearchSearchResponse {
		if req.Hybrid != nil {
			return meilisearchSearchResponse{Hits: []meilisearchSearchHit{{ContentID: meaning, RankingScore: 0.95}}}
		}
		if slices.Contains(req.AttributesToSearchOn, meilisearchPeopleAttribute) {
			return meilisearchSearchResponse{Hits: []meilisearchSearchHit{hit(people, 0)}}
		}
		recordLimit(req.Limit)
		hits := slices.Clone(titleHits[req.Offset:min(req.Offset+req.Limit, len(titleHits))])
		if !req.ShowMatchesPosition || !slices.Contains(req.AttributesToRetrieve, "title") {
			for i := range hits {
				hits[i].Title = ""
				hits[i].MatchesPosition.Title = nil
			}
		}
		return meilisearchSearchResponse{Hits: hits}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		encoder := json.NewEncoder(w)
		switch r.URL.Path {
		case "/indexes/split/settings":
			_, _ = w.Write([]byte(`{"pagination":{"maxTotalHits":1000}}`))
		case "/multi-search":
			var req struct{ Queries []meilisearchMultiSearchQuery }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			results := make([]meilisearchSearchResponse, 0, len(req.Queries))
			for _, query := range req.Queries {
				results = append(results, response(query.meilisearchSearchRequest))
			}
			_ = encoder.Encode(map[string]any{"results": results})
		case "/indexes/split/search":
			var req meilisearchSearchRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = encoder.Encode(response(req))
		default:
			t.Errorf("unexpected Meilisearch request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}
