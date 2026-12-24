package ai

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"syscall"
	"testing"

	"github.com/Silo-Server/silo-server/internal/ai/llm"
	aitranslate "github.com/Silo-Server/silo-server/internal/ai/translate"
)

// providerBody stands in for provider-controlled text that must never reach
// a viewer.
const providerBody = `{"error":{"message":"org-123 key sk-live-abc rejected"}}`

func providerErr(status int) error {
	return fmt.Errorf("translate cues 1-12: %w", provider(fmt.Errorf("chat API returned %d: %s: %w", status, providerBody, &llm.HTTPError{StatusCode: status})))
}

func provider(err error) error { return &providerError{err: err} }

// errUnreachable is what an HTTP client returns when nothing answers; S3
// and the AI provider client both return it.
var errUnreachable = &url.Error{Op: "Post", URL: "http://10.0.0.5:8000/v1/chat/completions", Err: syscall.ECONNREFUSED}

func TestFailureReasonNamesTheCauseWithoutProviderDetails(t *testing.T) {
	cases := []struct {
		name string
		kind JobKind
		err  error
		want string
	}{
		{"server error", JobKindTranslate, providerErr(503), failureUnavailable},
		{"gateway error object", JobKindTranslate, providerErr(502), failureUnavailable},
		{"key rejected", JobKindTranslate, providerErr(401), failureKeyRejected},
		{"key lacks access", JobKindTranscribe, providerErr(403), failureKeyRejected},
		{"payment required", JobKindTranslate, providerErr(402), failureBilling},
		{"endpoint or model not found", JobKindTranslate, providerErr(404), failureEndpointNotFound},
		{"audio too large", JobKindTranscribe, fmt.Errorf("transcribe chunk 1/2: %w", &providerError{err: &llm.HTTPError{StatusCode: 413}, audio: true}), failureAudioTooLarge},
		{"live audio too large", JobKindTranscribe, fmt.Errorf("transcribe chunk 1/2: %w", &providerError{err: &llm.HTTPError{StatusCode: 413}, audio: true, jobChunks: true}), failureLiveAudioTooLarge},
		{"text too large", JobKindTranslate, providerErr(413), failureTextTooLarge},
		{"text too large after transcription", JobKindTranscribeTranslate, providerErr(413), failureTextTooLarge},
		{"rate limited after retries", JobKindTranslate, providerErr(429), failureRateLimited},
		{"other client error", JobKindTranslate, providerErr(400), failureRejected},
		{"billing exhausted", JobKindTranscribe, provider(fmt.Errorf("%w: transcription API returned 429: %s", llm.ErrQuotaExhausted, providerBody)), failureBilling},
		{"plan ineligible", JobKindTranslate, provider(llm.ErrPlanIneligible), failurePlanIneligible},
		{"rate limit beats joined deadline", JobKindTranslate, errors.Join(providerErr(429), context.DeadlineExceeded), failureRateLimited},
		{"deadline", JobKindTranscribe, fmt.Errorf("transcribe chunk 1/2: %w", provider(context.DeadlineExceeded)), failureTimeout},
		{"unreachable", JobKindTranslate, provider(fmt.Errorf("chat API request failed: %w", errUnreachable)), failureUnreachable},
		{"storage unreachable", JobKindTranslate, fmt.Errorf("store translated subtitle: %w", errUnreachable), failureGeneric},
		{"deadline outside a provider request", JobKindTranscribe, fmt.Errorf("extract audio: %w", context.DeadlineExceeded), failureGeneric},
		{"unusable transcription", JobKindTranscribe, provider(fmt.Errorf("transcription endpoint returned text without timed segments (model %q): %w", "x", llm.ErrUnusableResponse)), failureUnusableOutput},
		{"unusable translation", JobKindTranslate, fmt.Errorf("translate cues 1-12: %w after 3 attempts: model omitted one or more cues", aitranslate.ErrInvalidModelResponse), failureUnusableOutput},
		{"no speech", JobKindTranscribe, ErrNoSpeech, failureNoSpeech},
		{"no audio track", JobKindTranscribe, fmt.Errorf("%w: file has no audio tracks", ErrSourceUnsupported), failureNoAudio},
		{"bitmap source", JobKindTranslate, fmt.Errorf("%w: bitmap track", ErrSourceUnsupported), failureSourceText},
		{"missing source", JobKindTranslate, fmt.Errorf("%w: source subtitle index out of range", errSourceMissing), failureSourceMissing},
		{"source changed while queued", JobKindTranslate, errSourceChanged, failureSourceMissing},
		{"empty source", JobKindTranslate, fmt.Errorf("%w: no subtitle cues found", errSourceEmpty), failureSourceEmpty},
		{"unexpected", JobKindTranslate, errors.New("extract embedded subtitle: exit status 1: /media/Private Name.mkv"), failureGeneric},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := failureReason(tc.kind, tc.err)
			if got != tc.want {
				t.Fatalf("failureReason() = %q, want %q", got, tc.want)
			}
			if PublicFailureMessage(got) != got {
				t.Fatalf("reason %q is not passed through to clients", got)
			}
		})
	}
}
