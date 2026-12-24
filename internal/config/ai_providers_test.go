package config

import (
	"maps"
	"testing"
)

type convertedEndpoint struct{ baseURL, key string }

type aiConversionCase struct {
	name                     string
	stored                   map[string]string
	text, speech, embeddings convertedEndpoint
	embeddingModel           string
	providers                int
	speechCustomAdded        bool
}

// aiConversionCases pair legacy settings with the endpoint and key each job
// resolved to under them.
var aiConversionCases = []aiConversionCase{
	{name: "fresh install", stored: map[string]string{}},
	{
		name:      "OpenAI key on the default endpoint also serves speech",
		stored:    map[string]string{"ai.api_key": "sk-text"},
		text:      convertedEndpoint{"https://api.openai.com", "sk-text"},
		speech:    convertedEndpoint{"https://api.openai.com", "sk-text"},
		providers: 1,
	},
	{
		name: "custom endpoint transcribing against the text endpoint",
		stored: map[string]string{
			"ai.base_url": "http://llama.lan:8080", "subtitle_ai.transcribe_enabled": "true",
		},
		text:              convertedEndpoint{"http://llama.lan:8080", ""},
		speech:            convertedEndpoint{"http://llama.lan:8080", ""},
		providers:         1,
		speechCustomAdded: true,
	},
	{
		name: "separate speech endpoint with its own key",
		stored: map[string]string{
			"ai.api_key": "sk-text", "ai.asr_base_url": "https://api.groq.com/openai", "ai.asr_api_key": "gsk-speech",
		},
		text:      convertedEndpoint{"https://api.openai.com", "sk-text"},
		speech:    convertedEndpoint{"https://api.groq.com/openai", "gsk-speech"},
		providers: 2,
	},
	{
		name: "speech endpoint borrowing the text key",
		stored: map[string]string{
			"ai.base_url": "https://gateway.example.test", "ai.api_key": "shared", "ai.asr_base_url": "http://speaches:8000",
		},
		text:      convertedEndpoint{"https://gateway.example.test", "shared"},
		speech:    convertedEndpoint{"http://speaches:8000", "shared"},
		providers: 2,
	},
	{
		// The chat client adds /v1 to a base URL without it, so both are one
		// OpenRouter endpoint and one provider when the key is shared.
		name: "OpenRouter text without /v1 and speech with it",
		stored: map[string]string{
			"subtitle_ai.base_url": "https://openrouter.ai/api", "subtitle_ai.api_key": "or-key",
			"ai.asr_base_url": "https://openrouter.ai/api/v1", "ai.asr_api_key": "or-key",
		},
		text:      convertedEndpoint{"https://openrouter.ai/api/v1", "or-key"},
		speech:    convertedEndpoint{"https://openrouter.ai/api/v1", "or-key"},
		providers: 1,
	},
	{
		name:   "default endpoint saved without a key never worked",
		stored: map[string]string{"ai.base_url": "https://api.openai.com"},
	},
	{
		name: "Gemini text and embeddings with one key share a provider",
		stored: map[string]string{
			"ai.base_url": "https://generativelanguage.googleapis.com/v1beta/openai", "ai.api_key": "g-key",
			"recommendations.embedding_base_url": "https://generativelanguage.googleapis.com", "recommendations.embedding_auth_token": "g-key",
			"recommendations.embedding_model": "gemini-embedding-001",
		},
		text:           convertedEndpoint{"https://generativelanguage.googleapis.com/v1beta/openai", "g-key"},
		embeddings:     convertedEndpoint{"https://generativelanguage.googleapis.com", "g-key"},
		embeddingModel: "gemini-embedding-001",
		providers:      1,
	},
	{
		name: "OpenAI-only embedding keys from an earlier build",
		stored: map[string]string{
			"recommendations.embedding_provider": "openai", "recommendations.openai_api_key": "sk-embed",
		},
		embeddings:     convertedEndpoint{"https://api.openai.com", "sk-embed"},
		embeddingModel: "text-embedding-3-small",
		providers:      1,
	},
	{
		name:           "recommendations that ran on the built-in Ollama default",
		stored:         map[string]string{"recommendations.enabled": "true"},
		embeddings:     convertedEndpoint{"http://ollama:11434", ""},
		embeddingModel: "all-minilm",
		providers:      1,
	},
}

// The conversion must leave every job on the endpoint and key the legacy
// settings gave it, so an upgrade changes nothing an administrator can see.
func TestPlanAIProviderConversionKeepsEachJobOnItsEndpoint(t *testing.T) {
	for _, test := range aiConversionCases {
		t.Run(test.name, func(t *testing.T) { checkAIConversion(t, test) })
	}
}

func checkAIConversion(t *testing.T, test aiConversionCase) {
	t.Helper()
	writes, _, err := PlanAIProviderConversion(test.stored)
	if err != nil {
		t.Fatal(err)
	}
	converted := maps.Clone(test.stored)
	maps.Copy(converted, writes)
	if err := ValidateAdminSettings(converted); err != nil {
		t.Fatalf("converted settings do not validate: %v", err)
	}
	cfg, err := LoadFromDB(converted)
	if err != nil {
		t.Fatal(err)
	}
	if got := (convertedEndpoint{cfg.AI.BaseURL, cfg.AI.APIKey}); got != test.text {
		t.Errorf("text = %+v, want %+v", got, test.text)
	}
	if got := (convertedEndpoint{cfg.AI.ASRBaseURL, cfg.AI.ASRAPIKey}); got != test.speech {
		t.Errorf("speech = %+v, want %+v", got, test.speech)
	}
	if got := (convertedEndpoint{cfg.Recommendations.EmbeddingBaseURL, cfg.Recommendations.EmbeddingAuthToken}); got != test.embeddings {
		t.Errorf("embeddings = %+v, want %+v", got, test.embeddings)
	}
	if test.embeddings.baseURL != "" && cfg.Recommendations.EmbeddingModel != test.embeddingModel {
		t.Errorf("embedding model = %q, want %q", cfg.Recommendations.EmbeddingModel, test.embeddingModel)
	}
	registry, err := ParseAIProviderRegistry(converted[AIProvidersSettingKey])
	if err != nil || registry.Version != aiProvidersVersion || len(registry.Providers) != test.providers {
		t.Fatalf("registry = %+v, %v; want %d providers at version %d", registry, err, test.providers, aiProvidersVersion)
	}
	if err := registry.Validate(); err != nil {
		t.Fatalf("converted registry does not validate: %v", err)
	}
	if test.speechCustomAdded {
		provider, _ := registry.Find(cfg.AI.SpeechProviderID)
		if provider.Type != AIProviderCustom || !provider.Supports(AICapabilitySpeech) {
			t.Fatalf("speech provider = %+v", provider)
		}
	}
	again, _, err := PlanAIProviderConversion(converted)
	if err != nil || again != nil {
		t.Fatalf("second conversion = %v, %v; want nothing to do", again, err)
	}
}
