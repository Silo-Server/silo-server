package intromarkers

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediasample"
)

// countingFailingExtractor is failingExtractor that counts its runs per file.
type countingFailingExtractor struct {
	failingExtractor
	runs map[int]*atomic.Int32
}

func (e countingFailingExtractor) Extract(ctx context.Context, candidate Candidate) (Fingerprint, bool, error) {
	e.runs[candidate.FileID].Add(1)
	return e.failingExtractor.Extract(ctx, candidate)
}

// An intro candidate without audio, or one whose ffmpeg run finds no stream
// to fingerprint, has nothing to fingerprint and isn't a failed extraction,
// which would keep its season group partial and analyzed again every week.
// A real failure still counts (#5560).
func TestIntroFingerprintsWithoutAudioAreNotFailures(t *testing.T) {
	noStream := &mediasample.Error{Attempts: []mediasample.AttemptError{{
		Reason:     mediasample.ReasonExit,
		Err:        errors.New("exit status 234"),
		StderrTail: "[out#0/chromaprint @ 0x645a6c4f1440] Output file does not contain any stream\nError opening output file -.\nError opening output files: Invalid argument",
	}}}
	failed := errors.New("ffmpeg sampling failed (exit): exit status 1")
	extractor := countingFailingExtractor{
		failingExtractor: failingExtractor{errFor: map[int]error{1: failed, 2: failed, 3: noStream, 4: failed}},
		runs:             map[int]*atomic.Int32{1: {}, 2: {}, 3: {}, 4: {}},
	}
	analyzer := &Analyzer{repo: &fakeIntroRepository{}, extractor: extractor, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	candidates := []Candidate{
		{FileID: 1, CodecAudio: ""},    // no audio in its probe
		{FileID: 2, CodecAudio: "   "}, // nor here
		{FileID: 3, CodecAudio: "aac"}, // audio in its probe, none in the file
		{FileID: 4, CodecAudio: "aac"}, // a real failure
	}

	_, counts, err := analyzer.ensureFingerprints(t.Context(), candidates)
	if err != nil {
		t.Fatal(err)
	}
	if counts.failed != 1 {
		t.Fatalf("failed extractions = %d, want only file 4's", counts.failed)
	}
	for id, want := range map[int]int32{1: 0, 2: 0, 3: 1, 4: 1} {
		if got := extractor.runs[id].Load(); got != want {
			t.Errorf("file %d: %d ffmpeg runs, want %d", id, got, want)
		}
	}
}
