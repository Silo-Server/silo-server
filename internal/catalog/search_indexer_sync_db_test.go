package catalog

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// searchSyncFake stands in for Meilisearch: it records every document and delete
// request and can fail or hook the document call. Every task finishes at once
// unless a test holds one back. It keeps each title's digests as the writes it
// applied left them, and answers documents/fetch from them when a test asks.
type searchSyncFake struct {
	mu        sync.Mutex
	docs      []searchSyncDoc
	raw       []searchSyncRawDoc
	deletes   [][]string
	failDocs  bool
	onDocsReq func()

	// fetch is how documents/fetch answers. The zero value is a key without the
	// documents.get action, so a sync writes every title as it did before the
	// digests existed.
	fetch   searchSyncFetch
	fetches int

	// index holds the digests of the applied writes, by content ID.
	index    map[string]searchSyncStored
	tasks    map[int64]*searchSyncTask
	lastTask int64
	// held are tasks accepted but not applied. Meilisearch applies one index's
	// tasks in the order it enqueued them, so a write that arrives after a held
	// task applies every held task first.
	held []*searchSyncTask
	// holdNext accepts the next write and holds it; dropNext also closes its
	// connection with no answer, so the sender cannot tell whether it registered.
	holdNext bool
	dropNext bool
	// failPolls is how many GET /tasks/{uid} calls answer 500 before they answer.
	failPolls int
	// ack, when set, replaces the body that acknowledges a write or a delete. The
	// fake still accepts the task, as a Meilisearch whose answer lost its task UID
	// would.
	ack string
}

type searchSyncFetch int

const (
	searchSyncFetchForbidden searchSyncFetch = iota // 403 invalid_api_key
	searchSyncFetchProxy404                         // 404 with no Meilisearch error body
	searchSyncFetchNoIndex                          // 404 index_not_found
	searchSyncFetchShort                            // 200 holding fewer documents than its total
	searchSyncFetchServes                           // the index's digests
)

type searchSyncDoc struct {
	ContentID string `json:"content_id"`
	Title     string `json:"title"`
}

// searchSyncRawDoc is a document as sent: its digests, and its `_vectors` member
// as it was written, absent (nil map), a null, or an array.
type searchSyncRawDoc struct {
	ContentID    string                     `json:"content_id"`
	Title        string                     `json:"title"`
	DocDigest    string                     `json:"doc_digest"`
	VectorDigest string                     `json:"vector_digest"`
	Vectors      map[string]json.RawMessage `json:"_vectors"`
}

type searchSyncStored struct {
	DocDigest    string
	VectorDigest string
}

type searchSyncTask struct {
	uid     int64
	docs    []searchSyncRawDoc
	deletes []string
	applied bool
}

// enqueueLocked records a task. Unless it is held, the tasks before it apply,
// then it does.
func (f *searchSyncFake) enqueueLocked(docs []searchSyncRawDoc, deletes []string, hold bool) *searchSyncTask {
	if f.index == nil {
		f.index = map[string]searchSyncStored{}
		f.tasks = map[int64]*searchSyncTask{}
	}
	f.lastTask++
	task := &searchSyncTask{uid: f.lastTask, docs: docs, deletes: deletes}
	f.tasks[task.uid] = task
	if hold {
		f.held = append(f.held, task)
		return task
	}
	f.applyHeldLocked()
	f.applyLocked(task)
	return task
}

func (f *searchSyncFake) applyLocked(task *searchSyncTask) {
	for _, doc := range task.docs {
		f.index[doc.ContentID] = searchSyncStored{DocDigest: doc.DocDigest, VectorDigest: doc.VectorDigest}
	}
	for _, id := range task.deletes {
		delete(f.index, id)
	}
	task.applied = true
}

func (f *searchSyncFake) applyHeldLocked() {
	for _, task := range f.held {
		f.applyLocked(task)
	}
	f.held = nil
}

// finishHeld applies the held tasks, as Meilisearch does once it reaches them.
func (f *searchSyncFake) finishHeld() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applyHeldLocked()
}

// stored returns the digests the index holds for contentID.
func (f *searchSyncFake) stored(contentID string) (searchSyncStored, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	stored, ok := f.index[contentID]
	return stored, ok
}

func (f *searchSyncFake) serveFetch(t *testing.T, w http.ResponseWriter, r *http.Request) {
	var request struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Errorf("decoding fetch request: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches++
	switch f.fetch {
	case searchSyncFetchForbidden:
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"The provided API key is invalid.","code":"invalid_api_key"}`))
	case searchSyncFetchProxy404:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("404 page not found"))
	case searchSyncFetchNoIndex:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Index not found.","code":"index_not_found"}`))
	case searchSyncFetchShort:
		_, _ = fmt.Fprintf(w, `{"results":[],"offset":0,"limit":%d,"total":%d}`, len(request.IDs), len(request.IDs))
	default:
		type result struct {
			ContentID    string `json:"content_id"`
			DocDigest    string `json:"doc_digest"`
			VectorDigest string `json:"vector_digest"`
		}
		results := []result{}
		for _, id := range request.IDs {
			if stored, ok := f.index[id]; ok {
				results = append(results, result{ContentID: id, DocDigest: stored.DocDigest, VectorDigest: stored.VectorDigest})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results, "offset": 0, "limit": len(request.IDs), "total": len(results)})
	}
}

func (f *searchSyncFake) handle(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		taskAnswer := func(task *searchSyncTask) {
			f.mu.Lock()
			ack := f.ack
			f.mu.Unlock()
			if ack != "" {
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(ack))
				return
			}
			_, _ = fmt.Fprintf(w, `{"taskUid":%d}`, task.uid)
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/documents/fetch"):
			f.serveFetch(t, w, r)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/documents/delete-batch"):
			var ids []string
			if err := json.NewDecoder(r.Body).Decode(&ids); err != nil {
				t.Errorf("decoding delete batch: %v", err)
			}
			f.mu.Lock()
			f.deletes = append(f.deletes, ids)
			hold := f.holdNext
			f.holdNext = false
			task := f.enqueueLocked(nil, ids, hold)
			f.mu.Unlock()
			taskAnswer(task)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/documents"):
			f.mu.Lock()
			hook, fail := f.onDocsReq, f.failDocs
			f.onDocsReq = nil
			f.mu.Unlock()
			if hook != nil {
				hook()
			}
			if fail {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"index unavailable","code":"internal"}`))
				return
			}
			var reader io.Reader = r.Body
			if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
				gz, gzErr := gzip.NewReader(r.Body)
				if gzErr != nil {
					t.Errorf("opening gzip documents: %v", gzErr)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer func() { _ = gz.Close() }()
				reader = gz
			}
			body, err := io.ReadAll(reader)
			if err != nil {
				t.Errorf("reading documents: %v", err)
			}
			var docs []searchSyncDoc
			if err := json.Unmarshal(body, &docs); err != nil {
				t.Errorf("decoding documents: %v", err)
			}
			var raw []searchSyncRawDoc
			if err := json.Unmarshal(body, &raw); err != nil {
				t.Errorf("decoding raw documents: %v", err)
			}
			f.mu.Lock()
			f.docs = append(f.docs, docs...)
			f.raw = append(f.raw, raw...)
			drop := f.dropNext
			hold := f.holdNext || drop
			f.holdNext, f.dropNext = false, false
			task := f.enqueueLocked(raw, nil, hold)
			f.mu.Unlock()
			if drop {
				conn, _, hijackErr := http.NewResponseController(w).Hijack()
				if hijackErr != nil {
					t.Errorf("hijacking the connection: %v", hijackErr)
					return
				}
				_ = conn.Close()
				return
			}
			taskAnswer(task)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/tasks/"):
			uid, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/tasks/"), 10, 64)
			if err != nil {
				t.Errorf("task path %q: %v", r.URL.Path, err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.failPolls > 0 {
				f.failPolls--
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"task store unavailable","code":"internal"}`))
				return
			}
			task, ok := f.tasks[uid]
			switch {
			case ok && !task.applied:
				_, _ = fmt.Fprintf(w, `{"taskUid":%d,"status":"enqueued"}`, uid)
			case ok || f.tasks == nil:
				_, _ = fmt.Fprintf(w, `{"taskUid":%d,"status":"succeeded"}`, uid)
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Task not found.","code":"task_not_found"}`))
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/stats"):
			f.mu.Lock()
			defer f.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"numberOfDocuments":%d}`, len(f.index))
		case r.Method == http.MethodGet && r.URL.Path == "/indexes":
			_, _ = w.Write([]byte(`{"results":[],"offset":0,"limit":100,"total":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/indexes",
			r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/settings"),
			r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/indexes/"):
			f.mu.Lock()
			task := f.enqueueLocked(nil, nil, false)
			f.mu.Unlock()
			taskAnswer(task)
		default:
			t.Errorf("unexpected Meilisearch request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// searchSyncFixture runs the event sync against the test database, a fake
// Meilisearch, and movies and events under one content-ID prefix.
type searchSyncFixture struct {
	t        *testing.T
	pool     *pgxpool.Pool
	indexer  *CatalogSearchIndexer
	fake     *searchSyncFake
	client   *meilisearchClient
	settings CatalogSearchSettings
	state    SearchIndexState
	prefix   string
}

// newSearchSyncFixture drains the events other tests left in the shared outbox,
// then sets the batch size the test wants. It restores the Meilisearch state
// row, which every sync writes, when the test ends.
func newSearchSyncFixture(t *testing.T, batchSize int) *searchSyncFixture {
	t.Helper()
	pool := searchOptimizationPool(t, nil)
	fake := &searchSyncFake{}
	fx := &searchSyncFixture{
		t:       t,
		pool:    pool,
		indexer: NewCatalogSearchIndexer(pool, nil),
		fake:    fake,
		client:  newMeilisearchTestClient(t, fake.handle(t)),
		state:   SearchIndexState{ActiveIndexUID: "sync-test-index"},
		prefix:  fmt.Sprintf("sync%d-", time.Now().UnixNano()),
	}
	fx.settings = DefaultCatalogSearchSettings()
	fx.settings.Provider = SearchProviderMeilisearch
	fx.settings.SyncBatchSize = 500

	var savedState *string
	err := pool.QueryRow(t.Context(),
		`SELECT to_jsonb(s)::text FROM catalog_search_index_state s WHERE provider = $1`, SearchProviderMeilisearch).Scan(&savedState)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		exec := func(sql string, args ...any) {
			if _, err := pool.Exec(ctx, sql, args...); err != nil {
				t.Errorf("cleanup %q: %v", sql, err)
			}
		}
		exec(`DELETE FROM catalog_search_index_events WHERE starts_with(content_id, $1) OR starts_with(previous_content_id, $1)`, fx.prefix)
		exec(`DELETE FROM media_items WHERE starts_with(content_id, $1)`, fx.prefix)
		exec(`DELETE FROM catalog_search_unconfirmed_writes WHERE starts_with(content_id, $1)`, fx.prefix)
		exec(`DELETE FROM catalog_search_index_state WHERE provider = $1`, SearchProviderMeilisearch)
		if savedState != nil {
			exec(`INSERT INTO catalog_search_index_state SELECT * FROM jsonb_populate_record(NULL::catalog_search_index_state, $1::jsonb)`, *savedState)
		}
	})

	fx.runUntilCaughtUp()
	fx.settings.SyncBatchSize = batchSize
	fx.fake.mu.Lock()
	fx.fake.docs, fx.fake.deletes = nil, nil
	fx.fake.mu.Unlock()
	return fx
}

func (fx *searchSyncFixture) id(name string) string { return fx.prefix + name }

func (fx *searchSyncFixture) addMovie(name, title string) {
	fx.t.Helper()
	if _, err := fx.pool.Exec(fx.t.Context(),
		`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', $2)`, fx.id(name), title); err != nil {
		fx.t.Fatal(err)
	}
}

// addEvent inserts one event through db, a pool or a transaction, and returns its ID.
func (fx *searchSyncFixture) addEvent(db searchIndexProviderQuerier, action, name, previousName string) int64 {
	fx.t.Helper()
	previous := ""
	if previousName != "" {
		previous = fx.id(previousName)
	}
	var id int64
	if err := db.QueryRow(fx.t.Context(), `
		INSERT INTO catalog_search_index_events (provider, action, content_id, previous_content_id)
		VALUES ($1, $2, $3, $4) RETURNING id`, SearchProviderMeilisearch, action, fx.id(name), previous).Scan(&id); err != nil {
		fx.t.Fatal(err)
	}
	return id
}

// requireOnlyEvents fails unless the events under the prefix are exactly ids,
// so no capture trigger event can shift a test's batches.
func (fx *searchSyncFixture) requireOnlyEvents(ids ...int64) {
	fx.t.Helper()
	rows, err := fx.pool.Query(fx.t.Context(), `
		SELECT id FROM catalog_search_index_events
		WHERE starts_with(content_id, $1) OR starts_with(previous_content_id, $1) ORDER BY id`, fx.prefix)
	if err != nil {
		fx.t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		fx.t.Fatal(err)
	}
	if !slices.Equal(got, ids) {
		fx.t.Fatalf("events under the test prefix = %v, want only the %v the test inserted", got, ids)
	}
}

func (fx *searchSyncFixture) run() (CatalogSearchIndexSyncStats, error) {
	fx.t.Helper()
	return fx.indexer.syncPendingEventsLocked(fx.t.Context(), fx.pool, nil, fx.settings, fx.client, fx.state, CatalogSearchIndexSyncStats{})
}

// runUntilCaughtUp syncs until a run finds no ready event.
func (fx *searchSyncFixture) runUntilCaughtUp() {
	fx.t.Helper()
	for range 200 {
		stats, err := fx.run()
		if err != nil {
			fx.t.Fatalf("sync: %v", err)
		}
		if stats.Events == 0 {
			return
		}
	}
	fx.t.Fatal("the sync never caught up")
}

// sent returns the documents sent under the prefix, by content ID without it.
func (fx *searchSyncFixture) sent() []searchSyncDoc {
	fx.fake.mu.Lock()
	defer fx.fake.mu.Unlock()
	var out []searchSyncDoc
	for _, doc := range fx.fake.docs {
		if name, ok := strings.CutPrefix(doc.ContentID, fx.prefix); ok {
			out = append(out, searchSyncDoc{ContentID: name, Title: doc.Title})
		}
	}
	return out
}

// sentCounts counts the documents sent under the prefix per content ID.
func (fx *searchSyncFixture) sentCounts() map[string]int {
	counts := map[string]int{}
	for _, doc := range fx.sent() {
		counts[doc.ContentID]++
	}
	return counts
}

// deleted returns the content IDs under the prefix, without it, that any delete
// batch named.
func (fx *searchSyncFixture) deleted() []string {
	fx.fake.mu.Lock()
	defer fx.fake.mu.Unlock()
	var out []string
	for _, batch := range fx.fake.deletes {
		for _, id := range batch {
			if name, ok := strings.CutPrefix(id, fx.prefix); ok {
				out = append(out, name)
			}
		}
	}
	return out
}

func (fx *searchSyncFixture) requireProcessed(want bool, ids ...int64) {
	fx.t.Helper()
	for _, id := range ids {
		var processed bool
		if err := fx.pool.QueryRow(fx.t.Context(),
			`SELECT processed_at IS NOT NULL FROM catalog_search_index_events WHERE id = $1`, id).Scan(&processed); err != nil {
			fx.t.Fatal(err)
		}
		if processed != want {
			fx.t.Errorf("event %d processed = %v, want %v", id, processed, want)
		}
	}
}

// One round reads the oldest ready events and every pending upsert and delete
// event of their titles, so a hot title is sent once, not once per batch, and
// the title reconciles against PostgreSQL whatever the event actions say.
func TestSearchIndexSyncMergesTitlesAcrossBatchesDB(t *testing.T) {
	t.Run("three batches", func(t *testing.T) {
		fx := newSearchSyncFixture(t, 2)
		for _, name := range []string{"A", "X1", "X2", "X3"} {
			fx.addMovie(name, "Title "+name)
		}
		var ids []int64
		for _, name := range []string{"A", "X1", "A", "X2", "A", "X3"} {
			ids = append(ids, fx.addEvent(fx.pool, SearchIndexEventUpsert, name, ""))
		}
		fx.requireOnlyEvents(ids...)

		fx.runUntilCaughtUp()

		want := map[string]int{"A": 1, "X1": 1, "X2": 1, "X3": 1}
		if got := fx.sentCounts(); !maps.Equal(got, want) {
			t.Errorf("documents sent per title = %v, want %v", got, want)
		}
		fx.requireProcessed(true, ids...)
	})

	t.Run("surviving rename source", func(t *testing.T) {
		fx := newSearchSyncFixture(t, 10)
		fx.addMovie("A", "Title A")
		fx.addMovie("B", "Title B")
		id := fx.addEvent(fx.pool, SearchIndexEventRename, "B", "A")
		fx.requireOnlyEvents(id)

		fx.runUntilCaughtUp()

		if got, want := fx.sentCounts(), map[string]int{"A": 1, "B": 1}; !maps.Equal(got, want) {
			t.Errorf("documents sent per title = %v, want %v", got, want)
		}
		if deleted := fx.deleted(); len(deleted) != 0 {
			t.Errorf("deleted %v, want no delete: both titles exist", deleted)
		}
		fx.requireProcessed(true, id)
	})

	t.Run("missing title", func(t *testing.T) {
		fx := newSearchSyncFixture(t, 10)
		id := fx.addEvent(fx.pool, SearchIndexEventUpsert, "M", "")
		fx.requireOnlyEvents(id)

		fx.runUntilCaughtUp()

		if got, want := fx.deleted(), []string{"M"}; !slices.Equal(got, want) {
			t.Errorf("deleted = %v, want %v: the title has no row", got, want)
		}
		if sent := fx.sent(); len(sent) != 0 {
			t.Errorf("sent %v, want no document", sent)
		}
		fx.requireProcessed(true, id)
	})
}

// An event that commits after a round read its titles carries a change the
// round's documents may not hold, so the round must leave it pending.
func TestSearchIndexSyncLeavesALateCommitPendingDB(t *testing.T) {
	fx := newSearchSyncFixture(t, 10)
	ctx := t.Context()
	fx.addMovie("A", "Before")

	// A second connection changes A's title and queues the event for it, and
	// commits while the run waits on the fake's first document request: after
	// the run loaded A and before it marks anything.
	tx, err := fx.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	low := fx.addEvent(tx, SearchIndexEventUpsert, "A", "")
	if _, err := tx.Exec(ctx, `UPDATE media_items SET title = 'After' WHERE content_id = $1`, fx.id("A")); err != nil {
		t.Fatal(err)
	}
	high := fx.addEvent(fx.pool, SearchIndexEventUpsert, "A", "")
	if high <= low {
		t.Fatalf("event IDs = %d then %d, want the committed event's ID above the open one's", low, high)
	}
	fx.fake.mu.Lock()
	fx.fake.onDocsReq = func() {
		if err := tx.Commit(context.Background()); err != nil {
			t.Errorf("committing the second connection: %v", err)
		}
	}
	fx.fake.mu.Unlock()

	if _, err := fx.run(); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if got, want := fx.sent(), []searchSyncDoc{{ContentID: "A", Title: "Before"}}; !slices.Equal(got, want) {
		t.Errorf("first run sent %v, want %v", got, want)
	}
	fx.requireProcessed(true, high)
	fx.requireProcessed(false, low)

	if _, err := fx.run(); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got, want := fx.sent(), []searchSyncDoc{{ContentID: "A", Title: "Before"}, {ContentID: "A", Title: "After"}}; !slices.Equal(got, want) {
		t.Errorf("documents sent over both runs = %v, want %v", got, want)
	}
	fx.requireProcessed(true, low)
	fx.requireOnlyEvents(low, high)
}

// A run keeps reading while its reads come back full, so a backlog longer than
// one batch clears in one run, and its stats cover every round. A larger round
// that fails keeps what the rounds before it synced and costs no event an
// attempt, so an event's last attempt is always at the normal size.
func TestSearchIndexSyncClearsABacklogInOneRunDB(t *testing.T) {
	t.Run("every round succeeds", func(t *testing.T) {
		fx := newSearchSyncFixture(t, 2)
		for _, name := range []string{"A", "B", "C"} {
			fx.addMovie(name, "Title "+name)
		}
		var ids []int64
		// M1 and M2 have no row, so both the first round and the next delete one.
		for _, name := range []string{"M1", "A", "M2", "B", "C"} {
			ids = append(ids, fx.addEvent(fx.pool, SearchIndexEventUpsert, name, ""))
		}
		fx.requireOnlyEvents(ids...)

		stats := fx.requireSyncOK()

		fx.requireProcessed(true, ids...)
		fx.requireSentCounts(map[string]int{"A": 1, "B": 1, "C": 1})
		if stats.Events != 5 || stats.Upserted != 3 || stats.Deleted != 2 {
			t.Errorf("stats = %d events, %d upserted, %d deleted, want 5, 3 and 2", stats.Events, stats.Upserted, stats.Deleted)
		}
	})

	t.Run("a later round fails", func(t *testing.T) {
		fx := newSearchSyncFixture(t, 2)
		var ids []int64
		for _, name := range []string{"A", "B", "C", "D", "E"} {
			fx.addMovie(name, "Title "+name)
			ids = append(ids, fx.addEvent(fx.pool, SearchIndexEventUpsert, name, ""))
		}
		fx.requireOnlyEvents(ids...)
		// The first round's document request succeeds; every one after it fails.
		fx.fake.mu.Lock()
		fx.fake.onDocsReq = func() {
			fx.fake.mu.Lock()
			defer fx.fake.mu.Unlock()
			fx.fake.failDocs = true
		}
		fx.fake.mu.Unlock()

		stats, err := fx.run()
		if err == nil {
			t.Error("the run succeeded, want the second round's error")
		}
		if stats.Events != 2 {
			t.Errorf("stats.Events = %d, want the first round's 2", stats.Events)
		}
		fx.requireProcessed(true, ids[:2]...)
		fx.requireProcessed(false, ids[2:]...)

		requireAttempts := func(want ...int) {
			t.Helper()
			rows, err := fx.pool.Query(t.Context(),
				`SELECT attempts FROM catalog_search_index_events WHERE id = ANY($1) ORDER BY id`, ids)
			if err != nil {
				t.Fatal(err)
			}
			attempts, err := pgx.CollectRows(rows, pgx.RowTo[int])
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(attempts, want) {
				t.Errorf("attempts = %v, want %v", attempts, want)
			}
		}
		requireAttempts(0, 0, 0, 0, 0)

		// The next run starts with C and D at the normal size and backs them off.
		if _, err := fx.run(); err == nil {
			t.Error("the next run succeeded, want its first round's error")
		}
		requireAttempts(0, 0, 1, 1, 0)
	})
}

// Grouping books syncs the index as it goes. An index of another version waits for the
// index's own task: a rebuild there would hold up the books.
func TestSearchIndexSyncOfABatchLeavesARebuildDB(t *testing.T) {
	fx := newSearchSyncFixture(t, 100)
	if _, err := fx.pool.Exec(t.Context(), `DELETE FROM catalog_search_index_state WHERE provider = $1`, SearchProviderMeilisearch); err != nil {
		t.Fatal(err)
	}
	fx.settings.MeilisearchURL = "http://127.0.0.1:1"
	fx.indexer.runtime = &fx.settings
	stats, err := fx.indexer.SyncOutboxBatch(t.Context(), nil, 5000)
	if err != nil || stats.Reason != "the search index waits to be rebuilt" || stats.RebuildAttempted {
		t.Fatalf("stats = %+v, %v; want the rebuild left alone", stats, err)
	}
}
