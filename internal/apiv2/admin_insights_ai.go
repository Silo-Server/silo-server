package apiv2

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/usage"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

type AdminInsightsAIInput struct {
	Range    string `query:"range" enum:"7d,30d,90d,1y,all,custom" default:"30d" doc:"Preset time window or custom"`
	FromDate string `query:"from_date" format:"date" doc:"Inclusive local start date (YYYY-MM-DD in tz), required when range=custom"`
	ToDate   string `query:"to_date" format:"date" doc:"Inclusive local end date (YYYY-MM-DD in tz), required when range=custom"`
	TZ       string `query:"tz" maxLength:"128" default:"UTC" doc:"IANA timezone identifier"`
	Refresh  bool   `query:"refresh" default:"false" doc:"Accepted for parity with the other Insights reads; AI usage is never cached"`
}

// AdminInsightsAIUsage is usage summed over a set of answered provider requests.
type AdminInsightsAIUsage struct {
	Requests          int64   `json:"requests" doc:"Provider requests answered, retries of a rejected answer included."`
	InputTokens       int64   `json:"input_tokens" doc:"Input tokens, cached input included."`
	CachedInputTokens int64   `json:"cached_input_tokens" doc:"Input tokens the provider served from its prompt cache."`
	OutputTokens      int64   `json:"output_tokens" doc:"Output tokens, reasoning tokens included."`
	TotalTokens       int64   `json:"total_tokens" doc:"input_tokens plus output_tokens."`
	AudioSeconds      float64 `json:"audio_seconds" doc:"Seconds of audio transcribed; speech models report audio instead of tokens."`
}

type AdminInsightsAIModel struct {
	AdminInsightsAIUsage
	Key          string `json:"key" doc:"Identifies the provider's model in points[].tokens_by_model."`
	ProviderID   string `json:"provider_id" doc:"AI provider the requests went to; \"chatgpt\" for a connected ChatGPT plan."`
	ProviderName string `json:"provider_name" doc:"The provider's current name; empty once the provider is removed."`
	ProviderType string `json:"provider_type" doc:"The provider's type, such as openai or ollama; empty once the provider is removed."`
	Model        string `json:"model"`
}

type AdminInsightsAIFeature struct {
	AdminInsightsAIUsage
	Feature string   `json:"feature" enum:"subtitle_translation,metadata_translation,transcription,embeddings,dialogue_recap,dialogue_ask,other" doc:"The Silo feature that made the requests."`
	Models  []string `json:"models" doc:"Models that served the feature, most tokens first."`
}

type AdminInsightsAIPoint struct {
	Date            string           `json:"date" format:"date" doc:"UTC calendar day (YYYY-MM-DD)"`
	InputTokens     int64            `json:"input_tokens"`
	OutputTokens    int64            `json:"output_tokens"`
	TokensByModel   map[string]int64 `json:"tokens_by_model" doc:"Input plus output tokens keyed by models[].key."`
	TokensByFeature map[string]int64 `json:"tokens_by_feature" doc:"Input plus output tokens keyed by features[].feature."`
}

type AdminInsightsAI struct {
	From          Instant                  `json:"from" doc:"Start of the first UTC day read; usage is kept per UTC day, so a window in another timezone reads the UTC days it covers by date."`
	To            Instant                  `json:"to" doc:"End of the window: now, or for range=custom the exclusive end of the last UTC day read."`
	TrackingSince *string                  `json:"tracking_since" nullable:"true" format:"date" doc:"First UTC day (YYYY-MM-DD) Silo counted AI usage, or null when unknown. Earlier requests were not recorded."`
	Summary       AdminInsightsAIUsage     `json:"summary" doc:"Window-wide totals."`
	Models        []AdminInsightsAIModel   `json:"models" doc:"Per-model totals, most tokens first, then most audio."`
	Features      []AdminInsightsAIFeature `json:"features" doc:"Per-feature totals, most tokens first, then most audio."`
	Points        []AdminInsightsAIPoint   `json:"points" doc:"Daily UTC usage in ascending date order; days without usage are omitted."`
}

type AdminInsightsAIOutput struct {
	Body AdminInsightsAI
}

func registerAdminInsightsAI(reg *Registry) {
	Register(reg, insightsOp("ai", "getAdminInsightsAI", "Read AI token and transcribed-audio usage per provider model, Silo feature and UTC day."), func(ctx context.Context, in *AdminInsightsAIInput) (*AdminInsightsAIOutput, error) {
		if reg.deps.AdminInsights == nil {
			return nil, unavailable("insights")
		}
		res, err := reg.deps.AdminInsights.ReadAdminInsightsAI(ctx, handlers.AdminInsightsAIQuery{
			Range: in.Range, FromDate: in.FromDate, ToDate: in.ToDate, TZ: in.TZ,
		})
		if err != nil || res == nil {
			return nil, adminInsightsProblem(err)
		}
		return &AdminInsightsAIOutput{Body: adminInsightsAIOf(res)}, nil
	})
}

func aiUsageOf(t usage.Totals) AdminInsightsAIUsage {
	return AdminInsightsAIUsage{
		Requests: t.Requests, InputTokens: t.InputTokens, CachedInputTokens: t.CachedInputTokens,
		OutputTokens: t.OutputTokens, TotalTokens: t.Tokens(), AudioSeconds: t.AudioSeconds,
	}
}

func adminInsightsAIOf(res *handlers.AdminInsightsAI) AdminInsightsAI {
	r := res.Report
	body := AdminInsightsAI{
		From: NewInstant(res.From), To: NewInstant(res.To), TrackingSince: utcDateOf(res.TrackingSince),
		Summary:  aiUsageOf(r.Summary),
		Models:   make([]AdminInsightsAIModel, 0, len(r.Models)),
		Features: make([]AdminInsightsAIFeature, 0, len(r.Features)),
		Points:   make([]AdminInsightsAIPoint, 0, len(r.Points)),
	}
	for _, m := range r.Models {
		provider := res.Providers[m.ProviderID]
		body.Models = append(body.Models, AdminInsightsAIModel{
			AdminInsightsAIUsage: aiUsageOf(m.Totals), Key: usage.ModelKey(m.ProviderID, m.Model),
			ProviderID: m.ProviderID, ProviderName: provider.Name, ProviderType: provider.Type, Model: m.Model,
		})
	}
	for _, f := range r.Features {
		body.Features = append(body.Features, AdminInsightsAIFeature{AdminInsightsAIUsage: aiUsageOf(f.Totals), Feature: string(f.Feature), Models: f.Models})
	}
	for _, p := range r.Points {
		byFeature := make(map[string]int64, len(p.TokensByFeature))
		for f, n := range p.TokensByFeature {
			byFeature[string(f)] = n
		}
		body.Points = append(body.Points, AdminInsightsAIPoint{
			Date: p.Date, InputTokens: p.InputTokens, OutputTokens: p.OutputTokens,
			TokensByModel: p.TokensByModel, TokensByFeature: byFeature,
		})
	}
	return body
}

// utcDateOf is t's UTC calendar day, or nil when t is.
func utcDateOf(t *time.Time) *string {
	if t == nil {
		return nil
	}
	day := t.UTC().Format(time.DateOnly)
	return &day
}
