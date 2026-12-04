package llm

import (
	"context"
	"encoding/json"

	"github.com/Silo-Server/silo-server/internal/ai/usage"
)

// SetUsageRecorder installs the recorder every answered request reports to.
// Call it before the client serves requests; nil records nothing.
func (c *Client) SetUsageRecorder(r usage.Recorder) {
	c.usage = r
}

// apiUsage reads the token counts of both OpenAI wire formats: Chat
// Completions (prompt/completion) and Responses (input/output), which
// transcription models also use. A response carries one set or neither.
type apiUsage struct {
	PromptTokens     usage.Count `json:"prompt_tokens"`
	CompletionTokens usage.Count `json:"completion_tokens"`
	PromptDetails    struct {
		CachedTokens usage.Count `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokens  usage.Count `json:"input_tokens"`
	OutputTokens usage.Count `json:"output_tokens"`
	InputDetails struct {
		CachedTokens usage.Count `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	// Seconds is the audio length a duration-billed transcription model reports.
	Seconds float64 `json:"seconds"`
}

// meter names where a request's usage is filed.
type meter struct {
	providerID string
	model      string
	feature    usage.Feature
}

func textMeter(ctx context.Context, cfg Config) meter {
	providerID := cfg.ProviderID
	if cfg.AuthMode == AuthModeChatGPT {
		providerID = usage.ChatGPTProviderID
	}
	return meter{providerID: providerID, model: cfg.ChatModel, feature: usage.FeatureFrom(ctx)}
}

// recordBody files one 200 attempt from its JSON response body.
func (c *Client) recordBody(ctx context.Context, m meter, body []byte, parseErr error) {
	if c.usage == nil {
		return
	}
	var envelope struct {
		Usage    apiUsage `json:"usage"`
		Duration float64  `json:"duration"`
	}
	_ = json.Unmarshal(body, &envelope)
	if envelope.Duration == 0 {
		envelope.Duration = envelope.Usage.Seconds
	}
	c.record(ctx, m, envelope.Usage, envelope.Duration, parseErr)
}

// record files one 200 attempt. It counts when Silo used the reply or the
// provider reported usage for it; a refusal inside a 200 (an error object, a
// failed stream event) bills nothing and is left out, like a 4xx. A usable
// reply without usage, as some local servers send, still counts.
func (c *Client) record(ctx context.Context, m meter, u apiUsage, audioSeconds float64, parseErr error) {
	if c.usage == nil || (parseErr != nil && u == (apiUsage{}) && audioSeconds == 0) {
		return
	}
	c.usage.Record(ctx, usage.Usage{
		ProviderID:        m.providerID,
		Model:             m.model,
		Feature:           m.feature,
		InputTokens:       int64(u.PromptTokens + u.InputTokens),
		CachedInputTokens: int64(u.PromptDetails.CachedTokens + u.InputDetails.CachedTokens),
		OutputTokens:      int64(u.CompletionTokens + u.OutputTokens),
		AudioSeconds:      audioSeconds,
	})
}
