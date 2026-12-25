package companion

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
)

// textConfigChat answers TextConfig with one fixed result.
type textConfigChat struct {
	cfg llm.Config
	err error
}

func (c textConfigChat) SystemUserChat(context.Context, string, string) (string, error) {
	return "", errors.New("not used")
}

func (c textConfigChat) TextConfig(context.Context) (llm.Config, error) { return c.cfg, c.err }

// TestProviderSaysNoneOnlyForASuccessfulRead: the library switch tells an admin
// that no subtitle text leaves the server when the state is none. A failed or
// timed-out settings read and a selected ChatGPT account that is paused, signed
// out or ineligible must not read as none: recaps send as soon as the read
// succeeds or the pause lifts.
func TestProviderSaysNoneOnlyForASuccessfulRead(t *testing.T) {
	configured := llm.Config{BaseURL: "https://provider.example", ChatModel: "model"}
	for _, tc := range []struct {
		name string
		chat textConfigChat
		want Provider
	}{
		{"no provider selected", textConfigChat{}, Provider{State: ProviderNone}},
		{"provider selected and working", textConfigChat{cfg: configured}, Provider{State: ProviderSet, Usable: true}},
		{"settings read failed", textConfigChat{err: errors.New("read settings: connection refused")}, Provider{State: ProviderUnknown}},
		{"settings read timed out", textConfigChat{err: fmt.Errorf("read settings: %w", context.DeadlineExceeded)}, Provider{State: ProviderUnknown}},
		{"ChatGPT usage paused", textConfigChat{err: chatgpt.ErrUsageLimited}, Provider{State: ProviderSet}},
		{"ChatGPT needs sign-in", textConfigChat{err: fmt.Errorf("text config: %w", chatgpt.ErrSignInRequired)}, Provider{State: ProviderSet}},
		{"ChatGPT plan ineligible", textConfigChat{err: chatgpt.ErrPlanIneligible}, Provider{State: ProviderSet}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(Config{Chat: tc.chat})
			if got := svc.Provider(context.Background()); got != tc.want {
				t.Fatalf("Provider() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
