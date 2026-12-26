// Package usage counts the tokens and audio Silo's AI features consume, so
// administrators can see what each provider, model and feature uses.
// Requests are counted as they are answered, retries included: a provider
// bills an answer Silo rejects (malformed JSON, an empty reply) like any other.
package usage

import (
	"context"
	"encoding/json"
	"math"
)

// Feature names the Silo feature that made an AI request.
type Feature string

const (
	FeatureSubtitleTranslation Feature = "subtitle_translation"
	FeatureMetadataTranslation Feature = "metadata_translation"
	FeatureTranscription       Feature = "transcription"
	FeatureEmbeddings          Feature = "embeddings"
	FeatureDialogueRecap       Feature = "dialogue_recap"
	FeatureDialogueAsk         Feature = "dialogue_ask"
	// FeatureOther is a request whose caller named no feature.
	FeatureOther Feature = "other"
)

// ChatGPTProviderID stands in for the provider of requests a connected
// ChatGPT plan answers; the plan is not an entry in the provider registry.
const ChatGPTProviderID = "chatgpt"

// Usage is what one answered provider request consumed.
type Usage struct {
	// ProviderID is the AI provider registry entry the request went to.
	ProviderID string
	Model      string
	Feature    Feature
	// InputTokens includes CachedInputTokens; OutputTokens includes any
	// reasoning tokens, as providers report them.
	InputTokens       int64
	CachedInputTokens int64
	OutputTokens      int64
	// AudioSeconds is the transcribed audio length; speech models report
	// it instead of tokens.
	AudioSeconds float64
}

// Count is a token count read from a provider reply. It reads leniently: a
// fractional count is truncated, and a value that isn't a number reads as
// zero, so an odd usage field never fails the reply it rides on.
type Count int64

// UnmarshalJSON implements json.Unmarshaler and never fails.
func (c *Count) UnmarshalJSON(b []byte) error {
	*c = 0
	var f float64
	if err := json.Unmarshal(b, &f); err == nil && f >= 0 && f < math.MaxInt64 {
		*c = Count(f)
	}
	return nil
}

// Recorder stores usage. Recording is best effort: a failure is the
// recorder's to log and never fails the request that consumed it.
type Recorder interface {
	Record(ctx context.Context, u Usage)
}

type featureKey struct{}

// WithFeature tags the AI requests made with ctx as coming from feature.
func WithFeature(ctx context.Context, feature Feature) context.Context {
	return context.WithValue(ctx, featureKey{}, feature)
}

// FeatureFrom returns the feature ctx was tagged with, or FeatureOther.
func FeatureFrom(ctx context.Context) Feature {
	if f, ok := ctx.Value(featureKey{}).(Feature); ok && f != "" {
		return f
	}
	return FeatureOther
}
