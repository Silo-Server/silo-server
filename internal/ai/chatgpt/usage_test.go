package chatgpt

import (
	"context"
	"errors"
	"testing"
)

func TestUsagePauseBlocksReadinessAndPinnedRequestsUntilExplicitCheck(t *testing.T) {
	s, store := selectionFixture(t, map[string]string{"ai.auth_mode": "chatgpt", "ai.chat_model": "gpt-6-luna"})
	cfg, err := s.TextConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChatGPTUsageLimited == nil || cfg.ChatGPTUsageVerified != nil {
		t.Fatal("ordinary requests must pause usage without resuming it")
	}
	source, err := cfg.ChatGPTTokenSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := cfg.ChatGPTUsageLimited(ctx, "a-token"); err != nil {
		t.Fatal(err)
	}
	state, err := s.Status(t.Context())
	if err != nil || state.ActiveClientID != "a" || state.Accounts[0].Connected || !state.Accounts[0].UsageLimited || state.Accounts[0].NeedsLogin || !state.Accounts[1].Connected {
		t.Fatalf("pause status: %+v, %v", state, err)
	}
	if a := stored(t, store).Accounts[0]; a.RefreshToken != "a-refresh" || a.AccessToken != "a-token" {
		t.Fatal("usage pause discarded credentials")
	}
	for name, check := range map[string]func() error{
		"readiness":      func() error { _, err := s.TextConfig(t.Context()); return err },
		"fresh source":   func() error { _, err := s.TokenSource(t.Context()); return err },
		"pinned source":  func() error { _, err := source(t.Context()); return err },
		"ordinary token": func() error { _, err := s.BearerToken(t.Context()); return err },
	} {
		t.Run(name, func(t *testing.T) {
			if err := check(); !errors.Is(err, ErrUsageLimited) {
				t.Fatalf("pause ignored: %v", err)
			}
		})
	}
	checkCfg, err := s.CheckTextConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	check, err := checkCfg.ChatGPTTokenSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if token, err := check(t.Context()); err != nil || token != "a-token" {
		t.Fatalf("explicit check cannot recheck usage: %q, %v", token, err)
	}
	if _, err := source(t.Context()); !errors.Is(err, ErrUsageLimited) {
		t.Fatal("fetching a check token cleared pause")
	}
	if err := checkCfg.ChatGPTUsageVerified(t.Context(), "a-token"); err != nil {
		t.Fatal(err)
	}
	if token, err := source(t.Context()); err != nil || token != "a-token" {
		t.Fatalf("explicit success did not resume: %q, %v", token, err)
	}
	if _, err := s.TextConfig(t.Context()); err != nil {
		t.Fatalf("readiness did not resume: %v", err)
	}
	if err := s.RejectUsageToken(t.Context(), "a-token"); err != nil {
		t.Fatal(err)
	}
	store.values[authModeSetting] = "api_key"
	store.values["ai.providers"] = `{"version":1,"providers":[{"id":"api","type":"custom","name":"API","base_url":"https://api.example.test","capabilities":["chat"]}]}`
	store.values["ai.text_provider_id"] = "api"
	apiConfig, err := s.TextConfig(t.Context())
	if err != nil || !apiConfig.TextConfigured() || apiConfig.ChatGPTUsageLimited != nil || apiConfig.ChatGPTUsageVerified != nil || apiConfig.ChatGPTTokenSource != nil {
		t.Fatalf("pause affected API-key provider: %+v, %v", apiConfig, err)
	}
}
