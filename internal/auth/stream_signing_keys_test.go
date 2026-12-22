package auth

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

var signingT0 = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

func mustStoredSigningKeys(t *testing.T, store *secretStore) *StreamSigningKeys {
	t.Helper()
	keys, err := LoadStreamSigningKeys(context.Background(), store)
	if err != nil || keys == nil {
		t.Fatalf("stored keys = %v, %v", keys, err)
	}
	return keys
}

// Servers that start at once on a database without keys each generate a set,
// and all of them must end up with the one that was stored, whether the row
// is missing or holds only whitespace.
func TestConcurrentPrimarySigningKeyInitializationConverges(t *testing.T) {
	for name, stored := range map[string]string{"no row": "", "whitespace": " \n"} {
		t.Run(name, func(t *testing.T) {
			const servers = 8
			store := &secretStore{heldReads: servers, readsDone: make(chan struct{})}
			if stored != "" {
				store.values = map[string]string{StreamSigningKeysSettingKey: stored}
			}
			kids := make([]string, servers)
			var wg sync.WaitGroup
			for i := range servers {
				wg.Go(func() {
					keys, err := EnsureStreamSigningKeys(context.Background(), store, signingT0)
					if err != nil {
						t.Errorf("server %d: %v", i, err)
						return
					}
					kids[i], _, _ = keys.Signing()
				})
			}
			wg.Wait()
			winner, _, ok := mustStoredSigningKeys(t, store).Signing()
			if !ok || !strings.HasPrefix(winner, StreamSigningKeyIDPrefix) || len(winner) != len(StreamSigningKeyIDPrefix)+32 {
				t.Fatalf("stored signing kid = %q, want %s and 128 bits of hex", winner, StreamSigningKeyIDPrefix)
			}
			for i, kid := range kids {
				if kid != winner {
					t.Errorf("server %d signs with %q, the stored set with %q", i, kid, winner)
				}
			}
			if store.writes != 1 {
				t.Errorf("writes = %d, want the one that landed", store.writes)
			}
		})
	}
}

// A stored set that does not parse is never replaced: a fresh set would
// orphan every token the old one signed, and a repaired one could sign with a
// key nobody published.
func TestEnsureStreamSigningKeysLeavesAnUnreadableSetAlone(t *testing.T) {
	store := &secretStore{values: map[string]string{StreamSigningKeysSettingKey: `{"version":2,"keys":[]}`}}
	if _, err := EnsureStreamSigningKeys(context.Background(), store, signingT0); err == nil {
		t.Fatal("an unreadable set was accepted")
	}
	if store.writes != 0 {
		t.Fatalf("writes = %d, want none", store.writes)
	}
	if _, _, err := AdvanceStreamSigningKeys(context.Background(), store, signingT0); err == nil {
		t.Fatal("a rotation step ran over an unreadable set")
	}
}

func TestParseStreamSigningKeysRefusesWhatItDoesNotUnderstand(t *testing.T) {
	fresh, err := newStreamSigningKeys(nil, signingT0)
	if err != nil {
		t.Fatal(err)
	}
	good, err := fresh.marshal()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(good), &doc); err != nil {
		t.Fatal(err)
	}
	key := doc["keys"].([]any)[0].(map[string]any)
	kid := key["kid"].(string)
	seed := key["private_key"].(string)
	mutate := func(edit func(doc map[string]any, key map[string]any)) string {
		var copyDoc map[string]any
		_ = json.Unmarshal([]byte(good), &copyDoc)
		edit(copyDoc, copyDoc["keys"].([]any)[0].(map[string]any))
		out, _ := json.Marshal(copyDoc)
		return string(out)
	}
	second := map[string]any{"kid": StreamSigningKeyIDPrefix + strings.Repeat("ab", 16), "private_key": seed, "created_at": 1}
	cases := map[string]string{
		"not JSON":       "st1-keys",
		"trailing data":  good + "{}",
		"unknown member": mutate(func(doc, _ map[string]any) { doc["extra"] = true }),
		"other version":  mutate(func(doc, _ map[string]any) { doc["version"] = 2 }),
		"no keys":        mutate(func(doc, _ map[string]any) { doc["keys"] = []any{} }),
		"foreign kid":    mutate(func(_, key map[string]any) { key["kid"] = "k1" }),
		"upper-case kid": mutate(func(_, key map[string]any) { key["kid"] = strings.ToUpper(kid) }),
		"short seed":     mutate(func(_, key map[string]any) { key["private_key"] = seed[:10] }),
		"padded seed":    mutate(func(_, key map[string]any) { key["private_key"] = seed + "=" }),
		"no signing key": mutate(func(_, key map[string]any) { delete(key, "activated_at") }),
		"two signing keys": mutate(func(doc, _ map[string]any) {
			doc["keys"] = append(doc["keys"].([]any), mergeKey(second, "activated_at", 5))
		}),
		"duplicate kid": mutate(func(doc, key map[string]any) {
			doc["keys"] = append(doc["keys"].([]any), mergeKey(second, "kid", key["kid"]))
		}),
		"retired, unsigned": mutate(func(doc, _ map[string]any) {
			doc["keys"] = append(doc["keys"].([]any), mergeKey(second, "not_after", 9))
		}),
	}
	for name, stored := range cases {
		if _, err := ParseStreamSigningKeys(stored); err == nil {
			t.Errorf("%s: accepted %s", name, stored)
		}
	}
	if _, err := ParseStreamSigningKeys(good); err != nil {
		t.Fatalf("the stored form does not read back: %v", err)
	}
}

func mergeKey(base map[string]any, member string, value any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	out[member] = value
	return out
}

// A rotation publishes the new key first, signs with it only after the
// publish lead, and keeps the key it replaced accepted for 25 hours after the
// last moment a server could still have signed with it.
func TestSigningRotationPublishesBeforeActivationAndOverlaps25Hours(t *testing.T) {
	ctx := context.Background()
	store := &secretStore{}
	if _, _, err := BeginStreamSigningRotation(ctx, store, signingT0); !errors.Is(err, ErrNoStreamSigningKeys) {
		t.Fatalf("a rotation without keys = %v, want ErrNoStreamSigningKeys", err)
	}
	first, err := EnsureStreamSigningKeys(ctx, store, signingT0)
	if err != nil {
		t.Fatal(err)
	}
	oldKID, _, _ := first.Signing()

	begun := signingT0.Add(time.Hour)
	published, nextKID, err := BeginStreamSigningRotation(ctx, store, begun)
	if err != nil {
		t.Fatal(err)
	}
	if kid, _, _ := published.Signing(); kid != oldKID {
		t.Fatalf("signing with %q as soon as the new key is published, want %q", kid, oldKID)
	}
	if _, err := published.Public().Lookup(nextKID, begun); err != nil {
		t.Fatalf("the new key is not in the public set before it signs: %v", err)
	}
	// A second request while one is under way starts nothing new.
	if _, again, err := BeginStreamSigningRotation(ctx, store, begun.Add(time.Minute)); err != nil || again != nextKID {
		t.Fatalf("second rotation = %q, %v, want the pending %q", again, err, nextKID)
	}

	early := begun.Add(StreamSigningPublishLead - time.Second)
	if keys, changed, err := AdvanceStreamSigningKeys(ctx, store, early); err != nil || changed {
		t.Fatalf("advance before the publish lead: changed=%v err=%v", changed, err)
	} else if kid, _, _ := keys.Signing(); kid != oldKID {
		t.Fatalf("signing with %q before the publish lead ended", kid)
	}
	writes := store.writes

	activated := begun.Add(StreamSigningPublishLead)
	keys, changed, err := AdvanceStreamSigningKeys(ctx, store, activated)
	if err != nil || !changed {
		t.Fatalf("advance at the publish lead: changed=%v err=%v", changed, err)
	}
	if kid, _, _ := keys.Signing(); kid != nextKID {
		t.Fatalf("signing with %q after activation, want %q", kid, nextKID)
	}
	var retired StreamSigningKey
	for _, key := range keys.Keys() {
		if key.ID == oldKID {
			retired = key
		}
	}
	lastIssuance := activated.Add(StreamSigningIssuanceGrace)
	if overlap := retired.NotAfter.Sub(lastIssuance); overlap < 25*time.Hour || overlap > 25*time.Hour+time.Minute {
		t.Fatalf("the replaced key is accepted for %s after its last possible issuance, want 25h", overlap)
	}
	if _, err := keys.Public().Lookup(oldKID, retired.NotAfter); err != nil {
		t.Fatalf("the replaced key is refused inside its overlap: %v", err)
	}

	// Nothing is due again until the replaced key's overlap is over, and the
	// usual pass writes nothing.
	if _, changed, err := AdvanceStreamSigningKeys(ctx, store, retired.NotAfter); err != nil || changed {
		t.Fatalf("advance at not_after: changed=%v err=%v", changed, err)
	}
	if store.writes != writes+1 {
		t.Fatalf("writes = %d, want one for the activation", store.writes-writes)
	}
	if got := len(mustStoredSigningKeys(t, store).Keys()); got != 2 {
		t.Fatalf("%d keys stored at the replaced key's not_after, want both", got)
	}
	keys, changed, err = AdvanceStreamSigningKeys(ctx, store, retired.NotAfter.Add(time.Second))
	if err != nil || !changed || len(keys.Keys()) != 1 {
		t.Fatalf("advance after not_after: %d keys, changed=%v err=%v, want the replaced key dropped", len(keys.Keys()), changed, err)
	}
}

// A key that is still accepted is never dropped to make room for another.
func TestSigningRotationNeverEvictsAnAcceptedKey(t *testing.T) {
	ctx := context.Background()
	store := &secretStore{}
	if _, err := EnsureStreamSigningKeys(ctx, store, signingT0); err != nil {
		t.Fatal(err)
	}
	now := signingT0
	for range maxStreamSigningKeys - 1 {
		now = now.Add(time.Minute)
		if _, _, err := BeginStreamSigningRotation(ctx, store, now); err != nil {
			t.Fatal(err)
		}
		now = now.Add(StreamSigningPublishLead)
		if _, changed, err := AdvanceStreamSigningKeys(ctx, store, now); err != nil || !changed {
			t.Fatalf("activation: changed=%v err=%v", changed, err)
		}
	}
	full := mustStoredSigningKeys(t, store)
	if len(full.Keys()) != maxStreamSigningKeys {
		t.Fatalf("%d keys, want a full set of %d", len(full.Keys()), maxStreamSigningKeys)
	}
	if _, _, err := BeginStreamSigningRotation(ctx, store, now.Add(time.Minute)); !errors.Is(err, ErrStreamSigningKeysFull) {
		t.Fatalf("rotation over a full set of accepted keys = %v, want ErrStreamSigningKeysFull", err)
	}
	if got := mustStoredSigningKeys(t, store).Keys(); len(got) != maxStreamSigningKeys {
		t.Fatalf("%d keys after the refused rotation, want all %d kept", len(got), maxStreamSigningKeys)
	}
	// Once the oldest is past its overlap, its place is free.
	oldest := full.Keys()[0].NotAfter
	if _, _, err := BeginStreamSigningRotation(ctx, store, oldest.Add(time.Second)); err != nil {
		t.Fatalf("rotation after the oldest key retired: %v", err)
	}
}

// The public set carries no private key, and the stored form is the only
// place the seed appears.
func TestStreamSigningPublicSetHoldsNoPrivateKey(t *testing.T) {
	keys, err := newStreamSigningKeys(nil, signingT0)
	if err != nil {
		t.Fatal(err)
	}
	_, private, _ := keys.Signing()
	stored, err := keys.marshal()
	if err != nil {
		t.Fatal(err)
	}
	seed := streamSigningSeedEncoding.EncodeToString(private.Seed())
	if !strings.Contains(stored, seed) {
		t.Fatal("the stored form does not hold the seed")
	}
	public, err := json.Marshal(keys.Public())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(public), seed) || strings.Contains(string(public), `"d"`) || strings.Contains(string(public), "private") {
		t.Fatalf("the public set leaks the private key: %s", public)
	}
	for _, key := range keys.Keys() {
		if key.private != nil {
			t.Fatal("Keys returns a private key")
		}
	}
	// The seed form a restore writes reads back as a set with one signing key.
	restored, err := ParseStreamSigningKeys(NewStreamSigningKeysFromSeed(private.Seed()))
	if err != nil {
		t.Fatal(err)
	}
	if _, key, ok := restored.Signing(); !ok || !key.Equal(ed25519.NewKeyFromSeed(private.Seed())) {
		t.Fatal("the set built from a seed does not sign with that seed's key")
	}
	if NewStreamSigningKeysFromSeed([]byte("short")) != "" {
		t.Fatal("a short seed produced a set")
	}
}

// An emergency replacement swaps every stored key, the one signing and any
// pending, for one new key that signs at once: nothing the old keys signed
// verifies against the new set. Without keys there is nothing to replace.
func TestReplaceStreamSigningKeysDropsEveryOldKeyAtOnce(t *testing.T) {
	ctx := context.Background()
	store := &secretStore{}
	if _, _, err := ReplaceStreamSigningKeys(ctx, store, signingT0); !errors.Is(err, ErrNoStreamSigningKeys) {
		t.Fatalf("a replacement without keys = %v, want ErrNoStreamSigningKeys", err)
	}
	first, err := EnsureStreamSigningKeys(ctx, store, signingT0)
	if err != nil {
		t.Fatal(err)
	}
	oldKID, _, _ := first.Signing()
	_, pendingKID, err := BeginStreamSigningRotation(ctx, store, signingT0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	now := signingT0.Add(2 * time.Hour)
	keys, kid, err := ReplaceStreamSigningKeys(ctx, store, now)
	if err != nil {
		t.Fatal(err)
	}
	if signing, _, _ := keys.Signing(); signing != kid || kid == oldKID || kid == pendingKID || len(keys.Keys()) != 1 {
		t.Fatalf("after the replacement: signing %q (new %q), %d keys", signing, kid, len(keys.Keys()))
	}
	stored := mustStoredSigningKeys(t, store)
	for _, old := range []string{oldKID, pendingKID} {
		if _, err := stored.Public().Lookup(old, now); err == nil {
			t.Fatalf("key %s is still accepted after the replacement", old)
		}
	}
}

// A stored set that no longer parses is not a reason to refuse the
// emergency replacement: it is what repairs it.
func TestReplaceStreamSigningKeysRepairsAnUnreadableSet(t *testing.T) {
	ctx := context.Background()
	store := &secretStore{}
	if _, err := store.SetIfAbsent(ctx, StreamSigningKeysSettingKey, "{not a key set"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadStreamSigningKeys(ctx, store); err == nil {
		t.Fatal("the damaged set was read")
	}
	_, kid, err := ReplaceStreamSigningKeys(ctx, store, signingT0)
	if err != nil {
		t.Fatalf("replacing an unreadable set: %v", err)
	}
	if signing, _, _ := mustStoredSigningKeys(t, store).Signing(); signing != kid {
		t.Fatalf("stored signing key %q, want the new %q", signing, kid)
	}
}
