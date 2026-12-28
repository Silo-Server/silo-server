package apiv2

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/dialogue/companion"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var recapSeq atomic.Int64

// recapProvider is the AI provider's transport: an httptest server that
// records each prompt and answers a digest or a combining prompt with a reply
// that cites what the prompt offered. failFirst answers the first request 503,
// and onFirst runs before it is answered. A translation prompt is answered with
// each bullet in "French", after onTranslate runs. Nothing here reaches a real
// provider.
type recapProvider struct {
	url         string
	failFirst   bool
	onFirst     func()
	onTranslate func()

	mu      sync.Mutex
	prompts []string
}

var (
	recapCueRef    = regexp.MustCompile(`\[(\d+)\]`)
	recapFactRef   = regexp.MustCompile(`\[(S\d+E\d+:[a-z0-9]+)\]`)
	recapBulletRef = regexp.MustCompile(`(?m)^\[(\d+)\] (.+)$`)
)

// recapTranslationPrefix starts every translated bullet the fake provider writes.
const recapTranslationPrefix = "Traduit : "

// recapTranslation answers a translation prompt with one translated item for
// each numbered bullet it holds.
func recapTranslation(user string) string {
	bullets := recapBulletRef.FindAllStringSubmatch(user, -1)
	items := make([]string, len(bullets))
	for i, m := range bullets {
		text, _ := json.Marshal(recapTranslationPrefix + m[2])
		items[i] = `{"ref":` + m[1] + `,"text":` + string(text) + `}`
	}
	return `{"bullets":[` + strings.Join(items, ",") + `]}`
}

func newRecapProvider(t *testing.T) *recapProvider {
	t.Helper()
	p := &recapProvider{}
	srv := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

func (p *recapProvider) serve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	user := body.Messages[1].Content
	p.mu.Lock()
	p.prompts = append(p.prompts, user)
	n := len(p.prompts)
	p.mu.Unlock()
	if n == 1 && p.onFirst != nil {
		p.onFirst()
	}
	if n == 1 && p.failFirst {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	reply, ok := p.replyTo(body.Messages[0].Content, user)
	if !ok {
		http.Error(w, "nothing offered", http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": reply}}}})
}

// replyTo writes the reply for the prompt the system message asks for: a
// translation, a digest of facts or a So far recap of cues. It is false when
// the prompt offers none of them.
func (p *recapProvider) replyTo(system, user string) (string, bool) {
	if strings.Contains(system, "translate") {
		return p.translated(user), true
	}
	if facts := recapFactRef.FindAllStringSubmatch(user, -1); len(facts) > 0 {
		items := make([]string, len(facts))
		for i, m := range facts {
			items[i] = `{"ref":"` + m[1] + `","text":"Recap of ` + m[1] + `."}`
		}
		return `{"bullets":[` + strings.Join(items, ",") + `]}`, true
	}
	if m := recapCueRef.FindStringSubmatch(user); m != nil {
		return `{"events":[{"cue":` + m[1] + `,"text":"Something happens."}]}`, true
	}
	return "", false
}

// translated runs the test's hook for a translation call, then translates.
func (p *recapProvider) translated(user string) string {
	if p.onTranslate != nil {
		p.onTranslate()
	}
	return recapTranslation(user)
}

func (p *recapProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.prompts)
}

// recapQueue records the files a recap asks to have built.
type recapQueue struct {
	mu    sync.Mutex
	files []int
}

func (q *recapQueue) Enqueue(file *models.MediaFile, _ string, _ bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.files = append(q.files, file.ID)
	return nil
}

func (q *recapQueue) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.files)
}

// readCounter counts the reads of the transcript store.
type readCounter struct {
	dialogue.ReadStore
	n atomic.Int64
}

func (c *readCounter) Status(ctx context.Context, fileIDs []int, language string) (map[int]dialogue.Row, time.Time, error) {
	c.n.Add(1)
	return c.ReadStore.Status(ctx, fileIDs, language)
}

func (c *readCounter) Payloads(ctx context.Context, fileIDs []int, language string,
	each func(fileID int, ident dialogue.Identity, src dialogue.Source, payload []byte) error,
) error {
	c.n.Add(1)
	return c.ReadStore.Payloads(ctx, fileIDs, language, each)
}

// recapLimiter is the per-account limiter: it records each call and allows
// every one until deny is set, then answers retryAfter.
type recapLimiter struct {
	mu         sync.Mutex
	keys       []string
	rates      []ratelimit.Rate
	denied     bool
	retryAfter time.Duration
}

func (l *recapLimiter) Allow(_ context.Context, key string, rate ratelimit.Rate) ratelimit.AllowResult {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.keys, l.rates = append(l.keys, key), append(l.rates, rate)
	if l.denied {
		return ratelimit.AllowResult{Allowed: false, RetryAfter: l.retryAfter}
	}
	return ratelimit.AllowResult{Allowed: true}
}

func (l *recapLimiter) Close() {}

func (l *recapLimiter) calls() ([]string, []ratelimit.Rate) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.keys...), append([]ratelimit.Rate(nil), l.rates...)
}

func (l *recapLimiter) reset(denied bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.keys, l.rates, l.denied, l.retryAfter = nil, nil, denied, retryAfter
}

// recapFile is one file of an episode: its resolution, and the text of the
// sidecar that is its only English text when set (else an embedded track).
// language is the language tag of the embedded track, English when empty; the
// file has no text at all when noText is set.
type recapFile struct {
	resolution string
	sidecar    string
	language   string
	noText     bool
}

// recapSeries is a series of one season in one library opted in to the Watch
// Companion; episode i has the synopsis "Synopsis of episode i+1."
type recapSeries struct {
	id       string
	library  int
	episodes []string
	files    [][]int
	sidecars map[int]string
}

func seedRecapSeries(t *testing.T, pool *pgxpool.Pool, rating string, age int, episodes ...[]recapFile) recapSeries {
	t.Helper()
	ctx := context.Background()
	sfx := strconv.FormatInt(time.Now().UnixNano(), 10) + "-" + strconv.FormatInt(recapSeq.Add(1), 10)
	s := recapSeries{id: "rcp-s-" + sfx, library: seedLibrary(t, pool, "rcp-lib-"+sfx), sidecars: map[int]string{}}
	mustExec(t, pool, `UPDATE media_folders SET dialogue_processing_enabled = true WHERE id = $1`, s.library)
	for i := range episodes {
		s.episodes = append(s.episodes, fmt.Sprintf("rcp-e%d-%s", i+1, sfx))
	}
	t.Cleanup(func() {
		mustExec(t, pool, `DELETE FROM media_files WHERE episode_id = ANY($1)`, s.episodes)
		mustExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, s.id)
	})
	mustExec(t, pool, `INSERT INTO media_items (content_id, type, title, status, content_rating, content_rating_age) VALUES ($1, 'series', 'Recap Series', 'matched', $2, $3)`,
		s.id, rating, age)
	mustExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, s.id, s.library)
	season := s.id + "-season"
	if err := catalogpkg.NewSeasonRepository(pool).Upsert(ctx, &models.Season{ContentID: season, SeriesID: s.id, SeasonNumber: 1, Title: "Season 1"}); err != nil {
		t.Fatalf("seed season: %v", err)
	}
	for i, files := range episodes {
		mustExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, overview) VALUES ($1, $2, $3, 1, $4, $5, $6)`,
			s.episodes[i], s.id, season, i+1, fmt.Sprintf("Episode %d", i+1), fmt.Sprintf("Synopsis of episode %d.", i+1))
		mustExec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, s.episodes[i], s.library)
		var ids []int
		for j, f := range files {
			tracks, externals := recapTrack(f), "[]"
			var sidecarPath string
			if f.sidecar != "" {
				sidecarPath = filepath.Join(t.TempDir(), fmt.Sprintf("e%d-f%d.en.srt", i+1, j))
				if err := os.WriteFile(sidecarPath, []byte(f.sidecar), 0o600); err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal([]models.ExternalSubtitle{{Path: sidecarPath, Language: "eng", Format: "srt"}})
				if err != nil {
					t.Fatal(err)
				}
				tracks, externals = "[]", string(raw)
			}
			var id int
			if err := pool.QueryRow(ctx, `
				INSERT INTO media_files (media_folder_id, file_path, episode_id, container, resolution, duration, file_size, file_hash,
				                         subtitle_tracks, external_subtitles, edition_key)
				VALUES ($1, $2, $3, 'mkv', $4, 1500, 4096, $5, $6::jsonb, $7::jsonb, '')
				RETURNING id`,
				s.library, fmt.Sprintf("/media/rcp-%s-e%d-f%d.mkv", sfx, i+1, j), s.episodes[i], f.resolution,
				fmt.Sprintf("hash-%s-%d-%d", sfx, i, j), tracks, externals).Scan(&id); err != nil {
				t.Fatalf("seed file: %v", err)
			}
			if sidecarPath != "" {
				s.sidecars[id] = sidecarPath
			}
			ids = append(ids, id)
		}
		s.files = append(s.files, ids)
	}
	return s
}

// recapTrack is the embedded text track of f, in JSON: one in its language, or
// none when it has no text.
func recapTrack(f recapFile) string {
	if f.noText {
		return "[]"
	}
	language := cmp.Or(f.language, "eng")
	return fmt.Sprintf(`[{"index":0,"container_track_id":"3","language":%q,"codec":"subrip","forced":false,"default":false,"hearing_impaired":false,"external":false}]`, language)
}

// plain is the file shape most episodes have: one 1080p file with an embedded
// English track.
var plain = []recapFile{{resolution: "1080p"}}

// recapViewers gives each profile its own access filter: P1 has a rating
// ceiling of PG, P2 may play only the given libraries up to 1080p, the owner
// has no limit.
func recapViewers(libraries ...int) *dialogueAccess {
	return &dialogueAccess{filters: map[string]catalogpkg.AccessFilter{
		dialogueP1:    {MaturityLimits: maturityCeiling("PG")},
		dialogueP2:    {AllowedLibraryIDs: libraries, MaxPlaybackQuality: "1080p"},
		dialogueOwner: {},
	}}
}

// recapWorld is the v2 handler over the real catalog, dialogue and recap
// stores, with a real LLM client on the fake provider, a one-slot AI semaphore
// the test can hold, and a playback attempt store the test fills.
type recapWorld struct {
	t        *testing.T
	pool     *pgxpool.Pool
	h        http.Handler
	provider *recapProvider
	queue    *recapQueue
	reads    *readCounter
	limiter  *recapLimiter
	attempts *playback.MemoryPlanStoreV3
	sem      chan struct{}
	slots    *companion.Slots
	// stores gives the handler the profiles' settings; nil leaves it none.
	stores userstore.UserStoreProvider
	// detail changes the catalog's detail service before the handler is built.
	detail func(*catalogpkg.DetailService)
}

// recapOption changes a recap world before its handler is built.
type recapOption func(*recapWorld)

func newRecapWorld(t *testing.T, pool *pgxpool.Pool, viewers *dialogueAccess, provider *recapProvider, options ...recapOption) *recapWorld {
	t.Helper()
	w := &recapWorld{
		t: t, pool: pool, provider: provider, queue: &recapQueue{}, limiter: &recapLimiter{},
		attempts: playback.NewMemoryPlanStoreV3(), sem: make(chan struct{}, 1),
	}
	for _, option := range options {
		option(w)
	}
	itemRepo, episodeRepo, seasonRepo := catalogpkg.NewItemRepository(pool), catalogpkg.NewEpisodeRepository(pool), catalogpkg.NewSeasonRepository(pool)
	detailSvc := catalogpkg.NewDetailService(itemRepo, episodeRepo, seasonRepo, catalogpkg.NewPersonRepository(pool), scanner.NewFileRepository(pool))
	if w.detail != nil {
		w.detail(detailSvc)
	}
	itemsH := handlers.NewItemsHandler(catalogpkg.NewBrowseRepository(pool), itemRepo, episodeRepo, seasonRepo, nil, nil, w.stores, detailSvc, nil)
	catalogH := handlers.NewCatalogResourceHandler(itemsH)
	w.reads = &readCounter{ReadStore: dialogue.NewStore(pool)}
	lister := &dialogue.Lister{Reads: subtitles.NewPgRepository(pool, nil)}
	transcripts := dialogue.NewService(w.reads, lister, w.queue)
	catalogH.SetWatchCompanion(companion.NewLines(transcripts, lister))

	root, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w.slots = companion.NewSlots(root, w.sem)
	recaps := companion.NewService(companion.Config{
		Node: "node-a", Stop: root.Done(), Store: companion.NewStore(pool),
		Status: w.reads, Sources: lister, Transcripts: transcripts,
		Chat:    llm.NewClient(llm.Config{BaseURL: provider.url, ChatModel: "fake-model"}),
		Consent: companion.Consent{Enabled: func(context.Context) (bool, error) { return true, nil }, Libraries: catalogpkg.NewFolderRepository(pool), Files: scanner.NewFileRepository(pool)},
		Slots:   w.slots,
		Poll:    20 * time.Millisecond, SettleTimeout: time.Minute,
	})
	watch := &handlers.WatchCompanionHandler{CatalogResourceHandler: catalogH, Recaps: recaps, Lister: lister, Attempts: w.attempts, Limiter: w.limiter}

	deps, _ := catalogDeps(t)
	deps.CursorSecret = []byte("watch-recaps-test-cursor-secret!")
	deps.CatalogAccess = viewers
	deps.CatalogItems = catalogH
	deps.WatchCompanion = watch
	deps.WatchRecaps = watch
	deps.WatchCompanionEnabled = func() bool { return true }
	deps.CatalogSettings = scopedVersionSettings{}
	w.h = newTestHandler(t, deps)
	return w
}

// setLibrary turns the Watch Companion opt-in of a library on or off. It is
// safe to call from the provider's handler.
func (w *recapWorld) setLibrary(library int, on bool) {
	if _, err := w.pool.Exec(context.Background(), `UPDATE media_folders SET dialogue_processing_enabled = $2 WHERE id = $1`, library, on); err != nil {
		w.t.Errorf("set library %d: %v", library, err)
	}
}

// ready stores the complete transcript of file j of episode i of s, with the
// descriptor a read finds for it now. sidecar is the text of the file's
// sidecar, when its source is one.
func (w *recapWorld) ready(s recapSeries, i, j int, sidecar ...string) {
	w.t.Helper()
	var text []byte
	if len(sidecar) > 0 {
		text = []byte(sidecar[0])
	}
	cues := []dialogue.Cue{{Start: time.Second, End: 3 * time.Second, Text: fmt.Sprintf("Line of episode %d.", i+1)}}
	dialogueFixture{pool: w.pool}.seedTranscript(w.t, s.episodes[i], s.files[i][j], cues, text)
}

// attempt stores a live playback attempt of profile at file with an accepted
// sample, changed by edit, and returns its ID.
func (w *recapWorld) attempt(profile string, file int, edit func(*playback.AttemptRecordV3)) string {
	id := "rcp-attempt-" + strconv.FormatInt(recapSeq.Add(1), 10)
	rec := playback.AttemptRecordV3{
		PlaybackAttemptID: id, SessionID: id, UserID: 1, ProfileID: profile,
		RequestedMediaFileID: file, EffectiveMediaFileID: file,
		ExpiresAt: time.Now().Add(time.Hour), LastSample: &playback.ProgressSampleV3{},
	}
	if edit != nil {
		edit(&rec)
	}
	w.attempts.ReplaceAttempt(context.Background(), rec)
	return id
}

func (w *recapWorld) post(profile, episode string, file int, attempt string) *httptest.ResponseRecorder {
	w.t.Helper()
	body := fmt.Sprintf(`{"file_id":%q,"kind":"previously","playback_attempt_id":%q}`, strconv.Itoa(file), attempt)
	return do(w.t, w.h, http.MethodPost, "/api/v2/watch/"+episode+"/companion/recaps", body, with(bearer(memberToken), "X-Profile-Id", profile))
}

func (w *recapWorld) get(profile, path string) *httptest.ResponseRecorder {
	w.t.Helper()
	return do(w.t, w.h, http.MethodGet, "/api/v2/watch/"+path, "", with(bearer(memberToken), "X-Profile-Id", profile))
}

func (w *recapWorld) companion(profile, episode string, file int) *httptest.ResponseRecorder {
	return w.get(profile, episode+"/companion?file_id="+strconv.Itoa(file))
}

func (w *recapWorld) earlier(profile, episode string, file, limit int, cursor string) *httptest.ResponseRecorder {
	path := fmt.Sprintf("%s/companion/earlier?file_id=%d&limit=%d", episode, file, limit)
	if cursor != "" {
		path += "&cursor=" + url.QueryEscape(cursor)
	}
	return w.get(profile, path)
}

// recapStatus is the status of the recap row of episode, "" when there is none.
func (w *recapWorld) recapStatus(episode string) string {
	var status string
	err := w.pool.QueryRow(context.Background(), `SELECT status FROM dialogue_recaps WHERE episode_id = $1`, episode).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		w.t.Fatalf("read recap status: %v", err)
	}
	return status
}

func (w *recapWorld) recapRows(episodes []string) int {
	var n int
	if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM dialogue_recaps WHERE episode_id = ANY($1)`, episodes).Scan(&n); err != nil {
		w.t.Fatalf("count recap rows: %v", err)
	}
	return n
}

func recapWait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for !cond() {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// requireProblemAt checks that doc carries a field error at location with code.
func requireProblemAt(t *testing.T, doc problemDoc, location, code string) {
	t.Helper()
	for _, e := range doc.Errors {
		if e.Location == location && e.Code == code {
			return
		}
	}
	t.Errorf("errors = %+v, want one at %s with code %s", doc.Errors, location, code)
}

// requireUntouched checks that nothing was read, queued, claimed or sent.
func (w *recapWorld) requireUntouched(s recapSeries) {
	w.t.Helper()
	if n := w.reads.n.Load(); n != 0 {
		w.t.Fatalf("%d transcript reads, want none", n)
	}
	if n := w.queue.count(); n != 0 {
		w.t.Fatalf("%d files queued, want none", n)
	}
	if n := w.recapRows(s.episodes); n != 0 {
		w.t.Fatalf("%d recap rows, want none", n)
	}
	if n := w.provider.count(); n != 0 {
		w.t.Fatalf("%d provider requests, want none", n)
	}
}

// requireAccepted checks a 202 answer that says the recap is being prepared.
func requireAccepted(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body %s", rec.Code, rec.Body.String())
	}
	if got := decodeAs[recapSectionJSON](t, rec, http.StatusAccepted); got.State != "preparing" || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("answer = %+v with Retry-After %q, want preparing with a Retry-After", got, rec.Header().Get("Retry-After"))
	}
}

type recapSectionJSON struct {
	State   string            `json:"state"`
	Bullets []json.RawMessage `json:"bullets"`
}

type companionJSON struct {
	EarlierAvailable bool             `json:"earlier_available"`
	Previously       recapSectionJSON `json:"previously"`
}

type earlierJSON struct {
	Items []struct {
		Episode struct {
			ID string `json:"id"`
		} `json:"episode"`
		Synopsis string `json:"synopsis"`
	} `json:"items"`
	Page struct {
		NextCursor string `json:"next_cursor"`
	} `json:"page"`
}

func decodeAs[T any](t *testing.T, rec *httptest.ResponseRecorder, status int) T {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, status, rec.Body.String())
	}
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, rec.Body.String())
	}
	return out
}

// warm writes the "Previously on" recap of episode i of s for the owner and
// waits until it is stored.
func (w *recapWorld) warm(s recapSeries, i int) {
	w.t.Helper()
	file := s.files[i][0]
	requireAccepted(w.t, w.post(dialogueOwner, s.episodes[i], file, w.attempt(dialogueOwner, file, nil)))
	recapWait(w.t, "the recap to complete", func() bool { return w.recapStatus(s.episodes[i]) == "complete" })
}

// TestRecapConsentIsCheckedAtEverySendDB: a recap that was accepted while the
// library was on sends nothing once the library is off, wherever the run is:
// waiting for transcripts, waiting for an AI slot, or between a provider's
// failed attempt and its retry. The claim is released with no cooldown.
func TestRecapConsentIsCheckedAtEverySendDB(t *testing.T) {
	setup := func(t *testing.T, provider *recapProvider) (*recapWorld, recapSeries) {
		pool := viewerAccessTestPool(t)
		s := seedRecapSeries(t, pool, "PG", 10, plain, plain, plain)
		return newRecapWorld(t, pool, recapViewers(s.library), provider), s
	}
	request := func(t *testing.T, w *recapWorld, s recapSeries) {
		t.Helper()
		file := s.files[2][0]
		requireAccepted(t, w.post(dialogueOwner, s.episodes[2], file, w.attempt(dialogueOwner, file, nil)))
	}
	requireStopped := func(t *testing.T, w *recapWorld, s recapSeries, requests int) {
		t.Helper()
		recapWait(t, "the run to end", func() bool { return w.recapStatus(s.episodes[2]) != "writing" })
		if got := w.provider.count(); got != requests {
			t.Fatalf("provider received %d requests, want %d", got, requests)
		}
		if got := w.recapStatus(s.episodes[2]); got != "" {
			t.Fatalf("recap row is %q, want the claim released with no row", got)
		}
	}

	t.Run("turned off while transcripts are pending", func(t *testing.T) {
		w, s := setup(t, newRecapProvider(t))
		request(t, w, s)
		w.setLibrary(s.library, false)
		w.ready(s, 0, 0)
		w.ready(s, 1, 0)
		requireStopped(t, w, s, 0)
	})

	t.Run("turned off while the run waits for an AI slot", func(t *testing.T) {
		w, s := setup(t, newRecapProvider(t))
		w.ready(s, 0, 0)
		w.ready(s, 1, 0)
		w.sem <- struct{}{}
		request(t, w, s)
		// Consent must be read after the wait, so turn the library off only once
		// the digests of both episodes are waiting for the slot.
		recapWait(t, "both digests to wait for the slot", func() bool { return w.slots.Waiting() == 2 })
		w.setLibrary(s.library, false)
		<-w.sem
		requireStopped(t, w, s, 0)
	})

	t.Run("turned off between a failed attempt and its retry", func(t *testing.T) {
		provider := newRecapProvider(t)
		w, s := setup(t, provider)
		provider.failFirst = true
		provider.onFirst = func() { w.setLibrary(s.library, false) }
		w.ready(s, 0, 0)
		w.ready(s, 1, 0)
		request(t, w, s)
		requireStopped(t, w, s, 1)
	})
}

// TestARecapIsReadForTheViewersOwnSourcesDB: a recap the owner warmed is not
// shown to a quality-capped profile whose plan reads a different file of an
// episode; that profile reads not_started and the read starts nothing.
func TestARecapIsReadForTheViewersOwnSourcesDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", 10, plain, []recapFile{{resolution: "2160p"}, {resolution: "1080p"}}, plain, plain)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	for i := range 3 {
		w.ready(s, i, 0)
	}
	w.warm(s, 3)
	playing := s.files[3][0]
	if got := decodeAs[companionJSON](t, w.companion(dialogueOwner, s.episodes[3], playing), http.StatusOK); got.Previously.State != "ready" {
		t.Fatalf("the owner reads %q, want ready", got.Previously.State)
	}
	sent, queued := w.provider.count(), w.queue.count()

	got := decodeAs[companionJSON](t, w.companion(dialogueP2, s.episodes[3], playing), http.StatusOK)
	if got.Previously.State != "not_started" || len(got.Previously.Bullets) != 0 {
		t.Fatalf("the quality-capped profile reads %+v, want not_started with no bullets", got.Previously)
	}
	if w.provider.count() != sent || w.queue.count() != queued {
		t.Fatalf("a read sent %d requests and queued %d files", w.provider.count()-sent, w.queue.count()-queued)
	}
}

// earlierSeries is ten episodes, each with a synopsis and a 1080p file but the
// second, which has only a 2160p file; none has a transcript.
func earlierSeries(t *testing.T, pool *pgxpool.Pool) recapSeries {
	t.Helper()
	files := make([][]recapFile, 10)
	for i := range files {
		files[i] = plain
	}
	files[1] = []recapFile{{resolution: "2160p"}}
	return seedRecapSeries(t, pool, "PG", 10, files...)
}

// TestEarlierListsOnlyTheViewersEligibleEpisodesDB: page 2 of the earlier
// episodes of a viewer who may not play the second episode's only file skips
// that episode, where the owner's page 2 shows it.
func TestEarlierListsOnlyTheViewersEligibleEpisodesDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := earlierSeries(t, pool)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	playing := s.files[9][0]

	page := func(profile string) (first, second earlierJSON) {
		t.Helper()
		first = decodeAs[earlierJSON](t, w.earlier(profile, s.episodes[9], playing, 1, ""), http.StatusOK)
		if len(first.Items) != 1 || first.Page.NextCursor == "" {
			t.Fatalf("%s page 1 = %+v, want one item and a cursor", profile, first)
		}
		return first, decodeAs[earlierJSON](t, w.earlier(profile, s.episodes[9], playing, 1, first.Page.NextCursor), http.StatusOK)
	}
	ownerFirst, ownerSecond := page(dialogueOwner)
	if ownerFirst.Items[0].Episode.ID != s.episodes[2] || len(ownerSecond.Items) != 1 || ownerSecond.Items[0].Episode.ID != s.episodes[1] {
		t.Fatalf("the owner's pages = %+v then %+v, want episode 3 then episode 2", ownerFirst, ownerSecond)
	}
	kidFirst, kidSecond := page(dialogueP2)
	if kidFirst.Items[0].Episode.ID != s.episodes[2] {
		t.Fatalf("the capped profile's page 1 = %+v, want episode 3", kidFirst)
	}
	if len(kidSecond.Items) != 1 || kidSecond.Items[0].Episode.ID != s.episodes[0] {
		t.Fatalf("the capped profile's page 2 = %+v, want episode 1 and not episode 2, whose only file it may not play", kidSecond)
	}
}

// TestEarlierListsTheRecappedEpisodesDB: with recapped, the page holds the six
// episodes Previously on covers, with their titles, and no earlier one.
func TestEarlierListsTheRecappedEpisodesDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := earlierSeries(t, pool)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	path := fmt.Sprintf("%s/companion/earlier?file_id=%d&recapped=true", s.id, s.files[9][0])
	got := decodeAs[struct {
		Items []struct {
			Episode struct{ ID, Title string } `json:"episode"`
		} `json:"items"`
	}](t, w.get(dialogueOwner, path), http.StatusOK)
	if len(got.Items) != 6 || got.Items[0].Episode.ID != s.episodes[8] || got.Items[5].Episode.ID != s.episodes[3] {
		t.Fatalf("recapped episodes = %+v, want episodes 9 to 4", got.Items)
	}
	if got.Items[0].Episode.Title != "Episode 9" {
		t.Fatalf("the newest recapped episode is titled %q, want Episode 9", got.Items[0].Episode.Title)
	}
}

// TestEarlierIsOffWithTheLibraryDB: with the library turned off, the earlier
// page has no items and the companion says nothing is available earlier.
func TestEarlierIsOffWithTheLibraryDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := earlierSeries(t, pool)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	playing := s.files[9][0]

	if got := decodeAs[earlierJSON](t, w.earlier(dialogueOwner, s.episodes[9], playing, 6, ""), http.StatusOK); len(got.Items) != 3 {
		t.Fatalf("earlier with the library on = %+v, want three episodes", got)
	}
	if got := decodeAs[companionJSON](t, w.companion(dialogueOwner, s.episodes[9], playing), http.StatusOK); !got.EarlierAvailable {
		t.Fatal("earlier_available is false with the library on")
	}

	w.setLibrary(s.library, false)
	if got := decodeAs[earlierJSON](t, w.earlier(dialogueOwner, s.episodes[9], playing, 6, ""), http.StatusOK); len(got.Items) != 0 {
		t.Fatalf("earlier with the library off = %+v, want no items", got)
	}
	got := decodeAs[companionJSON](t, w.companion(dialogueOwner, s.episodes[9], playing), http.StatusOK)
	if got.EarlierAvailable || got.Previously.State != "off" {
		t.Fatalf("companion with the library off = %+v, want earlier_available false and previously off", got)
	}
}

// TestARecapOfATitleAboveTheRatingCeilingIsNotFoundDB: a profile whose rating
// ceiling hides the series gets 404 on all three operations, before any
// transcript read, queue, recap row, provider request or limiter call.
func TestARecapOfATitleAboveTheRatingCeilingIsNotFoundDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "R", 17, plain, plain, plain)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	playing := s.files[2][0]

	if got := decodeAs[companionJSON](t, w.companion(dialogueOwner, s.episodes[2], playing), http.StatusOK); got.Previously.State == "" {
		t.Fatal("the unrestricted profile reads no section")
	}
	w.reads.n.Store(0)

	for name, rec := range map[string]*httptest.ResponseRecorder{
		"companion": w.companion(dialogueP1, s.episodes[2], playing),
		"earlier":   w.earlier(dialogueP1, s.episodes[2], playing, 6, ""),
		"recap":     w.post(dialogueP1, s.episodes[2], playing, w.attempt(dialogueP1, playing, nil)),
	} {
		t.Run(name, func(t *testing.T) {
			requireProblem(t, rec, TypeNotFound)
		})
	}
	w.requireUntouched(s)
	if keys, _ := w.limiter.calls(); len(keys) != 0 {
		t.Fatalf("the limiter was asked %v before the access rule refused", keys)
	}
}

// TestARecapReadsNotStartedAfterASameLengthSubtitleEditDB: after a recap is
// ready, a sidecar edited to the same length (the same size, a new content
// hash) reads not_started, because the recap's fingerprint follows the source.
func TestARecapReadsNotStartedAfterASameLengthSubtitleEditDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	before := "1\n00:00:01,000 --> 00:00:03,000\nTake in the line!\n"
	after := "1\n00:00:01,000 --> 00:00:03,000\nTake in the lane!\n"
	s := seedRecapSeries(t, pool, "PG", 10, []recapFile{{resolution: "1080p", sidecar: before}}, plain)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	w.ready(s, 0, 0, before)
	w.warm(s, 1)
	playing := s.files[1][0]
	if got := decodeAs[companionJSON](t, w.companion(dialogueOwner, s.episodes[1], playing), http.StatusOK); got.Previously.State != "ready" {
		t.Fatalf("the recap reads %q before the edit, want ready", got.Previously.State)
	}

	path := s.sidecars[s.files[0][0]]
	if len(after) != len(before) {
		t.Fatal("the edit is not the same length")
	}
	if err := os.WriteFile(path, []byte(after), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	mustExec(t, pool, `DELETE FROM dialogue_transcripts WHERE media_file_id = $1`, s.files[0][0])
	w.ready(s, 0, 0, after)

	if got := decodeAs[companionJSON](t, w.companion(dialogueOwner, s.episodes[1], playing), http.StatusOK); got.Previously.State != "not_started" {
		t.Fatalf("the recap reads %q after a same-length edit, want not_started", got.Previously.State)
	}
}

// TestRecapRequestsAreCountedPerAccountDB: every request that passes the access
// rule is counted under the account's own key and rate, a stored match
// included, and a refusal answers 429 with Retry-After before the playback
// attempt is looked at, a plan is built or anything is queued. The limiter is a
// fake because the memory limiter's clock cannot be controlled and Redis is not
// in CI.
func TestRecapRequestsAreCountedPerAccountDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", 10, plain, plain)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	w.ready(s, 0, 0)
	w.warm(s, 1)
	playing := s.files[1][0]
	sent, queued := w.provider.count(), w.queue.count()

	w.limiter.reset(false, 0)
	rec := w.post(dialogueOwner, s.episodes[1], playing, w.attempt(dialogueOwner, playing, nil))
	if got := decodeAs[recapSectionJSON](t, rec, http.StatusOK); got.State != "ready" {
		t.Fatalf("a stored recap answers %+v, want ready", got)
	}
	keys, rates := w.limiter.calls()
	if len(keys) != 1 || keys[0] != "dialogue-recap:1" {
		t.Fatalf("limiter keys = %v, want one call under dialogue-recap:1, a stored match included", keys)
	}
	if want := (ratelimit.Rate{RequestsPerSecond: 5, RequestsPerMinute: 30, Burst: 10}); rates[0] != want {
		t.Fatalf("limiter rate = %+v, want %+v", rates[0], want)
	}

	w.limiter.reset(true, 1500*time.Millisecond)
	rec = w.post(dialogueOwner, s.episodes[1], playing, "no-such-attempt")
	requireProblem(t, rec, TypeRateLimited)
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q, want 2", got)
	}
	if w.provider.count() != sent || w.queue.count() != queued {
		t.Fatal("a refused request sent to the provider or queued a file")
	}
}

// TestGrantedAppsCannotRequestRecapsDB: another app's session gets 403 on the
// recap POST before the limiter, a claim, a queue entry or a provider request.
func TestGrantedAppsCannotRequestRecapsDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", 10, plain, plain)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	playing := s.files[1][0]
	body := fmt.Sprintf(`{"file_id":%q,"kind":"previously","playback_attempt_id":%q}`, strconv.Itoa(playing), w.attempt(dialogueOwner, playing, nil))

	rec := do(t, w.h, http.MethodPost, "/api/v2/watch/"+s.episodes[1]+"/companion/recaps", body, with(bearer(grantedAppToken), "X-Profile-Id", dialogueOwner))
	requireProblem(t, rec, TypePermissionDenied)
	w.requireUntouched(s)
	if keys, _ := w.limiter.calls(); len(keys) != 0 {
		t.Fatalf("the limiter was asked %v for a refused app", keys)
	}
}

// TestARecapRequestMustCarryTheViewersLiveAttemptDB: a playback attempt of
// another profile, a stopped one, one playing another file, one with no
// accepted sample and one that does not exist each answer 422 on
// playback_attempt_id, with nothing claimed, queued or sent; the viewer's own
// live attempt at the file is accepted.
func TestARecapRequestMustCarryTheViewersLiveAttemptDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", 10, plain, plain)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	playing := s.files[1][0]
	stopped := time.Now()

	for _, tc := range []struct {
		name    string
		attempt string
	}{
		{"another profile's attempt", w.attempt(dialogueP1, playing, nil)},
		{"a stopped attempt", w.attempt(dialogueOwner, playing, func(r *playback.AttemptRecordV3) { r.StoppedAt = &stopped })},
		{"an attempt playing another file", w.attempt(dialogueOwner, s.files[0][0], nil)},
		{"an attempt with no accepted sample", w.attempt(dialogueOwner, playing, func(r *playback.AttemptRecordV3) { r.LastSample = nil })},
		{"an attempt that does not exist", "no-such-attempt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := requireProblem(t, w.post(dialogueOwner, s.episodes[1], playing, tc.attempt), TypeValidationFailed)
			requireProblemAt(t, doc, "body.playback_attempt_id", codeInvalid)
			w.reads.n.Store(0)
			w.requireUntouched(s)
		})
	}

	requireAccepted(t, w.post(dialogueOwner, s.episodes[1], playing, w.attempt(dialogueOwner, playing, nil)))
}

// TestOnlySoFarTakesAPositionDB: a player's request of another kind that names
// a position answers 422 on at_seconds, with nothing claimed, queued or sent.
func TestOnlySoFarTakesAPositionDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", 10, plain, plain)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	playing := s.files[1][0]

	body := fmt.Sprintf(`{"file_id":%q,"kind":"previously","playback_attempt_id":%q,"at_seconds":300}`, strconv.Itoa(playing), w.attempt(dialogueOwner, playing, nil))
	rec := do(t, w.h, http.MethodPost, "/api/v2/watch/"+s.episodes[1]+"/companion/recaps", body, with(bearer(memberToken), "X-Profile-Id", dialogueOwner))
	requireProblemAt(t, requireProblem(t, rec, TypeValidationFailed), locationBodyAtSeconds, codeInvalid)
	w.requireUntouched(s)
}

// TestTheNinthWaitingRecapIsRefusedDB: one node holds at most eight waiting
// recaps; the ninth answers 503 with Retry-After and leaves no row behind.
func TestTheNinthWaitingRecapIsRefusedDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	files := make([][]recapFile, 10)
	for i := range files {
		files[i] = plain
	}
	s := seedRecapSeries(t, pool, "PG", 10, files...)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))

	for i := 1; i <= 8; i++ {
		file := s.files[i][0]
		requireAccepted(t, w.post(dialogueOwner, s.episodes[i], file, w.attempt(dialogueOwner, file, nil)))
	}
	file := s.files[9][0]
	rec := w.post(dialogueOwner, s.episodes[9], file, w.attempt(dialogueOwner, file, nil))
	requireProblem(t, rec, TypeDependencyUnavailable)
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("the refusal carries no Retry-After")
	}
	if got := w.recapRows(s.episodes[9:]); got != 0 {
		t.Fatalf("the refused recap left %d rows", got)
	}
	if got := w.recapRows(s.episodes[1:9]); got != 8 {
		t.Fatalf("%d recaps are waiting, want 8", got)
	}
}
