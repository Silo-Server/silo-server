package companion

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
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
	"github.com/Silo-Server/silo-server/internal/ai/usage"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

// fakeText is where one file's transcript stands: "ready", "pending", "failed"
// (a build that failed and waits out its backoff) or "none" (no subtitles in
// the language).
type fakeText struct {
	kind string
	cues []dialogue.Cue
}

// textFake answers the three seams a recap reads transcripts through, from
// memory, so a test sets where each file stands.
type textFake struct {
	mu    sync.Mutex
	files map[int]*models.MediaFile
	texts map[int]fakeText
}

func (f *textFake) set(id int, t fakeText) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts[id] = t
}

func (f *textFake) get(id int) fakeText {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.texts[id]
}

func (f *textFake) source(id int) dialogue.Source {
	return dialogue.Source{Chosen: &dialogue.SourceRef{Kind: dialogue.KindEmbedded, StreamIndex: id}}
}

func (f *textFake) Status(_ context.Context, ids []int, _ string) (map[int]dialogue.Row, time.Time, error) {
	now := time.Now()
	rows := map[int]dialogue.Row{}
	for _, id := range ids {
		row := dialogue.Row{Version: dialogue.PayloadVersion, Identity: dialogue.IdentityOf(f.files[id]), Source: f.source(id)}
		switch f.get(id).kind {
		case "ready":
			row.State = dialogue.StateComplete
		case "failed":
			row.State = dialogue.StateFailed
			later := now.Add(time.Hour)
			row.RetryAfter = &later
		default:
			continue
		}
		rows[id] = row
	}
	return rows, now, nil
}

func (f *textFake) Current(_ context.Context, files []*models.MediaFile, _ string, _ map[int]dialogue.Source) (map[int]dialogue.Source, map[int]bool, error) {
	out := map[int]dialogue.Source{}
	for _, file := range files {
		if f.get(file.ID).kind == "none" {
			out[file.ID] = dialogue.Source{}
			continue
		}
		out[file.ID] = f.source(file.ID)
	}
	return out, nil, nil
}

func (f *textFake) Transcript(_ context.Context, file *models.MediaFile, _ string) (dialogue.FileTranscript, error) {
	t := f.get(file.ID)
	switch t.kind {
	case "ready":
		return dialogue.FileTranscript{Status: dialogue.FileReady, Transcript: dialogue.Transcript{Cues: t.cues}}, nil
	case "failed":
		return dialogue.FileTranscript{Status: dialogue.FileFailed}, nil
	case "none":
		return dialogue.FileTranscript{Status: dialogue.FileNoSubtitles}, nil
	}
	return dialogue.FileTranscript{Status: dialogue.FilePreparing}, nil
}

type providerRequest struct{ System, User string }

// fakeProvider is the AI provider's transport: an httptest server that records
// each request and answers a digest or a combining prompt with a reply that
// cites what the prompt offered. Nothing here reaches a real provider.
type fakeProvider struct {
	url      string
	mu       sync.Mutex
	requests []providerRequest
}

var (
	cueRef  = regexp.MustCompile(`\[(\d+)\]`)
	factRef = regexp.MustCompile(`\[(S\d+E\d+:[a-z0-9]+)\]`)
)

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	p := &fakeProvider{}
	srv := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

func (p *fakeProvider) serve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	req := providerRequest{System: body.Messages[0].Content, User: body.Messages[1].Content}
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	var reply string
	switch req.System {
	case digestSystem:
		m := cueRef.FindStringSubmatch(req.User)
		if m == nil {
			http.Error(w, "no line offered", http.StatusBadRequest)
			return
		}
		reply = `{"events":[{"cue":` + m[1] + `,"text":"Something happens."}]}`
	case combineSystem:
		var items []string
		for _, m := range factRef.FindAllStringSubmatch(req.User, -1) {
			items = append(items, `{"ref":"`+m[1]+`","text":"Recap of `+m[1]+`."}`)
		}
		reply = `{"bullets":[` + strings.Join(items, ",") + `]}`
	default:
		http.Error(w, "unknown prompt", http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": reply}}}})
}

func (p *fakeProvider) sent() []providerRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]providerRequest(nil), p.requests...)
}

// featureLog records the feature each answered request was filed under.
type featureLog struct {
	mu       sync.Mutex
	features []usage.Feature
}

func (l *featureLog) Record(_ context.Context, u usage.Usage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.features = append(l.features, u.Feature)
}

type libraryFake struct {
	mu   sync.Mutex
	open bool
}

func (l *libraryFake) GetByID(_ context.Context, id int) (*models.MediaFolder, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return &models.MediaFolder{ID: id, Enabled: true, DialogueProcessingEnabled: l.open}, nil
}

type filesFake struct{ files []*models.MediaFile }

func (f filesFake) GetByIDs(_ context.Context, ids []int) ([]*models.MediaFile, error) {
	var out []*models.MediaFile
	for _, file := range f.files {
		for _, id := range ids {
			if file.ID == id {
				out = append(out, file)
			}
		}
	}
	return out, nil
}

// recapFixture is one series of one season in a library that is opted in, with
// a media file for each episode; the last episode is the one playing.
type recapFixture struct {
	pool     *pgxpool.Pool
	store    *Store
	folder   int
	series   string
	episodes []string
	files    []*models.MediaFile
	synopsis []string
}

func newRecapFixture(t *testing.T, synopses ...string) *recapFixture {
	t.Helper()
	pool := openTestPool(t)
	sfx := strconv.FormatInt(time.Now().UnixNano(), 36)
	f := &recapFixture{pool: pool, store: NewStore(pool), series: "recap-series-" + sfx, synopsis: synopses}
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled, dialogue_processing_enabled)
		VALUES ('series', $1, true, true) RETURNING id`, "recap-"+sfx).Scan(&f.folder); err != nil {
		t.Fatalf("seed media folder: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, f.series)
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, f.folder)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, f.folder)
	})
	f.exec(t, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Recap')`, f.series)
	for i, synopsis := range synopses {
		episode := f.series + "-e" + strconv.Itoa(i+1)
		f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, overview) VALUES ($1, $2, 1, $3, $4)`,
			episode, f.series, i+1, synopsis)
		file := &models.MediaFile{MediaFolderID: f.folder, EpisodeID: episode, Duration: 1500, FileSize: 4096, FileHash: "hash-" + strconv.Itoa(i)}
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_files (media_folder_id, file_path, episode_id, duration, file_size, file_hash)
			VALUES ($1, $2, $3, 1500, 4096, $4) RETURNING id`, f.folder, "/recap-"+sfx+"/e"+strconv.Itoa(i+1)+".mkv", episode, file.FileHash).Scan(&file.ID); err != nil {
			t.Fatalf("seed media file: %v", err)
		}
		f.episodes, f.files = append(f.episodes, episode), append(f.files, file)
	}
	return f
}

func (f *recapFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// plan is the "Previously on" plan of the last episode: every earlier episode
// is a text source in English.
func (f *recapFixture) plan(t *testing.T) RecapPlan {
	t.Helper()
	in := PlanInput{Kind: KindPreviously, Serves: map[int][]string{}, Languages: map[int][]string{}}
	for i, episode := range f.episodes {
		file := catalog.DialogueFile{File: f.files[i], EpisodeID: episode, Season: 1, Episode: i + 1}
		in.Files = append(in.Files, file)
		in.Serves[f.files[i].ID] = []string{episode}
		in.Languages[f.files[i].ID] = []string{"en"}
		in.Seasons.Current = append(in.Seasons.Current, catalog.RecapEpisode{ContentID: episode, Season: 1, Number: i + 1, Synopsis: f.synopsis[i]})
		if i == len(f.episodes)-1 {
			in.Playing = file
		}
	}
	plan, err := BuildPlan(in)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	if len(plan.Sources()) != len(f.episodes)-1 {
		t.Fatalf("plan reads %d sources, want %d", len(plan.Sources()), len(f.episodes)-1)
	}
	return plan
}

// status is the status of the playing episode's "Previously on" row, "" when
// there is none.
func (f *recapFixture) status(t *testing.T) string {
	t.Helper()
	var status string
	err := f.pool.QueryRow(t.Context(), `SELECT status FROM dialogue_recaps WHERE episode_id = $1`, f.episodes[len(f.episodes)-1]).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatalf("read recap status: %v", err)
	}
	return status
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	for !cond() {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// recapHarness is a recap Service over the fixture's database, the in-memory
// transcripts and a provider transport that records what it is sent.
type recapHarness struct {
	*recapFixture
	text     *textFake
	provider *fakeProvider
	features *featureLog
	library  *libraryFake
	client   *llm.Client
	svc      *Service
	plan     RecapPlan
}

// harness starts a Service on node "node-a" with each file in kinds[i] (see
// fakeText), one cue per ready file.
func (f *recapFixture) harness(t *testing.T, kinds ...string) *recapHarness {
	t.Helper()
	text := &textFake{files: map[int]*models.MediaFile{}, texts: map[int]fakeText{}}
	for i, file := range f.files {
		text.files[file.ID] = file
		text.texts[file.ID] = fakeText{kind: "pending"}
		if i < len(kinds) {
			text.texts[file.ID] = fakeText{kind: kinds[i], cues: []dialogue.Cue{{Start: time.Second, End: 3 * time.Second, Text: "Line of episode " + strconv.Itoa(i+1) + "."}}}
		}
	}
	h := &recapHarness{recapFixture: f, text: text, provider: newFakeProvider(t), features: &featureLog{}, library: &libraryFake{open: true}}
	client := llm.NewClient(llm.Config{BaseURL: h.provider.url, ChatModel: "fake-model"})
	client.SetUsageRecorder(h.features)
	h.client = client
	root, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.svc = NewService(Config{
		Node: "node-a", Stop: root.Done(), Store: f.store,
		Status: text, Sources: text, Transcripts: text, Chat: client,
		Consent: Consent{Enabled: func(context.Context) (bool, error) { return true, nil }, Libraries: h.library, Files: filesFake{f.files}},
		Slots:   NewSlots(root, make(chan struct{}, 4)),
		Poll:    10 * time.Millisecond, RenewEvery: 20 * time.Millisecond, SettleTimeout: time.Minute,
	})
	h.plan = f.plan(t)
	return h
}

// TestARecapThatOutlivesOneLeaseIsNotTakenOverDB: the run renews its claim
// while it waits, so a recap that is still waiting for a transcript after the
// lease it was granted would have ended is not claimed by a second worker, and
// goes on to write one recap with one call per source and one to combine.
func TestARecapThatOutlivesOneLeaseIsNotTakenOverDB(t *testing.T) {
	f := newRecapFixture(t, "", "", "")
	h := f.harness(t, "ready", "pending")
	ctx := t.Context()

	sec, err := h.svc.Request(ctx, h.plan)
	if err != nil || sec.State != SectionPreparing {
		t.Fatalf("request = %+v, %v; want a recap being prepared", sec, err)
	}

	// Shorten the lease to a second on the database's clock, then wait for the
	// clock to pass it: a worker that does not renew has lost the claim by then.
	var expiry time.Time
	if err := f.pool.QueryRow(ctx, `UPDATE dialogue_recaps SET claim_expires_at = now() + interval '1 second'
		WHERE episode_id = $1 AND status = 'writing' RETURNING claim_expires_at`, f.episodes[2]).Scan(&expiry); err != nil {
		t.Fatalf("shorten the lease: %v", err)
	}
	waitUntil(t, "the database's clock to pass the shortened lease", func() bool {
		var over bool
		if err := f.pool.QueryRow(ctx, `SELECT now() > $1`, expiry).Scan(&over); err != nil {
			t.Fatalf("read the database's clock: %v", err)
		}
		return over
	})
	if _, won, err := f.store.Claim(ctx, h.plan.RecapKey(), "node-b"); err != nil || won {
		t.Fatalf("a second worker claimed a recap whose worker was still waiting: won %v, error %v", won, err)
	}

	h.text.set(f.files[1].ID, fakeText{kind: "ready", cues: []dialogue.Cue{{Start: time.Second, End: 3 * time.Second, Text: "Line of episode 2."}}})
	waitUntil(t, "the recap to complete", func() bool { return f.status(t) == "complete" })

	if got := len(h.provider.sent()); got != 3 {
		t.Fatalf("provider received %d requests, want 3: a digest for each of two sources and one to combine", got)
	}
	got, err := h.svc.Read(ctx, h.plan)
	if err != nil || got.State != SectionReady || len(got.Bullets) != 2 {
		t.Fatalf("read = %+v, %v; want the two bullets written", got, err)
	}
	h.features.mu.Lock()
	defer h.features.mu.Unlock()
	for _, feature := range h.features.features {
		if feature != usage.FeatureDialogueRecap {
			t.Fatalf("a call was filed under %q, want %q", feature, usage.FeatureDialogueRecap)
		}
	}
	if len(h.features.features) != 3 {
		t.Fatalf("%d calls were filed, want 3", len(h.features.features))
	}
}

// TestARecapStopsBeforeSendingToAProviderTheAdminReplacedDB: a call is pinned to
// the provider read when it started. When the admin changes where text goes
// while the call waits to retry, the next attempt sends nothing to the old
// destination and the run ends as a consent stop (no failure row, no cooldown).
// A change that is no change of destination, such as a rotated key, goes on.
func TestARecapStopsBeforeSendingToAProviderTheAdminReplacedDB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(cfg llm.Config, next string) llm.Config
		// answered is set when the old provider answers the first digest, so that
		// the change meets the one waiting for its slot and not a retry.
		answered bool
		wantEnd  string
	}{
		{"another endpoint", func(c llm.Config, next string) llm.Config { c.BaseURL = next; return c }, false, ""},
		{"another endpoint while a digest waits for its slot", func(c llm.Config, next string) llm.Config { c.BaseURL = next; return c }, true, ""},
		{"another model", func(c llm.Config, _ string) llm.Config { c.ChatModel = "other-model"; return c }, false, ""},
		{"another service tier", func(c llm.Config, _ string) llm.Config { c.ServiceTier = "priority"; return c }, false, ""},
		{"another registered provider", func(c llm.Config, _ string) llm.Config { c.ProviderID = "other-provider"; return c }, false, ""},
		{"another auth mode", func(c llm.Config, _ string) llm.Config {
			c.AuthMode = llm.AuthModeChatGPT
			c.ChatGPTTokenSource = func(context.Context) (func(context.Context) (string, error), error) { return nil, errors.New("unused") }
			return c
		}, false, ""},
		{"a rotated key", func(c llm.Config, _ string) llm.Config { c.APIKey = "rotated"; return c }, false, "complete"},
		{"a rotated key while a digest waits for its slot", func(c llm.Config, _ string) llm.Config { c.APIKey = "rotated"; return c }, true, "complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecapFixture(t, "", "", "")
			h := f.harness(t, "ready", "ready")
			// One slot, so the second digest waits for it while the first is being stopped.
			h.svc.cfg.Slots = NewSlots(t.Context(), make(chan struct{}, 1))
			next := newFakeProvider(t)

			// The old provider fails its first request and, before answering,
			// the admin switches: the client then waits to retry.
			var hits, staleKeys atomic.Int32
			old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					h.client.UpdateConfig(tc.change(h.client.Config(), next.url))
					if !tc.answered {
						http.Error(w, "overloaded", http.StatusServiceUnavailable)
						return
					}
				}
				if tc.answered && r.Header.Get("Authorization") != "Bearer rotated" && hits.Load() > 1 {
					staleKeys.Add(1)
				}
				h.provider.serve(w, r)
			}))
			t.Cleanup(old.Close)
			h.client.UpdateConfig(llm.Config{BaseURL: old.URL, ChatModel: "fake-model"})

			if sec, err := h.svc.Request(t.Context(), h.plan); err != nil || sec.State != SectionPreparing {
				t.Fatalf("request = %+v, %v; want a recap being prepared", sec, err)
			}
			waitUntil(t, "the run to end", func() bool { return f.status(t) != "writing" })

			if got := f.status(t); got != tc.wantEnd {
				t.Fatalf("recap row = %q after the run, want %q (a consent stop leaves no row and no cooldown)", got, tc.wantEnd)
			}
			if tc.wantEnd == "" && hits.Load() != 1 {
				t.Fatalf("old provider received %d requests, want only the one before the switch", hits.Load())
			}
			if n := staleKeys.Load(); n != 0 {
				t.Fatalf("%d requests after the key was rotated carried another key", n)
			}
			if n := len(next.sent()); n != 0 {
				t.Fatalf("the new provider received %d requests from a run pinned to the old one", n)
			}
		})
	}
}

// TestARecapFallsBackToTheSynopsisOfAnUnusableTranscriptDB: when a planned text
// source's transcript ends failed or with no subtitles, the recap reads that
// episode's synopsis in its place; with no synopsis the recap fails and sends
// nothing. A read finds the written recap, so both sides fingerprint the same
// inputs.
func TestARecapFallsBackToTheSynopsisOfAnUnusableTranscriptDB(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     string
		synopsis string
		wantDone string
	}{
		{"a failed transcript with a synopsis", "failed", "The crew is lost at sea.", "complete"},
		{"a file with no subtitles and a synopsis", "none", "The crew is lost at sea.", "complete"},
		{"a failed transcript and no synopsis", "failed", "", "failed"},
		{"a file with no subtitles and no synopsis", "none", "", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecapFixture(t, "The crew meets.", tc.synopsis, "")
			h := f.harness(t, "ready", tc.kind)
			ctx := t.Context()

			if sec, err := h.svc.Request(ctx, h.plan); err != nil || sec.State != SectionPreparing {
				t.Fatalf("request = %+v, %v; want a recap being prepared", sec, err)
			}
			waitUntil(t, "the recap to end", func() bool { return f.status(t) == tc.wantDone })

			sent := h.provider.sent()
			if tc.wantDone == "failed" {
				if len(sent) != 0 {
					t.Fatalf("a recap with a source it cannot read sent %d requests, want none", len(sent))
				}
				got, err := h.svc.Read(ctx, h.plan)
				if err != nil || got.State != SectionFailed || got.RetryAfter <= 0 {
					t.Fatalf("read = %+v, %v; want the failure with its cooldown", got, err)
				}
				return
			}
			if len(sent) != 2 || sent[0].System != digestSystem || sent[1].System != combineSystem {
				t.Fatalf("provider received %d requests, want a digest of the readable episode and one to combine", len(sent))
			}
			if !strings.Contains(sent[1].User, "synopsis: "+tc.synopsis) {
				t.Fatalf("the combining prompt does not carry the synopsis: %s", sent[1].User)
			}
			got, err := h.svc.Read(ctx, h.plan)
			if err != nil || got.State != SectionReady || len(got.Bullets) != 2 {
				t.Fatalf("read = %+v, %v; want the recap just written", got, err)
			}
			if b := got.Bullets[1]; b.Line != nil || b.EpisodeID == nil || *b.EpisodeID != f.episodes[1] {
				t.Fatalf("second bullet = %+v, want one that rests on the synopsis of episode 2", b)
			}
		})
	}
}

// TestARecapReadsItsEpisodesSideBySideDB: the digests of a recap are called for
// at the same time. When one fails, the recap fails and the other digest, cut
// short through no fault of its own, is left with no cooldown.
func TestARecapReadsItsEpisodesSideBySideDB(t *testing.T) {
	for _, tc := range []struct {
		name       string
		firstFails bool
		wantRecap  string
		wantRows   map[string]int
	}{
		{"both answer", false, "complete", map[string]int{"complete": 2}},
		{"one fails while the other is in flight", true, "failed", map[string]int{"failed": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecapFixture(t, "", "", "")
			h := f.harness(t, "ready", "ready")
			var digests atomic.Int32
			both, stop := make(chan struct{}), make(chan struct{})
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if n := digests.Add(1); n <= 2 {
					if n == 2 {
						close(both)
					}
					select {
					case <-both:
					case <-stop:
						return
					}
					if tc.firstFails && n == 1 {
						http.Error(w, "refused", http.StatusBadRequest)
						return
					}
					if tc.firstFails {
						<-stop
						return
					}
				}
				h.provider.serve(w, r)
			}))
			t.Cleanup(provider.Close)
			t.Cleanup(func() { close(stop) })
			h.client.UpdateConfig(llm.Config{BaseURL: provider.URL, ChatModel: "fake-model"})

			if _, err := h.svc.Request(t.Context(), h.plan); err != nil {
				t.Fatalf("request: %v", err)
			}
			waitUntil(t, "the recap to end", func() bool { return f.status(t) == tc.wantRecap })

			rows, err := f.pool.Query(t.Context(), `SELECT status FROM dialogue_digests WHERE media_file_id = ANY($1)`,
				[]int{f.files[0].ID, f.files[1].ID})
			if err != nil {
				t.Fatalf("read digests: %v", err)
			}
			statuses, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatalf("read digests: %v", err)
			}
			got := map[string]int{}
			for _, status := range statuses {
				got[status]++
			}
			if !maps.Equal(got, tc.wantRows) {
				t.Fatalf("digest rows %v, want %v", got, tc.wantRows)
			}
		})
	}
}
