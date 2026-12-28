package companion

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

// askShelf is one season in memory: what an Ask reads each file's transcript,
// its state and its stored digest through.
type askShelf struct {
	mu    sync.Mutex
	files []*models.MediaFile // file i+1 is episode i+1
	cues  map[int][]dialogue.Cue
	// states is where a file's transcript stands when it is not ready:
	// "preparing", "failed", "none", "old" (stored at another payload version)
	// or "moved" (stored from another state of the file).
	states  map[int]string
	digests map[int][]DigestEvent
	// reads counts the Transcript reads by file, and delivered lists the files
	// whose payload was handed out, one entry each time.
	reads     map[int]int
	delivered []int
	statusErr error
	busy      bool
}

func newAskShelf(episodes int) *askShelf {
	s := &askShelf{
		cues: map[int][]dialogue.Cue{}, states: map[int]string{},
		digests: map[int][]DigestEvent{}, reads: map[int]int{},
	}
	for n := 1; n <= episodes; n++ {
		s.files = append(s.files, &models.MediaFile{
			ID: n, MediaFolderID: 1, EpisodeID: fmt.Sprintf("e%d", n), Duration: 3600,
			FileSize: 4096, FileHash: fmt.Sprintf("hash-%d", n),
		})
	}
	return s
}

// input is the Ask of episode playing at at. The episode rows are the whole
// season, so it is the plan that keeps the playing and later ones out.
func (s *askShelf) input(playing int, at time.Duration) AskInput {
	in := AskInput{Serves: map[int][]string{}, Languages: map[int][]string{}, At: at}
	for i, f := range s.files {
		file := catalog.DialogueFile{File: f, EpisodeID: f.EpisodeID, Season: 1, Episode: i + 1}
		in.Files = append(in.Files, file)
		in.Serves[f.ID] = []string{f.EpisodeID}
		in.Languages[f.ID] = []string{"en"}
		in.Earlier = append(in.Earlier, catalog.RecapEpisode{ContentID: f.EpisodeID, Season: 1, Number: i + 1})
		if i == playing-1 {
			in.Playing = file
		}
	}
	return in
}

func (s *askShelf) plan(t *testing.T, playing int, at time.Duration) AskPlan {
	t.Helper()
	plan, err := BuildAskPlan(s.input(playing, at))
	if err != nil {
		t.Fatalf("BuildAskPlan: %v", err)
	}
	return plan
}

func (s *askShelf) source(id int) dialogue.Source {
	return dialogue.Source{Chosen: &dialogue.SourceRef{Kind: dialogue.KindEmbedded, StreamIndex: id}}
}

func (s *askShelf) Status(_ context.Context, ids []int, _ string) (map[int]dialogue.Row, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := map[int]dialogue.Row{}
	for _, id := range ids {
		if len(s.cues[id]) == 0 {
			continue
		}
		row := dialogue.Row{
			State: dialogue.StateComplete, Version: dialogue.PayloadVersion,
			Identity: dialogue.IdentityOf(s.files[id-1]), Source: s.source(id),
		}
		switch s.states[id] {
		case "preparing", "none":
			row.State = dialogue.StateBuilding
		case "failed":
			row.State = dialogue.StateFailed
		case "old":
			row.Version++
		case "moved":
			row.Identity.FileSize++
		}
		rows[id] = row
	}
	return rows, time.Now(), s.statusErr
}

func (s *askShelf) Transcript(_ context.Context, file *models.MediaFile, _ string) (dialogue.FileTranscript, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads[file.ID]++
	if s.busy {
		return dialogue.FileTranscript{}, dialogue.ErrBusy
	}
	switch s.states[file.ID] {
	case "preparing":
		return dialogue.FileTranscript{Status: dialogue.FilePreparing}, nil
	case "failed":
		return dialogue.FileTranscript{Status: dialogue.FileFailed}, nil
	case "none":
		return dialogue.FileTranscript{Status: dialogue.FileNoSubtitles}, nil
	}
	return dialogue.FileTranscript{Status: dialogue.FileReady, Transcript: dialogue.Transcript{Cues: s.cues[file.ID]}}, nil
}

func (s *askShelf) Payloads(_ context.Context, ids []int, _ string,
	each func(int, dialogue.Identity, dialogue.Source, []byte) error,
) error {
	for _, id := range ids {
		s.mu.Lock()
		state, cues := s.states[id], s.cues[id]
		ident := dialogue.IdentityOf(s.files[id-1])
		if state == "moved" {
			ident.FileSize++
		}
		held := len(cues) > 0 && (state == "" || state == "moved")
		if held {
			s.delivered = append(s.delivered, id)
		}
		s.mu.Unlock()
		if !held {
			continue
		}
		payload, err := dialogue.Encode(dialogue.Transcript{Cues: cues})
		if err != nil {
			return err
		}
		if err := each(id, ident, s.source(id), payload); err != nil {
			return err
		}
	}
	return nil
}

func (s *askShelf) CurrentByLanguage(_ context.Context, files []*models.MediaFile, _ map[int]string,
	_ map[int]dialogue.Source, _ time.Duration,
) (map[int]dialogue.Source, map[int]bool, error) {
	out := map[int]dialogue.Source{}
	for _, f := range files {
		out[f.ID] = s.source(f.ID)
	}
	return out, nil, nil
}

func (s *askShelf) ReadDigests(_ context.Context, keys []DigestKey) (map[int][]DigestEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[int][]DigestEvent{}
	for _, k := range keys {
		if events, ok := s.digests[k.MediaFileID]; ok {
			out[k.MediaFileID] = events
		}
	}
	return out, nil
}

func (s *askShelf) digest(id int, text string) { s.digests[id] = []DigestEvent{{Text: text}} }

// askProvider records each request an Ask sends and answers it as reply says,
// which is told how many requests came before it.
type askProvider struct {
	mu       sync.Mutex
	requests []providerRequest
	reply    func(before int, req providerRequest) (status int, content string)
}

func (p *askProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	req := providerRequest{System: body.Messages[0].Content, User: body.Messages[1].Content}
	p.mu.Lock()
	before := len(p.requests)
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	status, content := p.reply(before, req)
	if status != http.StatusOK {
		http.Error(w, content, status)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": content}}}})
}

func (p *askProvider) sent() []providerRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

var offeredRef = regexp.MustCompile(`\[([A-Z0-9]+#\d+)\]`)

// claimsOf is a reply with one claim that cites refs.
func claimsOf(text string, refs ...string) string {
	raw, _ := json.Marshal(map[string]any{"claims": []any{map[string]any{"text": text, "refs": refs}}})
	return string(raw)
}

func lookupOf(episodes, terms []string) string {
	raw, _ := json.Marshal(map[string]any{"lookup": map[string]any{"episodes": episodes, "terms": terms}})
	return string(raw)
}

// citeLast answers with one claim that cites the last line offered.
func citeLast(_ int, req providerRequest) (int, string) {
	refs := offeredRef.FindAllStringSubmatch(req.User, -1)
	if len(refs) == 0 {
		return http.StatusOK, `{"claims":[]}`
	}
	return http.StatusOK, claimsOf("It happened.", refs[len(refs)-1][1])
}

// askHarness is an Ask service over a shelf, with a real AI client whose
// requests reach an in-memory provider.
type askHarness struct {
	shelf    *askShelf
	provider *askProvider
	library  *libraryFake
	off      atomic.Bool // the server's setting is off
	client   *llm.Client
	svc      *Service
}

// newAskHarness makes the in-memory provider the process's default transport,
// which the AI client sends through, so no test that uses it may run in
// parallel. It works inside a synctest bubble.
func newAskHarness(t *testing.T, shelf *askShelf, reply func(int, providerRequest) (int, string)) *askHarness {
	t.Helper()
	h := &askHarness{shelf: shelf, provider: &askProvider{reply: reply}, library: &libraryFake{open: true}}
	server := httptest.NewTestServer(t, h.provider)
	transport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = transport })
	h.client = llm.NewClient(llm.Config{BaseURL: "http://provider.test/v1", ChatModel: "fake-model"})
	h.svc = NewService(Config{
		Status: shelf, Transcripts: shelf, Payloads: shelf, Freshness: shelf, Chat: h.client,
		Consent: Consent{Enabled: func(context.Context) (bool, error) { return !h.off.Load(), nil }, Libraries: h.library, Files: filesFake{shelf.files}},
		Slots:   NewSlots(t.Context(), make(chan struct{}, 4)),
	})
	h.svc.digestReads = shelf
	return h
}

// ask reads the playing file and asks, as the handler does.
func (h *askHarness) ask(ctx context.Context, plan AskPlan, question string) (AskResult, error) {
	playing, err := h.svc.AskPlaying(ctx, catalog.DialogueFile{File: plan.playing.file}, []string{"en"})
	if err != nil {
		return AskResult{}, err
	}
	return h.svc.Ask(ctx, plan, playing, question)
}

// primeCodecs builds the transcript codecs before a synctest bubble starts: a
// channel made inside one cannot be used after it.
func primeCodecs(t *testing.T) {
	t.Helper()
	payload, err := dialogue.Encode(dialogue.Transcript{Cues: []dialogue.Cue{{End: time.Second, Text: "prime"}}})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if _, _, err := dialogue.DecodeSized(payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
}

// askLinesOf is n lines 5 s apart, each about size characters long and named
// after its file and place.
func askLinesOf(file, n, size int) []dialogue.Cue {
	cues := make([]dialogue.Cue, n)
	for i := range cues {
		start := time.Duration(i*5) * time.Second
		text := fmt.Sprintf("ln%dx%d %s", file, i, strings.Repeat("w", size))
		cues[i] = askCue(start, start+4*time.Second, text)
	}
	return cues
}

const askAt = 30 * time.Minute

// longSeason is a season of earlier episodes of 50,000 characters each and a
// short playing one, so its lines never fit one call. It returns the plan of
// the playing episode.
func longSeason(t *testing.T, earlier int) (*askShelf, AskPlan) {
	t.Helper()
	s := newAskShelf(earlier + 1)
	for id := 1; id <= earlier; id++ {
		s.cues[id] = askLinesOf(id, 200, 250)
	}
	playing := earlier + 1
	for i := range 20 {
		start := time.Duration(i*5) * time.Second
		s.cues[playing] = append(s.cues[playing], askCue(start, start+4*time.Second, fmt.Sprintf("calm line %d", i)))
	}
	plan := s.plan(t, playing, askAt)
	return s, plan
}

// boundaryCase is a random season watched in one of its middle episodes, with
// what an Ask of it may and may not send. In some, the file of the episode
// before holds the playing one too, so nothing of it may be sent.
type boundaryCase struct {
	shelf   *askShelf
	input   AskInput
	planned bool
	// heard are the lines that may be sent, summaries the digests of earlier
	// episodes, and barred what must reach no request, by why.
	heard, summaries []string
	barred           map[string]string
	terms            []string
}

func newBoundaryCase(r *rand.Rand, planned bool) *boundaryCase {
	const (
		lateLine  = "an outbound request holds a line that ends after the playhead"
		cutLine   = "an outbound request holds a line of a recap or preview span"
		laterLine = "an outbound request holds a line of a later episode"
		barredSum = "an outbound request holds the digest of the playing or a later episode"
		synopsis  = "an outbound request holds a synopsis or the title"
	)
	playing := 4 + r.IntN(2)
	double := 0
	if r.IntN(3) == 0 {
		double = playing - 1
	}
	s := newAskShelf(playing + 2)
	c := &boundaryCase{shelf: s, planned: planned, barred: map[string]string{}}

	// The playhead is where one of the playing file's lines ends.
	var at time.Duration
	for id := 1; id <= playing+2; id++ {
		var (
			start time.Duration
			cuts  []Span
		)
		for range r.IntN(3) {
			from := 20 + r.IntN(300)
			kind := []string{models.MarkerSegmentRecap, models.MarkerSegmentPreview}[r.IntN(2)]
			s.files[id-1].MarkerSegments = append(s.files[id-1].MarkerSegments,
				models.MarkerSegment{Kind: kind, StartSeconds: float64(from), EndSeconds: float64(from + 40)})
			cuts = append(cuts, Span{Start: time.Duration(from) * time.Second, End: time.Duration(from+40) * time.Second})
		}
		count, size := 30+r.IntN(30), 0
		if planned && id < playing {
			count, size = 170+r.IntN(40), 300
		}
		for i := range count {
			start += time.Duration(1+r.IntN(8)) * time.Second
			end := start + time.Duration(1+r.IntN(12))*time.Second
			token := fmt.Sprintf("zz%dq%dzz", id, i)
			s.cues[id] = append(s.cues[id], askCue(start, end, token+strings.Repeat(" w", size/2)))
		}
		if id == playing {
			at = s.cues[id][count/2].End
		}
		for i, cue := range s.cues[id] {
			token := fmt.Sprintf("zz%dq%dzz", id, i)
			marked := slices.ContainsFunc(cuts, func(cut Span) bool { return cue.Start < cut.End && cue.End > cut.Start })
			switch {
			case id > playing || id == double:
				c.barred[token] = laterLine
			case marked:
				c.barred[token] = cutLine
			case id == playing && cue.End > at:
				c.barred[token] = lateLine
			default:
				c.heard = append(c.heard, token)
				continue
			}
			c.terms = append(c.terms, token)
		}
		sum := fmt.Sprintf("dg%ddg", id)
		s.digest(id, sum)
		if id < playing && id != double {
			c.summaries = append(c.summaries, sum)
		} else {
			c.barred[sum] = barredSum
		}
	}

	c.input = s.input(playing, at)
	if double > 0 {
		id := s.files[double-1].ID
		c.input.Serves[id] = append(c.input.Serves[id], s.files[playing-1].EpisodeID)
	}
	for i := range c.input.Earlier {
		token := fmt.Sprintf("syn%dsyn", i+1)
		c.input.Earlier[i].Synopsis = token
		c.barred[token] = synopsis
	}
	c.barred["titletoken"] = synopsis
	for i := range c.input.Files {
		c.input.Files[i].File.BaseTitle = "titletoken"
	}
	r.Shuffle(len(c.terms), func(i, j int) { c.terms[i], c.terms[j] = c.terms[j], c.terms[i] })
	return c
}

// TestAskSpoilerBoundary: whatever the lines, markers, digests and synopses of
// a season, no request of an Ask holds anything past the playhead, a marked
// line, a later episode, a summary of the playing or a later one, or a
// synopsis or title; and what may be read is offered.
func TestAskSpoilerBoundary(t *testing.T) {
	failed := map[string]bool{}
	fail := func(t *testing.T, seed int, message, detail string) {
		t.Helper()
		if !failed[message] {
			failed[message] = true
			t.Error(message)
			t.Logf("seed %d: %s", seed, detail)
		}
	}
	for seed := range 30 {
		r := rand.New(rand.NewPCG(uint64(seed), 11)) // a repeatable layout
		c := newBoundaryCase(r, seed%2 == 1)
		plan, err := BuildAskPlan(c.input)
		if err != nil {
			t.Fatalf("BuildAskPlan: %v", err)
		}
		// Call 1 asks for barred things by name; Call 2 answers nothing.
		h := newAskHarness(t, c.shelf, func(before int, req providerRequest) (int, string) {
			if req.System == askRouteSystem {
				labels := []string{episodeLabel(catalog.RecapEpisode{Season: 1, Number: plan.playing.episode + 1}), plan.playing.label, "S01E01"}
				return http.StatusOK, lookupOf(labels, c.terms[:min(len(c.terms), askMaxTerms)])
			}
			return http.StatusOK, `{"claims":[]}`
		})
		if _, err := h.ask(t.Context(), plan, "What happened to the ledger?"); err != nil {
			t.Fatalf("seed %d: Ask: %v", seed, err)
		}
		sent := h.provider.sent()
		if want := 1 + seed%2; len(sent) != want {
			t.Fatalf("seed %d: %d requests, want %d", seed, len(sent), want)
		}
		for _, req := range sent {
			body := req.System + req.User
			for token, why := range c.barred {
				if strings.Contains(body, token) {
					fail(t, seed, why, token)
				}
			}
		}
		if c.planned {
			for _, sum := range c.summaries {
				if !strings.Contains(sent[0].User, sum) {
					fail(t, seed, "Call 1 leaves out the digest of an earlier episode", sum)
				}
			}
			continue
		}
		for _, token := range c.heard {
			if !strings.Contains(sent[0].User, token) {
				fail(t, seed, "the direct call leaves out a line that may be read", token)
			}
		}
	}
}

// TestAskConsentAcrossRetries: the live state is asked before every attempt. A
// change while the client waits to retry stops the next attempt.
func TestAskConsentAcrossRetries(t *testing.T) {
	primeCodecs(t)
	for _, tc := range []struct {
		name    string
		change  func(h *askHarness)
		want    error
		message string
	}{
		{
			"the server's setting is turned off",
			func(h *askHarness) { h.off.Store(true) },
			ErrLibraryOff, "turning the server's setting off did not stop the retry",
		},
		{
			"the library is turned off",
			func(h *askHarness) {
				h.library.mu.Lock()
				defer h.library.mu.Unlock()
				h.library.open = false
			},
			ErrLibraryOff, "turning the library off did not stop the retry",
		},
		{
			"the text provider is switched",
			func(h *askHarness) {
				cfg := h.client.Config()
				cfg.BaseURL = "http://other.test/v1"
				h.client.UpdateConfig(cfg)
			},
			ErrProviderChanged, "switching the provider did not stop the retry",
		},
		{
			"a source file goes missing",
			func(h *askHarness) {
				// The send gate reads the library under this lock before
				// the files, which orders this write for the race detector.
				h.library.mu.Lock()
				defer h.library.mu.Unlock()
				missing := time.Now()
				h.shelf.files[0].MissingSince = &missing
			},
			ErrSourceGone, "a missing source file did not stop the retry",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				shelf := newAskShelf(3)
				for id := 1; id <= 3; id++ {
					shelf.cues[id] = askLinesOf(id, 3, 1)
				}
				h := newAskHarness(t, shelf, func(before int, req providerRequest) (int, string) {
					if before == 0 {
						return http.StatusInternalServerError, "overloaded"
					}
					return citeLast(before, req)
				})
				plan := shelf.plan(t, 3, askAt)
				done := make(chan error, 1)
				go func() {
					_, err := h.ask(t.Context(), plan, "What happened?")
					done <- err
				}()
				synctest.Wait() // the client sleeps before its retry
				if n := len(h.provider.sent()); n != 1 {
					t.Fatalf("%d requests before the change, want 1", n)
				}
				tc.change(h)
				err := <-done
				if n := len(h.provider.sent()); n != 1 || !errors.Is(err, tc.want) {
					t.Error(tc.message)
					t.Logf("%d requests, error %v", n, err)
				}
			})
		})
	}
}

// TestAskRoutes: lines that fit go to one call. Over the cap, Call 1 answers,
// names what to read, or is replaced by a search, and the direct decode stops
// at the cap.
func TestAskRoutes(t *testing.T) {
	// found plants a word at line at of episode 3 and another 15 s later.
	found := func(s *askShelf, at int) {
		s.cues[3][at].Text = "found the boathouse " + strings.Repeat("w", 250)
		s.cues[3][at+3].Text = "beside a lantern " + strings.Repeat("w", 250)
	}
	wantCall2 := func(t *testing.T, sent []providerRequest) {
		t.Helper()
		if len(sent) != 2 {
			t.Fatalf("%d requests, want Call 1 and Call 2", len(sent))
		}
		if !strings.Contains(sent[1].User, "the boathouse") || !strings.Contains(sent[1].User, "a lantern") {
			t.Error("Call 2 leaves out the window that matches")
		}
		if !strings.Contains(sent[1].User, "calm line 19") {
			t.Error("Call 2 leaves out the recent tail")
		}
	}

	t.Run("lines that fit make one call", func(t *testing.T) {
		s := newAskShelf(2)
		s.cues[1], s.cues[2] = askLinesOf(1, 5, 1), askLinesOf(2, 5, 1)
		h := newAskHarness(t, s, citeLast)
		got, err := h.ask(t.Context(), s.plan(t, 2, askAt), "What happened?")
		if err != nil {
			t.Fatalf("Ask: %v", err)
		}
		sent := h.provider.sent()
		if len(sent) != 1 || sent[0].System != askAnswerSystem || got.Text != "It happened [1]." || len(got.Sources) != 1 {
			t.Error("lines that fit did not make one answer call")
			t.Logf("%d requests, answer %+v", len(sent), got)
		}
	})
	t.Run("a look-up reads what it names", func(t *testing.T) {
		// The episode Call 1 names holds more than a call takes, and the
		// match is near its end.
		s, plan := longSeason(t, 3)
		s.cues[3] = askLinesOf(3, 350, 250)
		found(s, 340)
		h := newAskHarness(t, s, func(before int, req providerRequest) (int, string) {
			if before == 0 {
				return http.StatusOK, lookupOf([]string{"S01E03"}, []string{"boathouse"})
			}
			return citeLast(before, req)
		})
		if _, err := h.ask(t.Context(), plan, "Where was it?"); err != nil {
			t.Fatalf("Ask: %v", err)
		}
		wantCall2(t, h.provider.sent())
	})
	t.Run("claims from the recent lines answer at once", func(t *testing.T) {
		s, plan := longSeason(t, 3)
		h := newAskHarness(t, s, citeLast)
		got, err := h.ask(t.Context(), plan, "What happened?")
		if err != nil {
			t.Fatalf("Ask: %v", err)
		}
		if n := len(h.provider.sent()); n != 1 || len(got.Sources) != 1 || got.Sources[0].Text != "calm line 19" {
			t.Error("claims of Call 1 did not answer with a line of the tail")
			t.Logf("%d requests, answer %+v", n, got)
		}
	})
	t.Run("a reply that does not parse is replaced by a search", func(t *testing.T) {
		s, plan := longSeason(t, 3)
		found(s, 100)
		h := newAskHarness(t, s, func(before int, req providerRequest) (int, string) {
			if before == 0 {
				return http.StatusOK, "I think it was in the shed."
			}
			return citeLast(before, req)
		})
		if _, err := h.ask(t.Context(), plan, "Where is the boathouse?"); err != nil {
			t.Fatalf("Ask: %v", err)
		}
		wantCall2(t, h.provider.sent())
	})
	t.Run("decoding stops at the cap", func(t *testing.T) {
		s, plan := longSeason(t, 4)
		h := newAskHarness(t, s, citeLast)
		if _, err := h.ask(t.Context(), plan, "What happened?"); err != nil {
			t.Fatalf("Ask: %v", err)
		}
		// Two episodes of 50,000 characters pass the 80,000 of one call.
		if !slices.Equal(s.delivered, []int{1, 2}) {
			t.Error("decoding did not stop once the lines passed the cap")
			t.Logf("decoded files %v", s.delivered)
		}
	})
}

// TestAskCoverage: an earlier episode counts as read when a line or a digest of
// it was offered to a call, and only then. A row at another version or from
// another state of its file offers neither.
func TestAskCoverage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		digests []int
		states  map[int]string
		want    int
		message string
	}{
		{"digests of every episode", []int{1, 2, 3, 4, 5}, nil, 5, "stored digests of every episode leave the answer partial"},
		{"digests of three episodes", []int{3, 4, 5}, nil, 3, "episodes without an offered line or digest count as read"},
		{"episodes decoded and never offered", nil, nil, 0, "episodes without an offered line or digest count as read"},
		{
			"rows that are not current", []int{1, 2, 3, 4, 5},
			map[int]string{4: "old", 5: "moved"}, 3,
			"a row at another version or from another state of its file is used",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, plan := longSeason(t, 5)
			for _, id := range tc.digests {
				s.digest(id, fmt.Sprintf("dg%ddg", id))
			}
			for id, state := range tc.states {
				s.states[id] = state
			}
			h := newAskHarness(t, s, citeLast)
			got, err := h.ask(t.Context(), plan, "What happened?")
			if err != nil {
				t.Fatalf("Ask: %v", err)
			}
			sent := h.provider.sent()
			if len(sent) != 1 {
				t.Fatalf("%d requests, want Call 1 alone", len(sent))
			}
			offered := false
			for id := range tc.states {
				offered = offered || strings.Contains(sent[0].User, fmt.Sprintf("dg%ddg", id))
			}
			if got.EpisodesTotal != 5 || got.EpisodesRead != tc.want || offered {
				t.Error(tc.message)
				t.Logf("read %d of %d, want %d of 5", got.EpisodesRead, got.EpisodesTotal, tc.want)
			}
		})
	}
}

// TestAskPlayingStates: a playing file being prepared is read once and costs no
// call. One with no subtitles or a failed build answers from the earlier
// episodes, and an Ask with no line at all answers nothing without a call.
func TestAskPlayingStates(t *testing.T) {
	season := func(t *testing.T, state string) (*askShelf, AskPlan) {
		s := newAskShelf(3)
		s.cues[1], s.cues[2] = askLinesOf(1, 3, 1), askLinesOf(2, 3, 1)
		s.states[3] = state
		plan := s.plan(t, 3, askAt)
		return s, plan
	}
	t.Run("preparing", func(t *testing.T) {
		s, plan := season(t, "preparing")
		h := newAskHarness(t, s, citeLast)
		got, err := h.svc.AskPlaying(t.Context(), catalog.DialogueFile{File: plan.playing.file}, []string{"en"})
		if err != nil || got.Status != dialogue.FilePreparing || got.Language != "en" {
			t.Fatalf("AskPlaying = %+v, %v; want preparing", got, err)
		}
		if s.reads[3] != 1 || len(h.provider.sent()) != 0 {
			t.Errorf("a preparing file was read %d times with %d requests", s.reads[3], len(h.provider.sent()))
		}
	})
	for _, tc := range []struct {
		state   string
		want    dialogue.FileStatus
		message string
	}{
		{"none", dialogue.FileNoSubtitles, "a playing file with no subtitles does not read as such"},
		{"failed", dialogue.FileFailed, "a failed playing file does not read as failed"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			s, plan := season(t, tc.state)
			h := newAskHarness(t, s, citeLast)
			playing, err := h.svc.AskPlaying(t.Context(), catalog.DialogueFile{File: plan.playing.file}, []string{"en"})
			if err != nil {
				t.Fatalf("AskPlaying: %v", err)
			}
			if playing.Status != tc.want {
				t.Fatal(tc.message)
			}
			got, err := h.svc.Ask(t.Context(), plan, playing, "What happened?")
			if err != nil {
				t.Fatalf("Ask: %v", err)
			}
			if got.Text == "" || got.EpisodesRead != 2 || got.EpisodesTotal != 2 || s.reads[3] != 1 {
				t.Errorf("answer %+v after %d reads of the playing file, want one from two earlier episodes", got, s.reads[3])
			}
		})
	}
	t.Run("no line anywhere", func(t *testing.T) {
		s := newAskShelf(2)
		s.states[2] = "none"
		h := newAskHarness(t, s, citeLast)
		got, err := h.ask(t.Context(), s.plan(t, 2, askAt), "What happened?")
		if err != nil || got.Text != "" || got.Sources == nil || len(got.Sources) != 0 || len(h.provider.sent()) != 0 {
			t.Errorf("Ask = %+v, %v with %d requests; want no answer and no call", got, err, len(h.provider.sent()))
		}
	})
	t.Run("a full build queue", func(t *testing.T) {
		s, plan := season(t, "")
		s.busy = true
		h := newAskHarness(t, s, citeLast)
		if _, err := h.svc.AskPlaying(t.Context(), catalog.DialogueFile{File: plan.playing.file}, []string{"en"}); !errors.Is(err, dialogue.ErrBusy) {
			t.Errorf("AskPlaying = %v, want dialogue.ErrBusy", err)
		}
	})
}

// TestAskQueue: Ask has its own places, apart from the recaps'.
func TestAskQueue(t *testing.T) {
	h := newAskHarness(t, newAskShelf(1), citeLast)
	for range maxWaiting {
		h.svc.waiting <- struct{}{}
	}
	var releases []func()
	for range maxWaitingAsk {
		release, err := h.svc.AdmitAsk()
		if err != nil {
			t.Fatal("recaps that wait take the places of Asks")
		}
		releases = append(releases, release)
	}
	if _, err := h.svc.AdmitAsk(); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("Ask %d was admitted: %v", maxWaitingAsk+1, err)
	}
	releases[0]()
	if _, err := h.svc.AdmitAsk(); err != nil {
		t.Fatalf("a released place was not given out again: %v", err)
	}
}

// TestAskErrors: a failure of a store, the settings, the provider or its reply
// is ErrAskUnavailable and keeps its cause.
func TestAskErrors(t *testing.T) {
	primeCodecs(t)
	errBroken := errors.New("broken")
	short := func(t *testing.T) (*askShelf, AskPlan) {
		s := newAskShelf(2)
		s.cues[1], s.cues[2] = askLinesOf(1, 3, 1), askLinesOf(2, 3, 1)
		plan := s.plan(t, 2, askAt)
		return s, plan
	}
	unreadable := func(h *askHarness, cause error) {
		h.client.UpdateConfig(llm.Config{TextConfigSource: func(context.Context) (llm.Config, error) {
			return llm.Config{}, cause
		}})
	}
	check := func(t *testing.T, err, cause error) {
		t.Helper()
		if !errors.Is(err, ErrAskUnavailable) || (cause != nil && !errors.Is(err, cause)) {
			t.Errorf("Ask = %v, want ErrAskUnavailable with its cause", err)
		}
	}

	t.Run("a store read", func(t *testing.T) {
		s, plan := short(t)
		s.statusErr = errBroken
		_, err := newAskHarness(t, s, citeLast).ask(t.Context(), plan, "What happened?")
		check(t, err, errBroken)
	})
	for _, cause := range []error{errBroken, chatgpt.ErrSignInRequired} {
		t.Run("the settings: "+cause.Error(), func(t *testing.T) {
			s, plan := short(t)
			h := newAskHarness(t, s, citeLast)
			unreadable(h, cause)
			_, err := h.ask(t.Context(), plan, "What happened?")
			check(t, err, cause)
		})
	}
	t.Run("the provider after its retries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, plan := short(t)
			h := newAskHarness(t, s, func(int, providerRequest) (int, string) {
				return http.StatusInternalServerError, "overloaded"
			})
			_, err := h.ask(t.Context(), plan, "What happened?")
			check(t, err, nil)
			if n := len(h.provider.sent()); n < 2 {
				t.Errorf("%d attempts, want the client's retries", n)
			}
		})
	})
	t.Run("a reply to Call 2 that does not parse", func(t *testing.T) {
		s, plan := longSeason(t, 3)
		h := newAskHarness(t, s, func(before int, _ providerRequest) (int, string) {
			if before == 0 {
				return http.StatusOK, lookupOf([]string{"S01E01"}, nil)
			}
			return http.StatusOK, "no idea"
		})
		_, err := h.ask(t.Context(), plan, "What happened?")
		check(t, err, ErrBadReply)
	})
}

// TestAskLogs: no log line holds the question or the answer, a provider's error
// that echoes them included.
func TestAskLogs(t *testing.T) {
	const question, answer = "Who took zzquestionzz?", "Mara took zzanswerzz."
	for _, tc := range []struct {
		name  string
		reply func(int, providerRequest) (int, string)
	}{
		{"an answer", func(_ int, req providerRequest) (int, string) {
			return http.StatusOK, claimsOf(answer, offeredRef.FindStringSubmatch(req.User)[1])
		}},
		{"a refusal that echoes the request", func(_ int, req providerRequest) (int, string) {
			return http.StatusBadRequest, "cannot take " + question + " " + answer + " " + req.User
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
			t.Cleanup(func() {
				slog.SetDefault(previous)
				log.SetOutput(writer)
				log.SetFlags(flags)
			})
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
			s := newAskShelf(1)
			s.cues[1] = askLinesOf(1, 3, 1)
			h := newAskHarness(t, s, tc.reply)
			_, _ = h.ask(t.Context(), s.plan(t, 1, askAt), question)

			if !strings.Contains(logged.String(), "route=direct") {
				t.Fatal("the Ask wrote no log line")
			}
			for _, secret := range []string{"zzquestionzz", "zzanswerzz"} {
				if strings.Contains(logged.String(), secret) {
					t.Error("a log line holds the question's or the answer's text")
					t.Log(logged.String())
					break
				}
			}
		})
	}
}
