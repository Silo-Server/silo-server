package llm

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/usage"
)

func chatConfig(baseURL string) Config {
	return Config{BaseURL: baseURL, APIKey: "test-key", ChatModel: "test-model"}
}

const chatOK = `{"choices":[{"message":{"role":"assistant","content":"hello"}}]}`

func TestChatRetriesOn429HonoringRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		c := NewClient(chatConfig("https://chat.example.test"))
		c.chatHTTP.Transport = retryRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(chatOK))}
			if calls == 1 {
				response.Header.Set("Retry-After", "1")
				response.StatusCode = http.StatusTooManyRequests
			}
			return response, nil
		})
		start := time.Now()
		if _, err := c.Chat(t.Context(), []Message{{Role: "user", Content: "hi"}}, false); err != nil {
			t.Fatalf("Chat: %v", err)
		}
		if calls != 2 {
			t.Errorf("calls = %d, want 2", calls)
		}
		if elapsed := time.Since(start); elapsed < time.Second {
			t.Errorf("did not honor Retry-After: elapsed %v", elapsed)
		}
	})
}

type recordedUsage struct {
	mu   sync.Mutex
	rows []usage.Usage
}

func (r *recordedUsage) Record(_ context.Context, u usage.Usage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = append(r.rows, u)
}

func okResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestChatRecordsUsagePerAnsweredRequest(t *testing.T) {
	const usageBody = `"usage":{"prompt_tokens":120,"completion_tokens":40,"total_tokens":160,"prompt_tokens_details":{"cached_tokens":100},"completion_tokens_details":{"reasoning_tokens":30}}`
	for _, test := range []struct {
		name      string
		cfg       Config
		responses []string
		want      []usage.Usage
	}{
		{
			name:      "chat completions",
			cfg:       Config{ProviderID: "openai-1", BaseURL: "https://chat.example.test", ChatModel: "gpt-test"},
			responses: []string{`{"choices":[{"message":{"role":"assistant","content":"hello"}}],` + usageBody + `}`},
			want:      []usage.Usage{{ProviderID: "openai-1", Model: "gpt-test", Feature: usage.FeatureSubtitleTranslation, InputTokens: 120, CachedInputTokens: 100, OutputTokens: 40}},
		},
		{
			// The provider bills a reply Silo cannot use, so the retry counts twice.
			name: "unusable reply then retry",
			cfg:  Config{ProviderID: "openai-1", BaseURL: "https://chat.example.test", ChatModel: "gpt-test"},
			responses: []string{
				`{"choices":[],` + usageBody + `}`,
				`{"choices":[{"message":{"role":"assistant","content":"hello"}}],` + usageBody + `}`,
			},
			want: []usage.Usage{
				{ProviderID: "openai-1", Model: "gpt-test", Feature: usage.FeatureSubtitleTranslation, InputTokens: 120, CachedInputTokens: 100, OutputTokens: 40},
				{ProviderID: "openai-1", Model: "gpt-test", Feature: usage.FeatureSubtitleTranslation, InputTokens: 120, CachedInputTokens: 100, OutputTokens: 40},
			},
		},
		{
			// A refusal inside a 200 bills nothing, so only the retry counts.
			name: "in-response error without usage is not counted",
			cfg:  Config{ProviderID: "openai-1", BaseURL: "https://chat.example.test", ChatModel: "gpt-test"},
			responses: []string{
				`{"error":{"message":"overloaded"}}`,
				`{"choices":[{"message":{"role":"assistant","content":"hello"}}],` + usageBody + `}`,
			},
			want: []usage.Usage{{ProviderID: "openai-1", Model: "gpt-test", Feature: usage.FeatureSubtitleTranslation, InputTokens: 120, CachedInputTokens: 100, OutputTokens: 40}},
		},
		{
			name:      "server without usage still counts the request",
			cfg:       Config{ProviderID: "ollama-1", BaseURL: "http://ollama.example.test", ChatModel: "qwen3:14b"},
			responses: []string{`{"choices":[{"message":{"role":"assistant","content":"hello"}}]}`},
			want:      []usage.Usage{{ProviderID: "ollama-1", Model: "qwen3:14b", Feature: usage.FeatureSubtitleTranslation}},
		},
		{
			name: "responses API",
			cfg:  Config{ProviderID: "openai-1", BaseURL: "https://chat.example.test", ChatModel: "gpt-test", ServiceTier: serviceTierUltrafast},
			responses: []string{`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}],` +
				`"usage":{"input_tokens":90,"input_tokens_details":{"cached_tokens":10},"output_tokens":25,"output_tokens_details":{"reasoning_tokens":5},"total_tokens":115}}`},
			want: []usage.Usage{{ProviderID: "openai-1", Model: "gpt-test", Feature: usage.FeatureSubtitleTranslation, InputTokens: 90, CachedInputTokens: 10, OutputTokens: 25}},
		},
		{
			name: "ChatGPT plan stream",
			cfg: Config{AuthMode: AuthModeChatGPT, ProviderID: "openai-1", ChatModel: "gpt-test",
				ChatGPTTokenSource: testTokenSource(func(context.Context) (string, error) { return "token", nil })},
			responses: []string{"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":70,\"input_tokens_details\":{\"cached_tokens\":0},\"output_tokens\":12}}}\n\n"},
			want: []usage.Usage{{ProviderID: usage.ChatGPTProviderID, Model: "gpt-test", Feature: usage.FeatureSubtitleTranslation, InputTokens: 70, OutputTokens: 12}},
		},
		{
			name: "ChatGPT plan rate limit is not counted",
			cfg: Config{AuthMode: AuthModeChatGPT, ProviderID: "openai-1", ChatModel: "gpt-test",
				ChatGPTTokenSource: testTokenSource(func(context.Context) (string, error) { return "token", nil })},
			responses: []string{
				"data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\"}}}\n\n",
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":70,\"output_tokens\":12}}}\n\n",
			},
			want: []usage.Usage{{ProviderID: usage.ChatGPTProviderID, Model: "gpt-test", Feature: usage.FeatureSubtitleTranslation, InputTokens: 70, OutputTokens: 12}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := &recordedUsage{}
				client := NewClient(test.cfg)
				client.SetUsageRecorder(rec)
				calls := 0
				client.chatHTTP.Transport = retryRoundTripFunc(func(*http.Request) (*http.Response, error) {
					body := test.responses[min(calls, len(test.responses)-1)]
					calls++
					return okResponse(body), nil
				})
				ctx := usage.WithFeature(t.Context(), usage.FeatureSubtitleTranslation)
				if _, err := client.Chat(ctx, []Message{{Role: "user", Content: "hi"}}, false); err != nil {
					t.Fatalf("Chat: %v", err)
				}
				if len(rec.rows) != len(test.want) {
					t.Fatalf("recorded %d rows %+v, want %+v", len(rec.rows), rec.rows, test.want)
				}
				for i := range test.want {
					if rec.rows[i] != test.want[i] {
						t.Errorf("row %d = %+v, want %+v", i, rec.rows[i], test.want[i])
					}
				}
			})
		})
	}
}

func TestTranscribeNormalizesWordTimingStyles(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		want []TranscriptionWord
	}{
		{
			name: "whisper.cpp tokens",
			body: `{"segments":[{"start":0.1,"end":1.2,"text":"Waldimar, it's here.","words":[
				{"word":" Wal","start":0.1,"end":0.3},
				{"word":"dim","start":0.3,"end":0.5},
				{"word":"ar","start":0.5,"end":0.6},
				{"word":",","start":0.6,"end":0.6},
				{"word":" it","start":0.7,"end":0.8},
				{"word":"'s","start":0.8,"end":0.9},
				{"word":" here","start":0.9,"end":1.1},
				{"word":".","start":1.1,"end":1.2}
			]}]}`,
			want: []TranscriptionWord{
				{Start: 0.1, End: 0.6, Text: "Waldimar,"},
				{Start: 0.7, End: 0.9, Text: "it's"},
				{Start: 0.9, End: 1.2, Text: "here."},
			},
		},
		{
			name: "top-level tokens with a separate space",
			body: `{"segments":[{"start":0,"end":1,"text":"Hi there!"}],"words":[
				{"word":"\u00a0Hi","start":0,"end":0.3},
				{"word":" ","start":0.3,"end":0.4},
				{"word":"there","start":0.4,"end":0.9},
				{"word":"!","start":0.9,"end":1}
			]}`,
			want: []TranscriptionWord{
				{Start: 0, End: 0.3, Text: "Hi"},
				{Start: 0.4, End: 1, Text: "there!"},
			},
		},
		{
			name: "whole words",
			body: `{"segments":[{"start":0,"end":1,"text":"Hello world.","words":[
				{"word":"Hello","start":0,"end":0.4},
				{"word":"world.","start":0.5,"end":1}
			]}]}`,
			want: []TranscriptionWord{
				{Start: 0, End: 0.4, Text: "Hello"},
				{Start: 0.5, End: 1, Text: "world."},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := NewClient(Config{ASRBaseURL: "https://asr.example.test", ASRModel: "whisper-1"})
			client.asrHTTP.Transport = retryRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return okResponse(test.body), nil
			})

			got, err := client.Transcribe(t.Context(), TranscribeRequest{Filename: "test.wav", Audio: []byte("x")})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Segments) != 1 {
				t.Fatalf("segments = %d, want 1", len(got.Segments))
			}
			if words := got.Segments[0].Words; !slices.Equal(words, test.want) {
				t.Errorf("words = %+v, want %+v", words, test.want)
			}
		})
	}
}
