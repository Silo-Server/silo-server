package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/config"
)

type signedOutChatGPTStore struct{}

func (signedOutChatGPTStore) Get(_ context.Context, key string) (string, error) {
	if key == adminAIAuthModeKey {
		return "chatgpt", nil
	}
	return "", nil
}

func (signedOutChatGPTStore) UpdateValueAtomic(context.Context, string, func(string) (string, error)) error {
	return errors.New("not used")
}

// Both settings writes validate through prepareAIModelValidation, so a key it
// ignores would save a companion model the ChatGPT account cannot run.
func TestWatchCompanionModelChangesAreCheckedAgainstTheChatGPTAccount(t *testing.T) {
	h := &AdminHandler{ChatGPT: chatgpt.NewService(signedOutChatGPTStore{})}
	for _, key := range []string{config.WatchCompanionChatModelSettingKey, config.WatchCompanionReasoningEffortSettingKey} {
		if _, err := h.prepareAIModelValidation(t.Context(), map[string]string{key: "low"}); err == nil {
			t.Errorf("change %s passed without a ChatGPT account to check it against", key)
		}
	}
}
