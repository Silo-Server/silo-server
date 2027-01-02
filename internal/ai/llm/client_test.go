package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

// A redirect can name a host that no consent check saw, so a chat call reports
// the 3xx and sends nothing to the Location.
func TestChatRefusesRedirect(t *testing.T) {
	for name, serviceTier := range map[string]string{
		"chat completions": "",
		"Responses API":    serviceTierUltrafast,
	} {
		t.Run(name, func(t *testing.T) {
			var asked, followed atomic.Int32
			elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				followed.Add(1)
				w.WriteHeader(http.StatusBadRequest) // not retried, so a followed redirect fails at once
			}))
			defer elsewhere.Close()
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
			}))
			defer provider.Close()

			cfg := chatConfig(provider.URL)
			cfg.ServiceTier = serviceTier
			_, err := NewClient(cfg).Chat(t.Context(), []Message{{Role: "user", Content: "hi"}}, false)

			if httpErr, ok := errors.AsType[*HTTPError](err); !ok || httpErr.StatusCode != http.StatusTemporaryRedirect {
				t.Errorf("Chat error = %v, want an HTTPError with status 307", err)
			}
			if a, f := asked.Load(), followed.Load(); a != 1 || f != 0 {
				t.Errorf("requests: provider %d, Location %d; want 1 and 0", a, f)
			}
		})
	}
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

// TestAttemptGateRunsBeforeEveryAttempt shows that a request carrying a gate
// asks it before the first attempt and before each retry, and that an error
// from it ends the request with nothing more sent. A request with no gate
// retries as before.
func TestAttemptGateRunsBeforeEveryAttempt(t *testing.T) {
	errClosed := errors.New("closed")
	run := func(t *testing.T, gate AttemptGate) (sent int, err error) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			c := NewClient(chatConfig("https://chat.example.test"))
			c.chatHTTP.Transport = retryRoundTripFunc(func(*http.Request) (*http.Response, error) {
				sent++
				if sent == 1 {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("busy"))}, nil
				}
				return okResponse(chatOK), nil
			})
			ctx := t.Context()
			if gate != nil {
				ctx = WithAttemptGate(ctx, gate)
			}
			_, err = c.Chat(ctx, []Message{{Role: "user", Content: "hi"}}, false)
		})
		return sent, err
	}

	t.Run("a gate that allows every attempt sees both", func(t *testing.T) {
		asked := 0
		sent, err := run(t, func(context.Context) error { asked++; return nil })
		if err != nil || sent != 2 || asked != 2 {
			t.Fatalf("sent %d, gate asked %d, err %v; want 2 sent, 2 asked and no error", sent, asked, err)
		}
	})

	t.Run("a gate that refuses the retry leaves exactly one request sent", func(t *testing.T) {
		asked := 0
		sent, err := run(t, func(context.Context) error {
			asked++
			if asked == 2 {
				return errClosed
			}
			return nil
		})
		if !errors.Is(err, errClosed) || sent != 1 {
			t.Fatalf("sent %d, err %v; want 1 sent and the gate's error", sent, err)
		}
	})

	t.Run("a request with no gate retries as before", func(t *testing.T) {
		sent, err := run(t, nil)
		if err != nil || sent != 2 {
			t.Fatalf("sent %d, err %v; want 2 sent and no error", sent, err)
		}
	})

	// A ChatGPT request fetches its token while it is built, which can wait on
	// a refresh. The gate must read its state after that wait.
	t.Run("a gate that refuses while the request is being built leaves nothing sent", func(t *testing.T) {
		sent := 0
		var err error
		synctest.Test(t, func(t *testing.T) {
			open := true
			cfg := Config{AuthMode: AuthModeChatGPT, ChatModel: "gpt-test",
				ChatGPTTokenSource: testTokenSource(func(context.Context) (string, error) {
					open = false // the consent is withdrawn while the token is fetched
					return "token", nil
				})}
			c := NewClient(cfg)
			c.chatHTTP.Transport = retryRoundTripFunc(func(*http.Request) (*http.Response, error) {
				sent++
				return okResponse("data: {\"type\":\"response.completed\",\"response\":{}}\n\n"), nil
			})
			ctx := WithAttemptGate(t.Context(), func(context.Context) error {
				if !open {
					return errClosed
				}
				return nil
			})
			_, err = c.Chat(ctx, []Message{{Role: "user", Content: "hi"}}, false)
		})
		if !errors.Is(err, errClosed) || sent != 0 {
			t.Fatalf("sent %d, err %v; want nothing sent and the gate's error", sent, err)
		}
	})
}
