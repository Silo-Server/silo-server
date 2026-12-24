package llm

import (
	"context"
	"io"
	"net/http"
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
