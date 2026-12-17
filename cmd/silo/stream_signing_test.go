package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/cache"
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
	store      *signingStore
	keyedProxy bool
	announced  int
	now        time.Time
}

func (f *signingKeeperFixture) keeper(primary bool) *streamSigningKeeper {
	return &streamSigningKeeper{
		tokens:     auth.NewStreamTokens(func() string { return "keeper-secret" }, nil),
		store:      f.store,
		primary:    primary,
		keyedProxy: func() bool { return f.keyedProxy },
		announce:   func(context.Context) { f.announced++ },
		now:        func() time.Time { return f.now },
	}
}

// The row is created the first time a proxy holds a node key of its own, by
// the primary alone, and every API server reads it from then on. A
// deployment whose proxies all work from the database never has it.
func TestStreamSigningKeysAreCreatedWhenAProxyNeedsThem(t *testing.T) {
	f := &signingKeeperFixture{store: &signingStore{}, now: time.Now()}
	primary, frontend := f.keeper(true), f.keeper(false)
	ctx := t.Context()

	for range 2 {
		if err := primary.pass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if f.store.writes != 0 || f.announced != 0 || primary.tokens.PublicKeys() != nil {
		t.Fatalf("writes=%d announced=%d keys=%d with no keyed proxy, want nothing created", f.store.writes, f.announced, len(primary.tokens.PublicKeys()))
	}

	// A frontend never creates them, even once a proxy needs them.
	f.keyedProxy = true
	if err := frontend.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if f.store.writes != 0 || frontend.tokens.PublicKeys() != nil {
		t.Fatal("a frontend created the stream signing keys")
	}

	if err := primary.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if f.store.writes != 1 || f.announced != 1 || len(primary.tokens.PublicKeys()) != 1 {
		t.Fatalf("writes=%d announced=%d keys=%d after a proxy took a key, want one of each", f.store.writes, f.announced, len(primary.tokens.PublicKeys()))
	}
	if err := frontend.pass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := frontend.tokens.PublicKeys(); len(got) != 1 || got[0].ID != primary.tokens.PublicKeys()[0].ID {
		t.Fatal("the frontend does not hold the keys the primary stored")
	}

	// The usual pass writes and announces nothing, and the keys stay when
	// the last keyed proxy is gone: tokens signed with them are still out.
	f.keyedProxy = false
	for _, keeper := range []*streamSigningKeeper{primary, frontend, primary} {
		if err := keeper.pass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if f.store.writes != 1 || f.announced != 1 || len(primary.tokens.PublicKeys()) != 1 {
		t.Fatalf("writes=%d announced=%d after idle passes, want them unchanged", f.store.writes, f.announced)
	}
}

// The primary applies the rotation steps that are due and announces them;
// the other servers follow on their next read.
func TestStreamSigningKeeperAdvancesARotation(t *testing.T) {
	f := &signingKeeperFixture{store: &signingStore{}, keyedProxy: true, now: time.Now()}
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
	f := &signingKeeperFixture{store: &signingStore{}, keyedProxy: true, now: time.Now()}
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

// An API server from before the stream signing keys neither hides nor
// write-protects the row, so the primary does not create it while one runs:
// every live API replica must advertise streamSigningReplicaFeature. Until
// the census is installed nothing is created either; once the older
// replica's marker is gone, the keys are.
func TestStreamSigningKeysWaitForEveryAPIServer(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx := t.Context()
	current := cache.NewAPIReplicaPresence(client, "api-current")
	current.Advertise(streamSigningReplicaFeature)
	older := cache.NewAPIReplicaPresence(client, "api-older")
	for _, presence := range []*cache.APIReplicaPresence{current, older} {
		if err := presence.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
	}

	f := &signingKeeperFixture{store: &signingStore{}, keyedProxy: true, now: time.Now()}
	primary := f.keeper(true)
	primary.replicas = &streamSigningReplicas{}
	if err := primary.pass(ctx); err != nil || f.store.writes != 0 {
		t.Fatalf("before the census is installed: writes=%d err=%v, want none", f.store.writes, err)
	}
	primary.replicas.use(current)
	if err := primary.pass(ctx); err != nil || f.store.writes != 0 {
		t.Fatalf("beside an older API server: writes=%d err=%v, want none", f.store.writes, err)
	}
	server.SetTime(time.Now().Add(cache.APIReplicaTTL + time.Second))
	if err := current.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := primary.pass(ctx); err != nil || f.store.writes != 1 || len(primary.tokens.PublicKeys()) != 1 {
		t.Fatalf("after the older API server stopped: writes=%d keys=%d err=%v, want the keys created",
			f.store.writes, len(primary.tokens.PublicKeys()), err)
	}
}
