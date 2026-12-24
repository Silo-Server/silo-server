package ai

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// gatedASRClient answers every chunk with one line of speech and records the
// chunk's file name when its request arrives. It holds the first request
// until the gate is released.
type gatedASRClient struct {
	gate   *gate
	events *yieldEvents
}

func (c *gatedASRClient) Transcribe(ctx context.Context, req llm.TranscribeRequest) (*llm.Transcription, error) {
	c.events.add(req.Filename)
	c.gate.enter(ctx)
	return &llm.Transcription{Segments: []llm.TranscriptionSegment{{Start: 0, End: 2, Text: " hello"}}}, nil
}

// writeTwoAudioChunks writes chunk1.wav and chunk2.wav under dir, 30 s apart
// from startSec, for an injected extractor to hand to the transcriber.
func writeTwoAudioChunks(dir string, startSec float64) ([]playback.AudioChunk, error) {
	var chunks []playback.AudioChunk
	for i := range 2 {
		path := filepath.Join(dir, fmt.Sprintf("chunk%d.wav", i+1))
		if err := os.WriteFile(path, []byte("RIFF"), 0o600); err != nil {
			return nil, err
		}
		chunks = append(chunks, playback.AudioChunk{Path: path, Start: startSec + float64(30*i)})
	}
	return chunks, nil
}

// A whole-file transcription hands its AI slot to a job queued behind it
// between two chunks.
func TestWholeFileTranscriptionYieldsItsSlotBetweenChunks(t *testing.T) {
	g, events := newGate(), &yieldEvents{}
	t.Cleanup(g.Release)
	tr := &WhisperTranscriber{
		client: &gatedASRClient{gate: g, events: events},
		extract: func(_ context.Context, _ string, _ int, dir, _ string, _ int) ([]playback.AudioChunk, error) {
			return writeTwoAudioChunks(dir, 0)
		},
		probeOffset: func(context.Context, string, int, string) float64 { return 0 },
	}
	tr.SetExtraction("", 30)
	assertQueuedJobRunsBetweenCalls(t, g, events, func(ctx context.Context) error {
		_, _, err := tr.Transcribe(ctx, TranscribeJobRequest{FilePath: "/synthetic.mkv"}, nil)
		return err
	}, []string{"chunk1.wav", "queued", "chunk2.wav"})
}

// An incremental transcription hands its AI slot to a job queued behind it
// between two chunks.
func TestIncrementalTranscriptionYieldsItsSlotBetweenChunks(t *testing.T) {
	g, events := newGate(), &yieldEvents{}
	t.Cleanup(g.Release)
	tr := &WhisperTranscriber{
		client: &gatedASRClient{gate: g, events: events},
		incrementalExtract: func(_ context.Context, _ string, _ int, dir, _ string, startSec float64, _ int,
			onSegment func(playback.AudioChunk) error) error {
			chunks, err := writeTwoAudioChunks(dir, startSec)
			if err != nil {
				return err
			}
			for _, chunk := range chunks {
				if err := onSegment(chunk); err != nil {
					return err
				}
			}
			return nil
		},
		probeOffset: func(context.Context, string, int, string) float64 { return 0 },
	}
	tr.SetExtraction("", 30)
	assertQueuedJobRunsBetweenCalls(t, g, events, func(ctx context.Context) error {
		_, _, err := tr.Transcribe(ctx, TranscribeJobRequest{FilePath: "/synthetic.mkv", DurationSeconds: 600, Incremental: true}, nil)
		return err
	}, []string{"chunk1.wav", "queued", "chunk2.wav"})
}
