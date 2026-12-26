package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Silo-Server/silo-server/internal/ai/usage"
	"github.com/Silo-Server/silo-server/internal/lang"
)

// defaultTranscribeTimeout bounds a single transcription request when the
// caller does not size one to its chunk duration. Generous on purpose: local
// Whisper servers on modest hardware can run well below realtime.
const defaultTranscribeTimeout = 20 * time.Minute

// TranscribeRequest is one audio-transcription call. Audio is held in memory
// so the request can be rebuilt across retries; callers chunk long files
// (a 10-minute 16 kHz mono WAV is ~19 MB).
type TranscribeRequest struct {
	Filename string // e.g. "chunk00001.wav"; the extension hints the container
	Audio    []byte
	Language string        // optional language tag; the provider accepts only ISO 639-1
	Timeout  time.Duration // per-request deadline; 0 uses defaultTranscribeTimeout
}

// TranscriptionSegment is one timed segment of recognized speech, in seconds
// relative to the start of the submitted audio.
type TranscriptionSegment struct {
	Start float64
	End   float64
	Text  string
	// Words carries per-word timings when the endpoint honors
	// timestamp_granularities[]=word; empty otherwise. Word-level times let
	// cue building split paragraph-length segments and end cues when speech
	// actually stops instead of when the next segment begins.
	Words []TranscriptionWord
}

// TranscriptionWord is one recognized word with timing, in seconds relative
// to the start of the submitted audio.
type TranscriptionWord struct {
	Start float64
	End   float64
	Text  string
}

// Transcription is the parsed verbose_json transcription result.
type Transcription struct {
	// Language is the detected (or hinted) language as reported by the
	// endpoint. OpenAI returns an English language name ("english"); other
	// servers return ISO codes. Callers must normalize.
	Language string
	// Segments may legitimately be empty for speech-free audio (silence,
	// music-only chunks).
	Segments []TranscriptionSegment
}

type transcriptionWordJSON struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Word  string  `json:"word"`
}

type transcriptionResponse struct {
	Language string `json:"language"`
	Text     string `json:"text"`
	// Segments distinguishes "verbose_json honored, no speech" (empty array)
	// from "endpoint ignored verbose_json" (field absent) — the latter cannot
	// produce timed cues and must fail rather than silently emit nothing.
	Segments *[]struct {
		Start *float64                `json:"start"`
		End   *float64                `json:"end"`
		Text  string                  `json:"text"`
		Words []transcriptionWordJSON `json:"words"`
	} `json:"segments"`
	// Words is where OpenAI puts word timings; faster-whisper servers
	// (speaches) nest them inside each segment instead.
	Words []transcriptionWordJSON `json:"words"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// strictHostedASRHosts lists hosted transcription providers that reject
// multipart fields outside the OpenAI spec, so the faster-whisper-only
// vad_filter field must be omitted for them. Nothing is lost: hosted Whisper
// runs voice-activity detection server-side. Self-hosted servers (speaches,
// faster-whisper) need the explicit field — without it segment timestamps
// stretch wall-to-wall across silence. Matched by host suffix.
var strictHostedASRHosts = []string{
	"api.openai.com",
	"openai.azure.com",
	"api.groq.com",
	"api.mistral.ai",
	"openrouter.ai",
}

// hostMatchesAny reports whether baseURL's hostname equals or is a subdomain
// of any of the given host suffixes.
func hostMatchesAny(baseURL string, hosts []string) bool {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return false
	}
	if !strings.Contains(baseURL, "://") {
		baseURL = "https://" + baseURL
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// Transcribe performs one audio transcription against the ASR endpoint, using
// the OpenAI-compatible /v1/audio/transcriptions API with
// response_format=verbose_json for segment timestamps.
func (c *Client) Transcribe(ctx context.Context, req TranscribeRequest) (*Transcription, error) {
	cfg := c.Config()
	if !cfg.ASRConfigured() {
		return nil, fmt.Errorf("transcription endpoint is not configured")
	}
	if len(req.Audio) == 0 {
		return nil, fmt.Errorf("no audio data to transcribe")
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultTranscribeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	url := endpointURL(cfg.ASRBaseURL, "audio/transcriptions")
	hint, _, _ := strings.Cut(lang.TranslationTag(req.Language), "-")

	var result *Transcription
	m := meter{providerID: cfg.ASRProviderID, model: cfg.ASRModel, feature: usage.FeatureTranscription}
	doErr := c.doWithRetry(ctx, c.asrHTTP, "transcription API", m,
		func() (*http.Request, error) {
			var buf bytes.Buffer
			w := multipart.NewWriter(&buf)
			fw, err := w.CreateFormFile("file", req.Filename)
			if err != nil {
				return nil, fmt.Errorf("create multipart file: %w", err)
			}
			if _, err := fw.Write(req.Audio); err != nil {
				return nil, fmt.Errorf("write multipart audio: %w", err)
			}
			fields := [][2]string{
				{"model", cfg.ASRModel},
				{"response_format", "verbose_json"},
				{"temperature", "0"},
				// Word timings let cue building split paragraph-length
				// segments and end cues when speech actually stops; segment
				// granularity must be requested alongside or OpenAI omits it.
				{"timestamp_granularities[]", "segment"},
				{"timestamp_granularities[]", "word"},
			}
			if len(hint) == 2 {
				fields = append(fields, [2]string{"language", hint})
			}
			if !hostMatchesAny(cfg.ASRBaseURL, strictHostedASRHosts) {
				fields = append(fields, [2]string{"vad_filter", "true"})
			}
			for _, f := range fields {
				if err := w.WriteField(f[0], f[1]); err != nil {
					return nil, fmt.Errorf("write multipart field %s: %w", f[0], err)
				}
			}
			if err := w.Close(); err != nil {
				return nil, fmt.Errorf("finalize multipart body: %w", err)
			}

			httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(buf.Bytes()))
			if err != nil {
				return nil, fmt.Errorf("create request: %w", err)
			}
			httpReq.Header.Set("Content-Type", w.FormDataContentType())
			if key := cfg.ASRAPIKey; key != "" {
				httpReq.Header.Set("Authorization", "Bearer "+key)
			}
			return httpReq, nil
		},
		func(respBody []byte) error {
			var parsed transcriptionResponse
			if err := json.Unmarshal(respBody, &parsed); err != nil {
				return fmt.Errorf("decode transcription response: %w: %w", ErrUnusableResponse, err)
			}
			if parsed.Error != nil && parsed.Error.Message != "" {
				return &HTTPError{StatusCode: http.StatusBadGateway, InResponse: true, message: "transcription API error: " + parsed.Error.Message}
			}
			if parsed.Segments == nil {
				// Text without segments is a model answering plain json; an
				// empty reply may not be a transcription endpoint at all.
				err := fmt.Errorf("transcription endpoint did not return verbose_json segments (model %q); a verbose_json-capable Whisper endpoint is required: %w", cfg.ASRModel, ErrUnusableResponse)
				if strings.TrimSpace(parsed.Text) != "" {
					err = fmt.Errorf("%w: %w", ErrTimedSegmentsUnsupported, err)
				}
				return &permanentError{err: err}
			}
			out := &Transcription{Language: parsed.Language}
			for _, s := range *parsed.Segments {
				// Whisper may emit empty, zero-duration entries at chunk boundaries.
				// They contain no cue text and need no timestamps.
				if strings.TrimSpace(s.Text) == "" {
					continue
				}
				if s.Start == nil || s.End == nil || *s.Start < 0 || *s.End <= *s.Start {
					return &permanentError{err: fmt.Errorf("transcription endpoint returned missing or invalid segment timestamps (model %q): %w", cfg.ASRModel, ErrUnusableResponse)}
				}
				out.Segments = append(out.Segments, TranscriptionSegment{
					Start: *s.Start, End: *s.End, Text: s.Text, Words: wordsFromJSON(s.Words),
				})
			}
			if len(out.Segments) == 0 && strings.TrimSpace(parsed.Text) != "" {
				return &permanentError{err: fmt.Errorf("transcription endpoint returned text without timed segments (model %q): %w: %w", cfg.ASRModel, ErrTimedSegmentsUnsupported, ErrUnusableResponse)}
			}
			attachTopLevelWords(out.Segments, wordsFromJSON(parsed.Words))
			result = out
			return nil
		})
	if doErr != nil {
		if rejectsTimedOutput(doErr) {
			return nil, fmt.Errorf("transcription model %q does not support timed output: %w: %w", cfg.ASRModel, ErrTimedSegmentsUnsupported, doErr)
		}
		return nil, decorateTranscribeError(doErr)
	}
	return result, nil
}

// rejectsTimedOutput reports a 400 naming the field Silo uses to request
// timestamps. OpenAI answers this way for gpt-transcribe, which supports only
// json or text output and no timestamp granularities.
func rejectsTimedOutput(err error) bool {
	status, ok := errors.AsType[*HTTPError](err)
	if !ok || status.StatusCode != http.StatusBadRequest {
		return false
	}
	switch status.Param {
	case "response_format", "timestamp_granularities", "timestamp_granularities[]":
		return true
	}
	return false
}

func wordsFromJSON(words []transcriptionWordJSON) []TranscriptionWord {
	// whisper.cpp marks word boundaries with leading whitespace. Without
	// that signal, each entry is already a whole word.
	tokenized := slices.ContainsFunc(words, func(w transcriptionWordJSON) bool {
		return strings.TrimLeftFunc(w.Word, unicode.IsSpace) != w.Word
	})

	out := make([]TranscriptionWord, 0, len(words))
	var word strings.Builder
	for _, w := range words {
		if !tokenized {
			out = append(out, TranscriptionWord{Start: w.Start, End: w.End, Text: w.Word})
			continue
		}
		text := strings.TrimLeftFunc(w.Word, unicode.IsSpace)
		if text != w.Word {
			word.Reset()
		}
		if text == "" {
			continue
		}
		if word.Len() == 0 {
			out = append(out, TranscriptionWord{Start: w.Start})
		}
		word.WriteString(text)
		last := &out[len(out)-1]
		last.Text = word.String()
		last.End = w.End
	}
	return out
}

// attachTopLevelWords distributes an OpenAI-style top-level word list onto
// segments by word midpoint, for endpoints that report words separately from
// segments. Segments that already carry their own words are left untouched.
func attachTopLevelWords(segments []TranscriptionSegment, words []TranscriptionWord) {
	if len(segments) == 0 || len(words) == 0 {
		return
	}
	for _, s := range segments {
		if len(s.Words) > 0 {
			return
		}
	}
	si := 0
	for _, w := range words {
		mid := (w.Start + w.End) / 2
		for si < len(segments)-1 && mid >= segments[si].End {
			si++
		}
		segments[si].Words = append(segments[si].Words, w)
	}
}

// decorateTranscribeError appends a configuration hint to the errors a
// chat-only gateway produces when it receives a transcription upload (no
// /v1/audio/transcriptions route, or multipart rejected). Operators routinely
// point the shared base URL at a chat-only provider; without the hint the raw
// 400/404 reads like a pipeline bug instead of "set a Whisper endpoint".
func decorateTranscribeError(err error) error {
	msg := err.Error()
	likelyUnsupported := strings.Contains(msg, "returned 400") ||
		strings.Contains(msg, "returned 404") ||
		strings.Contains(msg, "returned 405")
	if !likelyUnsupported {
		return err
	}
	return fmt.Errorf("%w — the selected provider likely does not support audio transcription; "+
		"choose a Whisper-compatible speech-to-text provider and model under Admin Settings → AI Services "+
		"(e.g. a self-hosted faster-whisper/speaches server, Groq with whisper-large-v3-turbo, or OpenAI with whisper-1)", err)
}
