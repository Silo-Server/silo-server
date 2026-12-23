package chatgpt

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"
)

func (m *memoryStore) GetMany(_ context.Context, keys ...string) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	values := make(map[string]string, len(keys))
	for _, key := range keys {
		if value, ok := m.values[key]; ok {
			values[key] = value
		}
	}
	return values, nil
}

func (m *memoryStore) UpdateValueAndSettingsAtomic(ctx context.Context, _ string, update func(map[string]string) (map[string]string, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failNext {
		m.failNext = false
		return errors.New("simulated interrupted commit")
	}
	writes, err := update(maps.Clone(m.values))
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	maps.Copy(m.values, writes)
	return nil
}

func selectionFixture(t *testing.T, values map[string]string) (*Service, *memoryStore) {
	t.Helper()
	store := &memoryStore{values: maps.Clone(values)}
	save(t, store, credentials{Active: "a", Accounts: []account{
		{ClientID: "a", AccessToken: "a-token", RefreshToken: "a-refresh", ExpiresAt: time.Now().Add(time.Hour)},
		{ClientID: "b", AccessToken: "b-token", RefreshToken: "b-refresh", ExpiresAt: time.Now().Add(time.Hour)},
	}})
	return NewService(store), store
}
