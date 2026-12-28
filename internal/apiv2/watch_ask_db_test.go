package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/dialogue/companion"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// askModel is the AI provider's transport for Ask: an httptest server that
// records each prompt and answers with one claim citing every line offered.
// reply, when set, is the content it answers with instead. hook, when set, runs
// before the request is answered 503.
type askModel struct {
	url   string
	reply string
	hook  func()

	mu      sync.Mutex
	prompts []string
}

var askLineRef = regexp.MustCompile(`(?m)^\[([A-Z0-9]+#\d+)\] `)

func newAskModel(t *testing.T) *askModel {
	t.Helper()
	m := &askModel{}
	srv := httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(srv.Close)
	m.url = srv.URL
	return m
}

func (m *askModel) serve(w http.ResponseWriter, r *http.Request) {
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
	m.mu.Lock()
	m.prompts = append(m.prompts, user)
	m.mu.Unlock()
	if m.hook != nil {
		m.hook()
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	content := m.reply
	if content == "" {
		var refs []string
		for _, ref := range askLineRef.FindAllStringSubmatch(user, -1) {
			refs = append(refs, ref[1])
		}
		raw, _ := json.Marshal(map[string]any{"claims": []any{map[string]any{"text": "It happened.", "refs": refs}}})
		content = string(raw)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": content}}}})
}

func (m *askModel) sent() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.prompts)
}

// failingTranscripts is the transcript store, whose status reads fail while
// broken.
type failingTranscripts struct {
	dialogue.ReadStore
	broken atomic.Bool
}

func (f *failingTranscripts) Status(ctx context.Context, fileIDs []int, language string) (map[int]dialogue.Row, time.Time, error) {
	if f.broken.Load() {
		return nil, time.Time{}, errors.New("the transcript store is down")
	}
	return f.ReadStore.Status(ctx, fileIDs, language)
}

// brokenAttempts is a playback attempt store that cannot be read.
type brokenAttempts struct{}

func (brokenAttempts) GetAttemptByPlaybackAttemptID(context.Context, string) (*playback.AttemptRecordV3, error) {
	return nil, unreachable("the attempt store is down")
}

// unreachable is a database failure that can pass: the server cannot be dialed.
func unreachable(message string) error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New(message)}
}

// askWorld is a recapWorld whose companion service can also answer questions,
// over the Ask provider.
type askWorld struct {
	*recapWorld
	model       *askModel
	ai          *llm.Client
	service     *companion.Service
	watch       *handlers.WatchCompanionHandler
	transcripts *failingTranscripts
}

func newAskWorld(t *testing.T, pool *pgxpool.Pool, viewers *dialogueAccess) *askWorld {
	t.Helper()
	base := &recapWorld{
		t: t, pool: pool, queue: &recapQueue{}, limiter: &recapLimiter{},
		attempts: playback.NewMemoryPlanStoreV3(), sem: make(chan struct{}, 1),
	}
	itemRepo, episodeRepo, seasonRepo := catalogpkg.NewItemRepository(pool), catalogpkg.NewEpisodeRepository(pool), catalogpkg.NewSeasonRepository(pool)
	detailSvc := catalogpkg.NewDetailService(itemRepo, episodeRepo, seasonRepo, catalogpkg.NewPersonRepository(pool), scanner.NewFileRepository(pool))
	catalogH := handlers.NewCatalogResourceHandler(handlers.NewItemsHandler(
		catalogpkg.NewBrowseRepository(pool), itemRepo, episodeRepo, seasonRepo, nil, nil, nil, detailSvc, nil))
	store := &failingTranscripts{ReadStore: dialogue.NewStore(pool)}
	base.reads = &readCounter{ReadStore: store}
	lister := &dialogue.Lister{Reads: subtitles.NewPgRepository(pool, nil)}
	transcripts := dialogue.NewService(base.reads, lister, base.queue)
	catalogH.SetWatchCompanion(companion.NewLines(transcripts, lister))

	root, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	base.slots = companion.NewSlots(root, base.sem)
	model := newAskModel(t)
	ai := llm.NewClient(llm.Config{BaseURL: model.url, ChatModel: "fake-model"})
	service := companion.NewService(companion.Config{
		Node: "node-a", Stop: root.Done(), Store: companion.NewStore(pool),
		Status: base.reads, Sources: lister, Transcripts: transcripts,
		Payloads: base.reads, Freshness: lister, Chat: ai,
		Consent: companion.Consent{Enabled: func(context.Context) (bool, error) { return true, nil }, Libraries: catalogpkg.NewFolderRepository(pool), Files: scanner.NewFileRepository(pool)},
		Slots:   base.slots,
		Poll:    20 * time.Millisecond, SettleTimeout: time.Minute,
	})
	watch := &handlers.WatchCompanionHandler{CatalogResourceHandler: catalogH, Recaps: service, Lister: lister, Attempts: base.attempts, Limiter: base.limiter}

	deps, _ := catalogDeps(t)
	deps.CatalogAccess = viewers
	deps.CatalogItems = catalogH
	deps.WatchCompanion = watch
	deps.WatchRecaps = watch
	deps.WatchCompanionEnabled = func() bool { return true }
	deps.CatalogSettings = scopedVersionSettings{}
	base.h = newTestHandler(t, deps)
	return &askWorld{recapWorld: base, model: model, ai: ai, service: service, watch: watch, transcripts: store}
}

func (w *askWorld) askAs(token, profile, title string, file int, attempt string, at float64, question string) *httptest.ResponseRecorder {
	w.t.Helper()
	text, err := json.Marshal(question)
	if err != nil {
		w.t.Fatal(err)
	}
	body := fmt.Sprintf(`{"file_id":%q,"playback_attempt_id":%q,"at_seconds":%s,"question":%s}`,
		strconv.Itoa(file), attempt, strconv.FormatFloat(at, 'f', -1, 64), text)
	return do(w.t, w.h, http.MethodPost, "/api/v2/watch/"+title+"/companion/ask", body, with(bearer(token), "X-Profile-Id", profile))
}

// ask posts question as profile, about file of title at the playhead 100 with a
// live attempt whose last sample is there.
func (w *askWorld) ask(profile, title string, file int) *httptest.ResponseRecorder {
	w.t.Helper()
	return w.askAs(memberToken, profile, title, file, w.attemptAt(profile, file, 100), 100, "What happened?")
}

// offersAsk is the capability's ask member as token and profile read it.
func (w *askWorld) offersAsk(token, profile string) bool {
	w.t.Helper()
	rec := do(w.t, w.h, http.MethodGet, "/api/v2/capabilities/watch-companion", "", with(bearer(token), "X-Profile-Id", profile))
	return decodeAs[WatchCompanionCapability](w.t, rec, http.StatusOK).Ask
}

// requireCharged checks which allowances were charged since the last reset.
func (w *askWorld) requireCharged(keys ...string) {
	w.t.Helper()
	if got, _ := w.limiter.calls(); !slices.Equal(got, keys) {
		w.t.Fatalf("limiter keys = %v, want %v", got, keys)
	}
}

// requireNothingSpent checks that no allowance was charged and nothing was sent
// to the provider.
func (w *askWorld) requireNothingSpent() {
	w.t.Helper()
	w.requireCharged()
	if n := len(w.model.sent()); n != 0 {
		w.t.Fatalf("%d provider requests, want none", n)
	}
}

// requireRetryLater checks the 503 of a failure a later try may get past,
// which asks the client to wait after seconds.
func requireRetryLater(t *testing.T, rec *httptest.ResponseRecorder, after string) {
	t.Helper()
	requireProblem(t, rec, TypeDependencyUnavailable)
	if got := rec.Header().Get("Retry-After"); got != after {
		t.Fatalf("Retry-After = %q, want %s", got, after)
	}
}

// TestAskAccessDB: a title or file the viewer's rating ceiling, libraries or
// quality ceiling bar answers 404 before any allowance, transcript read or
// provider request, and an earlier file the viewer may not play gives an Ask
// none of its lines.
func TestAskAccessDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	large := []recapFile{{resolution: "2160p"}}
	adult := seedRecapSeries(t, pool, "R", 17, plain)
	cinema := seedRecapSeries(t, pool, "PG", pgAge, large)
	mixed := seedRecapSeries(t, pool, "PG", pgAge, plain, large, plain)
	w := newAskWorld(t, pool, recapViewers(cinema.library, mixed.library))

	for _, tc := range []struct {
		name    string
		profile string
		series  recapSeries
	}{
		{"above the rating ceiling", dialogueP1, adult},
		{"outside the allowed libraries", dialogueP2, adult},
		{"above the quality ceiling", dialogueP2, cinema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.t = t
			requireProblem(t, w.ask(tc.profile, tc.series.episodes[0], tc.series.files[0][0]), TypeNotFound)
			w.requireNothingSpent()
			if reads, queued := w.reads.n.Load(), w.queue.count(); reads != 0 || queued != 0 {
				t.Fatalf("%d transcript reads and %d files queued, want none", reads, queued)
			}
		})
	}

	w.t = t
	for i := range mixed.episodes {
		w.ready(mixed, i, 0)
	}
	got := decodeAs[WatchAsk](t, w.ask(dialogueP2, mixed.episodes[2], mixed.files[2][0]), http.StatusOK)
	prompts := strings.Join(w.model.sent(), "\n")
	if !strings.Contains(prompts, "Line of episode 1.") || strings.Contains(prompts, "Line of episode 2.") {
		t.Fatalf("the provider was sent, want episode 1's line and not the barred episode 2's:\n%s", prompts)
	}
	barred := mixed.files[1][0]
	if slices.ContainsFunc(got.Sources, func(s WatchAskSource) bool { return s.FileID == IDFromInt(int64(barred)) }) {
		t.Fatalf("sources cite the barred file %d: %+v", barred, got.Sources)
	}
}

// TestGrantedAppsCannotAskDB: another app's session gets 403 on an Ask before
// any allowance, read or provider request, and its capability does not offer
// Ask.
func TestGrantedAppsCannotAskDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", pgAge, plain)
	w := newAskWorld(t, pool, recapViewers(s.library))
	w.ready(s, 0, 0)
	file := s.files[0][0]

	rec := w.askAs(grantedAppToken, dialogueOwner, s.episodes[0], file, w.attemptAt(dialogueOwner, file, 100), 100, "What happened?")
	requireProblem(t, rec, TypePermissionDenied)
	w.requireNothingSpent()
	if reads := w.reads.n.Load(); reads != 0 {
		t.Fatalf("%d transcript reads, want none", reads)
	}
	if w.offersAsk(grantedAppToken, dialogueOwner) {
		t.Fatal("the capability offers Ask to a granted app")
	}
	if !w.offersAsk(memberToken, dialogueOwner) {
		t.Fatal("the capability does not offer Ask to the account's own session")
	}
}

// TestAskIsRefusedWithoutAProviderOrLibraryDB: with no provider, a ChatGPT plan
// that cannot send or settings that cannot be read, an Ask is refused and the
// capability does not offer it; a library that is off refuses it. Nothing is
// charged or sent.
func TestAskIsRefusedWithoutAProviderOrLibraryDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", pgAge, plain)
	w := newAskWorld(t, pool, recapViewers(s.library))
	w.ready(s, 0, 0)
	file := s.files[0][0]

	for _, tc := range []struct {
		name  string
		cause error
		want  ProblemType
	}{
		{"no provider", nil, TypeCapabilityNotConfigured},
		{"a paused ChatGPT plan", chatgpt.ErrUsageLimited, TypeCapabilityNotConfigured},
		{"a signed-out ChatGPT plan", chatgpt.ErrSignInRequired, TypeCapabilityNotConfigured},
		{"an ineligible ChatGPT plan", llm.ErrPlanIneligible, TypeCapabilityNotConfigured},
		{"unreadable settings", unreachable("the settings store is down"), TypeDependencyUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.t = t
			w.ai.UpdateConfig(llm.Config{TextConfigSource: func(context.Context) (llm.Config, error) {
				return llm.Config{}, tc.cause
			}})
			rec := w.ask(dialogueOwner, s.episodes[0], file)
			requireProblem(t, rec, tc.want)
			if tc.want == TypeDependencyUnavailable && rec.Header().Get("Retry-After") != "5" {
				t.Fatalf("Retry-After = %q, want 5", rec.Header().Get("Retry-After"))
			}
			if w.offersAsk(memberToken, dialogueOwner) {
				t.Fatalf("the capability offers Ask with %s", tc.name)
			}
			w.requireNothingSpent()
		})
	}

	w.t = t
	w.ai.UpdateConfig(llm.Config{BaseURL: w.model.url, ChatModel: "fake-model"})
	w.setLibrary(s.library, false)
	requireProblem(t, w.ask(dialogueOwner, s.episodes[0], file), TypeCapabilityDisabled)
	w.requireNothingSpent()
}

// TestAskNeedsTheViewersLiveAttemptDB: an attempt that is not the viewer's live,
// sampled attempt at the file, and a playhead ahead of its last sample or more
// than 30 seconds behind it, each answer the same 422 on playback_attempt_id
// with nothing charged or sent. A playhead at either end of that window is
// answered.
func TestAskNeedsTheViewersLiveAttemptDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", pgAge, plain, plain)
	w := newAskWorld(t, pool, recapViewers(s.library))
	w.ready(s, 0, 0)
	w.ready(s, 1, 0)
	file, stopped := s.files[1][0], time.Now()
	sampled := func(edit func(*playback.AttemptRecordV3)) string {
		return w.attempt(dialogueOwner, file, func(r *playback.AttemptRecordV3) {
			r.LastSample = &playback.ProgressSampleV3{Position: 100}
			edit(r)
		})
	}
	live := w.attemptAt(dialogueOwner, file, 100)

	message := ""
	for _, tc := range []struct {
		name    string
		attempt string
		at      float64
	}{
		{"another profile's attempt", w.attemptAt(dialogueP1, file, 100), 100},
		{"a stopped attempt", sampled(func(r *playback.AttemptRecordV3) { r.StoppedAt = &stopped }), 100},
		{"an expired attempt", sampled(func(r *playback.AttemptRecordV3) { r.ExpiresAt = stopped.Add(-time.Minute) }), 100},
		{"an attempt at another file", w.attemptAt(dialogueOwner, s.files[0][0], 100), 100},
		{"an attempt with no sample", sampled(func(r *playback.AttemptRecordV3) { r.LastSample = nil }), 100},
		{"a playhead ahead of the sample", live, 100.5},
		{"a playhead more than 30 seconds behind", live, 69.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.t = t
			rec := w.askAs(memberToken, dialogueOwner, s.episodes[1], file, tc.attempt, tc.at, "What happened?")
			p := requireProblem(t, rec, TypeValidationFailed)
			requireProblemAt(t, p, locationBody+".playback_attempt_id", codeInvalid)
			if len(p.Errors) != 1 || (message != "" && p.Errors[0].Detail != message) {
				t.Fatalf("errors = %+v, want the one message %q", p.Errors, message)
			}
			message = p.Errors[0].Detail
			w.requireNothingSpent()
		})
	}

	w.t = t
	for _, at := range []float64{100, 70} {
		rec := w.askAs(memberToken, dialogueOwner, s.episodes[1], file, live, at, "What happened?")
		decodeAs[WatchAsk](t, rec, http.StatusOK)
	}
}

// TestAskQuestionLengthDB: a question of 2 code points once trimmed, one of
// only control characters, and one of 301, each answer 422 at body.question.
func TestAskQuestionLengthDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", pgAge, plain)
	w := newAskWorld(t, pool, recapViewers(s.library))
	w.ready(s, 0, 0)
	file := s.files[0][0]
	attempt := w.attemptAt(dialogueOwner, file, 100)

	for _, question := range []string{"  ab  ", "\x00\x00\x00\x00", strings.Repeat("é", 301)} {
		rec := w.askAs(memberToken, dialogueOwner, s.episodes[0], file, attempt, 100, question)
		requireProblemAt(t, requireProblem(t, rec, TypeValidationFailed), locationBody+".question", codeInvalid)
	}
	w.requireNothingSpent()
}

// TestAskChargesOneAllowanceDB: an Ask whose transcript is still being built is
// charged to the poll allowance and sends nothing; a ready one is charged to the
// paid allowance; one with no Ask place left is charged to neither.
func TestAskChargesOneAllowanceDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", pgAge, plain)
	w := newAskWorld(t, pool, recapViewers(s.library))
	file := s.files[0][0]
	requireRate := func(want ratelimit.Rate) {
		t.Helper()
		if _, rates := w.limiter.calls(); rates[0] != want {
			t.Fatalf("limiter rate = %+v, want %+v", rates[0], want)
		}
	}
	requireLimited := func() {
		t.Helper()
		w.limiter.reset(true, 1500*time.Millisecond)
		rec := w.ask(dialogueOwner, s.episodes[0], file)
		requireProblem(t, rec, TypeRateLimited)
		if got := rec.Header().Get("Retry-After"); got != "2" {
			t.Fatalf("Retry-After = %q, want 2", got)
		}
	}

	got := decodeAs[WatchAsk](t, w.ask(dialogueOwner, s.episodes[0], file), http.StatusOK)
	if got.State != "preparing" || got.RetryAfterSeconds == nil || *got.RetryAfterSeconds != 3 ||
		got.Answer != nil || len(got.Sources) != 0 || got.Coverage.PlayingSubtitles != "preparing" {
		t.Fatalf("answer = %+v, want preparing with retry_after_seconds 3 and nothing answered", got)
	}
	if n := len(w.model.sent()); n != 0 {
		t.Fatalf("%d provider requests while preparing, want none", n)
	}
	w.requireCharged("dialogue-ask-poll:1")
	requireRate(ratelimit.Rate{RequestsPerSecond: 5, RequestsPerMinute: 30, Burst: 10})
	requireLimited()
	w.requireCharged("dialogue-ask-poll:1")

	w.ready(s, 0, 0)
	w.limiter.reset(false, 0)
	got = decodeAs[WatchAsk](t, w.ask(dialogueOwner, s.episodes[0], file), http.StatusOK)
	if got.State != "ready" || got.RetryAfterSeconds != nil || got.Answer == nil || *got.Answer != "It happened [1]." {
		t.Fatalf("answer = %+v, want the provider's claim with its pin", got)
	}
	w.requireCharged("dialogue-ask:1")
	requireRate(ratelimit.Rate{RequestsPerSecond: 2, RequestsPerMinute: 10, Burst: 3})
	requireLimited()
	w.requireCharged("dialogue-ask:1")

	w.limiter.reset(false, 0)
	for range 8 {
		release, err := w.service.AdmitAsk()
		if err != nil {
			t.Fatalf("take an Ask place: %v", err)
		}
		t.Cleanup(release)
	}
	requireRetryLater(t, w.ask(dialogueOwner, s.episodes[0], file), "30")
	w.requireCharged()
}

// TestAskTemporaryFailuresDB: a provider that fails until the deadline, a store
// that cannot be read and an answer that does not parse each answer 503 with
// Retry-After.
func TestAskTemporaryFailuresDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	s := seedRecapSeries(t, pool, "PG", pgAge, plain)
	w := newAskWorld(t, pool, recapViewers(s.library))
	w.ready(s, 0, 0)
	file := s.files[0][0]
	ask := func(t *testing.T, after string) {
		t.Helper()
		w.t = t
		requireRetryLater(t, w.ask(dialogueOwner, s.episodes[0], file), after)
	}

	t.Run("the deadline passes on a failing provider", func(t *testing.T) {
		expire := make(chan func(), 1)
		w.watch.AskDeadline = func(ctx context.Context, cause error) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancelCause(ctx)
			expire <- func() { cancel(cause) }
			return ctx, func() { cancel(nil) }
		}
		w.model.hook = func() { (<-expire)() }
		defer func() { w.watch.AskDeadline, w.model.hook = nil, nil }()
		ask(t, "30")
	})
	t.Run("the transcript store cannot be read", func(t *testing.T) {
		w.transcripts.broken.Store(true)
		defer w.transcripts.broken.Store(false)
		ask(t, "30")
	})
	t.Run("the attempt store cannot be read", func(t *testing.T) {
		w.watch.Attempts = brokenAttempts{}
		defer func() { w.watch.Attempts = w.attempts }()
		ask(t, "5")
	})
	t.Run("the answer does not parse", func(t *testing.T) {
		w.model.reply = "no answer here"
		defer func() { w.model.reply = "" }()
		ask(t, "30")
	})
}

// TestAskSplitMovieCitesTheEarlierPartDB: asked about part 2 of a split movie,
// an Ask cites a line of part 1 with its part and the movie's content_id, and no
// season or episode.
func TestAskSplitMovieCitesTheEarlierPartDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	m := seedRecapMovie(t, pool, "PG", pgAge)
	first := m.files[0][0]
	mustExec(t, pool, `UPDATE media_files SET presentation_group_key = 'feature', presentation_part_index = 1, presentation_part_total = 2 WHERE id = $1`, first)
	var second int
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO media_files (media_folder_id, file_path, content_id, container, resolution, duration, file_size, file_hash,
		                         subtitle_tracks, external_subtitles, edition_key, presentation_group_key, presentation_part_index, presentation_part_total)
		VALUES ($1, $2, $3, 'mkv', '1080p', $4, 4096, $5, $6::jsonb, '[]'::jsonb, '', 'feature', 2, 2)
		RETURNING id`,
		m.library, "/media/"+m.id+"-part2.mkv", m.id, movieLength, "hash-"+m.id+"-part2", recapTrack(plain[0])).Scan(&second); err != nil {
		t.Fatalf("seed part 2: %v", err)
	}
	w := newAskWorld(t, pool, recapViewers(m.library))
	for file, line := range map[int]string{first: "A line in part one.", second: "A line in part two."} {
		dialogueFixture{pool: pool}.seedTranscript(t, m.id, file, []dialogue.Cue{{Start: time.Second, End: 3 * time.Second, Text: line}}, nil)
	}

	got := decodeAs[WatchAsk](t, w.ask(dialogueOwner, m.id, second), http.StatusOK)
	i := slices.IndexFunc(got.Sources, func(s WatchAskSource) bool { return s.FileID == IDFromInt(int64(first)) })
	if i < 0 {
		t.Logf("sources = %+v", got.Sources)
		t.Fatal("no source is a line of part 1")
	}
	if s := got.Sources[i]; s.Part == nil || *s.Part != 1 || s.ContentID != m.id || s.Season != nil || s.Episode != nil {
		t.Fatalf("part 1's source = %+v, want part 1 of the movie %s with no season or episode", s, m.id)
	}
}
