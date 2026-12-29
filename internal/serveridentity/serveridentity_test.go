package serveridentity

import (
	"context"
	"sync"
	"testing"
)

type memStore struct {
	mu     sync.Mutex
	values map[string]string
	getErr error
	sets   int
}

func (m *memStore) Get(_ context.Context, key string) (string, error) {
	if m.getErr != nil {
		return "", m.getErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.values[key], nil
}

func (m *memStore) Set(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values == nil {
		m.values = map[string]string{}
	}
	m.values[key] = value
	m.sets++
	return nil
}

// conditionalMemStore adds the insert-if-absent surface the Postgres repo has.
type conditionalMemStore struct{ memStore }

func (m *conditionalMemStore) SetIfAbsent(_ context.Context, key, value string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values == nil {
		m.values = map[string]string{}
	}
	if m.values[key] != "" {
		return false, nil
	}
	m.values[key] = value
	m.sets++
	return true, nil
}

func TestEnsureConcurrentProcessesConverge(t *testing.T) {
	store := &conditionalMemStore{}
	const n = 32
	ids := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := Ensure(context.Background(), store)
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = id
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("processes disagree: %q vs %q", id, ids[0])
		}
	}
	if store.sets != 1 {
		t.Fatalf("sets = %d, want exactly one winner", store.sets)
	}
}
