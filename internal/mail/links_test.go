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
		fallback string
		want     string
	}{
		{"public", linkSettings{keyPublicURL: "https://silo.example.com/"}, "", "https://silo.example.com"},
		{"private waits for confirmation", linkSettings{keyPublicURL: private}, "", ""},
		{"private confirmed", linkSettings{keyPublicURL: private, keyPublicURLPrivateConfirmed: private}, "", private},
		{"private kept from before", linkSettings{keyPublicURL: private, keyPublicURLPrivateKept: private + "/"}, "", private},
		{"confirmation for an earlier address", linkSettings{keyPublicURL: private, keyPublicURLPrivateConfirmed: "http://silo.local"}, "", ""},
		{"this machine", linkSettings{keyPublicURL: "http://localhost:8080", keyPublicURLPrivateConfirmed: "http://localhost:8080"}, "", ""},
		{"held address does not use the fallback", linkSettings{keyPublicURL: private}, "https://silo.example.com", ""},
		{"public fallback", linkSettings{}, "https://silo.example.com/", "https://silo.example.com"},
		{"private fallback", nil, private, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := AccountLinkBase(context.Background(), tc.settings, tc.fallback); got != tc.want {
				t.Fatalf("AccountLinkBase() = %q, want %q", got, tc.want)
			}
		})
	}
}
