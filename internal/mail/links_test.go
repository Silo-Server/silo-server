package mail

import (
	"context"
	"errors"
	"testing"
)

type linkSettings map[string]string

func (s linkSettings) Get(_ context.Context, key string) (string, error) {
	value, ok := s[key]
	if !ok {
		return "", errors.New("unreadable")
	}
	return value, nil
}

func TestAccountLinkBase(t *testing.T) {
	const private = "http://192.168.1.20:8080"
	tests := []struct {
		name     string
		settings SettingReader
		want     string
	}{
		{"public", linkSettings{keyPublicURL: "https://silo.example.com/"}, "https://silo.example.com"},
		{"private waits for confirmation", linkSettings{keyPublicURL: private}, ""},
		{"private confirmed", linkSettings{keyPublicURL: private, keyPublicURLPrivateConfirmed: private}, private},
		{"private kept from before", linkSettings{keyPublicURL: private, keyPublicURLPrivateKept: private + "/"}, private},
		{"confirmation for an earlier address", linkSettings{keyPublicURL: private, keyPublicURLPrivateConfirmed: "http://silo.local"}, ""},
		{"not set", linkSettings{keyPublicURL: ""}, ""},
		{"no settings", nil, ""},
		{"this machine", linkSettings{keyPublicURL: "http://localhost:8080", keyPublicURLPrivateConfirmed: "http://localhost:8080"}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := AccountLinkBase(context.Background(), tc.settings); got != tc.want {
				t.Fatalf("AccountLinkBase() = %q, want %q", got, tc.want)
			}
		})
	}
}

// Clearing the address stops links at once, without a restart.
func TestAccountLinkBaseFollowsAClearedAddress(t *testing.T) {
	settings := linkSettings{keyPublicURL: "https://silo.example.com"}
	if got := AccountLinkBase(t.Context(), settings); got == "" {
		t.Fatal("no link base with an address set")
	}
	settings[keyPublicURL] = ""
	if got := AccountLinkBase(t.Context(), settings); got != "" {
		t.Fatalf("AccountLinkBase() = %q after clearing the address", got)
	}
}
