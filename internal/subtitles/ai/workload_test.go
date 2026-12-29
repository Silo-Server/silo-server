package ai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

const testDrawing = `<font face="Sign" size="68">{\an8}<font color="#ffffff">m 0 -6 l -4.5 -1.5 l -4.5 3 l 0 7.5</font></font>`

// echoProvider answers every chat request with "fr:<text>" and records the
// texts it was asked to translate, per request.
type echoProvider struct{ requests [][]string }

func (p *echoProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Messages []llm.Message `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	user := body.Messages[len(body.Messages)-1].Content
	var texts map[string]string
	_ = json.Unmarshal([]byte(user[strings.LastIndex(user, "\n{")+1:]), &texts)
	var sent []string
	for i := range len(texts) {
		sent = append(sent, texts[fmt.Sprint(i+1)])
	}
	p.requests = append(p.requests, sent)
	for key, text := range texts {
		texts[key] = "fr:" + text
	}
	content, _ := json.Marshal(texts)
	reply, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"message": map[string]string{"role": "assistant", "content": string(content)},
	}}})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(reply)
}

// runSidecarTranslation translates cues from an SRT sidecar through the real
// translator against an echoProvider, streaming to a live session.
func runSidecarTranslation(t *testing.T, cues []SubtitleCue, startPosition float64) (*echoProvider, *recordingRepo, *recordingSubtitleStore, *recordingNotifier) {
	t.Helper()
	provider := &echoProvider{}
	srv := httptest.NewServer(provider)
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "episode.srt")
	if err := os.WriteFile(path, SerializeSRT(cues), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &models.MediaFile{ID: 10, ExternalSubtitles: []models.ExternalSubtitle{{Path: path, Language: "eng", Format: "srt"}}}
	repo, store, notifier := &recordingRepo{}, &recordingSubtitleStore{}, &recordingNotifier{}
	translator := NewLLMTranslator(llm.NewClient(llm.Config{BaseURL: srv.URL, ChatModel: "test-model"}), 2, 0)
	svc := newRunTranscribeServiceWithFile(repo, translator, nil, store, notifier, Config{}, file)
	job := &Job{ID: 1, MediaFileID: 10, Kind: JobKindTranslate, TargetLanguage: "fr", SessionID: "s", StartPosition: startPosition}
	job.IdempotencyKey = idempotencyKey(10, JobKindTranslate, "0", "fr", "")
	svc.run(t.Context(), job)
	return provider, repo, store, notifier
}

func TestTypesetTrackSendsNearbyRepeatsOnceAndNoDrawings(t *testing.T) {
	var cues []SubtitleCue
	want := map[time.Duration]string{}
	add := func(start float64, text string) {
		cue := testCue(start, text)
		cues = append(cues, cue)
		if text != testDrawing {
			want[cue.Start] = "fr:" + text
		}
	}
	add(1, "Right.")
	for i := range 450 { // a sign drawn frame by frame
		add(10+float64(i)*0.125, "Bakery")
		add(10+float64(i)*0.125, testDrawing)
	}
	add(100, "Hello")
	add(400, "Right.") // a later scene, translated in its own context
	add(88, "Goodbye") // on both sides of the playhead
	add(91, "Goodbye")
	add(500, "Goodbye")
	sortCuesByStart(cues)

	provider, repo, store, notifier := runSidecarTranslation(t, cues, 90.5)

	wantRequests := [][]string{{"Goodbye", "Hello"}, {"Right.", "Goodbye"}, {"Right.", "Bakery"}}
	if !slices.EqualFunc(provider.requests, wantRequests, slices.Equal) {
		t.Fatalf("requests = %q, want %q", provider.requests, wantRequests)
	}
	if len(store.stored) != 1 {
		t.Fatalf("stored tracks = %d, failures = %+v", len(store.stored), repo.failures)
	}
	stored, err := ParseCues(store.stored[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != len(want) {
		t.Fatalf("stored cues = %d, want %d", len(stored), len(want))
	}
	for i, cue := range stored {
		if got := cueText(cue); got != want[cue.Start] || cue.End != cue.Start+2*time.Second {
			t.Fatalf("stored cue at %v-%v = %q, want %q", cue.Start, cue.End, got, want[cue.Start])
		}
		if i > 0 && cue.Start < stored[i-1].Start {
			t.Fatalf("stored cue %d is out of order", i)
		}
	}

	streamed, done := map[float64]bool{}, 0
	for _, event := range notifier.events {
		if event.kind != "cues" {
			continue
		}
		if len(event.cues) > maxCuesPerUpdate {
			t.Fatalf("one update carries %d cues, limit %d", len(event.cues), maxCuesPerUpdate)
		}
		if first := event.cues[0]; len(streamed) == 0 && first.Start != 91 {
			t.Fatalf("first streamed cue = %+v, want the one at the playhead", first)
		}
		for _, cue := range event.cues {
			if text := want[time.Duration(cue.Start*float64(time.Second))]; cue.Text != text || streamed[cue.Start] {
				t.Fatalf("streamed cue %+v is wrong or repeated, want text %q", cue, text)
			}
			streamed[cue.Start] = true
		}
		if event.done != len(streamed) || event.total != len(want) {
			t.Fatalf("progress = %d/%d after %d cues, want total %d", event.done, event.total, len(streamed), len(want))
		}
		done = event.done
	}
	if done != len(want) {
		t.Fatalf("streamed %d cues, want %d", done, len(want))
	}
}

func TestTranslationStopsBeforeTheProviderWhenATrackCannotBeTranslated(t *testing.T) {
	tooMany := make([]SubtitleCue, maxTranslateTexts+1)
	for i := range tooMany {
		tooMany[i] = testCue(float64(i), fmt.Sprintf("Line %d", i))
	}
	tests := []struct {
		name string
		cues []SubtitleCue
		want string
	}{
		{"only drawings", []SubtitleCue{testCue(1, testDrawing), testCue(2, testDrawing)}, failureSourceEmpty},
		{"too many texts", tooMany, failureTooMuchText},
		{"too many characters", []SubtitleCue{testCue(1, strings.Repeat("é", maxTranslateChars+1))}, failureTooMuchText},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			provider, repo, store, notifier := runSidecarTranslation(t, tc.cues, 0)
			if len(provider.requests) != 0 || len(store.stored) != 0 {
				t.Fatalf("requests = %d, stored = %d, want none", len(provider.requests), len(store.stored))
			}
			if len(repo.failures) != 1 || repo.failures[0].message != tc.want {
				t.Fatalf("failures = %+v, want %q", repo.failures, tc.want)
			}
			if last := notifier.events[len(notifier.events)-1]; last.kind != "failed" || last.message != tc.want {
				t.Fatalf("last event = %+v, want the failure", last)
			}
		})
	}
}

// A live transcribe_translate job translates one audio chunk at a time; the
// limit covers the job, and the transcript is kept.
func TestLiveTranscribeTranslateStopsAtTheJobLimit(t *testing.T) {
	half := strings.Repeat("a", maxTranslateChars/2)
	translator := &recordingTranslator{}
	repo, store, notifier := &recordingRepo{}, &recordingSubtitleStore{}, &recordingNotifier{}
	transcriber := &chunkedTranscriber{detected: "en", chunks: [][]SubtitleCue{
		{testCue(0, half)}, {testCue(30, half)}, {testCue(60, "one more")}, {testCue(90, "and another")},
	}}
	svc := newRunTranscribeService(repo, translator, transcriber, store, notifier, Config{})
	svc.run(t.Context(), &Job{ID: 1, MediaFileID: 10, Kind: JobKindTranscribeTranslate, TargetLanguage: "fr", SessionID: "s"})

	if len(translator.calls) != 2 {
		t.Fatalf("translated chunks = %d, want the 2 within the limit", len(translator.calls))
	}
	if len(store.stored) != 1 || store.stored[0].Provider != subtitles.ProviderTranscribed {
		t.Fatalf("stored = %d tracks, want only the transcript", len(store.stored))
	}
	if len(repo.failures) != 1 || repo.failures[0].message != failureTooMuchText {
		t.Fatalf("failures = %+v, want %q", repo.failures, failureTooMuchText)
	}
}

func TestIsDrawing(t *testing.T) {
	tests := []struct {
		text string
		want bool
	}{
		{testDrawing, true},
		{`<b>m -4 0 b -4 -2 -2 -4 0 -4 2 -4 4 -2 4 0 4 2 2 4 0 4 -2 4 -4 2 -4 0</b>`, true},
		{`{\p1}m 0 0 s 100 0 100 100 0 100 c{\p0}`, true},
		{`m0 0l100 0 1.5e-05 100`, true},
		{"m 0 0 l 100 0\n100 100 0 100", true},
		{`n 5 5 m 0 0 l 1 1 m 2 2 b 1 1 2 2 3 3`, true},

		{`m 5 10`, false},
		{`m 5 10 l`, false},
		{`<b>{\an1}na</b>`, false},
		{`I'm 5 or 6 blocks away`, false},
		{`M 4 6 l 2 3`, false},
		{`m 100 200 l 30 40 metres`, false},
		{`b 12 14, bingo`, false},
		{`{\p1}m 0 0 l 5 5{\p0} Bakery`, false},
	}
	for _, tc := range tests {
		if got := isDrawing(testCue(0, tc.text)); got != tc.want {
			t.Errorf("isDrawing(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}
