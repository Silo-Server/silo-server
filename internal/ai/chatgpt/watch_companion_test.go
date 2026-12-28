package chatgpt

import (
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

const companionProviders = `{"providers":[{"id":"openai","name":"OpenAI","type":"openai","base_url":"https://api.openai.com","api_key":"k"},{"id":"local","name":"Local","type":"custom","base_url":"http://ai.example.test","capabilities":["chat"]}]}`

func TestWatchCompanionTextConfig(t *testing.T) {
	shared := map[string]string{
		config.AIProvidersSettingKey: companionProviders, config.AITextProviderSettingKey: "openai",
		"ai.chat_model": "shared", "ai.reasoning_effort": "high", config.AIServiceTierSettingKey: "ultrafast",
	}
	type want struct{ model, effort, tier string }
	for _, tc := range []struct {
		name    string
		changes map[string]string
		want    want
	}{
		{"no model of its own uses the shared settings", map[string]string{
			config.WatchCompanionReasoningEffortSettingKey: "low", config.WatchCompanionServiceTierSettingKey: "priority",
		}, want{"shared", "high", "ultrafast"}},
		{"its own model brings its own effort and tier", map[string]string{
			config.WatchCompanionChatModelSettingKey: "own", config.WatchCompanionReasoningEffortSettingKey: "low", config.WatchCompanionServiceTierSettingKey: "priority",
		}, want{"own", "low", "priority"}},
		{"its own model inherits neither effort nor tier", map[string]string{
			config.WatchCompanionChatModelSettingKey: "own",
		}, want{"own", "", ""}},
		{"a tier is not sent to another provider", map[string]string{
			config.AITextProviderSettingKey: "local", config.WatchCompanionChatModelSettingKey: "own", config.WatchCompanionServiceTierSettingKey: "priority",
		}, want{"own", "", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, store := selectionFixture(t, shared)
			for key, value := range tc.changes {
				store.values[key] = value
			}
			got, err := s.WatchCompanionTextConfig(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if (want{got.ChatModel, got.ReasoningEffort, got.ServiceTier}) != tc.want || !got.TextConfigured() {
				t.Fatalf("companion config = %q %q %q, configured %v; want %+v", got.ChatModel, got.ReasoningEffort, got.ServiceTier, got.TextConfigured(), tc.want)
			}
			other, err := s.TextConfig(t.Context())
			if err != nil || other.ChatModel != "shared" || other.ReasoningEffort != "high" {
				t.Fatalf("shared config = %q %q, %v; the companion's model must not reach other features", other.ChatModel, other.ReasoningEffort, err)
			}
		})
	}
}

func TestChatGPTAccountMustOfferTheWatchCompanionModel(t *testing.T) {
	values := map[string]string{
		"ai.auth_mode": "chatgpt", "ai.chat_model": "gpt-6-luna",
		config.WatchCompanionChatModelSettingKey: "gpt-6-sol", config.WatchCompanionReasoningEffortSettingKey: "low",
	}
	s, store := selectionFixture(t, values)
	validation := &ModelValidation{clientID: "a", models: []Model{{ID: "gpt-6-luna"}}}
	if err := validation.Check(store.values, store.values); !errors.Is(err, ErrModelUnavailable) {
		t.Fatalf("save a model the account lacks = %v, want ErrModelUnavailable", err)
	}
	validation.models = append(validation.models, Model{ID: "gpt-6-sol"})
	if err := validation.Check(store.values, store.values); err != nil {
		t.Fatalf("save a model the account offers = %v", err)
	}

	// Activating an account without the model falls back to the shared one and
	// stores that, so later saves and calls do not fail on it.
	if _, err := s.mutateSettingsWithSnapshot(t.Context(), func(_ *credentials, v map[string]string) error {
		return reconcileModel(v, []Model{{ID: "gpt-6-luna"}})
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.WatchCompanionTextConfig(t.Context())
	if err != nil || got.ChatModel != "gpt-6-luna" || store.values[config.WatchCompanionReasoningEffortSettingKey] != "" {
		t.Fatalf("after activation model = %q, effort %q, %v", got.ChatModel, store.values[config.WatchCompanionReasoningEffortSettingKey], err)
	}
}
