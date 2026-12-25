package catalog

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A viewer cannot tell a title they may not see from one that does not exist.
// Every search of an index of the whole shelf answers as if the index held only
// the titles they may see: the same titles, totals, pages and jumps.
//
// The index here knows no access at all and returns every match, so the filter
// Silo sends decides nothing. With SILO_TEST_MEILISEARCH_URL set, a Meilisearch
// that holds Silo's own documents takes its place.
func TestMeilisearchNeverTellsOfAHiddenTitleDB(t *testing.T) {
	shelf := newBookshelf(t)
	index := newSearchIndexOf(t, shelf.pool, shelf.prefix, shelf.visible(shelfViewer{}, true, false))
	whole := index.search(t, index.ids)
	queries := []string{
		shelf.prefix,
		// The best match is a hidden title for some viewers. It must not make
		// the ones they may see look like poor matches.
		shelf.prefix + " adult", shelf.prefix + " rating or library", shelf.prefix + " rating or format",
		shelf.prefix + " zebra",
	}
	for account, viewer := range shelf.viewers {
		t.Run(viewer.name, func(t *testing.T) {
			t.Parallel()
			filter := shelf.filter(viewer)
			seen := shelf.visible(viewer, true, false)
			only := index.search(t, seen)
			for _, query := range queries {
				got, want := searchShelfIndex(t, whole, account+1, query, filter), searchShelfIndex(t, only, account+1, query, filter)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%q tells of a hidden title:\n got %+v\nwant %+v", strings.TrimPrefix(query, shelf.prefix), got, want)
				}
			}
			found := slices.Sorted(slices.Values(searchShelfIndex(t, whole, account+1, shelf.prefix, filter)[0].ids))
			if !slices.Equal(found, seen) {
				t.Errorf("found %v, want %v", found, seen)
			}
		})
	}
}

// shelfSearch is everything one search tells its viewer.
type shelfSearch struct {
	how     string
	ids     []string
	total   int
	hasMore bool
	mode    string
	reason  string
}

// searchShelfIndex runs a query as a whole, page by page, by a jump, and by
// offset, as the older clients do. The account keeps the searches that later
// pages continue, a few at a time.
func searchShelfIndex(t *testing.T, provider *MeilisearchSearchProvider, account int, query string, filter AccessFilter) []shelfSearch {
	t.Helper()
	var told []shelfSearch
	search := func(how string, req CatalogSearchRequest) *CatalogSearchResult {
		t.Helper()
		req.Query, req.Access, req.SessionAccount = query, filter, account
		found, err := provider.Search(t.Context(), req)
		if err != nil {
			t.Fatalf("%s of %q: %v", how, query, err)
		}
		told = append(told, shelfSearch{how: how, ids: contentIDsFromMediaItems(found.Items), total: found.Total, hasMore: found.HasMore, mode: found.Mode, reason: found.FallbackReason})
		return found
	}
	page := search("whole", CatalogSearchRequest{CursorPaging: true, Limit: 200})
	scope, everything := page.CursorScope, len(page.Items)
	page = search("first page", CatalogSearchRequest{CursorPaging: true, Limit: 5})
	for page.Next != nil {
		page = search("next page", CatalogSearchRequest{CursorPaging: true, Limit: 5, Continuation: page.Next})
	}
	for _, position := range []int{1, everything, everything + 1} {
		search("jump", CatalogSearchRequest{CursorPaging: true, Limit: 5, Continuation: scope, Seek: &position})
	}
	for _, offset := range []int{0, 1, 5, 100} {
		search("offset", CatalogSearchRequest{Limit: 5, Offset: offset})
	}
	return told
}

// testSearchIndex is a search index of the titles ids. Without a url it is a
// stand-in.
type testSearchIndex struct {
	repo     *ItemRepository
	ids      []string
	url, uid string
	// everything makes the stand-in answer each search with all of ids, or with those that
	// finds, when set, holds for.
	everything bool
	finds      func(id, query string) bool
	// asked is told the query of each search that reaches the index.
	asked func(query string)
}

func newSearchIndexOf(t *testing.T, pool *pgxpool.Pool, uid string, ids []string) *testSearchIndex {
	t.Helper()
	index := &testSearchIndex{repo: NewItemRepository(pool), ids: ids, url: os.Getenv("SILO_TEST_MEILISEARCH_URL"), uid: uid}
	if index.url == "" {
		return index
	}
	client, err := newMeilisearchClient(index.url, "", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	wait := func(task meilisearchTaskRef, err error) {
		t.Helper()
		if err == nil {
			err = client.WaitTask(ctx, task)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	wait(client.CreateIndex(ctx, index.uid))
	t.Cleanup(func() { _, _ = client.DeleteIndex(context.Background(), index.uid) })
	settings := maps.Clone(catalogSearchMeilisearchSettings(DefaultMeilisearchEmbedder, false, false))
	settings["filterableAttributes"] = append(slices.Clone(settings["filterableAttributes"].([]string)), "content_id") // for search
	wait(client.UpdateSettings(ctx, index.uid, settings))
	docs, err := (&CatalogSearchIndexer{pool: pool}).LoadDocumentsByIDs(ctx, index.ids, nil, DefaultMeilisearchEmbedder, false, false)
	if err != nil || len(docs) != len(index.ids) {
		t.Fatalf("loaded %d documents of %d: %v", len(docs), len(index.ids), err)
	}
	if err := forEachCatalogSearchDocumentPayload(docs, 0, func(payload catalogSearchDocumentPayload) error {
		wait(client.AddDocuments(ctx, index.uid, payload.body))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return index
}

// search returns Silo's search over the index as if it held only the titles ids.
func (i *testSearchIndex) search(t *testing.T, ids []string) *MeilisearchSearchProvider {
	t.Helper()
	answer := standInMeilisearch(ids)
	if i.everything {
		answer = func(request meilisearchSearchRequest) meilisearchSearchResponse {
			ids := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return i.finds != nil && !i.finds(id, request.Query) })
			page := meilisearchSearchResponse{Hits: []meilisearchSearchHit{}, EstimatedTotalHits: len(ids)}
			for _, id := range ids[min(request.Offset, len(ids)):min(request.Offset+request.Limit, len(ids))] {
				page.Hits = append(page.Hits, meilisearchSearchHit{ContentID: id})
			}
			return page
		}
	}
	if i.url != "" {
		answer = func(request meilisearchSearchRequest) meilisearchSearchResponse {
			request.Filter = joinMeilisearchFilters(request.Filter, `content_id IN ["`+strings.Join(ids, `", "`)+`"]`)
			client, err := newMeilisearchClient(i.url, "", 30*time.Second)
			if err != nil {
				t.Error(err)
			}
			response, err := client.Search(t.Context(), i.uid, request)
			if err != nil {
				t.Error(err)
			}
			return response
		}
	}
	client := newMeilisearchTestClient(t, serveMeilisearch(func(request meilisearchSearchRequest) meilisearchSearchResponse {
		if i.asked != nil {
			i.asked(request.Query)
		}
		return answer(request)
	}))
	// After one request that takes too long, the provider refuses all others.
	client.httpClient.Timeout = 30 * time.Second
	return &MeilisearchSearchProvider{
		itemRepo: i.repo, sessions: &memorySearchSessionStore{}, client: client, fallback: NewPostgresSearchProvider(i.repo),
		config: MeilisearchProviderConfig{MatchingStrategy: DefaultMeilisearchMatchingStrategy, Embedder: DefaultMeilisearchEmbedder},
		stateRepo: fakeMeilisearchIndexStateStore{state: SearchIndexState{
			ActiveIndexUID: i.uid, SettingsFingerprint: catalogSearchMeilisearchSettingsFingerprint,
			SchemaVersion: catalogSearchMeilisearchSchemaVersion(DefaultMeilisearchEmbedder, nil, false, false),
		}},
	}
}

// standInMeilisearch ranks titles by how many of the query's words they match,
// the last word dropped first, as Meilisearch's matching strategy "last" does.
func standInMeilisearch(ids []string) func(meilisearchSearchRequest) meilisearchSearchResponse {
	words := func(text string) []string {
		return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return r == ' ' || r == '-' })
	}
	ids = slices.Sorted(slices.Values(ids))
	return func(request meilisearchSearchRequest) meilisearchSearchResponse {
		if slices.Equal(request.AttributesToSearchOn, []string{meilisearchPeopleAttribute}) {
			return meilisearchSearchResponse{Hits: []meilisearchSearchHit{}}
		}
		query := words(request.Query)
		hits := []meilisearchSearchHit{}
		for matching := len(query); matching > 0; matching-- {
			for _, id := range ids {
				matched := 0
				for matched < len(query) && slices.Contains(words(id), query[matched]) {
					matched++
				}
				if matched == matching {
					hits = append(hits, meilisearchSearchHit{ContentID: id, RankingScoreDetails: &meilisearchRankingScoreDetails{
						Words: &meilisearchWordsDetail{MatchingWords: matched, MaxMatchingWords: len(query)},
					}})
				}
			}
		}
		total := len(hits)
		hits = hits[min(request.Offset, total):min(request.Offset+request.Limit, total)]
		return meilisearchSearchResponse{Hits: hits, EstimatedTotalHits: total}
	}
}

// serveMeilisearch serves the parts of Meilisearch's API that a search uses.
func serveMeilisearch(search func(meilisearchSearchRequest) meilisearchSearchResponse) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		var answer any
		switch {
		case strings.HasSuffix(r.URL.Path, "/settings"):
			answer = json.RawMessage(`{"pagination":{"maxTotalHits":1000}}`)
		case r.URL.Path == "/multi-search":
			var requests struct {
				Queries []meilisearchSearchRequest `json:"queries"`
			}
			_ = json.Unmarshal(body, &requests)
			results := []meilisearchSearchResponse{}
			for _, request := range requests.Queries {
				results = append(results, search(request))
			}
			answer = map[string]any{"results": results}
		default:
			var request meilisearchSearchRequest
			_ = json.Unmarshal(body, &request)
			answer = search(request)
		}
		_ = json.NewEncoder(w).Encode(answer)
	}
}
