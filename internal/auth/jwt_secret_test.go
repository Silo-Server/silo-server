package auth

import (
	"context"
	"sync"
	"testing"
)

// secretStore is an in-memory server_settings. SetIfAbsent writes only over
// an empty string, as ServerSettingsRepo's conditional upsert does; a stored
// whitespace value is ciphertext there, so it does not count as empty.
type secretStore struct {
	mu     sync.Mutex
	values map[string]string
	writes int
	// dropWrites makes writes succeed without storing anything.
	dropWrites bool
}

func (s *secretStore) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[key], nil
}

// UpdateValueAtomic runs update on the current value under the store's lock,
// as ServerSettingsRepo does under its key lock. Writing back the same value
// does not count as a write.
func (s *secretStore) UpdateValueAtomic(_ context.Context, key string, update func(string) (string, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, err := update(s.values[key])
	if err != nil {
		return err
	}
	if value != s.values[key] {
		s.store(key, value)
	}
	return nil
}

func (s *secretStore) SetIfAbsent(_ context.Context, key, value string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values[key] != "" {
		return false, nil
	}
	s.store(key, value)
	return true, nil
}

func (s *secretStore) store(key, value string) {
	s.writes++
	if s.dropWrites {
		return
	}
	if s.values == nil {
		s.values = map[string]string{}
	}
	s.values[key] = value
}

func TestEnsureJWTSecret(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stored     string
		dropWrites bool
		wantKept   bool
		wantErr    bool
	}{
		{name: "keeps a stored secret", stored: "existing-secret", wantKept: true},
		{name: "replaces a whitespace-only secret", stored: "  \n"},
		{name: "fails when the stored value stays empty", dropWrites: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &secretStore{values: map[string]string{JWTSecretSettingKey: tc.stored}, dropWrites: tc.dropWrites}
			secret, err := EnsureJWTSecret(t.Context(), store)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("secret %q, want an error", secret)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantKept {
				if secret != tc.stored || store.writes != 0 {
					t.Fatalf("secret %q after %d writes, want %q kept", secret, store.writes, tc.stored)
				}
				return
			}
			if secret == tc.stored || secret != store.values[JWTSecretSettingKey] || store.writes != 1 {
				t.Fatalf("secret %q, stored %q after %d writes; want one new secret", secret, store.values[JWTSecretSettingKey], store.writes)
			}
		})
	}
}
