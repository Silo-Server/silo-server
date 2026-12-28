package companion

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/ai/usage"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// askOverHTTP is a real AI client and the loopback provider it sends to.
func askOverHTTP(t *testing.T, reply func(int, providerRequest) (int, string)) (*llm.Client, *askProvider) {
	t.Helper()
	provider := &askProvider{reply: reply}
	server := httptest.NewServer(provider)
	t.Cleanup(server.Close)
	return llm.NewClient(llm.Config{BaseURL: server.URL, ChatModel: "fake-model"}), provider
}

// askService is an Ask service over cfg, in an opted-in library of files.
func askService(t *testing.T, cfg Config, files []*models.MediaFile) *Service {
	t.Helper()
	cfg.Consent = Consent{Enabled: func(context.Context) (bool, error) { return true, nil }, Libraries: &libraryFake{open: true}, Files: filesFake{files}}
	cfg.Slots = NewSlots(t.Context(), make(chan struct{}, 4))
	return NewService(cfg)
}

// askFixturePlan is the Ask of the fixture's last episode, ten minutes in, and
// what was read of its playing file.
func askFixturePlan(t *testing.T, f *recapFixture) (AskPlan, PlayingRead) {
	t.Helper()
	in := AskInput{Serves: map[int][]string{}, Languages: map[int][]string{}, At: 10 * time.Minute}
	for i, episode := range f.episodes {
		file := catalog.DialogueFile{File: f.files[i], EpisodeID: episode, Season: 1, Episode: i + 1}
		in.Files = append(in.Files, file)
		in.Serves[f.files[i].ID] = []string{episode}
		in.Languages[f.files[i].ID] = []string{"en"}
		in.Earlier = append(in.Earlier, catalog.RecapEpisode{ContentID: episode, Season: 1, Number: i + 1, Synopsis: f.synopsis[i]})
		if i == len(f.episodes)-1 {
			in.Playing = file
		}
	}
	plan, err := BuildAskPlan(in)
	if err != nil {
		t.Fatalf("BuildAskPlan: %v", err)
	}
	playing := PlayingRead{
		Status: dialogue.FileReady, Language: "en",
		Transcript: dialogue.Transcript{Cues: []dialogue.Cue{askCue(time.Second, 2*time.Second, "now playing")}},
	}
	return plan, playing
}

// seedTranscript stores cues as the finished transcript of file, read from src.
func seedTranscript(t *testing.T, store *dialogue.Store, file *models.MediaFile, src dialogue.Source, cues []dialogue.Cue) {
	t.Helper()
	key := dialogue.Key{MediaFileID: file.ID, Language: "en"}
	ident := dialogue.IdentityOf(file)
	if won, err := store.Claim(t.Context(), key, "ask-test", ident, src, time.Time{}); err != nil || !won {
		t.Fatalf("claim the transcript: won %v, %v", won, err)
	}
	payload, err := dialogue.Encode(dialogue.Transcript{Cues: cues})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if wrote, err := store.Complete(t.Context(), key, "ask-test", ident, src, payload, len(cues)); err != nil || !wrote {
		t.Fatalf("complete the transcript: wrote %v, %v", wrote, err)
	}
}

// TestAskFreshness: an earlier episode whose subtitle file was replaced after
// its transcript was built offers none of its lines and counts as not read,
// whether the Ask makes one call or two. An unchanged one is offered.
func TestAskFreshness(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lines   int
		size    int
		calls   int
		message string
	}{
		{"one call", 3, 1, 1, "a replaced subtitle file's lines are offered on the direct path"},
		{"two calls", 200, 250, 2, "a replaced subtitle file's lines are offered on the planned path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecapFixture(t, "", "", "")
			lister := &dialogue.Lister{Reads: subtitles.NewPgRepository(f.pool, nil)}
			transcripts := dialogue.NewStore(f.pool)

			dir := t.TempDir()
			sidecar := func(n int, text string) {
				t.Helper()
				path := filepath.Join(dir, fmt.Sprintf("e%d.en.srt", n))
				if err := os.WriteFile(path, []byte("1\n00:00:01,000 --> 00:00:02,000\n"+text+"\n"), 0o600); err != nil {
					t.Fatalf("write a sidecar: %v", err)
				}
				f.files[n-1].ExternalSubtitles = []models.ExternalSubtitle{{Path: path, Language: "en", Format: "srt"}}
			}
			sidecar(1, "kept")
			sidecar(2, "old")
			sources, _, err := lister.Current(t.Context(), f.files[:2], "en", nil)
			if err != nil {
				t.Fatalf("describe the sidecars: %v", err)
			}
			for n, word := range map[int]string{1: "kept", 2: "stale"} {
				cues := make([]dialogue.Cue, tc.lines)
				for i := range cues {
					start := time.Duration(i*5) * time.Second
					cues[i] = askCue(start, start+4*time.Second, fmt.Sprintf("%s line %d %s", word, i, strings.Repeat("w", tc.size)))
				}
				seedTranscript(t, transcripts, f.files[n-1], sources[f.files[n-1].ID], cues)
			}
			sidecar(2, "a replacement with other text")

			client, provider := askOverHTTP(t, func(before int, req providerRequest) (int, string) {
				if req.System == askRouteSystem {
					return http.StatusOK, lookupOf([]string{"S01E01", "S01E02"}, nil)
				}
				return http.StatusOK, `{"claims":[]}`
			})
			svc := askService(t, Config{Store: f.store, Status: transcripts, Payloads: transcripts, Freshness: lister, Chat: client}, f.files)
			plan, playing := askFixturePlan(t, f)
			got, err := svc.Ask(t.Context(), plan, playing, "What happened?")
			if err != nil {
				t.Fatalf("Ask: %v", err)
			}
			sent := provider.sent()
			if len(sent) != tc.calls {
				t.Fatalf("%d requests, want %d", len(sent), tc.calls)
			}
			last := sent[len(sent)-1].User
			if !strings.Contains(last, "kept line 0") {
				t.Fatalf("the unchanged episode is not offered")
			}
			if strings.Contains(last, "stale line") || got.EpisodesRead != 1 || got.EpisodesTotal != 2 {
				t.Error(tc.message)
				t.Logf("read %d of %d", got.EpisodesRead, got.EpisodesTotal)
			}
		})
	}
}

// textShelf reads the recap fixture's in-memory transcripts the way an Ask
// reads stored ones.
type textShelf struct{ *textFake }

func (s textShelf) Payloads(_ context.Context, ids []int, _ string,
	each func(int, dialogue.Identity, dialogue.Source, []byte) error,
) error {
	for _, id := range ids {
		t := s.get(id)
		if t.kind != "ready" {
			continue
		}
		payload, err := dialogue.Encode(dialogue.Transcript{Cues: t.cues})
		if err != nil {
			return err
		}
		if err := each(id, dialogue.IdentityOf(s.files[id]), s.source(id), payload); err != nil {
			return err
		}
	}
	return nil
}

func (s textShelf) CurrentByLanguage(_ context.Context, files []*models.MediaFile, _ map[int]string,
	_ map[int]dialogue.Source, _ time.Duration,
) (map[int]dialogue.Source, map[int]bool, error) {
	out := map[int]dialogue.Source{}
	for _, f := range files {
		out[f.ID] = s.source(f.ID)
	}
	return out, nil, nil
}

// TestAskReadsRecapDigest: a digest the recap path wrote for an earlier file is
// the one Ask's batch read finds.
func TestAskReadsRecapDigest(t *testing.T) {
	f := newRecapFixture(t, "The crew meets.", "", "")
	h := f.harness(t, "ready", "ready")
	if _, err := h.svc.Request(t.Context(), h.plan); err != nil {
		t.Fatalf("request a recap: %v", err)
	}
	waitUntil(t, "the recap to complete", func() bool { return f.status(t) == "complete" })

	// Lines long enough that the story does not fit one call.
	for _, file := range f.files[:2] {
		cues := make([]dialogue.Cue, 200)
		for i := range cues {
			start := time.Duration(i*5) * time.Second
			cues[i] = askCue(start, start+4*time.Second, fmt.Sprintf("line %d %s", i, strings.Repeat("w", 250)))
		}
		h.text.set(file.ID, fakeText{kind: "ready", cues: cues})
	}
	client, provider := askOverHTTP(t, func(int, providerRequest) (int, string) { return http.StatusOK, `{"claims":[]}` })
	shelf := textShelf{h.text}
	svc := askService(t, Config{Store: f.store, Status: h.text, Payloads: shelf, Freshness: shelf, Chat: client}, f.files)
	plan, playing := askFixturePlan(t, f)
	got, err := svc.Ask(t.Context(), plan, playing, "What happened?")
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	sent := provider.sent()
	if len(sent) != 1 {
		t.Fatalf("%d requests, want Call 1 alone", len(sent))
	}
	for _, block := range []string{"S01E01\n- Something happens.", "S01E02\n- Something happens."} {
		if !strings.Contains(sent[0].User, block) {
			t.Fatalf("Ask does not read the digest the recap path wrote")
		}
	}
	if got.EpisodesRead != 2 {
		t.Errorf("%d episodes read, want 2", got.EpisodesRead)
	}
}

// TestAskUsageFeature: the usage row an Ask's call writes is filed under
// dialogue_ask.
func TestAskUsageFeature(t *testing.T) {
	pool := openTestPool(t)
	model := fmt.Sprintf("ask-usage-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM ai_usage_daily WHERE model = $1`, model)
	})
	client, _ := askOverHTTP(t, citeLast)
	cfg := client.Config()
	cfg.ChatModel = model
	client.UpdateConfig(cfg)
	client.SetUsageRecorder(usage.NewStore(pool, nil))

	file := &models.MediaFile{ID: 1, MediaFolderID: 1, Duration: 3600}
	svc := askService(t, Config{Chat: client}, []*models.MediaFile{file})
	plan, err := BuildAskPlan(AskInput{Playing: catalog.DialogueFile{File: file}, MovieID: "movie", At: time.Minute})
	if err != nil {
		t.Fatalf("BuildAskPlan: %v", err)
	}
	playing := PlayingRead{
		Status: dialogue.FileReady, Language: "en",
		Transcript: dialogue.Transcript{Cues: []dialogue.Cue{askCue(time.Second, 2*time.Second, "a line")}},
	}
	if _, err := svc.Ask(t.Context(), plan, playing, "What happened?"); err != nil {
		t.Fatalf("Ask: %v", err)
	}
	var feature string
	if err := pool.QueryRow(t.Context(), `SELECT feature FROM ai_usage_daily WHERE model = $1`, model).Scan(&feature); err != nil {
		t.Fatalf("read the usage row: %v", err)
	}
	if feature != string(usage.FeatureDialogueAsk) {
		t.Fatalf("an Ask's call is not filed under dialogue_ask")
	}
}
