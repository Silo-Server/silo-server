package ai

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Silo-Server/silo-server/internal/ai/jobrunner"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	aitranslate "github.com/Silo-Server/silo-server/internal/ai/translate"
	"github.com/Silo-Server/silo-server/internal/ai/usage"
)

// LLMTranslator translates subtitle cues with an OpenAI-compatible chat model
// via the shared aitranslate batch protocol. Only the text is sent to the
// model — timestamps never leave the server — so timing alignment is
// structurally guaranteed. A few preceding source cues are included as
// untranslated context so the model can keep scene continuity across batch
// boundaries. A text repeated by nearby cues is sent once.
type LLMTranslator struct {
	client *llm.Client
	// batching is atomic so admin settings changes apply to jobs started
	// afterwards without rebuilding the translator.
	batchSize        atomic.Int32
	contextNeighbors atomic.Int32
}

// NewLLMTranslator builds a translator. batchSize and contextNeighbors fall
// back to sane defaults when non-positive.
func NewLLMTranslator(client *llm.Client, batchSize, contextNeighbors int) *LLMTranslator {
	t := &LLMTranslator{client: client}
	t.SetBatching(batchSize, contextNeighbors)
	return t
}

// SetBatching updates the translation batch size and context-neighbor count.
// Safe for concurrent use; jobs started afterwards pick the new values up.
// Non-positive batch sizes and negative neighbor counts fall back to the
// same defaults as construction.
func (t *LLMTranslator) SetBatching(batchSize, contextNeighbors int) {
	if batchSize <= 0 {
		batchSize = 40
	}
	if contextNeighbors < 0 {
		contextNeighbors = 0
	}
	t.batchSize.Store(int32(batchSize))
	t.contextNeighbors.Store(int32(contextNeighbors))
}

// Translate implements Translator.
func (t *LLMTranslator) Translate(ctx context.Context, req TranslateRequest, onBatch func(batch []SubtitleCue, done, total int)) ([]SubtitleCue, error) {
	if t.client == nil {
		return nil, fmt.Errorf("translator client is nil")
	}
	if strings.TrimSpace(req.TargetLanguage) == "" {
		return nil, fmt.Errorf("target language is required")
	}
	total := len(req.Cues)
	if total == 0 {
		return nil, fmt.Errorf("no cues to translate")
	}

	// Preserve timing by copying input cues and only replacing Lines.
	out := make([]SubtitleCue, total)
	copy(out, req.Cues)

	groups := groupRepeats(req.Cues)
	if err := new(workload).add(groups); err != nil {
		return nil, err
	}
	segments := make([]aitranslate.Segment, len(groups))
	for i, g := range groups {
		segments[i] = aitranslate.Segment{ID: strconv.Itoa(i + 1), Text: g.text}
	}

	srcName := aitranslate.LanguageDisplayName(req.SourceLanguage)
	tgtName := aitranslate.LanguageDisplayName(req.TargetLanguage)

	// Between two provider calls the job hands its AI slot to jobs queued
	// behind it, so a long translation cannot hold the shared bound for its
	// whole length. Yield only acts inside a dispatched job.
	calls := 0
	chat := func(ctx context.Context, system, user string) (string, error) {
		if calls > 0 {
			if err := jobrunner.Yield(ctx); err != nil {
				return "", err
			}
		}
		calls++
		messages := []llm.Message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		}
		content, err := t.client.Chat(usage.WithFeature(ctx, usage.FeatureSubtitleTranslation), messages, true)
		if err != nil {
			return "", &providerError{err: err}
		}
		return content, nil
	}

	done := 0
	_, err := aitranslate.Translate(ctx, chat, aitranslate.Request{
		Segments:         segments,
		SystemPrompt:     translationSystemPrompt(srcName, tgtName),
		TargetName:       tgtName,
		EntryNoun:        "cues",
		BatchSize:        int(t.batchSize.Load()),
		ContextNeighbors: int(t.contextNeighbors.Load()),
	}, func(batch []aitranslate.Segment, doneSegs, _ int) {
		// Batches are sequential ranges of groups ending at doneSegs.
		var filled []SubtitleCue
		for i, g := range groups[doneSegs-len(batch) : doneSegs] {
			for _, cue := range g.cues {
				out[cue].Lines = splitCueLines(batch[i].Text)
				filled = append(filled, out[cue])
			}
		}
		for update := range slices.Chunk(filled, maxCuesPerUpdate) {
			done += len(update)
			if onBatch != nil {
				onBatch(update, done, total)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func translationSystemPrompt(srcName, tgtName string) string {
	src := srcName
	if src == "" {
		src = "the source language"
	}
	return fmt.Sprintf(
		"You are a professional subtitle translator. Translate subtitle cues from %s into %s. "+
			"Produce natural, idiomatic %s that preserves meaning, tone, register, and proper nouns. "+
			"You receive a JSON object whose keys are cue numbers and whose values are the source text. "+
			"Respond with ONLY a JSON object using the exact same keys, where each value is the translation of that cue. "+
			"Preserve line breaks within a cue as \\n. Do not add, remove, merge, split, reorder, or renumber cues, "+
			"and do not output anything except the JSON object.",
		src, tgtName, tgtName,
	)
}

func splitCueLines(v string) []string {
	lines := strings.Split(v, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return []string{""}
	}
	return lines
}
