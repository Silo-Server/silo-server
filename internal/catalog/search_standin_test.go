package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// testSearchIndex is a search index that holds the documents of a few titles as Silo
// writes them. With SILO_TEST_MEILISEARCH_URL set it is in a Meilisearch, and without it
// in standInMeilisearch.
type testSearchIndex struct {
	repo *ItemRepository
	// docs are the documents, by content ID, and ids their IDs. Those of a book with
	// several editions include one for each edition.
	docs     []catalogSearchDocument
	ids      []string
	url, uid string
	// asked is told of each search that reaches the index.
	asked func(meilisearchSearchRequest)
}

// newSearchIndexOf returns an index of the titles.
func newSearchIndexOf(t *testing.T, pool *pgxpool.Pool, uid string, titles []string) *testSearchIndex {
	t.Helper()
	ctx := t.Context()
	indexer := &CatalogSearchIndexer{pool: pool}
	titles, err := indexer.withBooksOfTitles(ctx, titles)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := indexer.LoadDocumentsByIDs(ctx, titles, nil, DefaultMeilisearchEmbedder, false, false)
	if err != nil {
		t.Fatal(err)
	}
	// Hits that match alike come in the order in which they were added, here by their books.
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	books, err := indexer.pool.Query(ctx, `SELECT edition_content_id, work_content_id FROM book_editions WHERE work_content_id = ANY($1)`, titles)
	if err != nil {
		t.Fatal(err)
	}
	key := map[string]string{}
	var edition, book string
	if _, err := pgx.ForEachRow(books, []any{&edition, &book}, func() error { key[edition] = book + " " + edition; return nil }); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(docs, func(a, b catalogSearchDocument) int {
		return strings.Compare(cmp.Or(key[a.ContentID], a.ContentID), cmp.Or(key[b.ContentID], b.ContentID))
	})
	index := &testSearchIndex{repo: NewItemRepository(pool), docs: docs, url: os.Getenv("SILO_TEST_MEILISEARCH_URL"), uid: uid}
	for _, doc := range docs {
		index.ids = append(index.ids, doc.ContentID)
	}
	if index.url == "" {
		return index
	}
	client, err := newMeilisearchClient(index.url, "", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := forEachCatalogSearchDocumentPayload(docs, 0, func(payload catalogSearchDocumentPayload) error {
		wait(client.AddDocuments(ctx, index.uid, payload.body))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return index
}

// search returns Silo's search over the index as if it held only the documents ids.
func (i *testSearchIndex) search(t *testing.T, ids []string) *MeilisearchSearchProvider {
	t.Helper()
	answer := standInMeilisearch(slices.DeleteFunc(slices.Clone(i.docs), func(doc catalogSearchDocument) bool { return !slices.Contains(ids, doc.ContentID) }))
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
			i.asked(request)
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

var (
	standInEditions = regexp.MustCompile(`editions (IN|!=) \[?([^\])]*)`)
	standInTypes    = regexp.MustCompile(`\btype = "(\w+)"`)
)

// standInMeilisearch answers searches of docs as Meilisearch does where Silo depends on it:
// with quoted phrases, one that is never closed among them, exclusions, prefixes of the
// last word, and the three ways to leave out words of a long search. It knows no typos and
// ranks by the words that match alone. Of a filter it applies the types and the kinds of
// documents, and nothing that has to do with access.
func standInMeilisearch(docs []catalogSearchDocument) func(meilisearchSearchRequest) meilisearchSearchResponse {
	words := func(text string) []string {
		return strings.Fields(strings.Map(func(r rune) rune {
			if strings.ContainsRune("-'’“”.,:", r) {
				return ' '
			}
			return r
		}, strings.ToLower(text)))
	}
	type indexed struct {
		catalogSearchDocument
		texts, people [][]string
	}
	index := make([]indexed, len(docs))
	for i, doc := range docs {
		index[i].catalogSearchDocument = doc
		for _, text := range slices.Concat([]string{doc.Title, doc.SortTitle, doc.OriginalTitle, strconv.Itoa(doc.Year)}, doc.TitleVariants, doc.Genres) {
			index[i].texts = append(index[i].texts, words(text))
		}
		for _, name := range doc.People {
			index[i].people = append(index[i].people, words(name))
		}
	}
	type term struct {
		words  []string
		prefix bool
	}
	return func(request meilisearchSearchRequest) meilisearchSearchResponse {
		var terms, excluded []term
		for rest := strings.TrimSpace(request.Query); rest != ""; rest = strings.TrimSpace(rest) {
			minus := strings.HasPrefix(rest, "-")
			rest = strings.TrimPrefix(rest, "-")
			var token term
			if phrase, ok := strings.CutPrefix(rest, `"`); ok {
				phrase, rest, _ = strings.Cut(phrase, `"`)
				token.words = words(phrase)
			} else {
				end := strings.IndexAny(rest+" ", " \"")
				token.words, rest = words(rest[:end]), rest[end:]
				token.prefix = !minus && strings.TrimSpace(rest) == ""
			}
			switch {
			case len(token.words) == 0:
			case minus:
				excluded = append(excluded, token)
			default:
				terms = append(terms, token)
			}
		}
		onPeople := slices.Contains(request.AttributesToSearchOn, meilisearchPeopleAttribute)
		has := func(doc indexed, token term) bool {
			texts := doc.texts
			if onPeople {
				texts = doc.people
			}
			return slices.ContainsFunc(texts, func(text []string) bool {
				for at := range text {
					if len(text)-at < len(token.words) {
						return false
					}
					last := len(token.words) - 1
					if slices.Equal(text[at:at+last], token.words[:last]) && (text[at+last] == token.words[last] || token.prefix && strings.HasPrefix(text[at+last], token.words[last])) {
						return true
					}
				}
				return false
			})
		}
		filtered := slices.DeleteFunc(slices.Clone(index), func(doc indexed) bool {
			if kinds := standInEditions.FindStringSubmatch(request.Filter); kinds != nil {
				named := strings.Contains(kinds[2], strconv.Quote(doc.Editions))
				switch {
				case kinds[1] == "IN" && doc.Type == bookItemType && !named, kinds[1] == "!=" && named:
					return true
				case kinds[1] == "!=" && !slices.ContainsFunc(docs, func(doc catalogSearchDocument) bool { return doc.Editions != "" }):
					return true // No document has the attribute. Meilisearch then finds nothing.
				}
			}
			types := standInTypes.FindAllStringSubmatch(strings.ReplaceAll(request.Filter, `OR type = "book")`, ")"), -1)
			if len(types) > 0 && !slices.ContainsFunc(types, func(kind []string) bool { return kind[1] == doc.Type }) {
				return true
			}
			return slices.ContainsFunc(excluded, func(token term) bool { return has(doc, token) })
		})
		order := slices.Clone(terms) // The word to leave out first is the last.
		if request.MatchingStrategy == "frequency" {
			// It counts the whole index, also the documents that the filter leaves out.
			held := func(token term) (count int) {
				for _, doc := range index {
					if has(doc, token) {
						count++
					}
				}
				if count == 0 {
					return len(index) + 1
				}
				return count
			}
			slices.SortStableFunc(order, func(a, b term) int { return held(a) - held(b) })
		}
		fewest := 1
		if request.MatchingStrategy == "all" {
			fewest = len(terms)
		}
		hits := []meilisearchSearchHit{}
		found := map[string]bool{}
		for matching := len(order); matching >= fewest && matching > 0; matching-- {
			for _, doc := range filtered {
				if found[doc.ContentID] || slices.ContainsFunc(order[:matching], func(token term) bool { return !has(doc, token) }) {
					continue
				}
				found[doc.ContentID] = true
				hits = append(hits, meilisearchSearchHit{ContentID: doc.ContentID, Type: doc.Type, EditionID: doc.EditionID, RankingScoreDetails: &meilisearchRankingScoreDetails{
					Words: &meilisearchWordsDetail{MatchingWords: matching, MaxMatchingWords: len(order)},
				}})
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
