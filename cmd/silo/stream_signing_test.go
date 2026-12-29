package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
)

// signingStore is an in-memory server_settings row store with the
// conditional and locked writes the stream signing keys use.
type signingStore struct {
	mu     sync.Mutex
	value  string
	writes int
	err    error
}

func (s *signingStore) Get(context.Context, string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.value, s.err
}

func (s *signingStore) SetIfAbsent(_ context.Context, _, value string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil || s.value != "" {
		return false, s.err
	}
	s.value, s.writes = value, s.writes+1
	return true, nil
}

func (s *signingStore) UpdateValueAtomic(_ context.Context, _ string, update func(string) (string, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	value, err := update(s.value)
	if err != nil {
		return err
	}
	if value != s.value {
		s.value, s.writes = value, s.writes+1
	}
	return nil
}

type signingKeeperFixture struct {
	store     *signingStore
	announced int
	now       time.Time
}

func (f *signingKeeperFixture) keeper(primary bool) *streamSigningKeeper {
	return &streamSigningKeeper{
		tokens:   auth.NewStreamTokens(func() string { return "keeper-secret" }, nil),
		store:    f.store,
		primary:  primary,
		announce: func(context.Context) { f.announced++ },
		now:      func() time.Time { return f.now },
	}
}

// The primary applies the rotation steps that are due and announces them;
// the other servers follow on their next read.
func TestStreamSigningKeeperAdvancesARotation(t *testing.T) {
	f := &signingKeeperFixture{store: &signingStore{}, now: time.Now()}
	primary, frontend := f.keeper(true), f.keeper(false)
	ctx := t.Context()
	for _, keeper := range []*streamSigningKeeper{primary, frontend} {
		if err := keeper.pass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	first := primary.tokens.PublicKeys()[0].ID

	if _, _, err := auth.BeginStreamSigningRotation(ctx, f.store, f.now); err != nil {
		t.Fatal(err)
	}
	if err := frontend.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := frontend.tokens.PublicKeys(); len(got) != 2 || !got[0].NotAfter.IsZero() {
		t.Fatalf("frontend keys while the new key is only published = %+v, want both, neither retiring", got)
	}

	f.now = f.now.Add(auth.StreamSigningPublishLead)
	announced := f.announced
	if err := primary.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if f.announced != announced+1 {
		t.Fatalf("announcements = %d, want one for the activation", f.announced-announced)
	}
	if err := frontend.pass(ctx); err != nil {
		t.Fatal(err)
	}
	for name, keeper := range map[string]*streamSigningKeeper{"primary": primary, "frontend": frontend} {
		got := keeper.tokens.PublicKeys()
		if len(got) != 2 || got[0].ID != first || got[0].NotAfter.IsZero() || !got[1].NotAfter.IsZero() {
			t.Fatalf("%s keys after the activation = %+v, want the first key retiring and the new one signing", name, got)
		}
	}
}

// A store that cannot be read leaves a server with the keys it last read.
func TestStreamSigningKeeperKeepsItsKeysThroughAStoreFailure(t *testing.T) {
	f := &signingKeeperFixture{store: &signingStore{}, now: time.Now()}
	primary := f.keeper(true)
	if err := primary.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.store.err = errors.New("postgres: connection refused")
	if err := primary.pass(t.Context()); err == nil {
		t.Fatal("a failed read was not reported")
	}
	if len(primary.tokens.PublicKeys()) != 1 {
		t.Fatal("a failed read dropped the keys the server held")
	}
}
