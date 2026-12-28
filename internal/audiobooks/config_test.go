package audiobooks

import (
	"context"
	"errors"
	"testing"
)

// loginSettingsStore serves one stored value (or error) for every key.
type loginSettingsStore struct {
	value string
	err   error
}

func (s loginSettingsStore) Get(context.Context, string) (string, error) { return s.value, s.err }
func (loginSettingsStore) SetIfAbsent(context.Context, string, string) (bool, error) {
	return false, nil
}

// A settings read failure must not reopen login an operator turned off.
func TestStandaloneLoginEnabledReturnsReadError(t *testing.T) {
	wantErr := errors.New("settings unavailable")
	provider := &ABSConfigProvider{Settings: loginSettingsStore{err: wantErr}}
	enabled, err := provider.StandaloneLoginEnabled(t.Context())
	if !errors.Is(err, wantErr) {
		t.Fatalf("StandaloneLoginEnabled error = %v, want %v", err, wantErr)
	}
	if enabled {
		t.Fatal("StandaloneLoginEnabled reported enabled on a failed settings read")
	}
}

// refusingSettingsStore has no stored value and cannot store one.
type refusingSettingsStore struct {
	loginSettingsStore
	err error
}

func (s refusingSettingsStore) SetIfAbsent(context.Context, string, string) (bool, error) {
	return false, s.err
}

// A key that was never stored would sign tokens no other server accepts, and
// that this one refuses after a restart.
func TestJWTSecretRefusesAKeyItCannotStore(t *testing.T) {
	wantErr := errors.New("settings are read-only")
	provider := &ABSConfigProvider{Settings: refusingSettingsStore{err: wantErr}}
	if secret, err := provider.JWTSecret(t.Context()); !errors.Is(err, wantErr) || secret != nil {
		t.Fatalf("JWTSecret returned %d bytes, error %v; want no key and %v", len(secret), err, wantErr)
	}
}
