package ai

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/jobrunner"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// fakeASRClient transcribes by returning canned segments per chunk filename.
type fakeASRClient struct {
	perChunk map[string][]llm.TranscriptionSegment
	language string
	requests []llm.TranscribeRequest
	err      error
}

func (f *fakeASRClient) Transcribe(_ context.Context, req llm.TranscribeRequest) (*llm.Transcription, error) {
	f.requests = append(f.requests, llm.TranscribeRequest{
		Filename: req.Filename, Language: req.Language, Timeout: req.Timeout,
	})
	if f.err != nil {
		return nil, f.err
	}
	return &llm.Transcription{Language: f.language, Segments: f.perChunk[req.Filename]}, nil
}

func wordSeq(startAt, dur, gap float64, words ...string) []llm.TranscriptionWord {
	out := make([]llm.TranscriptionWord, 0, len(words))
	at := startAt
	for _, w := range words {
		out = append(out, llm.TranscriptionWord{Start: at, End: at + dur, Text: " " + w})
		at += dur + gap
	}
	return out
}

func TestCuesFromWordsSplitsParagraphAtSentencesAndCapacity(t *testing.T) {
	// A paragraph-length segment (the "465-char single cue" failure) must
	// split into readable cues. Sentence ends close a cue once a line's worth
	// of text has accumulated; capacity closes one regardless.
	var words []llm.TranscriptionWord
	for i := 0; i < 6; i++ {
		words = append(words, wordSeq(float64(i)*3, 0.3, 0.1,
			"this", "sentence", "keeps", "going", "and", "going", "until", "it", "stops.")...)
	}
	cues := cuesFromWords(words, 0)
	if len(cues) < 4 {
		t.Fatalf("cues = %d, want the paragraph split into several", len(cues))
	}
	maxRunes := cueMaxLineLength * cueMaxLines
	for i, c := range cues {
		text := strings.Join(c.Lines, " ")
		if got := len([]rune(text)); got > maxRunes {
			t.Errorf("cue %d has %d runes, over capacity %d: %q", i, got, maxRunes, text)
		}
		if dur := c.End - c.Start; dur > time.Duration(maxCueSeconds*float64(time.Second))+time.Second {
			t.Errorf("cue %d duration %v exceeds max", i, dur)
		}
	}
}

func TestTranscribeIncrementalDoesNotRestartAtBeginningAfterProviderFailure(t *testing.T) {
	client := &fakeASRClient{err: context.DeadlineExceeded}
	var starts []float64
	tr := &WhisperTranscriber{
		client: client,
		incrementalExtract: func(_ context.Context, _ string, _ int, dir, _ string, startSec float64, _ int,
			onSegment func(playback.AudioChunk) error) error {
			starts = append(starts, startSec)
			path := filepath.Join(dir, "speech.wav")
			if err := os.WriteFile(path, []byte("RIFF"), 0o600); err != nil {
				return err
			}
			return onSegment(playback.AudioChunk{Path: path, Start: startSec})
		},
		probeOffset: func(context.Context, string, int, string) float64 { return 0 },
	}
	tr.SetExtraction("", 30)
	_, _, err := tr.Transcribe(t.Context(), TranscribeJobRequest{
		FilePath:        "/synthetic.mkv",
		StartPosition:   125,
		DurationSeconds: 600,
		Incremental:     true,
	}, nil)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "at 120.000s") {
		t.Fatalf("error = %v, want original provider failure at the playhead chunk", err)
	}
	if len(starts) != 1 || starts[0] != 120 || len(client.requests) != 1 {
		t.Fatalf("pass starts = %v, ASR calls = %d; provider failure must not restart extraction", starts, len(client.requests))
	}
}

// TestQueuedTranscriptionsDoNotHoldAudio: each running transcription keeps a
// whole track of extracted audio on disk, so jobs queued behind the AI slots
// must not extract theirs until a running one ends.
func TestQueuedTranscriptionsDoNotHoldAudio(t *testing.T) {
	var mu sync.Mutex
	held, peak := 0, 0
	extract := func(_ context.Context, _ string, _ int, dir, _ string, _ int) ([]playback.AudioChunk, error) {
		mu.Lock()
		held++
		peak = max(peak, held)
		mu.Unlock()
		var chunks []playback.AudioChunk
		for i := range 3 {
			path := filepath.Join(dir, fmt.Sprintf("chunk%d.wav", i))
			if err := os.WriteFile(path, []byte("RIFF"), 0o600); err != nil {
				return nil, err
			}
			chunks = append(chunks, playback.AudioChunk{Path: path, Start: float64(30 * i)})
		}
		return chunks, nil
	}
	runner := jobrunner.New(t.Context(), jobrunner.NewSemaphore(1), nopJobStore{}, "subtitle ai", slog.New(slog.DiscardHandler))
	var jobs sync.WaitGroup
	for id := range int64(4) {
		jobs.Add(1)
		runner.Dispatch(id, func(ctx context.Context) {
			defer jobs.Done()
			tr := &WhisperTranscriber{
				client:      &fakeASRClient{perChunk: map[string][]llm.TranscriptionSegment{"chunk0.wav": {{End: 2, Text: " hello"}}}},
				extract:     extract,
				probeOffset: func(context.Context, string, int, string) float64 { return 0 },
			}
			tr.SetExtraction("", 30)
			if _, _, err := tr.Transcribe(ctx, TranscribeJobRequest{FilePath: "/synthetic.mkv"}, nil); err != nil {
				t.Errorf("job %d: %v", id, err)
			}
			mu.Lock()
			held--
			mu.Unlock()
		}, nil)
	}
	jobs.Wait()
	if peak != 1 {
		t.Fatalf("%d transcriptions held extracted audio at once with one AI slot, want 1", peak)
	}
}
