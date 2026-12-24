package handlers

import (
	"context"
	"sync"
	"testing"
	"time"
)

type serializedSettingsStore struct {
	mu sync.Mutex

	values map[string]string

	atomicCalls int
	active      int
	maxActive   int
	directSets  int
	directBatch int
}

func newSerializedSettingsStore(values map[string]string) *serializedSettingsStore {
	return &serializedSettingsStore{values: values}
}

func (s *serializedSettingsStore) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[key], nil
}

func (s *serializedSettingsStore) GetAll(context.Context) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneSettings(s.values), nil
}

func (s *serializedSettingsStore) Set(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.directSets++
	s.values[key] = value
	return nil
}

func (s *serializedSettingsStore) SetMany(_ context.Context, values map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.directBatch++
	for key, value := range values {
		s.values[key] = value
	}
	return nil
}

func (s *serializedSettingsStore) UpdateAtomic(
	_ context.Context,
	update func(current map[string]string) (map[string]string, error),
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.atomicCalls++
	s.active++
	if s.active > s.maxActive {
		s.maxActive = s.active
	}
	defer func() { s.active-- }()

	// Widen the race window: a handler that reads outside this capability would
	// allow both prospective snapshots to validate against the same state.
	time.Sleep(10 * time.Millisecond)
	writes, err := update(cloneSettings(s.values))
	if err != nil {
		return err
	}
	for key, value := range writes {
		s.values[key] = value
	}
	return nil
}

func cloneSettings(values map[string]string) map[string]string {
	cloned := make(map[string]string, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

// raceSaves runs two saves at once and reports how many were accepted and how
// many refused as invalid.
func raceSaves(t *testing.T, saves ...func() error) (accepted, refused int) {
	t.Helper()
	start := make(chan struct{})
	results := make(chan error, len(saves))
	for _, save := range saves {
		go func() {
			<-start
			results <- save()
		}()
	}
	close(start)
	for range saves {
		switch err := <-results; adminErrorStatus(err) {
		case 200:
			accepted++
		case 400:
			refused++
		default:
			t.Fatalf("unexpected result: %v", err)
		}
	}
	return accepted, refused
}

// Two saves that are each valid but invalid together run one at a time, so
// the second sees the first and is refused.
func TestAdminSettingsAtomicUpdateSerializesCrossFieldValidation(t *testing.T) {
	store := newSerializedSettingsStore(map[string]string{
		"auth.access_token_expiry":  "8h",
		"auth.refresh_token_expiry": "30d",
	})
	handler := &AdminHandler{SettingsRepo: store}

	accepted, refused := raceSaves(t,
		func() error { return saveAdminSetting(t, handler, "auth.access_token_expiry", "48h", false) },
		func() error { return saveAdminSetting(t, handler, "auth.refresh_token_expiry", "24h", false) },
	)
	if accepted != 1 || refused != 1 {
		t.Fatalf("accepted %d refused %d, want one of each", accepted, refused)
	}
	current, _ := store.GetAll(t.Context())
	if err := validateProspectiveAdminSettings(current, false); err != nil {
		t.Fatalf("serialized final settings are invalid: %v; values=%#v", err, current)
	}
	if store.atomicCalls != 2 || store.maxActive != 1 {
		t.Fatalf("atomic calls=%d max active=%d, want 2 and 1", store.atomicCalls, store.maxActive)
	}
}
