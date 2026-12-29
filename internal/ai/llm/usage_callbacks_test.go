package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestSubscriptionUsageLimitPausesWithoutRetry(t *testing.T) {
	for _, test := range []struct {
		name, body string
		status     int
	}{
		{"HTTP", `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`, http.StatusTooManyRequests},
		{"SSE failed", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"subscription_sharing_usage_limit_exceeded\"}}}\n\n", http.StatusOK},
		{"SSE error", "data: {\"type\":\"error\",\"code\":\"subscription_sharing_usage_limit_exceeded\"}\n\n", http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls, pauses := 0, 0
			pausedToken := ""
			client := NewClient(Config{AuthMode: AuthModeChatGPT, ChatModel: "gpt-6-luna",
				ChatGPTTokenSource: testTokenSource(func(context.Context) (string, error) { return "pinned-token", nil }),
				ChatGPTUsageLimited: func(_ context.Context, token string) error {
					pauses++
					pausedToken = token
					return nil
				},
				ChatGPTUsageVerified: func(context.Context, string) error { t.Fatal("usage limit cleared the pause"); return nil },
				ChatGPTTokenRejected: func(context.Context, string, bool) error { t.Fatal("usage limit refreshed credentials"); return nil },
				ChatGPTPlanRejected:  func(context.Context, string) error { t.Fatal("usage limit rejected plan eligibility"); return nil },
			})
			client.chatHTTP.Transport = retryRoundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})
			out, err := client.Chat(t.Context(), []Message{{Role: "user", Content: "check"}}, false)
			if out != "" || !errors.Is(err, ErrQuotaExhausted) || calls != 1 || pauses != 1 || pausedToken != "pinned-token" {
				t.Fatalf("usage limit: output=%q, err=%v, calls=%d, pauses=%d, token=%q", out, err, calls, pauses, pausedToken)
			}
		})
	}
}
